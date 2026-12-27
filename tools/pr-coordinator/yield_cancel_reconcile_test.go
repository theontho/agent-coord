package prcoord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestYieldRunnersStarvingAndRecovery(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := c.Clock.Now().UTC().Truncate(time.Second)
	oldCreated := now.Add(-15 * time.Minute).Format(time.RFC3339)
	recentCreated := now.Add(-1 * time.Minute).Format(time.RFC3339)

	// Verify OS label mapping.
	for _, tc := range []struct {
		labels []string
		want   string
	}{
		{[]string{"macos-14"}, "macOS"},
		{[]string{"windows-latest"}, "Windows"},
		{[]string{"ubuntu-24.04-arm"}, "Linux ARM"},
		{[]string{"ubuntu-latest"}, "Linux"},
		{[]string{"self-hosted", "linux"}, "Linux"},
		{[]string{"custom"}, "other"},
	} {
		if got := yieldRunnersOsOf(&runJob{Labels: tc.labels}); got != tc.want {
			t.Errorf("yieldRunnersOsOf(%v) = %q, want %q", tc.labels, got, tc.want)
		}
	}

	starving := true
	var cancelledIDs []string
	var reranIDs []string
	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("api", "user"):
			inv.Printf(`{"login":"owner"}` + "\n")
			return 0
		case inv.Prefix("pr", "list"):
			inv.Printf(`[
				{"headRefName":"prio-br","headRefOid":"p111","labels":[{"name":"priority"}],"author":{"login":"collab"},"isCrossRepository":false},
				{"headRefName":"agent-br","headRefOid":"a111","labels":[],"author":{"login":"owner"},"isCrossRepository":false}
			]`)
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs?status=queued&per_page=100"):
			if starving {
				inv.Printf(`{"workflow_runs":[
					{"id":101,"name":"CI","event":"pull_request","status":"queued","head_branch":"prio-br","head_sha":"p111","head_repository":{"full_name":"example/gadgets"}},
					{"id":202,"name":"CI","event":"pull_request","status":"queued","head_branch":"agent-br","head_sha":"a111","head_repository":{"full_name":"example/gadgets"}},
					{"id":203,"name":"MQ","event":"merge_group","status":"queued","head_branch":"agent-br","head_sha":"a111","head_repository":{"full_name":"example/gadgets"}}
				]}`)
			} else {
				inv.Printf(`{"workflow_runs":[]}`)
			}
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs?status=in_progress&per_page=100"):
			if starving {
				inv.Printf(`{"workflow_runs":[
					{"id":204,"name":"CI","event":"pull_request","status":"in_progress","head_branch":"agent-br","head_sha":"a111","head_repository":{"full_name":"example/gadgets"}}
				]}`)
			} else {
				inv.Printf(`{"workflow_runs":[]}`)
			}
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs/101/jobs?per_page=100"):
			inv.Printf(`{"jobs":[{"name":"build","status":"queued","labels":["ubuntu-latest"],"created_at":"%s"}]}`, oldCreated)
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs/202/jobs?per_page=100"):
			if starving {
				inv.Printf(`{"jobs":[{"name":"test","status":"queued","labels":["macos-14"],"created_at":"%s"}]}`, recentCreated)
			} else {
				inv.Printf(`{"jobs":[{"name":"test","status":"completed","conclusion":"cancelled","labels":["macos-14"],"created_at":"%s"}]}`, recentCreated)
			}
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs/203/jobs?per_page=100"):
			inv.Printf(`{"jobs":[{"name":"mq-test","status":"queued","labels":["ubuntu-latest"],"created_at":"%s"}]}`, recentCreated)
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs/204/jobs?per_page=100"):
			inv.Printf(`{"jobs":[{"name":"started-job","status":"in_progress","labels":["windows-latest"],"created_at":"%s"}]}`, recentCreated)
			return 0
		case inv.Prefix("run", "cancel"):
			cancelledIDs = append(cancelledIDs, inv.Args[3])
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs/202"):
			if strings.HasSuffix(inv.Args[2], "/jobs") || strings.Contains(inv.Args[2], "/jobs?") {
				inv.Printf(`{"jobs":[{"name":"test","status":"completed","conclusion":"cancelled"}]}`)
				return 0
			}
			inv.Printf(`{"id":202,"event":"pull_request","status":"completed","conclusion":"cancelled","head_branch":"agent-br","head_sha":"a111","head_repository":{"full_name":"example/gadgets"}}`)
			return 0
		case inv.Prefix("run", "view", "202"):
			inv.Printf(`{"jobs":[{"name":"test","status":"completed","conclusion":"cancelled"}]}`)
			return 0
		case inv.Prefix("run", "rerun", "202", "--failed"):
			reranIDs = append(reranIDs, "202")
			return 0
		}
		return 1
	})

	// Phase 1: priority job starving -> writes locks/yield, cancels only unstarted agent PR run 202.
	c.Command("yield-runners")
	if !Exists(c.DataPath("locks", "yield")) {
		t.Fatal("expected locks/yield to be created")
	}
	if len(cancelledIDs) != 1 || cancelledIDs[0] != "202" {
		t.Fatalf("cancelledIDs = %v, want [202]", cancelledIDs)
	}
	savedCancelled := readJSONFile[[]yieldCancelled](t, c.DataPath("yield_cancelled.json"))
	if len(savedCancelled) != 1 || savedCancelled[0].ID != 202 {
		t.Fatalf("yield_cancelled.json = %+v", savedCancelled)
	}
	s, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Runners == nil || s.Runners.Running["Windows"] != 1 || s.Runners.Waiting["macOS"] != 1 || len(s.RunnerHistory) != 1 {
		t.Fatalf("unexpected runner usage: %+v history=%+v", s.Runners, s.RunnerHistory)
	}

	// Phase 2: priority no longer starving -> removes locks/yield and reruns 202.
	starving = false
	c.Command("yield-runners")
	if Exists(c.DataPath("locks", "yield")) {
		t.Fatal("locks/yield should be removed once priority PR is no longer starving")
	}
	if len(reranIDs) != 1 || reranIDs[0] != "202" {
		t.Fatalf("reranIDs = %v, want [202]", reranIDs)
	}
	if remaining := readJSONFile[[]yieldCancelled](t, c.DataPath("yield_cancelled.json")); len(remaining) != 0 {
		t.Fatalf("remaining cancelled = %+v, want empty", remaining)
	}
}

