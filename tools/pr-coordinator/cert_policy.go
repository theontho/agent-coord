package prcoord

// Review evidence and ready-router plans for exact-head certification.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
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

// Settled reports a review that no longer holds readiness back.
func (s ReviewState) Settled() bool {
	return s == ReviewStateSettled || s == ReviewStateStartTimeout
}

// draftMarker is DATA/draft-prerequisites-PR.json: what has been done for
// a draft's head on the way to readiness.
type draftMarker struct {
	Head string `json:"head"`
	// ReviewWaitSince is when the wait for the head's review began (Unix
	// time).
	ReviewWaitSince   *float64 `json:"review_wait_since,omitempty"`
	Review            bool     `json:"review,omitempty"`             // the reviewer was requested
	IndependentReview bool     `json:"independent_review,omitempty"` // a clean independent review was recorded
	// Cert lists the certification targets requested ("*" for the
	// default set) when no ready router plans certification.
	Cert         []string      `json:"cert,omitempty"`
	RouteAttempt *routeAttempt `json:"route_attempt,omitempty"`
}

// routeAttempt is the latest routed certification request.
type routeAttempt struct {
	Base     string `json:"base"`
	PID      int    `json:"pid"`
	Requests int    `json:"requests"`
}

func certPolicyReviewMarker(pr int) string {
	return filepath.Join(P.Data, fmt.Sprintf("draft-prerequisites-%d.json", pr))
}

// loadDraftMarker reads the PR's marker; an unreadable one is empty.
func loadDraftMarker(pr int) draftMarker {
	var m draftMarker
	if state.ReadJSON(certPolicyReviewMarker(pr), &m) != nil {
		return draftMarker{}
	}
	return m
}

var (
	certPolicyReMu    sync.Mutex
	certPolicyReCache = map[string]*regexp.Regexp{}
)

func certPolicyCompile(pattern string) (*regexp.Regexp, error) {
	certPolicyReMu.Lock()
	re, ok := certPolicyReCache[pattern]
	certPolicyReMu.Unlock()
	if ok {
		return re, nil
	}
	compiled, err := regexp.Compile(`\A(?:` + pattern + `)\z`)
	if err != nil {
		return nil, fmt.Errorf("drafts.reviewer_pattern: %w", err)
	}
	certPolicyReMu.Lock()
	certPolicyReCache[pattern] = compiled
	certPolicyReMu.Unlock()
	return compiled, nil
}

