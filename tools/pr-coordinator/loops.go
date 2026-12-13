package main

// Foreground supervisor and collection loops; one of each per project.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Patchable for tests.
var loopsSleep = sleepSeconds

func init() {
	for _, name := range []string{"supervise", "collect"} {
		kind := name
		registerCommand(kind, func(args []string) int { return loopsLoop(kind, args) })
	}
}

// loopsRecord runs a coordinator state command (check=True, timeout 90 s).
func loopsRecord(args ...any) {
	argv := make([]string, len(args))
	for i, a := range args {
		argv[i] = Str(a)
	}
	Run(CLI(argv...), RunOpts{Check: true, Timeout: 90})
}

// loopsSum is sum(d.values()): an int unless a value is a float.
func loopsSum(d *Map) any {
	total, isFloat := 0.0, false
	for _, v := range d.Values() {
		f, ok := AsFloat(v)
		if !ok {
			panic(TypeError(fmt.Sprintf("unsupported operand type(s) for +: 'int' and '%s'", typeName(v))))
		}
		if _, isF := v.(float64); isF {
			isFloat = true
		}
		total += f
	}
	if isFloat {
		return total
	}
	return int(total)
}

func loopsHeadline() {
	hours := P.Cfg.Dashboard.HeadlineHours
	start := P.Cfg.Dashboard.HeadlineSince
	if start == "" {
		start = Strftime("%Y-%m-%dT%H:%M:%SZ", app.Clock.Now().UTC().Add(-time.Duration(hours*float64(time.Hour))))
	}
	merged := landingJSONGh("pr", "list", "--state", "merged", "--search", "merged:>="+start,
		"--limit", "500", "--json", "number")
	var queue []string
	for _, n := range landingQueueNumbers() {
		queue = append(queue, fmt.Sprintf("#%d", n))
	}
	queueText := strings.Join(queue, " ")
	if queueText == "" {
		queueText = "empty"
	}
	var train []*Map
	for _, r := range trainRows(Load(filepath.Join(P.Data, "train.json"), []any{})) {
		row := r.(*Map)
		if s := row.Get("stage"); s != "merged" && s != "closed" {
			train = append(train, row)
		}
	}
	var blocked []string
	for _, row := range train {
		if row.Get("stage") == "blocked" {
			blocked = append(blocked, "#"+Str(Idx(row, "pr")))
		}
	}
	state, _ := Load(filepath.Join(P.Data, "state.json"), NewMap()).(*Map)
	runners, _ := state.GetOr("runners", NewMap()).(*Map)
	running, _ := runners.GetOr("running", NewMap()).(*Map)
	waiting, _ := runners.GetOr("waiting", NewMap()).(*Map)
	mergedCount := 0
	switch m := merged.(type) {
	case []any:
		mergedCount = len(m)
	case *Map:
		mergedCount = m.Len()
	}
	text := fmt.Sprintf("%d PRs merged since %s · merge queue: %s · landing train: %d PRs",
		mergedCount, Str(start), queueText, len(train))
	if len(blocked) > 0 {
		text += fmt.Sprintf(" (%d blocked: %s)", len(blocked), strings.Join(blocked, " "))
	}
	text += fmt.Sprintf(" · runners %s running / %s waiting", Str(loopsSum(running)), Str(loopsSum(waiting)))
	loopsRecord("headline", text)
}

func loopsQueueEvent(number int) *Map {
	nodes := IdxList(landingPull(number, "timelineItems(last:1,itemTypes:[ADDED_TO_MERGE_QUEUE_EVENT,"+
		"REMOVED_FROM_MERGE_QUEUE_EVENT]){nodes{__typename "+
		"... on RemovedFromMergeQueueEvent{reason createdAt}}}"), "timelineItems", "nodes")
	if len(nodes) == 0 {
		return NewMap()
	}
	m, _ := nodes[0].(*Map)
	return m
}

func loopsTouch(path string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		panic(FromOSError(err, path))
	}
	f.Close()
	now := app.Clock.Now()
	os.Chtimes(path, now, now)
}