func TestCancelStaleHostedAndLocalCerts(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("\n[certification]\ncancel_process_matches = [\"pytest\", \"cert-worker\"]\n")
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(c.DataPath("state.json"), &state.State{
		Certs: []state.Cert{
			{PR: 7, Target: "linux", Status: "running", SHA: "oldsha001", Host: "local", PID: state.NumberID(500)},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var signalled []int
	Patch(t, &cancelStaleSignal, func(pid int, sig syscall.Signal) bool {
		signalled = append(signalled, pid)
		return true
	})

	var cancelledRuns []string
	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("api", "user"):
			inv.Printf(`{"login":"owner"}` + "\n")
			return 0
		case inv.Prefix("pr", "list"):
			inv.Printf(`[
				{"number":7,"headRefName":"feat-7","headRefOid":"newsha999999","labels":[],"author":{"login":"owner"},"isCrossRepository":false},
				{"number":8,"headRefName":"prio-8","headRefOid":"newsha888888","labels":[{"name":"priority"}],"author":{"login":"owner"},"isCrossRepository":false}
			]`)
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs?event=pull_request&status=queued&per_page=100"):
			inv.Printf(`{"workflow_runs":[
				{"id":701,"name":"CI","head_branch":"feat-7","head_sha":"oldsha001","head_repository":{"full_name":"example/gadgets"}},
				{"id":702,"name":"CI","head_branch":"feat-7","head_sha":"newsha999999","head_repository":{"full_name":"example/gadgets"}},
				{"id":801,"name":"CI","head_branch":"prio-8","head_sha":"oldsha888","head_repository":{"full_name":"example/gadgets"}}
			]}`)
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs?event=pull_request&status=in_progress&per_page=100"):
			inv.Printf(`{"workflow_runs":[]}`)
			return 0
		case inv.Prefix("run", "cancel"):
			cancelledRuns = append(cancelledRuns, inv.Args[3])
			return 0
		}
		return 1
	})
	c.Handle("git", func(inv *Invocation) int { return 0 })
	c.Handle("ps", func(inv *Invocation) int {
		if inv.Has("-p") {
			inv.Printf("pr-coord --project gadgets cert 7\n")
			return 0
		}
		inv.Printf("500 1 pr-coord --project gadgets cert 7\n501 500 bash -c cert-worker\n502 501 python pytest tests/\n999 1 python pytest unrelated\n")
		return 0
	})

	c.Command("cancel-stale")
	if len(cancelledRuns) != 1 || cancelledRuns[0] != "701" {
		t.Fatalf("cancelledRuns = %v, want [701]", cancelledRuns)
	}
	if len(signalled) != 2 || signalled[0] != 501 || signalled[1] != 502 {
		t.Fatalf("signalled PIDs = %v, want [501 502]", signalled)
	}
}