// prReview is a pull request review from the REST API.
type prReview struct {
	CommitID string `json:"commit_id"`
	State    string `json:"state"`
	User     *struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

// certPolicyReviewState resolves the current-head review gate, including
// recorded timeout evidence.
func certPolicyReviewState(ctx context.Context, pr int, head string, row *PullRequest) (ReviewState, error) {
	if row.HeadRefOid != head {
		return ReviewStateBlocked, nil
	}
	pattern := P.Cfg.Drafts.ReviewerPattern
	var pages [][]prReview
	if err := ghJSON(ctx, &pages, "api", fmt.Sprintf("repos/%s/pulls/%d/reviews?per_page=100", P.Repo, pr), "--paginate", "--slurp"); err != nil {
		return 0, err
	}
	var reviewerRe *regexp.Regexp
	matchReviewer := func(text string) (bool, error) {
		if reviewerRe == nil {
			var err error
			reviewerRe, err = certPolicyCompile(pattern)
			if err != nil {
				return false, err
			}
		}
		return reviewerRe.MatchString(text), nil
	}
	var exact []prReview
	for _, page := range pages {
		for _, r := range page {
			if r.CommitID == head {
				exact = append(exact, r)
			}
		}
	}
	accepted, inProgress := false, false
	for _, r := range exact {
		if r.State == "PENDING" {
			inProgress = true
		}
		if accepted || (r.State != "APPROVED" && r.State != "COMMENTED" && r.State != "CHANGES_REQUESTED") ||
			r.User == nil || r.User.Type != "Bot" {
			continue
		}
		ok, err := matchReviewer(r.User.Login)
		if err != nil {
			return 0, err
		}
		accepted = ok
	}
	nodes := row.ReviewRequests.Nodes
	truncated := row.ReviewRequests.PageInfo.HasNextPage
	if inProgress || (accepted && (len(nodes) > 0 || truncated)) {
		return ReviewStateInProgress, nil
	}
	if accepted {
		if landingReviewed(row) {
			return ReviewStateSettled, nil
		}
		return ReviewStateBlocked, nil
	}
	marker := loadDraftMarker(pr)
	if marker.Head == head && marker.IndependentReview && marker.ReviewWaitSince != nil &&
		UnixNow()-*marker.ReviewWaitSince >= P.Cfg.Drafts.ReviewStartSeconds && !truncated {
		all := true
		for _, n := range nodes {
			login := ""
			if n.RequestedReviewer != nil {
				login = n.RequestedReviewer.Login
			}
			ok, err := matchReviewer(login)
			if err != nil {
				return 0, err
			}
			if !ok {
				all = false
				break
			}
		}
		if all && landingReviewed(row) {
			return ReviewStateStartTimeout, nil
		}
	}
	if len(nodes) > 0 || truncated {
		return ReviewStateRequested, nil
	}
	return ReviewStateMissing, nil
}

// CertStatus is a certification context's latest state on a commit.
type CertStatus struct{ Context, State string }

// CertStatuses are a commit's certification contexts, newest state of
// each, in GitHub's order.
type CertStatuses []CertStatus

// Get returns the context's state ("" when it has none).
func (s CertStatuses) Get(context string) string {
	for _, st := range s {
		if st.Context == context {
			return st.State
		}
	}
	return ""
}

// Has reports whether the context has a state.
func (s CertStatuses) Has(context string) bool {
	for _, st := range s {
		if st.Context == context {
			return true
		}
	}
	return false
}

// String lists each context's state, for messages.
func (s CertStatuses) String() string {
	parts := make([]string, len(s))
	for i, st := range s {
		parts[i] = strconv.Quote(st.Context) + ": " + strconv.Quote(st.State)
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// certPolicyStatuses returns each certification context's latest state on
// the commit. It queries GitHub's combined status endpoint (which returns only
// the latest state per context) and also accepts legacy raw status arrays.
func certPolicyStatuses(ctx context.Context, head string) (CertStatuses, error) {
	type statusRow struct {
		Context string `json:"context"`
		State   string `json:"state"`
	}
	type combinedPage struct {
		Statuses []statusRow `json:"statuses"`
		Context  string      `json:"context"`
		State    string      `json:"state"`
	}
	var raw json.RawMessage
	if err := ghJSON(ctx, &raw, "api", fmt.Sprintf("repos/%s/commits/%s/status?per_page=100", P.Repo, head), "--paginate", "--slurp"); err != nil {
		return nil, err
	}
	prefix := P.Cfg.Certification.StatusPrefix
	var latest CertStatuses
	seen := map[string]struct{}{}
	addRow := func(row statusRow) {
		if !strings.HasPrefix(row.Context, prefix) {
			return
		}
		if _, ok := seen[row.Context]; ok {
			return
		}
		seen[row.Context] = struct{}{}
		latest = append(latest, CertStatus(row))
	}
	var combinedPages []combinedPage
	if err := json.Unmarshal(raw, &combinedPages); err == nil {
		for _, page := range combinedPages {
			if page.Statuses == nil && page.Context != "" {
				addRow(statusRow{Context: page.Context, State: page.State})
				continue
			}
			for _, row := range page.Statuses {
				addRow(row)
			}
		}
		return latest, nil
	}
	var legacyPages [][]statusRow
	if err := json.Unmarshal(raw, &legacyPages); err == nil {
		for _, page := range legacyPages {
			for _, row := range page {
				addRow(row)
			}
		}
		return latest, nil
	}
	var single combinedPage
	if err := json.Unmarshal(raw, &single); err == nil {
		for _, row := range single.Statuses {
			addRow(row)
		}
		return latest, nil
	}
	return nil, fmt.Errorf("gh api: unexpected commit status response")
}

func certPolicyRouted() bool {
	return len(P.Cfg.Certification.ReadyRouter) > 0
}

func certPolicyPlannedPath(pr int, head, base string) string {
	return filepath.Join(P.Data, "cert-plans", fmt.Sprintf("%d-%s-%s.json", pr, head, base))
}

// certPolicyPlanOutcome is the saved plan's outcome ("" when there is
// none).
func certPolicyPlanOutcome(pr int, head, base string) string {
	var plan struct {
		Outcome string `json:"outcome"`
	}
	if state.ReadJSON(certPolicyPlannedPath(pr, head, base), &plan) != nil {
		return ""
	}
	return plan.Outcome
}

var certPolicyFetchRetryDelays = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}

func certPolicyTransientFetchLockError(stderr string) bool {
	text := strings.ToLower(stderr)
	return strings.Contains(text, "cannot lock ref") ||
		(strings.Contains(text, "unable to create") && strings.Contains(text, ".lock") && strings.Contains(text, "file exists"))
}

func certPolicyFetchRouterRefs(ctx context.Context, pr int, delays []time.Duration) error {
	command := []string{"git", "fetch", "-q", "--no-tags", P.Remote, P.Base, fmt.Sprintf("pull/%d/head", pr)}
	for attempt := 0; ; attempt++ {
		result, err := runCaptureIn(ctx, command, CmdOpts{Dir: P.Checkout, Timeout: 120 * time.Second})
		if err != nil {
			return err
		}
		if result.Code == 0 {
			return nil
		}
		if attempt < len(delays) && certPolicyTransientFetchLockError(result.Stderr) {
			if err := sleepContext(ctx, delays[attempt]); err != nil {
				return err
			}
			continue
		}
		return checkExit(result)
	}
}

var certPolicyOIDRe = regexp.MustCompile(`\A[a-f0-9]{40}\z`)
var certPolicyLayerRe = regexp.MustCompile(`\A[a-z0-9-]+\z`)

var errRouterLayers = errors.New("ready router returned invalid certification layers")

// certPolicyRouterLayers runs a trusted project router against the pinned
// PR and base commits and returns the set of layers.
func certPolicyRouterLayers(ctx context.Context, pr int, head, base string) (map[string]bool, error) {
	if !certPolicyOIDRe.MatchString(head) || !certPolicyOIDRe.MatchString(base) {
		return nil, errors.New("certification router needs full base and head commit IDs")
	}
	if err := certPolicyFetchRouterRefs(ctx, pr, certPolicyFetchRetryDelays); err != nil {
		return nil, err
	}
	command := P.Expand(P.Cfg.Certification.ReadyRouter, map[string]string{"pr": strconv.Itoa(pr), "head": head, "base": base})
	result, err := runCaptureIn(ctx, command, CmdOpts{Dir: P.Checkout, Timeout: 90 * time.Second})
	if err != nil {
		return nil, err
	}
	if err := checkExit(result); err != nil {
		return nil, err
	}
	output := result.Stdout
	var layers any
	if P.Cfg.Certification.ReadyRouterFormat == "actions" {
		fields := map[string]string{}
		for _, line := range splitLines(output) {
			if k, v, ok := strings.Cut(line, "="); ok {
				fields[k] = v
			}
		}
		cli, hasCli := fields["cli"]
		if fields["routed"] != "true" || !hasCli || (cli != "true" && cli != "false") {
			return nil, errors.New("ready router did not return valid route flags")
		}
		// Hosted smoke/optional workflows in a policy-only diff are not local lanes.
		required, ok := fields["required_layers"]
		if !ok {
			return nil, errors.New("ready router did not return required_layers")
		}
		if err := json.Unmarshal([]byte(required), &layers); err != nil {
			return nil, fmt.Errorf("ready router required_layers: %w", err)
		}
		if cli == "false" {
			layers = []any{"generic"}
		} else {
			moves, ok := fields["move_modules"]
			if !ok {
				return nil, errors.New("ready router did not return move_modules")
			}
			var moved any
			if err := json.Unmarshal([]byte(moves), &moved); err != nil {
				return nil, fmt.Errorf("ready router move_modules: %w", err)
			}
			if routerMovesModules(moved) {
				layers = []any{"generic"}
			}
		}
	} else {
		var plan struct {
			Head   string `json:"head"`
			Base   string `json:"base"`
			Layers any    `json:"layers"`
		}
		if err := json.Unmarshal([]byte(output), &plan); err != nil {
			return nil, fmt.Errorf("ready router plan: %w", err)
		}
		if plan.Head != head || plan.Base != base {
			return nil, errors.New("ready router returned a plan for a different head or base")
		}
		layers = plan.Layers
	}
	list, ok := layers.([]any)
	if !ok {
		return nil, errRouterLayers
	}
	set := map[string]bool{}
	for _, l := range list {
		s, isStr := l.(string)
		if !isStr || !certPolicyLayerRe.MatchString(s) {
			return nil, errRouterLayers
		}
		set[s] = true
	}
	if !set["generic"] {
		return nil, errRouterLayers
	}
	return set, nil
}

// routerMovesModules reports whether the router's move_modules value names
// any move: a non-empty list or object, true, a nonzero number or text.
func routerMovesModules(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// RoutedTarget is a certification target's mapped hosts and the layer
// each certifies.
type RoutedTarget struct {
	Target string
	Hosts  []HostLayer
}

// HostLayer is a host certifying a layer.
type HostLayer struct{ Host, Layer string }

// certPolicyRoutedTargets maps attestations to aliases and slots without
// substituting native platforms, in slot order.
func certPolicyRoutedTargets(layers map[string]bool) []RoutedTarget {
	cert := &P.Cfg.Certification
	var out []RoutedTarget
	for _, target := range P.Cfg.SlotKeys() {
		t := RoutedTarget{Target: target}
		for _, host := range cert.Slots[target] {
			layer := cert.Layer(target)
			if layer == "platform" {
				layer = P.HostSpec(host).Platform
			}
			if layers[layer] {
				t.Hosts = append(t.Hosts, HostLayer{host, layer})
			}
		}
		out = append(out, t)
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
