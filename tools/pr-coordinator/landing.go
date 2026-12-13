package main

// Fail-closed GitHub checks shared by landing and refresh operations.

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// landingGh is patchable for tests.
var landingGh = Gh

// landingJSONGh runs gh and parses JSON stdout; raises RuntimeError on a
// nonzero exit or GraphQL errors.
func landingJSONGh(args ...string) any {
	result := landingGh(RunOpts{Capture: true, Timeout: 90}, args...)
	if result.Code != 0 {
		msg := strings.TrimSpace(result.Stderr)
		if msg == "" {
			msg = "gh " + args[0] + " failed"
		}
		panic(RuntimeError(msg))
	}
	data, err := JSONLoadsString(result.Stdout)
	if err != nil {
		panic(err)
	}
	if m, ok := data.(*Map); ok && Truthy(m.Get("errors")) {
		panic(RuntimeError(Str(m.Get("errors"))))
	}
	return data
}

// landingQuery runs a repository GraphQL selection and returns repository.
func landingQuery(selection string, args ...string) *Map {
	data := landingJSONGh(append([]string{"api", "graphql", "-f", "query=" + P.GraphQL(selection)}, args...)...)
	return IdxMap(data, "data", "repository")
}

// landingPull returns pullRequest(number){selection}.
func landingPull(number int, selection string) *Map {
	return IdxMap(landingQuery(fmt.Sprintf("pullRequest(number:%d){%s}", number, selection)), "pullRequest")
}

func landingQueued(number int) bool {
	return Truthy(Idx(landingPull(number, "mergeQueueEntry{position}"), "mergeQueueEntry"))
}

// landingQueueNumbers lists PR numbers in the base branch merge queue.
func landingQueueNumbers() []int {
	branch := JSONCompact(P.Base)
	cursor := ""
	var out []int
	for {
		after := ""
		if cursor != "" {
			after = ",after:" + JSONCompact(cursor)
		}
		queue := IdxMap(landingQuery("mergeQueue(branch:"+branch+"){entries(first:100"+after+")"+
			"{nodes{pullRequest{number}} pageInfo{hasNextPage endCursor}}}"), "mergeQueue")
		if queue == nil {
			return out
		}
		entries := IdxMap(queue, "entries")
		for _, row := range IdxList(entries, "nodes") {
			out = append(out, IdxInt(row, "pullRequest", "number"))
		}
		if !Truthy(Idx(entries, "pageInfo", "hasNextPage")) {
			return out
		}
		cursor = Str(Idx(entries, "pageInfo", "endCursor"))
	}
}

// landingChecks returns (ready, pending, rows) for gh pr checks.
func landingChecks(number int) (bool, bool, []any) {
	result := landingGh(RunOpts{Capture: true, Timeout: 90}, "pr", "checks", strconv.Itoa(number), "--json", "bucket,name,workflow,link")
	parsed, err := JSONLoadsString(result.Stdout)
	if err != nil {
		return false, false, []any{}
	}
	rows, ok := parsed.([]any)
	if !ok {
		return false, false, []any{}
	}
	for _, r := range rows {
		if _, ok := r.(*Map); !ok {
			return false, false, []any{}
		}
	}
	pending := false
	for _, r := range rows {
		if r.(*Map).Get("bucket") == "pending" {
			pending = true
		}
	}
	command := P.Command("landing", "pr_checks_ready", nil, map[string]any{"pr": number})
	if len(command) > 0 {
		input := result.Stdout
		gate := Run(command, RunOpts{Cwd: P.Checkout, Input: &input, Capture: true, Timeout: 180})
		return gate.Code == 0, pending, rows
	}
	required := map[string]bool{}
	for _, r := range asList(P.Get("landing", "required_checks", []any{"required"})) {
		required[Str(r)] = true
	}
	passed := map[string]bool{}
	allOK := true
	for _, r := range rows {
		row := r.(*Map)
		bucket := row.Get("bucket")
		if bucket == "pass" {
			passed[Str(row.Get("name"))] = true
		}
		if bucket != "pass" && bucket != "skipping" {
			allOK = false
		}
	}
	subset := true
	for name := range required {
		if !passed[name] {
			subset = false
		}
	}
	return result.Code == 0 && len(required) > 0 && subset && allOK, pending, rows
}