// Only a pass of yield-runners removes its marker, so a marker that none has
// refreshed pauses nothing; a manual hold never expires.
func TestStaleYieldMarkerDoesNotPauseLanding(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	for _, tc := range []struct {
		marker string
		age    time.Duration
		paused bool
	}{
		{"yield", 5 * time.Minute, true},
		{"yield", 2 * time.Hour, false},
		{"hold", 72 * time.Hour, true},
	} {
		path := c.DataPath("locks", tc.marker)
		c.WriteFile(path, "")
		at := c.Clock.Now().Add(-tc.age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		if landingPaused() != tc.paused {
			t.Errorf("%s %s old: paused %v", tc.marker, tc.age, !tc.paused)
		}
		os.Remove(path)
	}
}

// A long pause and a stale marker each raise one event.
func TestPauseEvents(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	yield := c.DataPath("locks", "yield")
	step := func(refresh bool, d time.Duration) []eventItem {
		t.Helper()
		c.Clock.Sleep(d)
		if refresh {
			c.WriteFile(yield, "prio-br: build waiting 12 min\n")
			os.Chtimes(yield, c.Clock.Now(), c.Clock.Now())
		}
		found, err := eventsPaused()
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	for minute := 0; minute < 60; minute += 10 {
		if found := step(true, 10*time.Minute); len(found) != 0 {
			t.Fatalf("minute %d: %v", minute, found)
		}
	}
	long := step(true, 10*time.Minute)
	if len(long) != 1 || !strings.Contains(long[0].Message, "PAUSED: landing has been paused for 60 min by locks/yield") {
		t.Fatal(long)
	}
	if again := step(true, 10*time.Minute); len(again) != 1 || again[0].Key != long[0].Key {
		t.Fatal(again)
	}
	stale := step(false, 45*time.Minute)
	if len(stale) != 1 || stale[0].Key == long[0].Key || !strings.Contains(stale[0].Message, "ignoring locks/yield") {
		t.Fatal(stale)
	}
	if again := step(false, time.Hour); len(again) != 1 || again[0].Key != stale[0].Key {
		t.Fatal(again)
	}
	// The next pause counts from its own start.
	if found := step(true, time.Minute); len(found) != 0 {
		t.Fatal(found)
	}
}

// A push between the two listings starts a run at a head the first one did
// not show; that run is the current one, whichever is read first.
func TestCancelStaleKeepsTheRunOfAPushItRacesWith(t *testing.T) {
	c := NewFixture(t)
	var mu sync.Mutex
	head, reads := "oldsha", 0
	c.Handle("gh", func(inv *Invocation) int {
		mu.Lock()
		listed := head
		mu.Unlock()
		run := func(id int, sha string) string {
			return fmt.Sprintf(`{"id":%d,"name":"CI","head_branch":"feat-7","head_sha":%q,"head_repository":{"full_name":"example/gadgets"}}`, id, sha)
		}
		runs := run(701, "oldsha")
		if listed == "newsha" {
			runs += "," + run(702, "newsha")
		}
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf(`[{"number":7,"headRefName":"feat-7","headRefOid":%q,"labels":[],"author":{"login":"owner"}}]`, listed)
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "status=queued"):
			inv.Printf(`{"workflow_runs":[%s]}`, runs)
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "actions/runs"):
			inv.Printf(`{"workflow_runs":[]}`)
			return 0
		case inv.Prefix("run", "cancel"):
			if inv.Args[3] != "701" {
				t.Errorf("cancelled %s, the current head's run", inv.Args[3])
			}
			return 0
		default:
			inv.Printf(`{"login":"owner"}`)
			return 0
		}
		mu.Lock()
		if reads++; reads == 1 {
			head = "newsha" // pushed just after the first listing
		}
		mu.Unlock()
		return 0
	})
	c.Handle("ps", Reply("", 0))
	c.Command("cancel-stale")
	mu.Lock()
	gotReads := reads
	mu.Unlock()
	if gotReads != 2 {
		t.Fatalf("%d listings", gotReads)
	}
}

