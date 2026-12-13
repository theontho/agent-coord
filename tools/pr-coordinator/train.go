package main

// Refresh, validate and land ready PRs handed off by implementers.

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const trainWaitingCapacity = "waiting-capacity"

// trainNoDecline is run_step(declined=None).
const trainNoDecline = math.MinInt

// trainLock is the module LOCK serializing train.json updates in-process.
var trainLock sync.Mutex

// Patchable for tests (train.sh, train.review, train.time.sleep, ...).
var (
	trainSh             func(cmd []string, cwd string, timeout float64) (int, string)
	trainSleep          func(seconds float64)
	trainTime           func() float64
	trainReview         func(n int) *Map
	trainGh             func(o RunOpts, args ...string) *Proc
	trainPrInfo         func(n int) *Map
	trainStatus         func(n int, stage, note string)
	trainNeedAgent      func(n int, why string)
	trainLand           func(entry *Map)
	trainRefreshToDraft func(n int, wt, branch, head string, active func() bool)
)

func init() {
	trainSh = trainShImpl
	trainSleep = sleepSeconds
	trainTime = UnixNow
	trainReview = landingReview
	trainGh = Gh
	trainPrInfo = trainPrInfoImpl
	trainStatus = trainStatusImpl
	trainNeedAgent = trainNeedAgentImpl
	trainLand = trainLandImpl
	trainRefreshToDraft = trainRefreshToDraftImpl
	registerCommand("train", trainMain)
}

func trainPath() string { return filepath.Join(P.Data, "train.json") }

func trainQuickTests() []any { return ToAny(P.Cfg.Landing.QuickTests) }