const landingReviewSelection = "id state isDraft author{__typename login} isCrossRepository baseRefName headRefName headRefOid " +
	"mergeable mergeStateStatus reviewDecision mergeQueueEntry{position} autoMergeRequest{enabledAt} " +
	"labels(first:100){nodes{name} pageInfo{hasNextPage}} " +
	"reviewRequests(first:100){nodes{requestedReviewer{... on Bot{login} ... on User{login}}} " +
	"pageInfo{hasNextPage}} " +
	"reviewThreads(first:100){nodes{isResolved} pageInfo{hasNextPage}}"

// landingReview fetches the fields every landing decision uses.
func landingReview(number int) *Map { return landingPull(number, landingReviewSelection) }

// landingLabels is the set of label names.
func landingLabels(info *Map) map[string]bool {
	out := map[string]bool{}
	for _, e := range IdxList(info, "labels", "nodes") {
		out[IdxStr(e, "name")] = true
	}
	return out
}

func landingAllowedBot(info *Map) bool {
	author := info.Map("author")
	// GraphQL returns an unprefixed login for a Bot; the config uses app/<login>.
	branches := asList(P.BotBranches.Get("app/" + Str(author.Get("login"))))
	if author.Get("__typename") != "Bot" || Idx(info, "isCrossRepository") != false || Idx(info, "baseRefName") != P.Base {
		return false
	}
	head := Idx(info, "headRefName")
	for _, b := range branches {
		if b == head {
			return true
		}
	}
	return false
}

func landingOwnerAuthored(info *Map) bool {
	return info.Map("author").Get("login") == P.Owner && !Truthy(Idx(info, "isCrossRepository"))
}

func landingBotAdmission(pr int) string {
	return filepath.Join(P.Data, "bot-admissions", fmt.Sprintf("%d.json", pr))
}

// landingBotAdmitted: only allowlisted bots need a local record of exact-head
// readiness admission.
func landingBotAdmitted(pr int, info *Map) bool {
	if !landingAllowedBot(info) {
		return true
	}
	return JSONEqual(Load(landingBotAdmission(pr), NewMap()), NewMap("head", Idx(info, "headRefOid"), "branch", Idx(info, "headRefName")))
}

// EligibleOpts are landing.eligible keyword arguments.
type EligibleOpts struct {
	Owned     bool // default true
	Stack     *Stack
	Draft     bool
	AllowBots bool // default true
}

// DefaultEligible is eligible()'s defaults.
func DefaultEligible() EligibleOpts { return EligibleOpts{Owned: true, AllowBots: true} }

func landingEligible(info *Map, o EligibleOpts) bool {
	if info == nil || info.Len() == 0 || Idx(info, "state") != "OPEN" || Idx(info, "isDraft") != o.Draft {
		return false
	}
	base := Idx(info, "baseRefName")
	if o.Stack != nil {
		base = o.Stack.Base
	}
	if base != P.Base {
		return false
	}
	if Truthy(Idx(info, "labels", "pageInfo", "hasNextPage")) || landingLabels(info)[P.HandsOff] {
		return false
	}
	if o.Owned && !(landingOwnerAuthored(info) || (o.AllowBots && landingAllowedBot(info))) {
		return false
	}
	return true
}

func landingReviewed(info *Map) bool {
	threads := IdxMap(info, "reviewThreads")
	decision := Idx(info, "reviewDecision")
	if Truthy(Idx(threads, "pageInfo", "hasNextPage")) {
		return false
	}
	for _, t := range IdxList(threads, "nodes") {
		if !Truthy(Idx(t, "isResolved")) {
			return false
		}
	}
	if decision == "CHANGES_REQUESTED" || decision == "REVIEW_REQUIRED" {
		return false
	}
	return !Truthy(P.Get("landing", "require_approval", false)) || decision == "APPROVED"
}