func TestReconcileDeduplicatesSHAAndUpdatesInProcess(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig(`
[hosts.mac]
platform = "macos"
[certification]
status_prefix = "local-cert/"
[certification.layers]
mac = "platform"
`)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	if err := state.Save(c.DataPath("state.json"), &state.State{
		Certs: []state.Cert{
			{PR: 7, Target: "linux", Status: "running", SHA: sha, Host: "box", PID: state.NumberID(401)},
			{PR: 7, Target: "mac", Status: "queued", SHA: sha, Host: "mac", PID: state.NumberID(402)},
			{PR: 7, Target: "win", Status: "running", SHA: sha, Host: "win", PID: state.NumberID(403)},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var statusCalls int
	c.Handle("ps", Reply("", 1))
	c.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("api", "repos/example/gadgets/commits/"+sha+"/statuses") {
			statusCalls++
			inv.Printf(`[{"context":"local-cert/linux","state":"success"},{"context":"local-cert/macos","state":"failure"}]`)
			return 0
		}
		return 1
	})

	c.Command("reconcile")
	if statusCalls != 1 {
		t.Fatalf("gh statuses called %d times for shared SHA, want 1", statusCalls)
	}
	if calls := c.Runner.CallsTo("pr-coord"); len(calls) != 0 {
		t.Fatalf("reconcile should apply cert updates in-process, but spawned: %v", calls)
	}
	s, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, cert := range s.Certs {
		got[cert.Target] = cert.Status
	}
	if got["linux"] != "pass" || got["mac"] != "fail" || got["win"] != "error" {
		t.Fatalf("reconciled cert statuses = %+v", got)
	}
}

func TestEventsJournalCompactionPreservesCursorsAndSeenIDs(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	const total = eventsMaxJournalEvents + 250
	j := &Journal{
		Events: make([]Event, total),
		Consumers: map[string]Consumer{
			eventsDefaultConsumer: {Cursor: total - 5, LastConsumed: "2026-01-02T09:00:00+00:00"},
			"secondary":           {Cursor: total - 10, LastConsumed: "2026-01-02T08:50:00+00:00"},
		},
		Supervisor: &Supervisor{LastHeartbeat: "2026-01-02T09:00:00+00:00"},
	}
	for i := range total {
		j.Events[i] = Event{ID: fmt.Sprintf("ev:%d", i), At: "2026-01-02T09:00:00+00:00", Message: fmt.Sprintf("msg %d", i)}
	}
	if err := state.WriteJSON(c.DataPath(eventsJournal), j); err != nil {
		t.Fatal(err)
	}

	// Deliver pending 5 events for supervisor -> triggers compaction on save.
	res := c.Run(Opts{Check: true}, "events", "--wait", "--json")
	batch := decodeJSON[[]Event](t, res.Stdout)
	if len(batch) != 5 || batch[0].ID != fmt.Sprintf("ev:%d", total-5) {
		t.Fatalf("unexpected delivered batch: len=%d first=%+v", len(batch), batch)
	}
	after := readJSONFile[Journal](t, c.DataPath(eventsJournal))
	if len(after.Events) != eventsRetainJournalEvents {
		t.Fatalf("compacted events len = %d, want %d", len(after.Events), eventsRetainJournalEvents)
	}
	// Supervisor should have 0 pending; secondary should still have 10 pending.
	if pending := len(after.Events) - after.Consumers[eventsDefaultConsumer].Cursor; pending != 0 {
		t.Fatalf("supervisor pending = %d, want 0", pending)
	}
	if pending := len(after.Events) - after.Consumers["secondary"].Cursor; pending != 10 {
		t.Fatalf("secondary pending = %d, want 10", pending)
	}
	// Dropped IDs remain in Seen() via LegacySeen.
	seen := after.Seen()
	if !seen["ev:0"] || !seen["ev:100"] {
		t.Fatal("dropped event IDs missing from Seen()")
	}
	// Secondary consumer still receives its exact 10 pending events.
	res2 := c.Run(Opts{Check: true}, "events", "--wait", "--consumer", "secondary", "--json")
	batch2 := decodeJSON[[]Event](t, res2.Stdout)
	if len(batch2) != 10 || batch2[0].ID != fmt.Sprintf("ev:%d", total-10) {
		t.Fatalf("secondary batch: len=%d first=%+v", len(batch2), batch2)
	}
}

func TestResolveDeliveredCursorSurvivesConcurrentCompaction(t *testing.T) {
	t.Parallel()
	// Simulate eventsDeliver reading cursor=1245, batch=[ev:1245..ev:1249],
	// while a concurrent eventsCollect appends ev:1250 and compacts the journal.
	const total = eventsMaxJournalEvents + 250
	j := &Journal{
		Events: make([]Event, total+1),
		Consumers: map[string]Consumer{
			eventsDefaultConsumer: {Cursor: total - 5, LastConsumed: "2026-01-02T09:00:00+00:00"},
			"other":               {Cursor: total - 10, LastConsumed: "2026-01-02T08:50:00+00:00"},
		},
	}
	for i := range total + 1 {
		j.Events[i] = Event{ID: fmt.Sprintf("ev:%d", i), At: "2026-01-02T09:00:00+00:00", Message: fmt.Sprintf("msg %d", i)}
	}
	lastDeliveredID := fmt.Sprintf("ev:%d", total-1)
	if !j.compact() {
		t.Fatal("expected journal compaction to occur")
	}
	next := resolveDeliveredCursor(j, eventsDefaultConsumer, total, lastDeliveredID)
	if next != len(j.Events)-1 {
		t.Fatalf("resolved cursor = %d, want %d (len=%d)", next, len(j.Events)-1, len(j.Events))
	}
	if j.Events[next].ID != fmt.Sprintf("ev:%d", total) {
		t.Fatalf("next event = %+v, want ev:%d", j.Events[next], total)
	}
	// If lastID is absent (already dropped), cursor stays safely clamped.
	clamped := resolveDeliveredCursor(j, eventsDefaultConsumer, total+50, "ev:already-dropped")
	if clamped > len(j.Events) || clamped != j.Consumers[eventsDefaultConsumer].Cursor {
		t.Fatalf("clamped cursor = %d, want %d (len=%d)", clamped, j.Consumers[eventsDefaultConsumer].Cursor, len(j.Events))
	}
}

func TestEventsCollectRunsGitHubSourcesConcurrentlyAndPreservesOrder(t *testing.T) {
	c := NewFixture(t)
	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("api", "repos/example/gadgets/commits/trunk"):
			inv.Printf("abc123456789\n")
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "check-runs"):
			inv.Printf("unit\thttps://example.test/1\n")
		case inv.Prefix("api", "graphql"):
			inv.Printf(`{"data":{"repository":{"pullRequests":{"nodes":[{"number":9,"title":"Fix race","timelineItems":{"nodes":[{"reason":"failed_checks","createdAt":"2026-01-02T10:00:00Z"}]}}]}}}}`)
		}
		return 0
	})
	c.Command("event-collect", "--once")
	j := readJSONFile[Journal](t, c.DataPath(eventsJournal))
	if len(j.Events) != 2 || !strings.HasPrefix(j.Events[0].ID, "main:") || !strings.HasPrefix(j.Events[1].ID, "dropped:") {
		t.Fatalf("unexpected events: %+v", j.Events)
	}
}