// pyPrefix is s[:n] on code points.
func pyPrefix(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// pySuffix is s[-n:] on code points.
func pySuffix(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// pyFrom is s[n:] on code points.
func pyFrom(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return ""
	}
	return string(r[n:])
}

func trainShImpl(cmd []string, cwd string, timeout float64) (int, string) {
	r := Run(cmd, RunOpts{Cwd: cwd, Capture: true, Timeout: timeout})
	if r.Code == 0 {
		return r.Code, r.Stdout
	}
	return r.Code, r.Stdout + r.Stderr
}

func trainCLI(args ...string) []string { return CLI(args...) }

// trainLockedJSON is locked_json: read (default on error), optionally update
// and save, under the in-process and file locks.
func trainLockedJSON(path string, update func(any) any, def any) any {
	trainLock.Lock()
	defer trainLock.Unlock()
	release := Locked("train.lock", true, "")
	defer release()
	data := def
	if raw, err := os.ReadFile(path); err == nil {
		if v, perr := JSONLoads(raw); perr == nil {
			data = v
		}
	}
	if update != nil {
		data = update(data)
		Save(path, data)
	}
	return data
}

// trainRows iterates a train.json value like `for row in rows`.
func trainRows(v any) []any {
	if v == nil {
		panic(TypeError("expected a list, got null"))
	}
	l, ok := v.([]any)
	if !ok {
		panic(TypeError(fmt.Sprintf("expected a list, got %s", typeName(v))))
	}
	return l
}

func trainNow() string { return Strftime("%Y-%m-%d %H:%M", app.Clock.Now()) }

func trainStatusImpl(n int, stage, note string) {
	trainSh(trainCLI("pr", "--machine", "landing train", "--note", note, strconv.Itoa(n), stage), "", 0)
	trainSh(trainCLI("log", fmt.Sprintf("train #%d: %s: %s", n, stage, note)), "", 0)
	trainLockedJSON(trainPath(), func(t any) any {
		for _, e := range trainRows(t) {
			if JSONEqual(Idx(e, "pr"), n) {
				e.(*Map).UpdateKV("stage", stage, "note", note, "at", trainNow())
			}
		}
		return t
	}, []any{})
}

func trainNeedAgentImpl(n int, why string) {
	Check(updateQuestions(true, func(qs []state.Question) ([]state.Question, bool) {
		return append(qs, state.Question{
			ID:       state.TextID(fmt.Sprintf("train-%d-%d", n, int64(UnixNow()))),
			Agent:    "landing-train",
			PR:       fmt.Sprintf("#%d", n),
			Question: why,
		}), true
	}))
	trainStatus(n, "blocked", pyPrefix(why, 200))
}

func trainStageIn(row any, stages ...string) bool {
	stage := row.(*Map).Get("stage")
	for _, s := range stages {
		if stage == s {
			return true
		}
	}
	return false
}

// trainRegistered: an active (not waiting or parked) entry at this head.
func trainRegistered(pr int, head string) bool {
	for _, row := range trainRows(Load(trainPath(), []any{})) {
		if JSONEqual(Idx(row, "pr"), pr) && JSONEqual(row.(*Map).GetOr("head", head), head) &&
			!trainStageIn(row, trainWaitingCapacity, "blocked", "closed", "merged") {
			return true
		}
	}
	return false
}

// TrainRegisterOpts are register's keyword arguments ("" means None).
type TrainRegisterOpts struct {
	Readd       bool
	BlockedOnly bool
	WaitReason  string
	Expected    string
}

func trainRegister(pr int, wt, head string, o TrainRegisterOpts) {
	wt = Resolve(wt)
	added := false
	stage := "new"
	if o.WaitReason != "" {
		stage = trainWaitingCapacity
	}
	update := func(data any) any {
		rows := trainRows(data)
		if o.Expected != "" {
			found := false
			for _, row := range rows {
				if JSONEqual(Idx(row, "pr"), pr) && JSONEqual(row.(*Map).Get("token"), o.Expected) {
					found = true
					break
				}
			}
			if !found {
				return rows
			}
		}
		if o.BlockedOnly {
			found := false
			for _, row := range rows {
				if JSONEqual(Idx(row, "pr"), pr) && row.(*Map).Get("stage") == "blocked" {
					found = true
					break
				}
			}
			if !found {
				panic(ValueError(fmt.Sprintf("#%d has no blocked landing train entry", pr)))
			}
		}
		for _, r := range rows {
			row := r.(*Map)
			if JSONEqual(Idx(row, "pr"), pr) && JSONEqual(row.GetOr("head", head), head) {
				current := row.Get("stage")
				if current != "blocked" && current != "closed" && current != "merged" &&
					!((current == trainWaitingCapacity) != (o.WaitReason != "") ||
						(o.Readd && !JSONEqual(Idx(row, "worktree"), wt))) {
					row.SetDefault("head", head)
					return rows
				}
			}
		}
		added = true
		out := []any{}
		for _, row := range rows {
			if !JSONEqual(Idx(row, "pr"), pr) {
				out = append(out, row)
			}
		}
		entry := NewMap("pr", pr, "head", head, "worktree", wt, "stage", stage,
			"added", trainNow(), "token", UUID4Hex())
		if o.WaitReason != "" {
			entry.UpdateKV("note", o.WaitReason, "at", trainNow())
		}
		return append(out, entry)
	}
	trainLockedJSON(trainPath(), update, []any{})
	switch {
	case o.WaitReason != "":
		if added {
			trainSh(trainCLI("log", fmt.Sprintf("train #%d: %s: %s", pr, stage, o.WaitReason)), "", 0)
		}
		fmt.Fprintf(app.Stdout, "#%d handed to the landing train (%s); the train will mark it ready when admitted. You can stop now.\n", pr, stage)
	case added:
		trainSh(trainCLI("log", fmt.Sprintf("#%d: registered %s with the landing train (%s)", pr, pyPrefix(head, 9), wt)), "", 0)
		fmt.Fprintf(app.Stdout, "#%d handed to the landing train (%s); you can stop now.\n", pr, wt)
	case o.Expected == "":
		fmt.Fprintf(app.Stdout, "#%d already registered with the landing train at %s.\n", pr, pyPrefix(head, 9))
	}
}

// trainRetry is train_retry(n, head, step, **inputs); extra is key/value
// pairs in call order.
func trainRetry(n int, head any, step string, extra ...any) *Retry {
	inputs := map[string]any{"pr": n, "head": head, "settings": P.Cfg.Landing}
	for i := 0; i+1 < len(extra); i += 2 {
		inputs[extra[i].(string)] = extra[i+1]
	}
	return NewRetry(P.Data, "train-"+step, inputs)
}

func trainRetryLimit(msg string, cause error) *PyErr {
	return &PyErr{Type: "RetryLimit", Msg: msg, Cause: cause}
}

func trainAlways() bool { return true }

func trainEnqueueChecked(n int, head string, active func() bool) bool {
	if active == nil {
		active = trainAlways
	}
	action := trainRetry(n, head, "enqueue")
	dropped := trainRetry(n, head, "merge-group").MustPrevious("queue-failed_checks")
	if len(dropped) > 0 {
		panic(trainRetryLimit(fmt.Sprintf("Merge group failed at %s; diagnose before re-enqueueing. Log: %s",
			pyPrefix(head, 9), Str(dropped[len(dropped)-1])), nil))
	}
	for attempt := 0; attempt < 2; attempt++ {
		if !active() || landingPaused() {
			return false
		}
		action.MustCheck()
		var outcome EnqueueResult
		var kind, detail string
		classes := append([]string{"StackError"}, retryActionErrors...)
		if e := Try(func() { outcome, kind, detail = landingEnqueueResult(n, head, false, active) }, classes...); e != nil {
			if e.IsA("StackError") {
				log := action.MustRecord("native-stack", e.Msg)
				panic(trainRetryLimit(fmt.Sprintf("Native stack landing stopped: %s; log %s", e.Msg, log), e))
			}
			action.MustRecord(retryErrorClass(e), e.Msg)
			panic(e)
		}
		if outcome == EnqueueQueued {
			if detail != "" {
				trainSh(trainCLI("log", fmt.Sprintf("train #%d: %s", n, detail)), "", 0)
			}
			return true
		}
		if outcome == EnqueueStopped {
			if strings.HasPrefix(kind, "stack-") {
				panic(trainRetryLimit(detail, nil))
			}
			return false
		}
		log := action.MustRecord(kind, detail)
		if attempt == 0 {
			action.MustCheck()
			if !active() || landingPaused() {
				return false
			}
			current := trainReview(n)
			if current.Len() == 0 || !JSONEqual(Idx(current, "headRefOid"), head) {
				return false
			}
			trainSh(trainCLI("log", fmt.Sprintf("train #%d: re-checking enqueue gate once; log %s", n, log)), "", 0)
			trainSleep(P.Cfg.Landing.EnqueueRetrySeconds)
		}
	}
	action.MustCheck()
	return false
}

// trainGhJSON is gh_json: parsed stdout of a successful gh call that printed
// an object or array, else nil.
func trainGhJSON(args ...string) any {
	code, out := trainSh(GhArgv(args...), "", 0)
	trimmed := strings.TrimSpace(out)
	if code == 0 && (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) {
		v, err := JSONLoadsString(out)
		if err != nil {
			panic(err)
		}
		return v
	}
	return nil
}

func trainPrInfoImpl(n int) *Map {
	v := trainGhJSON("pr", "view", strconv.Itoa(n), "--json", "state,isDraft,headRefName,headRefOid,baseRefOid,mergeStateStatus")
	if v == nil {
		return nil
	}
	m, ok := v.(*Map)
	if !ok {
		panic(TypeError("list indices must be integers or slices, not str"))
	}
	return m
}

func trainInQueue(n int) bool { return landingQueued(n) }

func trainLastRemoval(n int) (any, any) {
	nodes := IdxList(landingPull(n, "timelineItems(last:1,itemTypes:[REMOVED_FROM_MERGE_QUEUE_EVENT])"+
		"{nodes{... on RemovedFromMergeQueueEvent{reason createdAt}}}"), "timelineItems", "nodes")
	if len(nodes) == 0 {
		return nil, nil
	}
	return Idx(nodes[0], "reason"), Idx(nodes[0], "createdAt")
}

func trainChecksReady(n int) (bool, bool, []any) { return landingChecks(n) }

// trainOnlyCancelledRun: a workflow run's only non-success jobs are
// cancelled ones (plus aggregate gates).
func trainOnlyCancelledRun(runID any) bool {
	code, out := trainSh(GhArgv("run", "view", Str(runID), "--json", "jobs"), "", 0)
	jobs := []any{}
	if code == 0 {
		v, err := JSONLoadsString(out)
		if err != nil {
			panic(err)
		}
		jobs = IdxList(v, "jobs")
	}
	aggregates := map[string]bool{}
	for _, a := range P.Cfg.Landing.AggregateChecks {
		aggregates[a] = true
	}
	return trainOnlyCancelledJobs(jobs, aggregates)
}

func trainOnlyCancelledJobs(jobs []any, aggregates map[string]bool) bool {
	anyCancelled := false
	for _, j := range jobs {
		if j.(*Map).Get("conclusion") == "cancelled" {
			anyCancelled = true
			break
		}
	}
	if !anyCancelled {
		return false
	}
	for _, j := range jobs {
		job := j.(*Map)
		c := job.Get("conclusion")
		if c == "success" || c == "skipped" || c == "neutral" || c == "cancelled" {
			continue
		}
		name, ok := job.Get("name").(string)
		if c == "failure" && ok && aggregates[name] {
			continue
		}
		return false
	}
	return true
}

func trainOnlyCancelled(n int) bool {
	runs, _ := trainGhJSON("run", "list", "--event", "merge_group", "--limit", "40", "--json", "databaseId,headBranch").([]any)
	for _, run := range runs {
		if strings.Contains(IdxStr(run, "headBranch"), fmt.Sprintf("pr-%d-", n)) {
			return trainOnlyCancelledRun(Idx(run, "databaseId"))
		}
	}
	return false
}

func trainUTCStamp() string { return Strftime("%Y-%m-%dT%H:%M:%SZ", app.Clock.Now().UTC()) }

// trainWaitMergedOrRemoved returns true once merged, false when parked; it
// also returns false (Python None) when the entry is withdrawn.
func trainWaitMergedOrRemoved(n int, head, since string, active func() bool) bool {
	if active == nil {
		active = trainAlways
	}
	action := trainRetry(n, head, "merge-group")
	for active() {
		info := trainPrInfo(n)
		if info != nil && Idx(info, "state") == "MERGED" {
			trainStatus(n, "merged", "landed by the train")
			return true
		}
		if !trainInQueue(n) {
			reason, at := trainLastRemoval(n)
			if Truthy(at) && Str(at) >= since {
				if landingPaused() {
					trainSleep(120)
					continue
				}
				cancelled := reason == "failed_checks" && trainOnlyCancelled(n)
				if cancelled && (info == nil || !JSONEqual(Idx(info, "headRefOid"), head)) {
					trainNeedAgent(n, fmt.Sprintf("#%d: cancellation-only retry could not safely enqueue; head changed.", n))
					return false
				}
				if cancelled && len(action.MustPrevious("queue-cancelled")) == 0 {
					// The merge-group run was cancelled (queue rebuilt), not failed: re-enqueue once.
					if !active() {
						return false
					}
					action.MustRecord("queue-cancelled", fmt.Sprintf("Merge-group cancellation at %s.", Str(at)))
					if !trainEnqueueChecked(n, head, active) {
						trainNeedAgent(n, fmt.Sprintf("#%d: cancellation-only retry could not safely enqueue.", n))
						return false
					}
					trainStatus(n, "queued", "merge-group run was cancelled (queue rebuilt); re-enqueued")
					since = trainUTCStamp()
					trainSleep(120)
					continue
				}
				why := fmt.Sprintf("#%d was removed from the merge queue (%s at %s); look at the merge-group run.", n, Str(reason), Str(at))
				log := action.MustRecord("queue-"+Str(reason), why)
				trainNeedAgent(n, why+" Log: "+log)
				return false
			}
		}
		trainSleep(180)
	}
	return false
}

// trainSettledHead gives GitHub time to report our own just-pushed head
// before calling it foreign.
func trainSettledHead(n int, expected string, attempts int, pause float64) string {
	read := func() any {
		info := trainPrInfo(n)
		if info == nil {
			return nil
		}
		return Idx(info, "headRefOid")
	}
	head := read()
	for i := 0; i < attempts; i++ {
		if JSONEqual(head, expected) {
			break
		}
		trainSleep(pause)
		head = read()
	}
	if head == nil {
		panic(RuntimeError("could not read PR state"))
	}
	return Str(head)
}

func trainAllGenerated(paths []string) bool {
	for _, p := range paths {
		if !P.GeneratedFull(p) {
			return false
		}
	}
	return true
}

// trainRefresh merges the base, regenerates and pushes. It returns nil
// (stopped, an agent was asked), false (nothing to do), true (pushed) or
// "queued".
func trainRefresh(n int, wt, branch string, active func() bool, draftHead *string) any {
	if active == nil {
		active = trainAlways
	}
	remoteBranch := P.Remote + "/" + branch
	trainGitStep(wt, "fetch", "-q", P.Remote, P.Base, branch)
	_, out := trainSh([]string{"git", "status", "--porcelain", "--untracked-files=no"}, wt, 0)
	var dirty []string
	for _, line := range splitLines(out) {
		if strings.TrimSpace(line) != "" {
			dirty = append(dirty, pyFrom(line, 3))
		}
	}
	if len(dirty) > 0 && trainAllGenerated(dirty) {
		// Leftover regeneration from an interrupted refresh: it is regenerated below anyway.
		trainGitStep(wt, append([]string{"checkout", "--"}, dirty...)...)
		out = ""
	}
	if strings.TrimSpace(out) != "" {
		trainNeedAgent(n, fmt.Sprintf("#%d: worktree %s has uncommitted changes; train won't touch it.", n, wt))
		return nil
	}
	// Keep unpushed local commits (e.g. an agent's conflict resolution) when they build on the remote branch.
	_, cur := trainSh([]string{"git", "rev-parse", "--abbrev-ref", "HEAD"}, wt, 0)
	ahead := strings.TrimSpace(cur) == branch
	if ahead {
		code, _ := trainSh([]string{"git", "merge-base", "--is-ancestor", remoteBranch, "HEAD"}, wt, 0)
		ahead = code == 0
	}
	if !ahead {
		// Never destroy divergent commits (or switch an unrelated branch in a supplied worktree).
		diverged := strings.TrimSpace(cur) != branch
		if !diverged {
			code, _ := trainSh([]string{"git", "merge-base", "--is-ancestor", "HEAD", remoteBranch}, wt, 0)
			diverged = code != 0
		}
		if diverged {
			trainNeedAgent(n, fmt.Sprintf("#%d: worktree branch is wrong or diverged; local commits left intact.", n))
			return nil
		}
		trainGitStep(wt, "merge", "--ff-only", remoteBranch)
	}
	_, localOnly := trainSh([]string{"git", "rev-list", "--count", remoteBranch + "..HEAD"}, wt, 0)
	code, _ := trainSh([]string{"git", "merge-base", "--is-ancestor", P.BaseRef(), "HEAD"}, wt, 0)
	if lo := strings.TrimSpace(localOnly); code == 0 && lo != "" && lo != "0" {
		code = 1 // main already merged locally but unpushed: still run regen/gate/push below
	}
	if code == 0 {
		return false
	}
	code, out = trainSh([]string{"git", "-c", "merge.generated.driver=true", "merge", "--no-edit", P.BaseRef()}, wt, 0)
	if code != 0 {
		_, conflicted := trainSh([]string{"git", "diff", "--name-only", "--diff-filter=U"}, wt, 0)
		files := splitLines(conflicted)
		if len(files) == 0 {
			panic(RuntimeError("git merge failed: " + pySuffix(out, 500)))
		}
		if !trainAllGenerated(files) {
			trainSh([]string{"git", "merge", "--abort"}, wt, 0)
			trainNeedAgent(n, fmt.Sprintf("#%d: merging main conflicts in source files %s; needs an agent to resolve.", n, Repr(ToAny(files))))
			return nil
		}
		for _, f := range files {
			// Take main's side. If main deleted the file (modify/delete), delete it too; never resurrect it.
			onMain, _ := trainSh([]string{"git", "cat-file", "-e", P.BaseRef() + ":" + f}, wt, 0)
			if onMain == 0 {
				trainGitStep(wt, "checkout", "--theirs", "--", f)
				trainGitStep(wt, "add", "--", f)
			} else {
				trainGitStep(wt, "rm", "-q", "--", f)
			}
		}
		trainGitStep(wt, "-c", "core.editor=true", "commit", "--no-edit", "-q")
	}
	_, gone := trainSh([]string{"git", "diff", "--name-only", "--diff-filter=A", P.BaseRef(), "HEAD"}, wt, 0)
	var stale []string
	for _, f := range splitLines(gone) {
		if !P.GeneratedFull(f) {
			continue
		}
		if _, h := trainSh([]string{"git", "log", "-1", "--format=%h", P.BaseRef(), "--", f}, wt, 0); strings.TrimSpace(h) != "" {
			stale = append(stale, f)
		}
	}
	if len(stale) > 0 { // generated file main deleted but this PR still carries: remove it
		trainGitStep(wt, append([]string{"rm", "-q", "--"}, stale...)...)
		trainGitStep(wt, "commit", "-q", "-m", "Drop generated files that main no longer tracks")
	}
	for _, step := range []struct {
		name string
		cmd  config.Command
	}{{"provision", P.Cfg.Landing.Provision}, {"regenerate", P.Cfg.Landing.Regenerate}} {
		command := P.Expand(step.cmd, map[string]any{"worktree": wt, "pr": n})
		if len(command) > 0 {
			code, out, log := trainRunStep(n, wt, step.name, command, 1800, trainNoDecline)
			if code != 0 {
				trainNeedAgent(n, fmt.Sprintf("#%d: %s failed after merging the base; log %s\n%s", n, step.name, log, pySuffix(out, 1500)))
				return nil
			}
		}
	}
	_, changed := trainSh([]string{"git", "status", "--porcelain"}, wt, 0)
	if strings.TrimSpace(changed) != "" {
		var paths []string
		for _, line := range splitLines(changed) {
			paths = append(paths, pyFrom(line, 3))
		}
		if !trainAllGenerated(paths) {
			trainNeedAgent(n, fmt.Sprintf("#%d: regeneration modified non-generated files; review %s.", n, wt))
			return nil
		}
		trainGitStep(wt, append([]string{"add", "-A", "--"}, paths...)...)
		trainGitStep(wt, "commit", "-q", "-m", "Regenerate references after merging the base")
	}
	gate := P.Expand(P.Cfg.Landing.QuickGate, map[string]any{"worktree": wt, "pr": n})
	quick := trainExistingTests(wt)
	code, out, log := 0, "", ""
	if len(gate) > 0 && (len(quick) > 0 || len(trainQuickTests()) == 0) {
		host := P.Cfg.Landing.QuickHost
		if host != "" {
			args := append([]string{"rt", "--admit-now", host, wt, "--"}, gate...)
			code, out, log = trainRunStep(n, wt, "quick-gate", trainCLI(append(args, quick...)...), 5400, remoteRtNotAdmitted)
		}
		if host == "" || code == remoteRtNotAdmitted {
			command := P.Expand(P.Cfg.Landing.QuickLocalPrefix, map[string]any{"pr": n})
			argv := append(append(append([]string{}, command...), gate...), quick...)
			code, out, log = trainRunStep(n, wt, "quick-gate", argv, 5400, trainNoDecline)
		}
	}
	if code != 0 {
		var kept []string
		for _, l := range splitLines(out) {
			if !strings.Contains(l, "agent-coord:") {
				kept = append(kept, l)
			}
		}
		tail := pySuffix(strings.Join(kept, "\n"), 1500)
		trainNeedAgent(n, fmt.Sprintf("#%d: quick gate failed after merging main + regen; log %s\n%s", n, log, tail))
		return nil
	}
	if !active() {
		return nil
	}
	current := trainReview(n)
	if current.Len() > 0 && Truthy(Idx(current, "mergeQueueEntry")) {
		return "queued" // preserve any unpushed local resolutions
	}
	remoteHead := strings.TrimSpace(trainGitStep(wt, "rev-parse", remoteBranch))
	var allowed bool
	if draftHead == nil {
		allowed = landingEligible(current, DefaultEligible())
	} else {
		allowed = current.Len() > 0 && Truthy(Idx(current, "isDraft")) && remoteHead == *draftHead &&
			landingEligible(current.Copy().Set("isDraft", false), DefaultEligible())
	}
	if !allowed || !JSONEqual(Idx(current, "headRefOid"), remoteHead) {
		trainNeedAgent(n, fmt.Sprintf("#%d: head or eligibility changed during refresh; no push made.", n))
		return nil
	}
	if !active() {
		return nil
	}
	code, out, log = trainRunStep(n, wt, "push", []string{"git", "push", "-q", P.Remote, "HEAD:refs/heads/" + branch}, 180, trainNoDecline)
	if code != 0 {
		trainNeedAgent(n, fmt.Sprintf("#%d: push failed; log %s: %s", n, log, pySuffix(out, 500)))
		return nil
	}
	return true
}

// trainGitStep runs git in wt (timeout 180 s) and raises on failure.
func trainGitStep(wt string, args ...string) string {
	code, out := trainSh(append([]string{"git"}, args...), wt, 180)
	if code != 0 {
		panic(RuntimeError(fmt.Sprintf("git %s failed: %s", args[0], pySuffix(out, 500))))
	}
	return out
}

// trainRefreshRequirements returns conflicts and shared generated paths
// (sorted), not mere distance from base.
func trainRefreshRequirements(wt, base, head string) ([]string, []string) {
	ancestor := strings.TrimSpace(trainGitStep(wt, "merge-base", base, head))
	if ancestor == base {
		return []string{}, []string{}
	}
	changes := func(tip string) map[string]bool {
		out := trainGitStep(wt, "diff", "--name-only", "--no-renames", "-z", ancestor, tip, "--")
		set := map[string]bool{}
		for _, p := range strings.Split(strings.TrimRight(out, "\x00"), "\x00") {
			set[p] = true
		}
		return set
	}
	onBase, onHead := changes(base), changes(head)
	overlap := []string{}
	for p := range onBase {
		if onHead[p] && P.GeneratedFull(p) {
			overlap = append(overlap, p)
		}
	}
	sort.Strings(overlap)
	code, out := trainSh([]string{"git", "-c", "merge.generated.driver=git merge-file --marker-size=%L %A %O %B",
		"merge-tree", "--write-tree", "--name-only", base, head}, wt, 90)
	if code != 0 && code != 1 {
		panic(RuntimeError("could not compute merge requirements: " + pySuffix(out, 500)))
	}
	conflicts := []string{}
	if code != 0 {
		first, _, _ := strings.Cut(out, "\n\n")
		lines := splitLines(first)
		if len(lines) > 1 {
			for _, p := range lines[1:] {
				if p != "" {
					conflicts = append(conflicts, p)
				}
			}
		}
		if len(conflicts) == 0 {
			panic(RuntimeError("could not identify files requiring conflict resolution"))
		}
	}
	return conflicts, overlap
}

func trainLatestRequirements(n int, head string) (string, []string, []string) {
	ref := fmt.Sprintf("refs/coord/train/%d", n)
	trainGitStep(P.Checkout, "fetch", "-q", P.Remote, P.Base, fmt.Sprintf("+pull/%d/head:%s", n, ref))
	if strings.TrimSpace(trainGitStep(P.Checkout, "rev-parse", ref)) != head {
		panic(ValueError(fmt.Sprintf("#%d: head changed outside the train", n)))
	}
	base := strings.TrimSpace(trainGitStep(P.Checkout, "rev-parse", P.BaseRef()))
	conflicts, overlap := trainRefreshRequirements(P.Checkout, base, head)
	return base, conflicts, overlap
}

func trainUnresolvedSourceConflicts(n int, wt, head, base string, conflicts []string) bool {
	var source []string
	for _, p := range conflicts {
		if !P.GeneratedFull(p) {
			source = append(source, p)
		}
	}
	if len(source) == 0 {
		return false
	}
	local := strings.TrimSpace(trainGitStep(wt, "rev-parse", "HEAD"))
	if local != head {
		if code, _ := trainSh([]string{"git", "merge-base", "--is-ancestor", head, local}, wt, 30); code == 0 {
			localConflicts, _ := trainRefreshRequirements(wt, base, local)
			if trainAllGenerated(localConflicts) {
				return false
			}
		}
	}
	trainNeedAgent(n, fmt.Sprintf("#%d: conflicts with main in source files %s; needs an agent to resolve.", n, Repr(ToAny(source))))
	return true
}

func trainRefreshToDraftImpl(n int, wt, branch, head string, active func() bool) {
	current := trainReview(n)
	if !active() || !landingEligible(current, DefaultEligible()) || !JSONEqual(Idx(current, "headRefOid"), head) {
		return
	}
	bot := landingAllowedBot(current)
	if bot && (!landingBotAdmitted(n, current) || !JSONEqual(Idx(current, "headRefName"), branch)) {
		trainNeedAgent(n, fmt.Sprintf("#%d: bot PR branch or admission changed; no refresh made.", n))
		return
	}
	if Truthy(Idx(current, "mergeQueueEntry")) || Truthy(Idx(current, "autoMergeRequest")) {
		trainNeedAgent(n, fmt.Sprintf("#%d: dequeue or disable auto-merge before refreshing this PR.", n))
		return
	}
	trainGh(RunOpts{Check: true, Timeout: 90}, "pr", "ready", strconv.Itoa(n), "--undo")
	if bot {
		Unlink(landingBotAdmission(n))
	}
	pushed := trainRefresh(n, wt, branch, active, &head)
	if pushed == true {
		trainNeedAgent(n, fmt.Sprintf("#%d: refresh changed the head; review the new draft, then use finish-draft.", n))
	} else if pushed == false {
		trainNeedAgent(n, fmt.Sprintf("#%d: refresh is no longer needed; re-admit the draft with finish-draft.", n))
	}
}

func trainFailed(conclusion any) bool { return conclusion == "failure" || conclusion == "timed_out" }

// trainMainConclusions returns the latest completed conclusion of each named
// check on main's first-parent history from tip (stopping at stop).
func trainMainConclusions(tip string, names []string, stop string) map[string]any {
	limit := P.Cfg.Landing.MainHistoryCommits
	span := []string{tip}
	if stop != "" {
		span = append(span, "^"+stop)
	}
	commits := strings.Fields(trainGitStep(P.Checkout, append([]string{"rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", limit)}, span...)...))
	wanted := map[string]bool{}
	for _, n := range names {
		wanted[n] = true
	}
	found := map[string]any{}
	for _, sha := range commits {
		pages := trainGhJSON("api", fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=100&filter=latest", P.Repo, sha), "--paginate", "--slurp")
		if pages == nil {
			return found // unknown history: never guess
		}
		list, isList := pages.([]any)
		if !isList {
			list = []any{pages}
		}
		for _, page := range list {
			pm, _ := page.(*Map)
			runs, _ := pm.GetOr("check_runs", []any{}).([]any)
			for _, r := range runs {
				run := r.(*Map)
				name, ok := run.Get("name").(string)
				if !ok || !wanted[name] {
					continue
				}
				if _, seen := found[name]; !seen && run.Get("status") == "completed" {
					found[name] = run.Get("conclusion")
				}
			}
		}
		if len(found) >= len(wanted) {
			all := true
			for n := range wanted {
				if _, ok := found[n]; !ok {
					all = false
				}
			}
			if all {
				break
			}
		}
	}
	return found
}

// trainFixedOnMain returns the failing checks (sorted) that main already
// failed at or before the PR's merge-base and has since fixed. Empty unless
// every non-passing check qualifies, so a real PR failure is never refreshed
// away.
func trainFixedOnMain(head string, rows []any) []string {
	var bad []*Map
	for _, r := range rows {
		row := r.(*Map)
		if b := row.Get("bucket"); b != "pass" && b != "skipping" {
			bad = append(bad, row)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	set := map[string]bool{}
	for _, row := range bad {
		name, ok := row.Get("name").(string)
		if !ok || row.Get("bucket") != "fail" {
			return nil
		}
		set[name] = true
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	tip := strings.TrimSpace(trainGitStep(P.Checkout, "rev-parse", P.BaseRef()))
	fork := strings.TrimSpace(trainGitStep(P.Checkout, "merge-base", P.BaseRef(), head))
	if fork == tip {
		return nil
	}
	before := trainMainConclusions(fork, names, "")
	after := trainMainConclusions(tip, names, fork)
	for _, name := range names {
		if !trainFailed(before[name]) || after[name] != "success" {
			return nil
		}
	}
	return names
}

// trainRefreshIfMainFixed refreshes a PR whose checks failed only because it
// is built on a red main that is green again.
func trainRefreshIfMainFixed(n int, wt, branch, head string, rows []any, stacked bool, active func() bool) bool {
	if stacked {
		return false
	}
	fixed := trainFixedOnMain(head, rows)
	if len(fixed) == 0 {
		return false
	}
	trainStatus(n, "fixing", fmt.Sprintf("checks %s failed on main at this PR's base and pass on main now; refreshing with main", Repr(ToAny(fixed))))
	trainRefreshToDraft(n, wt, branch, head, active)
	return true
}

func trainExistingTests(wt string) []string {
	var out []string
	for _, t := range trainQuickTests() {
		if IsFile(filepath.Join(wt, Str(t))) {
			out = append(out, Str(t))
		}
	}
	return out
}

func trainRunStep(n int, wt, step string, command []string, timeout float64, declined int) (int, string, string) {
	head := strings.TrimSpace(trainGitStep(wt, "rev-parse", "HEAD"))
	action := trainRetry(n, head, step, "argv", ToAny(command))
	var code int
	var out string
	action.Observe("", func() { code, out = trainSh(command, wt, timeout) })
	log := ""
	if code != 0 && code != declined {
		log = action.MustRecord(fmt.Sprintf("exit-%d", code), pySuffix(out, 16000))
	}
	return code, out, log
}

func trainToken(row *Map) any {
	return row.GetOr("token", row.Get("added"))
}

func trainAssigned(entry *Map) bool {
	token := trainToken(entry)
	for _, row := range trainRows(Load(trainPath(), []any{})) {
		if JSONEqual(Idx(row, "pr"), Idx(entry, "pr")) && JSONEqual(trainToken(row.(*Map)), token) {
			return true
		}
	}
	return false
}

func trainAdmitWaiting(entry *Map) {
	n, head := IdxInt(entry, "pr"), IdxStr(entry, "head")
	release := Locked(fmt.Sprintf("finish-draft-%d.lock", n), false, "")
	defer release()
	if !trainAssigned(entry) {
		return
	}
	row := trainReview(n)
	if Idx(row, "state") != "OPEN" {
		trainStatus(n, strings.ToLower(IdxStr(row, "state")), "no longer open")
		return
	}
	if !JSONEqual(Idx(row, "headRefOid"), head) {
		trainNeedAgent(n, fmt.Sprintf("#%d: draft head changed while waiting for capacity; rerun finish-draft.", n))
		return
	}
	if Truthy(Idx(row, "isDraft")) {
		if draftsTryAdmit(n, head, IdxStr(row, "headRefName"), func() bool { return trainAssigned(entry) }) != "" {
			return
		}
	} else if !JSONEqual(Idx(draftsReadyPr(n), "headRefOid"), head) {
		// Recover if interrupted after marking ready but before updating train.json.
		panic(ValueError("head changed before train registration"))
	}
	trainRegister(n, IdxStr(entry, "worktree"), head, TrainRegisterOpts{Expected: Str(Idx(entry, "token"))})
}

// trainLandSafely lands a PR, retrying transient failures (GitHub API,
// network) before asking for help. land() resumes from the PR's current
// state, so a retry repeats no completed step.
func trainLandSafely(entry *Map, attempts int, pause float64) {
	n := IdxInt(entry, "pr")
	entry = entry.Copy()
	waiting := func() bool { return entry.Get("stage") == trainWaitingCapacity }
	Try(func() {
		release := Locked(fmt.Sprintf("land-pr-%d.lock", n), false, "")
		defer release()
		for attempt := 1; attempt <= attempts; attempt++ {
			if Truthy(entry.Get("added")) && !trainAssigned(entry) {
				return
			}
			classes := append([]string{"RetryLimit"}, retryActionErrors...)
			e := Try(func() {
				if waiting() {
					trainRetry(n, Idx(entry, "head"), "admit", "base", nil).MustCheck()
					trainAdmitWaiting(entry)
					return
				}
				info := trainPrInfo(n)
				if info == nil {
					panic(RuntimeError("could not read PR state"))
				}
				entry.Set("head", Idx(info, "headRefOid"))
				entry.Set("base", info.Get("baseRefOid"))
				trainRetry(n, entry.Get("head"), "land", "base", entry.Get("base")).MustCheck()
				trainLand(entry)
			}, classes...)
			if e == nil {
				return
			}
			if e.IsA("RetryLimit") {
				if !Truthy(entry.Get("added")) || trainAssigned(entry) {
					trainNeedAgent(n, e.Msg)
				}
				return
			}
			if e.IsA("BlockingIOError") || (Truthy(entry.Get("added")) && !trainAssigned(entry)) {
				return
			}
			step := "land"
			if waiting() {
				step = "admit"
			}
			action := trainRetry(n, entry.Get("head"), step, "base", entry.Get("base"))
			log := action.MustRecord(retryErrorClass(e), e.Msg)
			if limit := Try(action.MustCheck, "RetryLimit"); limit != nil {
				trainNeedAgent(n, limit.Msg)
				return
			}
			if attempt == attempts {
				trainNeedAgent(n, fmt.Sprintf("Train stopped safely: %s; log %s", e.Msg, log))
				return
			}
			trainSh(trainCLI("log", fmt.Sprintf("train #%d: retrying after: %s; log %s", n, e.Msg, log)), "", 0)
			trainSleep(pause * float64(attempt))
		}
	}, "BlockingIOError")
}

func trainLandImpl(entry *Map) {
	n, wt := IdxInt(entry, "pr"), IdxStr(entry, "worktree")
	active := func() bool { return trainAssigned(entry) }
	if !active() {
		return
	}
	if !Exists(wt) && !IsSymlink(wt) {
		head, _ := entry.Get("head").(string)
		wt, _ = draftsHandoffWorktree(n, head)
		trainLockedJSON(trainPath(), func(data any) any {
			out := []any{}
			for _, r := range trainRows(data) {
				row := r.(*Map)
				if JSONEqual(trainToken(row), trainToken(entry)) && JSONEqual(Idx(row, "pr"), n) {
					out = append(out, row.Copy().Set("worktree", wt))
				} else {
					out = append(out, row)
				}
			}
			return out
		}, []any{})
	}
	if trainGitStep(wt, "rev-parse", "--path-format=absolute", "--git-common-dir") !=
		trainGitStep(P.Checkout, "rev-parse", "--path-format=absolute", "--git-common-dir") {
		trainNeedAgent(n, fmt.Sprintf("#%d: assigned worktree does not belong to the configured checkout.", n))
		return
	}
	for active() {
		info := trainPrInfo(n)
		if info == nil {
			panic(RuntimeError("could not read PR state"))
		}
		if Idx(info, "state") != "OPEN" {
			trainStatus(n, strings.ToLower(IdxStr(info, "state")), "no longer open")
			return
		}
		entry.Set("head", Idx(info, "headRefOid"))
		entry.Set("base", info.Get("baseRefOid"))
		trainRetry(n, entry.Get("head"), "land", "base", entry.Get("base")).MustCheck()
		var stack *Stack
		if e := Try(func() { stack = stackLookup(n) }, "StackError"); e != nil {
			trainNeedAgent(n, "Could not determine stack membership: "+e.Msg)
			return
		}
		current := trainReview(n)
		o := DefaultEligible()
		o.Stack = stack
		if !landingEligible(current, o) {
			trainNeedAgent(n, fmt.Sprintf("#%d is not an eligible ready owner or allowlisted bot PR targeting the configured base.", n))
			return
		}
		if !landingBotAdmitted(n, current) {
			trainNeedAgent(n, fmt.Sprintf("#%d: bot PR head needs readiness admission via finish-draft.", n))
			return
		}
		if trainInQueue(n) {
			trainStatus(n, "queued", "already in the merge queue; watching")
			trainWaitMergedOrRemoved(n, IdxStr(info, "headRefOid"), trainUTCStamp(), active)
			return
		}
		if stack != nil {
			if problem := stackPrefixProblem(stack); problem != "" {
				trainNeedAgent(n, problem)
				return
			}
		}
		head := IdxStr(info, "headRefOid")
		branch := IdxStr(info, "headRefName")
		base, conflicts, _ := trainLatestRequirements(n, head)
		if trainUnresolvedSourceConflicts(n, wt, head, base, conflicts) {
			return
		}
		needsLane := laneTouches(n)
		trainStatus(n, "waiting", "waiting for a conflict-free lane slot")
		for landingPaused() || (needsLane && !laneAcquire(n)) {
			if !active() {
				return
			}
			trainSleep(120)
		}
		if !active() {
			return // removed from the train (an agent took it back)
		}
		base, conflicts, overlap := trainLatestRequirements(n, head)
		if len(conflicts) > 0 || len(overlap) > 0 {
			if !trainUnresolvedSourceConflicts(n, wt, head, base, conflicts) {
				if stack != nil || stackMembership(n) != nil {
					trainNeedAgent(n, fmt.Sprintf("#%d: the train cannot resolve generated overlap or conflicts in a stack.", n))
					return
				}
				trainStatus(n, "fixing", "refreshing required generated overlap or conflict")
				trainRefreshToDraft(n, wt, branch, head, active)
			}
			return
		}
		trainStatus(n, "waiting", "waiting for PR checks")
		checkedHead := head
		entry.Set("head", checkedHead)
		checksAction := trainRetry(n, checkedHead, "checks")
		checksAction.MustCheck()
		rerunAction := trainRetry(n, checkedHead, "cancelled-checks")
		deadline := trainTime() + 3*3600
		for active() {
			ok, pending, rows := trainChecksReady(n)
			if ok {
				break
			}
			if !pending {
				// Lost runners/cancellations: rerun the run's failed+cancelled jobs once before asking for help.
				runSet := map[string]bool{}
				for _, r := range rows {
					c := r.(*Map)
					link, _ := c.GetOr("link", "").(string)
					if b := c.Get("bucket"); (b == "fail" || b == "cancel") && strings.Contains(link, "/runs/") {
						runID, _, _ := strings.Cut(strings.SplitN(link, "/runs/", 3)[1], "/")
						runSet[runID] = true
					}
				}
				failedRuns := make([]string, 0, len(runSet))
				for r := range runSet {
					failedRuns = append(failedRuns, r)
				}
				sort.Strings(failedRuns)
				if len(failedRuns) > 0 && len(rerunAction.MustPrevious("cancelled")) == 0 && func() bool {
					for _, r := range failedRuns {
						if !trainOnlyCancelledRun(r) {
							return false
						}
					}
					return true
				}() {
					rerunAction.MustRecord("cancelled", "Cancelled workflows: "+Repr(ToAny(failedRuns)))
					for _, r := range failedRuns {
						trainSh(GhArgv("run", "rerun", r, "--failed"), "", 0)
					}
					trainStatus(n, "waiting", "reran cancelled jobs; waiting for PR checks")
					trainSleep(180)
					continue
				}
				if trainRefreshIfMainFixed(n, wt, branch, head, rows, stack != nil || stackMembership(n) != nil, active) {
					return
				}
				why := fmt.Sprintf("#%d: PR checks failed on the current head; see `gh pr checks %d`.", n, n)
				log := checksAction.MustRecord("failed-checks", why)
				trainNeedAgent(n, why+" Log: "+log)
				return
			}
			if trainTime() > deadline {
				why := fmt.Sprintf("#%d: PR checks still pending after 3 h.", n)
				log := checksAction.MustRecord("checks-timeout", why)
				trainNeedAgent(n, why+" Log: "+log)
				return
			}
			trainSleep(180)
		}
		if !active() {
			return
		}
		head = trainSettledHead(n, checkedHead, 5, 30)
		if head != checkedHead {
			trainNeedAgent(n, fmt.Sprintf("#%d: head changed outside the train; no enqueue made.", n))
			return
		}
		since := trainUTCStamp()
		for landingPaused() {
			if !active() {
				return
			}
			_, conflicts, overlap := trainLatestRequirements(n, head)
			if len(conflicts) > 0 || len(overlap) > 0 {
				continue
			}
			trainSleep(120)
		}
		if !active() {
			return
		}
		if !trainEnqueueChecked(n, head, active) {
			if landingPaused() {
				continue
			}
			if active() {
				trainNeedAgent(n, fmt.Sprintf("#%d: enqueue gate rejected the current head; parked.", n))
			}
			return
		}
		trainStatus(n, "queued", "enqueued at "+pyPrefix(head, 9))
		trainWaitMergedOrRemoved(n, head, since, active)
		return
	}
}

func trainMain(args []string) int {
	cl := newCommandLine("train", "add|retry|remove|list|run [PR]", "hand ready PRs to the landing train")
	worktree := cl.String("worktree", "", "the PR's worktree `path`")
	rest, err := cl.Parse(args)
	if err == nil {
		err = wantArgs(rest, 1, 2, "add|retry|remove|list|run [PR]")
	}
	if err == nil {
		err = checkChoice("command", rest[0], []string{"add", "retry", "remove", "list", "run"})
	}
	var pr int
	if err == nil && len(rest) == 2 {
		pr, err = positionalInt("PR", rest[1])
	}
	cmd := ""
	if err == nil {
		cmd = rest[0]
		if (cmd == "add" || cmd == "retry" || cmd == "remove") && pr < 1 {
			err = usagef("%s requires a positive PR number", cmd)
		}
	}
	if err != nil {
		return cl.Fail(err)
	}
	switch cmd {
	case "add", "retry":
		landingAssertOwner()
		retry := cmd == "retry"
		path := *worktree
		if retry {
			var parked *Map
			for _, row := range trainRows(Load(trainPath(), []any{})) {
				if JSONEqual(Idx(row, "pr"), pr) && row.(*Map).Get("stage") == "blocked" {
					parked = row.(*Map)
					break
				}
			}
			if parked == nil {
				panic(ValueError(fmt.Sprintf("#%d has no blocked landing train entry", pr)))
			}
			if path == "" {
				path = IdxStr(parked, "worktree")
			}
		}
		head := IdxStr(draftsReadyPr(pr), "headRefOid")
		wt := P.Worktree(pr, "train")
		if path != "" {
			wt = expandUser(path)
		}
		if !Exists(wt) && !IsSymlink(wt) {
			wt, _ = draftsHandoffWorktree(pr, head)
		}
		trainRegister(pr, wt, head, TrainRegisterOpts{Readd: true, BlockedOnly: retry})
	case "remove":
		trainLockedJSON(trainPath(), func(t any) any {
			out := []any{}
			if t == nil {
				return out
			}
			for _, e := range trainRows(t) {
				if !JSONEqual(Idx(e, "pr"), pr) {
					out = append(out, e)
				}
			}
			return out
		}, []any{})
		fmt.Fprintf(app.Stdout, "#%d removed from the landing train\n", pr)
	case "list":
		if rows := trainLockedJSON(trainPath(), nil, []any{}); Truthy(rows) {
			for _, e := range trainRows(rows) {
				fmt.Fprintln(app.Stdout, Repr(e))
			}
		}
	default:
		landingAssertOwner()
		release := Locked("train-daemon.lock", false, "")
		defer release()
		trainRun()
	}
	return 0
}

// trainRun starts a landing worker per active entry, every minute.
func trainRun() {
	running := map[int]chan struct{}{}
	for {
		for n, done := range running {
			select {
			case <-done:
				delete(running, n)
			default:
			}
		}
		if rows := trainLockedJSON(trainPath(), nil, []any{}); Truthy(rows) {
			for _, r := range trainRows(rows) {
				e := r.(*Map)
				n := IdxInt(e, "pr")
				if _, ok := running[n]; ok || trainStageIn(e, "merged", "closed", "blocked") {
					continue
				}
				done := make(chan struct{})
				running[n] = done
				go func() {
					defer close(done)
					defer func() {
						if rec := recover(); rec != nil {
							err := asPyErr(rec)
							fmt.Fprintf(app.Stderr, "train: landing #%d failed: %s\n%s", n, err.Msg, debug.Stack())
						}
					}()
					trainLandSafely(e, 3, 120)
				}()
			}
		}
		trainSleep(60)
	}
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("train.json")