// landingOnlyFailedCertifications checks all contexts on the pinned commit,
// not a branch or merge ref.
func landingOnlyFailedCertifications(head string) bool {
	prefix := P.CertPrefix
	if prefix == "" {
		return false
	}
	cursor := ""
	failed := false
	for {
		after := ""
		if cursor != "" {
			after = ",after:" + JSONCompact(cursor)
		}
		commit := IdxMap(landingQuery("object(oid:"+JSONCompact(head)+"){... on Commit{oid statusCheckRollup"+
			"{contexts(first:100"+after+"){nodes{__typename "+
			"... on StatusContext{context state} ... on CheckRun{status conclusion}} "+
			"pageInfo{hasNextPage endCursor}}}}}"), "object")
		if commit.Len() == 0 || Idx(commit, "oid") != head || !Truthy(Idx(commit, "statusCheckRollup")) {
			return false
		}
		contexts := IdxMap(commit, "statusCheckRollup", "contexts")
		for _, n := range IdxList(contexts, "nodes") {
			node, _ := n.(*Map)
			if node.Len() == 0 {
				return false
			}
			switch Idx(node, "__typename") {
			case "StatusContext":
				st := Idx(node, "state")
				if st == "SUCCESS" {
					continue
				}
				if (st == "FAILURE" || st == "ERROR") && strings.HasPrefix(IdxStr(node, "context"), prefix) {
					failed = true
					continue
				}
			case "CheckRun":
				c := Idx(node, "conclusion")
				if Idx(node, "status") == "COMPLETED" && (c == "SUCCESS" || c == "SKIPPED" || c == "NEUTRAL") {
					continue
				}
			}
			return false
		}
		page := IdxMap(contexts, "pageInfo")
		if !Truthy(Idx(page, "hasNextPage")) {
			return failed
		}
		end := Idx(page, "endCursor")
		if !Truthy(end) || Str(end) == cursor {
			return false
		}
		cursor = Str(end)
	}
}

func landingMergeable(info *Map, readinessPassed bool) bool {
	if Idx(info, "mergeable") != "MERGEABLE" {
		return false
	}
	state := Idx(info, "mergeStateStatus")
	if state == "CLEAN" || state == "BEHIND" || state == "BLOCKED" {
		return true
	}
	// A configured readiness gate may accept hosted coverage instead of local
	// attestations. Never turn that verdict into a successful local attestation.
	return state == "UNSTABLE" && readinessPassed &&
		Truthy(P.Get("landing", "pr_checks_ready", nil)) &&
		landingOnlyFailedCertifications(IdxStr(info, "headRefOid"))
}

// landingPaused reports a yield or hold marker.
func landingPaused() bool {
	for _, name := range []string{"yield", "hold"} {
		if Exists(filepath.Join(P.Data, "locks", name)) {
			return true
		}
	}
	return false
}

// EnqueueResult is the outcome of an enqueue attempt.
type EnqueueResult int

const (
	EnqueueQueued EnqueueResult = iota + 1
	EnqueueRecheck
	EnqueueStopped
)

func (r EnqueueResult) String() string {
	return map[EnqueueResult]string{EnqueueQueued: "QUEUED", EnqueueRecheck: "RECHECK", EnqueueStopped: "STOPPED"}[r]
}

func landingEnqueue(number int, head string, priority bool) bool {
	outcome, _, _ := landingEnqueueResult(number, head, priority, nil)
	return outcome == EnqueueQueued
}

func landingStackAction(stack *Stack) (string, *string) {
	action := Str(P.Get("landing", "stack_merge_action", "merge_queue"))
	if action != "merge_queue" && action != "direct_merge" {
		panic(StackError("landing.stack_merge_action must be merge_queue or direct_merge"))
	}
	if stack.Base != P.Base {
		panic(StackError(fmt.Sprintf("stack #%d targets unexpected base %s", stack.Number, strconv.Quote(stack.Base))))
	}
	var queue any
	if err := Try(func() {
		queue = Idx(landingQuery("mergeQueue(branch:"+JSONCompact(stack.Base)+"){id}"), "mergeQueue")
	}, "RuntimeError", "ValueError", "KeyError", "SubprocessError"); err != nil {
		panic(&PyErr{Type: "StackError", Msg: fmt.Sprintf("cannot determine merge queue for %s: %s", stack.Base, err.Msg), Cause: err})
	}
	if (queue != nil) != (action == "merge_queue") {
		panic(StackError("landing.stack_merge_action does not match the queue on " + stack.Base))
	}
	if action == "merge_queue" {
		return action, nil
	}
	allowed, _ := stackRead("").(*Map)
	var methods []any
	if method := P.Get("landing", "stack_merge_method", nil); method == nil {
		var preference any
		Try(func() {
			preference = strings.ToLower(IdxStr(landingQuery("viewerDefaultMergeMethod"), "viewerDefaultMergeMethod"))
		}, "RuntimeError", "ValueError", "KeyError", "AttributeError", "SubprocessError", "TypeError")
		methods = []any{preference, "merge", "squash", "rebase"}
	} else {
		methods = []any{method}
	}
	for _, c := range methods {
		s, ok := c.(string)
		if ok && (s == "merge" || s == "squash" || s == "rebase") && allowed.Get("allow_"+s+"_merge") == true {
			return action, &s
		}
	}
	panic(StackError("no allowed direct stack merge method"))
}