func TestCoordSyncParallelMissingPRLookups(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(c.DataPath("state.json"), &state.State{
		PRs: []state.PR{
			{Number: 1, Title: "One", Stage: "ready"},
			{Number: 2, Title: "Two", Stage: "review"},
			{Number: 3, Title: "Three", Stage: "todo"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf(`[{"number":3,"title":"Three updated","author":{"login":"owner"},"labels":[]}]`)
			return 0
		case inv.Prefix("pr", "view", "1"):
			inv.Printf("MERGED\n")
			return 0
		case inv.Prefix("pr", "view", "2"):
			inv.Printf("CLOSED\n")
			return 0
		}
		return 1
	})
	c.Command("sync")
	s, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.PRs) != 3 || s.PRs[0].Stage != "merged" || s.PRs[1].Stage != "closed" || s.PRs[2].Title != "Three updated" {
		t.Fatalf("synced PRs = %+v", s.PRs)
	}
}

func TestRefreshReportsCancelsHostScansOnWorkflowListFailure(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig(`
[hosts.worker]
ssh = "worker-ssh"
[hosts.worker.junit]
rt_worktrees = ["/srv/junit"]
rt_xml = "out/**/*.xml"
[tests.hosted_workflows]
ci = "ci.yml"
`)
	p, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Prepare(); err != nil {
		t.Fatal(err)
	}
	Patch(t, &P, p)
	var cancelled atomic.Bool
	c.Handle("ssh", func(inv *Invocation) int {
		<-inv.Ctx.Done()
		cancelled.Store(true)
		return 1
	})
	c.Handle("gh", func(inv *Invocation) int {
		inv.Errorf("api down\n")
		return 1
	})
	Patch(t, &app, &App{
		Stdin: strings.NewReader(""), Stdout: os.Stdout, Stderr: os.Stderr,
		Environ: c.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord",
	})
	err = refreshReports(context.Background(), false)
	if err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("expected workflow list error, got %v", err)
	}
	if !cancelled.Load() {
		t.Fatal("expected host scan goroutine context to be cancelled on early return")
	}
}
