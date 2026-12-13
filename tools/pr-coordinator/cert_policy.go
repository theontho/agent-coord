package main

// Review evidence and ready-router plans for exact-head certification.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ReviewState is the current-head review gate.
type ReviewState int

const (
	ReviewStateMissing ReviewState = iota + 1
	ReviewStateRequested
	ReviewStateInProgress
	ReviewStateBlocked
	ReviewStateSettled
	ReviewStateStartTimeout
)

var reviewStateNames = map[ReviewState]string{
	ReviewStateMissing:      "MISSING",
	ReviewStateRequested:    "REQUESTED",
	ReviewStateInProgress:   "IN_PROGRESS",
	ReviewStateBlocked:      "BLOCKED",
	ReviewStateSettled:      "SETTLED",
	ReviewStateStartTimeout: "START_TIMEOUT",
}

// Name is the enum member name (ReviewState.X.name).
func (s ReviewState) Name() string { return reviewStateNames[s] }

// String is str(ReviewState.X).
func (s ReviewState) String() string { return "ReviewState." + s.Name() }

// Settled is the ReviewState.settled property.
func (s ReviewState) Settled() bool {
	return s == ReviewStateSettled || s == ReviewStateStartTimeout
}

// certPolicyTime is time.time (patchable).
var certPolicyTime = UnixNow

// certPolicySleep is time.sleep for fetch retries (patchable).
var certPolicySleep = sleepSeconds

// certPolicyRun is subprocess.run for the router (patchable).
var certPolicyRun = Run

func certPolicyReviewMarker(pr int) string {
	return filepath.Join(P.Data, fmt.Sprintf("draft-prerequisites-%d.json", pr))
}

// certPolicyReviewStartSeconds is drafts.review_start_seconds (a number).
func certPolicyReviewStartSeconds() float64 {
	v := P.Get("drafts", "review_start_seconds", 1800)
	f, ok := AsFloat(v)
	if !ok {
		panic(TypeError("unsupported operand type(s) for >=: 'float' and '" + typeName(v) + "'"))
	}
	return f
}

// certPolicyFullmatch is re.fullmatch(pattern, text) is not None.
func certPolicyFullmatch(pattern, text string) bool {
	re, err := regexp.Compile(`\A(?:` + pattern + `)\z`)
	if err != nil {
		panic(&PyErr{Type: "PatternError", Msg: err.Error()})
	}
	return re.MatchString(text)
}

// certPolicyReviewState resolves the current-head review gate, including
// recorded timeout evidence.
func certPolicyReviewState(pr int, head string, row *Map) ReviewState {
	if Idx(row, "headRefOid") != head {
		return ReviewStateBlocked
	}
	pattern := Str(P.Get("drafts", "reviewer_pattern",
		`(?i)^(?:app/)?copilot(?:-pull-request-reviewer)?(?:\[bot\])?$`))
	reviews := landingJSONGh("api", fmt.Sprintf("repos/%s/pulls/%d/reviews", P.Repo, pr), "--paginate", "--slurp")
	var exact []*Map
	for _, page := range asList(reviews) {
		for _, e := range asList(page) {
			entry, _ := e.(*Map)
			if entry.Get("commit_id") == head {
				exact = append(exact, entry)
			}
		}
	}
	accepted := false
	for _, entry := range exact {
		st := entry.Get("state")
		if st != "APPROVED" && st != "COMMENTED" && st != "CHANGES_REQUESTED" {
			continue
		}
		user, _ := entry.Get("user").(*Map)
		if !Truthy(user) || user.Get("type") != "Bot" {
			continue
		}
		if certPolicyFullmatch(pattern, IdxStr(user, "login")) {
			accepted = true
			break
		}
	}
	requests, _ := row.GetOr("reviewRequests", NewMap()).(*Map)
	nodes := asList(requests.GetOr("nodes", []any{}))
	pageInfo, _ := requests.GetOr("pageInfo", NewMap()).(*Map)
	truncated := Truthy(pageInfo.Get("hasNextPage"))
	inProgress := false
	for _, entry := range exact {
		if entry.Get("state") == "PENDING" {
			inProgress = true
		}
	}
	if inProgress || (accepted && (len(nodes) > 0 || truncated)) {
		return ReviewStateInProgress
	}
	if accepted {
		if landingReviewed(row) {
			return ReviewStateSettled
		}
		return ReviewStateBlocked
	}
	marker := LoadMap(certPolicyReviewMarker(pr))
	since := marker.Get("review_wait_since")
	if marker.Get("head") == head && Truthy(marker.Get("independent_review")) && since != nil {
		sinceF, _ := AsFloat(since)
		if certPolicyTime()-sinceF >= certPolicyReviewStartSeconds() && !truncated {
			all := true
			for _, n := range nodes {
				node, _ := n.(*Map)
				reviewer, _ := node.Get("requestedReviewer").(*Map)
				login := Str(reviewer.GetOr("login", ""))
				if !certPolicyFullmatch(pattern, login) {
					all = false
					break
				}
			}
			if all && landingReviewed(row) {
				return ReviewStateStartTimeout
			}
		}
	}
	if len(nodes) > 0 || truncated {
		return ReviewStateRequested
	}
	return ReviewStateMissing
}

// certPolicyStatuses maps each certification context to its latest state.
func certPolicyStatuses(head string) *Map {
	pages := landingJSONGh("api", fmt.Sprintf("repos/%s/commits/%s/statuses", P.Repo, head), "--paginate", "--slurp")
	latest := NewMap()
	for _, page := range asList(pages) {
		for _, row := range asList(page) {
			context := IdxStr(row, "context")
			if strings.HasPrefix(context, P.CertPrefix) {
				latest.SetDefault(context, Idx(row, "state"))
			}
		}
	}
	return latest
}