func landingStackEnqueue(pr int, head string, stack *Stack, info *Map, active func() bool) (EnqueueResult, string, string) {
	action, method := landingStackAction(stack)
	numbers := func(rows []*Map) []int {
		out := []int{}
		for _, r := range rows {
			out = append(out, r.Int("number"))
		}
		return out
	}
	preflight := func() {
		fresh := stackLookup(pr)
		if fresh == nil || fresh.Number != stack.Number || fresh.Base != stack.Base ||
			!JSONEqual(ToAny(fresh.Prefix()), ToAny(stack.Prefix())) {
			panic(StackError("stack prefix changed before submission"))
		}
		prefix := fresh.Prefix()
		for _, lower := range prefix[:len(prefix)-1] {
			if Idx(landingReview(lower.Int("number")), "state") != "MERGED" {
				panic(StackError(fmt.Sprintf("lower stack PR #%d is not merged", lower.Int("number"))))
			}
		}
		boundary := prefix[len(prefix)-1]
		boundaryHead := boundary.Map("head")
		current := landingReview(pr)
		o := DefaultEligible()
		o.Stack = fresh
		if !landingEligible(current, o) ||
			!landingBotAdmitted(pr, current) ||
			!landingReviewed(current) ||
			Truthy(Idx(current, "mergeQueueEntry")) ||
			Truthy(Idx(current, "autoMergeRequest")) ||
			Idx(current, "headRefOid") != head ||
			Idx(current, "headRefName") != Idx(info, "headRefName") ||
			Idx(current, "baseRefName") != Idx(info, "baseRefName") ||
			!landingMergeable(current, true) ||
			boundary.Get("state") != "open" ||
			boundary.Get("draft") != false ||
			boundaryHead.Get("ref") != Idx(current, "headRefName") ||
			boundaryHead.Get("sha") != head ||
			landingPaused() ||
			!active() {
			panic(StackError("stack boundary changed or is no longer safe to submit"))
		}
	}
	state, record := stackMerge(pr, head, stack, action, method, preflight)
	if state == "enqueued" && action != "merge_queue" {
		panic(StackError("unexpected queue result for direct stack merge; record: " + record))
	}
	fresh := stackDetail(stack.Number, pr)
	if !JSONEqual(numbers(fresh.Prefix()), numbers(stack.Prefix())) {
		panic(StackError("stack prefix changed after merge-async; record: " + record))
	}
	for _, member := range fresh.Prefix() {
		n := member.Int("number")
		current := landingReview(n)
		if Idx(current, "state") != "MERGED" && !(state == "enqueued" && n == pr &&
			Idx(current, "state") == "OPEN" && Idx(current, "headRefOid") == head &&
			Truthy(Idx(current, "mergeQueueEntry"))) {
			panic(StackError(fmt.Sprintf("could not verify #%d %s; record: %s", n, state, record)))
		}
	}
	var upper []string
	for _, n := range fresh.Upper() {
		upper = append(upper, fmt.Sprintf("#%d", n))
	}
	remaining := strings.Join(upper, ", ")
	if remaining == "" {
		remaining = "none"
	}
	return EnqueueQueued, "", fmt.Sprintf("stack #%d %s; upper PRs not submitted: %s; record: %s", stack.Number, state, remaining, record)
}