func loopsPriorityPr(n int, current *Map) {
	if stackMembership(n) != nil {
		return // Do not dequeue or jump only one member of a native stack.
	}
	tags := landingLabels(current)
	entry := Idx(current, "mergeQueueEntry")
	authorized := tags[P.Cfg.Labels.LandAsap] || Truthy(Idx(current, "autoMergeRequest")) || Truthy(entry)
	if !authorized {
		loopsRecord("pr", "--machine", "priority (author)", "--note", "Waiting for author to request merge", n, "waiting")
		return
	}
	head := IdxStr(current, "headRefOid")
	if tags[P.Cfg.Labels.LandAsap] && !Truthy(entry) {
		runs := landingJSONGh("run", "list", "--commit", head, "--limit", "10", "--json", "databaseId,conclusion,event")
		for _, run := range IdxList(runs) {
			rid := Idx(run, "databaseId")
			marker := filepath.Join(P.Data, "locks", "rerun-"+Str(rid))
			if Idx(run, "event") == "pull_request" && Idx(run, "conclusion") == "cancelled" &&
				!Exists(marker) && trainOnlyCancelledRun(rid) {
				outcome := Gh(RunOpts{Capture: true, Timeout: 90}, "run", "rerun", Str(rid), "--failed")
				if outcome.Code == 0 {
					loopsTouch(marker)
					loopsRecord("log", fmt.Sprintf("priority #%d: reran cancelled jobs in %s", n, Str(rid)))
				}
			}
		}
	}
	if !landingReviewed(current) || !landingMergeable(current, false) {
		return
	}
	if Truthy(entry) {
		marker := filepath.Join(P.Data, "locks", fmt.Sprintf("jumped-%d-%s", n, pyPrefix(head, 9)))
		position, _ := AsFloat(Idx(entry, "position"))
		if position <= 1 || Exists(marker) {
			return
		}
		if ready, _, _ := landingChecks(n); !ready {
			return
		}
		// Re-read before moving an entry; do not touch anyone's branch.
		now := landingReview(n)
		o := DefaultEligible()
		o.Owned = false
		nowTags := landingLabels(now)
		if !landingEligible(now, o) || !(nowTags[P.Cfg.Labels.Priority] || nowTags[P.Cfg.Labels.LandAsap]) ||
			!JSONEqual(Idx(now, "headRefOid"), head) || !Truthy(Idx(now, "mergeQueueEntry")) {
			return
		}
		if pos, _ := AsFloat(Idx(now, "mergeQueueEntry", "position")); pos <= 1 ||
			!landingReviewed(now) || !landingMergeable(now, false) {
			return
		}
		result := landingJSONGh("api", "graphql", "-f",
			"query=mutation($id:ID!){dequeuePullRequest(input:{id:$id}){clientMutationId}}",
			"-f", "id="+Str(Idx(now, "id")))
		if rm, _ := result.(*Map); !Truthy(rm.Get("data")) {
			return
		}
		// Use the same previously validated SHA; dequeue also disables auto-merge.
		result = landingJSONGh("api", "graphql", "-f",
			"query=mutation($id:ID!,$sha:GitObjectID!){enqueuePullRequest("+
				"input:{pullRequestId:$id,jump:true,expectedHeadOid:$sha}){mergeQueueEntry{position}}}",
			"-f", "id="+Str(Idx(now, "id")), "-f", "sha="+head)
		rm, _ := result.(*Map)
		if !Truthy(rm.Map("data").Map("enqueuePullRequest").Get("mergeQueueEntry")) {
			panic(RuntimeError(fmt.Sprintf("priority #%d dequeued but could not be re-enqueued", n)))
		}
		loopsTouch(marker)
		loopsRecord("log", fmt.Sprintf("priority #%d: moved to front of merge queue", n))
	} else if tags[P.Cfg.Labels.LandAsap] && landingEnqueue(n, head, true) {
		loopsRecord("log", fmt.Sprintf("priority #%d: enqueued at front", n))
	}
}

func loopsRefreshTriage() string {
	Run([]string{"git", "fetch", "-q", P.Remote, P.Base}, RunOpts{Cwd: P.Checkout, Check: true, Timeout: 180})
	triage := Run(CLI("triage"), RunOpts{Capture: true, Timeout: 300, Check: true}).Stdout
	AtomicText(filepath.Join(P.Data, "triage.jsonl"), triage)
	loopsRecord("sync")
	return triage
}

func loopsSuperviseCycle() {
	triage := loopsRefreshTriage()
	loopsRecord("reconcile")
	loopsHeadline()
	train := map[int]bool{}
	for _, r := range trainRows(Load(filepath.Join(P.Data, "train.json"), []any{})) {
		if s := r.(*Map).Get("stage"); s != "closed" && s != "merged" {
			n, _ := AsInt(Idx(r, "pr"))
			train[n] = true
		}
	}
	for _, line := range splitLines(triage) {
		row, err := JSONLoadsString(line)
		if err != nil {
			panic(err)
		}
		nv := Idx(row, "n")
		if e := Try(func() { loopsSuperviseOne(nv, train) }, "BlockingIOError", "OSError", "RuntimeError", "ValueError", "KeyError", "SubprocessError"); e != nil {
			if e.IsA("BlockingIOError") {
				continue
			}
			fmt.Fprintf(app.Stderr, "supervise #%s: %s\n", Str(nv), e.Msg)
		}
	}
}