func certPolicyRouted() bool {
	return Truthy(P.Get("certification", "ready_router", nil))
}

func certPolicyPlannedPath(pr int, head, base string) string {
	return filepath.Join(P.Data, "cert-plans", fmt.Sprintf("%d-%s-%s.json", pr, head, base))
}

// certPolicyPlanOutcome is the saved plan's outcome (nil when absent).
func certPolicyPlanOutcome(pr int, head, base string) any {
	return LoadMap(certPolicyPlannedPath(pr, head, base)).Get("outcome")
}

var certPolicyFetchRetryDelays = []float64{0.5, 1.0, 2.0}

func certPolicyTransientFetchLockError(stderr string) bool {
	text := strings.ToLower(stderr)
	return strings.Contains(text, "cannot lock ref") ||
		(strings.Contains(text, "unable to create") && strings.Contains(text, ".lock") && strings.Contains(text, "file exists"))
}

func certPolicyFetchRouterRefs(pr int, delays []float64) {
	command := []string{"git", "fetch", "-q", "--no-tags", P.Remote, P.Base, fmt.Sprintf("pull/%d/head", pr)}
	for attempt := 0; attempt <= len(delays); attempt++ {
		result := certPolicyRun(command, RunOpts{Cwd: P.Checkout, Capture: true, Timeout: 120})
		if result.Code == 0 {
			return
		}
		if attempt < len(delays) && certPolicyTransientFetchLockError(result.Stderr) {
			certPolicySleep(delays[attempt])
			continue
		}
		panic(CalledProcessError(result))
	}
}

var certPolicyOIDRe = regexp.MustCompile(`\A[a-f0-9]{40}\z`)
var certPolicyLayerRe = regexp.MustCompile(`\A[a-z0-9-]+\z`)

// certPolicyRouterLayers runs a trusted project router against the pinned
// PR and base commits and returns the set of layers.
func certPolicyRouterLayers(pr int, head, base string) map[string]bool {
	if !certPolicyOIDRe.MatchString(head) || !certPolicyOIDRe.MatchString(base) {
		panic(ValueError("certification router needs full base and head commit IDs"))
	}
	certPolicyFetchRouterRefs(pr, certPolicyFetchRetryDelays)
	command := P.Command("certification", "ready_router", nil, map[string]any{"pr": pr, "head": head, "base": base})
	output := certPolicyRun(command, RunOpts{Cwd: P.Checkout, Capture: true, Check: true, Timeout: 90}).Stdout
	loads := func(s string) any {
		v, err := JSONLoadsString(s)
		if err != nil {
			panic(err)
		}
		return v
	}
	var layers any
	if P.Get("certification", "ready_router_format", "json") == "actions" {
		fields := map[string]string{}
		for _, line := range splitLines(output) {
			if k, v, ok := strings.Cut(line, "="); ok {
				fields[k] = v
			}
		}
		cli, hasCli := fields["cli"]
		if fields["routed"] != "true" || !hasCli || (cli != "true" && cli != "false") {
			panic(ValueError("ready router did not return valid route flags"))
		}
		// Hosted smoke/optional workflows in a policy-only diff are not local lanes.
		required, ok := fields["required_layers"]
		if !ok {
			panic(KeyError("required_layers"))
		}
		layers = loads(required)
		if cli == "false" {
			layers = []any{"generic"}
		} else {
			moves, ok := fields["move_modules"]
			if !ok {
				panic(KeyError("move_modules"))
			}
			if Truthy(loads(moves)) {
				layers = []any{"generic"}
			}
		}
	} else {
		plan := loads(output)
		if Idx(plan, "head") != head || Idx(plan, "base") != base {
			panic(ValueError("ready router returned a plan for a different head or base"))
		}
		layers = Idx(plan, "layers")
	}
	list, ok := layers.([]any)
	valid := ok
	hasGeneric := false
	set := map[string]bool{}
	if ok {
		for _, l := range list {
			s, isStr := l.(string)
			if !isStr || !certPolicyLayerRe.MatchString(s) {
				valid = false
				continue
			}
			if s == "generic" {
				hasGeneric = true
			}
			set[s] = true
		}
	}
	if !valid || !hasGeneric {
		panic(ValueError("ready router returned invalid certification layers"))
	}
	return set
}

// certPolicyRoutedTargets maps attestations to aliases and slots without
// substituting native platforms: target -> {host: layer}, in slot order.
func certPolicyRoutedTargets(layers map[string]bool, slots *Map) *Map {
	mapping, _ := P.Get("certification", "layers", NewMap()).(*Map)
	out := NewMap()
	for _, target := range slots.Keys() {
		hosts := NewMap()
		for _, h := range asList(slots.Get(target)) {
			host := Str(h)
			var layer any
			if mapping.Get(target) == "platform" {
				spec, ok := P.Hosts.Get(host).(*Map)
				if !ok {
					panic(KeyError(host))
				}
				layer = spec.Get("platform")
			} else {
				layer = mapping.GetOr(target, target)
			}
			if s, isStr := layer.(string); isStr && layers[s] {
				hosts.Set(host, s)
			}
		}
		out.Set(target, hosts)
	}
	return out
}

// certPolicySortedLayers returns a layer set in sorted order.
func certPolicySortedLayers(layers map[string]bool) []string {
	out := make([]string, 0, len(layers))
	for l := range layers {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("cert-plans/*.json", "draft-prerequisites-*.json")