// landingEnqueueResult returns (outcome, failure kind, detail).
func landingEnqueueResult(number int, head string, priority bool, active func() bool) (EnqueueResult, string, string) {
	if active == nil {
		active = func() bool { return true }
	}
	stackNumber := stackMembership(number)
	if stackNumber != nil && priority {
		return EnqueueStopped, "", "use the landing train for native stacks"
	}
	var stack *Stack
	if stackNumber != nil {
		stack = stackDetail(*stackNumber, number)
	}
	if stack != nil {
		if problem := stackPrefixProblem(stack); problem != "" {
			return EnqueueStopped, "stack-prefix", problem
		}
	}
	o := DefaultEligible()
	o.Owned = !priority
	o.Stack = stack
	// Check before and after the CI gate: never apply an old verdict to a new head.
	before := landingReview(number)
	if !landingEligible(before, o) || (!priority && !landingBotAdmitted(number, before)) || Idx(before, "headRefOid") != head {
		return EnqueueStopped, "", "PR head or eligibility changed"
	}
	if !priority && landingPaused() {
		return EnqueueStopped, "", "landing paused"
	}
	ready, _, rows := landingChecks(number)
	if !ready {
		var parts []string
		for _, r := range rows {
			row := r.(*Map)
			parts = append(parts, Str(row.Get("name"))+": "+Str(row.Get("bucket")))
		}
		summary := strings.Join(parts, ", ")
		if summary == "" {
			summary = "no checks"
		}
		return EnqueueRecheck, "readiness-gate", fmt.Sprintf("PR readiness gate rejected %s: %s", head, summary)
	}
	info := landingReview(number)
	if !landingEligible(info, o) || (!priority && !landingBotAdmitted(number, info)) || !landingReviewed(info) || Idx(info, "headRefOid") != head {
		return EnqueueStopped, "", "PR head, eligibility or review changed"
	}
	if Truthy(Idx(info, "mergeQueueEntry")) {
		return EnqueueQueued, "", ""
	}
	if !landingMergeable(info, !priority) {
		// GitHub can still be computing mergeability just after a head update.
		outcome := EnqueueStopped
		if Idx(info, "mergeable") == "UNKNOWN" {
			outcome = EnqueueRecheck
		}
		return outcome, "mergeability", fmt.Sprintf("PR mergeability: %s (%s)", Str(Idx(info, "mergeable")), Str(Idx(info, "mergeStateStatus")))
	}
	if stack != nil {
		if Truthy(Idx(info, "autoMergeRequest")) {
			return EnqueueStopped, "stack-auto-merge", "disable auto-merge before landing a stack"
		}
		return landingStackEnqueue(number, head, stack, info, active)
	}
	if stackMembership(number) != nil || !active() {
		return EnqueueStopped, "", "PR membership or train assignment changed"
	}
	if priority {
		if !landingLabels(info)[P.LandAsap] {
			return EnqueueStopped, "", "priority label removed"
		}
		result := landingGh(RunOpts{Capture: true, Timeout: 90}, "api", "graphql", "-f",
			"query=mutation($id:ID!,$sha:GitObjectID!){enqueuePullRequest("+
				"input:{pullRequestId:$id,jump:true,expectedHeadOid:$sha}){mergeQueueEntry{position}}}",
			"-f", "id="+Str(Idx(info, "id")), "-f", "sha="+head)
		if result.Code == 0 {
			parsed, err := JSONLoadsString(result.Stdout)
			if err != nil {
				panic(err)
			}
			pm, _ := parsed.(*Map)
			if Truthy(pm.Map("data").Map("enqueuePullRequest").Get("mergeQueueEntry")) {
				return EnqueueQueued, "", ""
			}
		}
		msg := strings.TrimSpace(result.Stderr)
		if msg == "" {
			msg = "priority enqueue rejected"
		}
		return EnqueueRecheck, "priority-enqueue", msg
	}
	if landingPaused() {
		return EnqueueStopped, "", "landing paused"
	}
	flags := P.Command("landing", "merge_flags", []any{"--squash", "--auto"}, nil)
	has := func(f string) bool {
		for _, x := range flags {
			if x == f {
				return true
			}
		}
		return false
	}
	if !has("--auto") || has("--admin") || has("--disable-auto") {
		panic(ValueError("landing.merge_flags must enable auto-merge without bypassing protections"))
	}
	args := append([]string{"pr", "merge", strconv.Itoa(number)}, flags...)
	args = append(args, "--match-head-commit", head)
	result := landingGh(RunOpts{Capture: true, Timeout: 90}, args...)
	if result.Code != 0 {
		msg := strings.TrimSpace(result.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("gh merge exited %d", result.Code)
		}
		return EnqueueRecheck, fmt.Sprintf("merge-exit-%d", result.Code), msg
	}
	return EnqueueQueued, "", ""
}

// landingAssertOwner requires the authenticated login to be the owner.
func landingAssertOwner() {
	login := IdxStr(landingJSONGh("api", "user"), "login")
	if casefold(login) != casefold(P.Owner) {
		panic(RuntimeError(fmt.Sprintf("authenticated GitHub login %s is not configured owner %s", strconv.Quote(login), strconv.Quote(P.Owner))))
	}
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("bot-admissions/*.json")