func loopsSuperviseOne(nv any, train map[int]bool) {
	n, ok := AsInt(nv)
	if !ok {
		n = parseInt(Str(nv))
	}
	current := landingReview(n)
	o := DefaultEligible()
	o.Owned = false
	if !landingEligible(current, o) {
		return
	}
	tags := landingLabels(current)
	if Truthy(Idx(current, "mergeQueueEntry")) {
		loopsRecord("pr", "--note", "merge queue: position "+Str(Idx(current, "mergeQueueEntry", "position")), n, "queued")
	}
	if tags[P.Cfg.Labels.Priority] || tags[P.Cfg.Labels.LandAsap] {
		loopsPriorityPr(n, current)
		return
	}
	noBots := DefaultEligible()
	noBots.AllowBots = false
	if train[n] || !landingEligible(current, noBots) || Truthy(Idx(current, "mergeQueueEntry")) || Truthy(Idx(current, "autoMergeRequest")) {
		return
	}
	lastEvent := loopsQueueEvent(n)
	reason := lastEvent.Get("reason")
	if reason == "failed_checks" {
		loopsRecord("pr", n, "fixing", "--note", "Merge group failed; needs investigation before re-enqueue")
		return
	}
	if reason != nil && reason != "manual" && reason != "merged" {
		loopsRecord("pr", n, "dropped", "--note",
			fmt.Sprintf("Removed from the merge queue: %s at %s", Str(reason), Str(lastEvent.GetOr("createdAt", ""))))
	}
	if landingPaused() || !landingReviewed(current) || !landingMergeable(current, false) {
		return
	}
	if ready, _, _ := landingChecks(n); !ready {
		return
	}
	if laneTouches(n) && !laneAcquire(n) {
		loopsRecord("pr", n, "waiting", "--note", "Passable; waiting for generated-files lane")
		return
	}
	release := Locked(fmt.Sprintf("land-pr-%d.lock", n), false, "")
	defer release()
	for _, row := range trainRows(Load(filepath.Join(P.Data, "train.json"), []any{})) {
		if JSONEqual(Idx(row, "pr"), n) {
			if s := row.(*Map).Get("stage"); s != "closed" && s != "merged" {
				return
			}
		}
	}
	head := IdxStr(current, "headRefOid")
	if trainEnqueueChecked(n, head, nil) {
		loopsRecord("log", fmt.Sprintf("supervisor: enqueue #%d at %s", n, pyPrefix(head, 9)))
	}
}

func loopsCollectCycle(tick int, mutate bool) {
	jobs := []string{"hosts"}
	if mutate {
		jobs = append(jobs, "yield-runners", "cancel-stale")
	}
	if tick%5 == 0 {
		if !mutate {
			loopsRefreshTriage()
			loopsHeadline()
		}
		jobs = append(jobs, "lifecycle", "graph")
	}
	for _, command := range jobs {
		if e := Try(func() { Run(CLI(command), RunOpts{Check: true, Timeout: 1200}) }, "OSError", "SubprocessError"); e != nil {
			fmt.Fprintf(app.Stderr, "collect %s: %s\n", command, e.Msg)
		}
	}
}

func loopsLoop(kind string, args []string) int {
	cl := newCommandLine(kind, "", fmt.Sprintf("Run the project %s loop in the foreground.", kind))
	once := cl.Bool("once", false, "run one cycle and exit")
	mutate := kind == "supervise"
	if kind == "collect" {
		cl.BoolVar(&mutate, "mutate", false, "yield and cancel GitHub runs, not just collect state")
	}
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	if mutate {
		landingAssertOwner()
	}
	release := Locked(kind+".lock", false, "")
	defer release()
	delay := P.Cfg.Loops.CollectSeconds
	if kind == "supervise" {
		delay = P.Cfg.Loops.SuperviseSeconds
	}
	for tick := 0; ; tick++ {
		e := Try(func() {
			if kind == "supervise" {
				loopsSuperviseCycle()
			} else {
				loopsCollectCycle(tick, mutate)
			}
		}, "OSError", "RuntimeError", "ValueError", "KeyError", "SubprocessError")
		if e != nil {
			fmt.Fprintf(app.Stderr, "%s: %s\n", kind, e.Msg)
			if *once {
				return 1
			}
		}
		if *once {
			return 0
		}
		loopsSleep(delay)
	}
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("triage.jsonl")
