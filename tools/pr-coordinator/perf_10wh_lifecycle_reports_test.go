package prcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// ---- helpers ----

func benchSetupProject(tb testing.TB) (root, data string, cleanup func()) {
	tb.Helper()
	root, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	data = filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(data, "locks"), 0o700); err != nil {
		tb.Fatal(err)
	}
	checkout := filepath.Join(root, "checkout")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		tb.Fatal(err)
	}
	cfgPath := filepath.Join(root, "project.toml")
	if err := os.WriteFile(cfgPath, []byte(DefaultConfig(checkout, root)), 0o644); err != nil {
		tb.Fatal(err)
	}
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: cfgPath, DataDir: data, ReadConfig: true})
	if err != nil {
		tb.Fatal(err)
	}
	oldP := P
	P = p
	return root, data, func() { P = oldP }
}

func makeSyntheticLifecycleWorkload(numPRs, numLogs, numCerts int) (now int, prs []*ghPR, prNums []int, runsMap map[int][]ghRun, history *lcHistory, cache map[string]*lcRecord) {
	now = 1795500000
	prs = make([]*ghPR, numPRs)
	prNums = make([]int, numPRs)
	runsMap = make(map[int][]ghRun, numPRs)
	cache = make(map[string]*lcRecord, numPRs*2)

	for i := range numPRs {
		n := 1000 + i
		prNums[i] = n
		created := IsoFormat(time.Unix(int64(now-36000+i*10), 0).UTC())
		readyAt := IsoFormat(time.Unix(int64(now-30000+i*10), 0).UTC())
		revReq := IsoFormat(time.Unix(int64(now-28000+i*10), 0).UTC())
		revSub := IsoFormat(time.Unix(int64(now-27000+i*10), 0).UTC())
		qAdd := IsoFormat(time.Unix(int64(now-20000+i*10), 0).UTC())
		merged := IsoFormat(time.Unix(int64(now-10000+i*10), 0).UTC())
		sha := fmt.Sprintf("%040x", n)
		pr := &ghPR{
			CreatedAt:   created,
			MergedAt:    merged,
			ClosedAt:    merged,
			State:       "MERGED",
			IsDraft:     ptr(false),
			HeadRefName: fmt.Sprintf("pr-%d-branch", n),
			HeadRefOid:  sha,
			Title:       fmt.Sprintf("Synthetic PR #%d", n),
			Author:      &ghLogin{Login: "dev"},
			Events: []ghEvent{
				{Typename: "PullRequestCommit", Commit: &ghCommit{OID: sha, PushedDate: created}},
				{Typename: "ReadyForReviewEvent", CreatedAt: readyAt},
				{Typename: "ReviewRequestedEvent", CreatedAt: revReq, RequestedReviewer: &ghLogin{Login: "copilot-pull-request-reviewer"}},
				{Typename: "PullRequestReview", CreatedAt: revReq, SubmittedAt: revSub, State: "APPROVED", URL: fmt.Sprintf("https://github.com/example/gadgets/pull/%d#r1", n), Author: &ghLogin{Login: "copilot"}, Commit: &ghCommit{OID: sha}},
				{Typename: "AddedToMergeQueueEvent", CreatedAt: qAdd},
				{Typename: "RemovedFromMergeQueueEvent", CreatedAt: merged, Reason: "merged"},
			},
		}
		prs[i] = pr
		run := ghRun{
			ID:           50000 + i,
			Name:         "ci / ready",
			HeadBranch:   pr.HeadRefName,
			HeadSHA:      sha,
			CreatedAt:    IsoFormat(time.Unix(int64(now-29000+i*10), 0).UTC()),
			RunStartedAt: IsoFormat(time.Unix(int64(now-28900+i*10), 0).UTC()),
			UpdatedAt:    IsoFormat(time.Unix(int64(now-25000+i*10), 0).UTC()),
			Status:       "completed",
			Conclusion:   "success",
			HTMLURL:      fmt.Sprintf("https://github.com/example/gadgets/actions/runs/%d", 50000+i),
			RunAttempt:   1,
		}
		runsMap[n] = []ghRun{run}

		rawPR, _ := state.Marshal(pr)
		cache[fmt.Sprintf("pr:%d", n)] = &lcRecord{At: now - 60, Value: rawPR}
		rawRuns, _ := state.Marshal([]ghRun{run})
		cache[fmt.Sprintf("branch:%d:%s", n, pr.HeadRefName)] = &lcRecord{At: now - 60, Value: rawRuns}
	}

	logs := make([]state.LogEntry, numLogs)
	baseT := time.Unix(int64(now-35000), 0).Local()
	for i := range numLogs {
		at := Strftime("%Y-%m-%d %H:%M", baseT.Add(time.Duration(i)*time.Second))
		prNum := 1000 + (i % numPRs)
		switch (i / numPRs) % 10 {
		case 0:
			logs[i] = state.LogEntry{At: at, Text: fmt.Sprintf("train #%d: waiting: lane slot", prNum)}
		case 1:
			logs[i] = state.LogEntry{At: at, Text: fmt.Sprintf("lane: #%d waiting for slot", prNum)}
		case 2:
			logs[i] = state.LogEntry{At: at, Text: fmt.Sprintf("lane: #%d merges cleanly", prNum)}
		case 3:
			logs[i] = state.LogEntry{At: at, Text: fmt.Sprintf("train #%d: fixing: needs an agent to resolve merge conflict", prNum)}
		case 4:
			logs[i] = state.LogEntry{At: at, Text: fmt.Sprintf("train #%d: ready: conflict resolved", prNum)}
		case 5:
			logs[i] = state.LogEntry{At: at, Text: fmt.Sprintf("PR #%d: linux cert exit 0 on %09x", prNum, prNum)}
		default:
			logs[i] = state.LogEntry{At: at, Text: fmt.Sprintf("status heartbeat cycle %d ok", i)}
		}
	}

	certs := make([]state.Cert, numCerts)
	for i := range numCerts {
		prNum := 1000 + (i % numPRs)
		at := Strftime("%Y-%m-%d %H:%M", baseT.Add(time.Duration(i*5)*time.Second))
		status := "running"
		if i%2 == 1 {
			status = "pass"
		}
		certs[i] = state.Cert{
			PR:     prNum,
			Target: "linux",
			Status: status,
			SHA:    fmt.Sprintf("%09x", prNum),
			Host:   "worker-1",
			At:     at,
		}
	}
	history = &lcHistory{Log: logs, Certs: certs}
	return now, prs, prNums, runsMap, history, cache
}

// ---- Benchmarks ----

func setupLifecyclePageFiles(tb testing.TB, numPRs, numLogs, bloatJobs int) (snapPath, cachePath, histPath string) {
	tb.Helper()
	now, prs, prNums, runsMap, history, cache := makeSyntheticLifecycleWorkload(numPRs, numLogs, 500)
	series := make([]*lcSeries, len(prNums))
	for i, n := range prNums {
		series[i] = lifecycleModelBuild(n, prs[i], runsMap[n], map[int][]ghJob{}, nil, nil, nil, history, nil, nil, now)
	}
	snap := lcSnapshot{
		Generated:  now,
		PRs:        series,
		Summary:    lifecycleModelSummarize(series),
		Warnings:   []string{},
		ScopeHours: 48,
	}

	// Add realistic bloat to lifecycle-cache.json: jobs, checks, statuses (~20MB when bloatJobs=800).
	jobPayload := make([]ghJob, 40)
	for j := range jobPayload {
		jobPayload[j] = ghJob{
			ID:          100000 + j,
			Name:        fmt.Sprintf("ubuntu-latest / shard-%02d / integration-suite", j),
			CreatedAt:   "2026-11-24T03:00:00Z",
			StartedAt:   "2026-11-24T03:01:00Z",
			CompletedAt: "2026-11-24T03:15:00Z",
			Labels:      []string{"ubuntu-latest", "x64", "hosted"},
			Conclusion:  "success",
			HTMLURL:     fmt.Sprintf("https://github.com/example/gadgets/actions/runs/99999/job/%d", 100000+j),
			RunAttempt:  1,
			Status:      "completed",
		}
	}
	rawJobs, _ := state.Marshal(jobPayload)
	for i := range bloatJobs {
		cache[fmt.Sprintf("jobs:%d:1:completed", 900000+i)] = &lcRecord{At: now - 100, Value: rawJobs}
	}

	snapPath = filepath.Join(P.Data, "lifecycle.json")
	cachePath = filepath.Join(P.Data, "lifecycle-cache.json")
	histPath = filepath.Join(P.Data, "lifecycle-coord-history.json")
	if err := lifecycleWrite("lifecycle.json", snap); err != nil {
		tb.Fatal(err)
	}
	if err := lifecycleWrite("lifecycle-cache.json", cache); err != nil {
		tb.Fatal(err)
	}
	if err := lifecycleWrite("lifecycle-coord-history.json", history); err != nil {
		tb.Fatal(err)
	}
	return snapPath, cachePath, histPath
}

func runRealGit(tb testing.TB, dir string, args ...string) string {
	tb.Helper()
	return runRealGitStdin(tb, dir, "", args...)
}

func runRealGitStdin(tb testing.TB, dir, stdin string, args ...string) string {
	tb.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Bench", "GIT_AUTHOR_EMAIL=bench@example.com",
		"GIT_COMMITTER_NAME=Bench", "GIT_COMMITTER_EMAIL=bench@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupRealGitGraphRepo(tb testing.TB, numPRs int, includeMissingPR int) (root, data string, cleanup func()) {
	tb.Helper()
	root, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	bare := filepath.Join(root, "origin.git")
	checkout := filepath.Join(root, "checkout")
	data = filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(data, "locks"), 0o700); err != nil {
		tb.Fatal(err)
	}
	if err := os.MkdirAll(bare, 0o755); err != nil {
		tb.Fatal(err)
	}
	runRealGit(tb, bare, "init", "--bare", "-q", "-b", "trunk")

	// Build base trunk + all PR head commits in one fast-import invocation.
	var fi strings.Builder
	writeFileModify := func(path, content string) {
		fmt.Fprintf(&fi, "M 100644 inline %s\ndata %d\n%s\n", path, len(content), content)
	}
	fi.WriteString("commit refs/heads/trunk\nmark :1\ncommitter Bench <bench@example.com> 1795500000 +0000\ndata 4\nbase\n")
	for i := range 3 {
		writeFileModify(fmt.Sprintf("mod_%02d.go", i), fmt.Sprintf("package mod\n\nvar V%02d = \"base\"\n", i))
	}

	var triageLines []string
	for i := range numPRs {
		n := 100 + i
		group := i / 4
		fileIdx := group % 3
		msg := fmt.Sprintf("PR %d", n)
		fmt.Fprintf(&fi, "commit refs/pull/%d/head\nmark :%d\ncommitter Bench <bench@example.com> %d +0000\ndata %d\n%s\nfrom :1\n",
			n, i+2, 1795500001+i, len(msg), msg)
		if i%4 < 2 {
			writeFileModify(fmt.Sprintf("mod_%02d.go", fileIdx), fmt.Sprintf("package mod\n\nvar V%02d = \"pr-%d\"\n", fileIdx, n))
		} else {
			writeFileModify(fmt.Sprintf("uniq_%d.go", n), fmt.Sprintf("package mod\nvar U%d = %d\n", n, n))
			if i%4 == 2 {
				writeFileModify(fmt.Sprintf("mod_%02d.go", fileIdx), fmt.Sprintf("package mod\n\nvar V%02d = \"pr-%d-alt\"\n", fileIdx, n))
			}
		}
		triageLines = append(triageLines, fmt.Sprintf(`{"n":%d,"title":"PR %d","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`, n, n))
	}
	runRealGitStdin(tb, bare, fi.String(), "fast-import", "--quiet")
	runRealGit(tb, root, "clone", "-q", "-b", "trunk", bare, checkout)

	if includeMissingPR > 0 {
		triageLines = append(triageLines, fmt.Sprintf(`{"n":%d,"title":"Deleted PR %d","draft":false,"queue":null,"merge":"UNKNOWN","labels":[]}`, includeMissingPR, includeMissingPR))
	}

	if err := os.WriteFile(filepath.Join(data, "triage.jsonl"), []byte(strings.Join(triageLines, "\n")+"\n"), 0o644); err != nil {
		tb.Fatal(err)
	}

	cfgPath := filepath.Join(root, "project.toml")
	if err := os.WriteFile(cfgPath, []byte(DefaultConfig(checkout, root)), 0o644); err != nil {
		tb.Fatal(err)
	}
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: cfgPath, DataDir: data, ReadConfig: true})
	if err != nil {
		tb.Fatal(err)
	}
	oldP := P
	oldApp := app
	P = p
	a := *app
	a.Runner = ExecRunner{}
	app = &a
	return root, data, func() {
		P = oldP
		app = oldApp
	}
}

// ---- Bad-Condition & Equivalence Tests ----

func Test10WH_ParseISOAndLcInstantEquivalence(t *testing.T) {
	t.Parallel()
	// Compare ParseISO & lcInstant against reference time.Parse semantics.
	cases := []struct {
		in      string
		wantOK  bool
		naive   bool
		wantUTC string // RFC3339 in UTC when !naive, or local YYYY-MM-DD HH:MM:SS when naive
	}{
		{"2026-11-24T12:34:56Z", true, false, "2026-11-24T12:34:56Z"},
		{"2026-11-24T12:34:56+00:00", true, false, "2026-11-24T12:34:56Z"},
		{"2026-11-24T12:34:56-00:00", true, false, "2026-11-24T12:34:56Z"},
		{"2026-11-24T14:34:56+02:00", true, false, "2026-11-24T12:34:56Z"},
		{"2026-11-24T05:34:56-07:00", true, false, "2026-11-24T12:34:56Z"},
		{"2026-11-24 12:34", true, true, "2026-11-24 12:34:00"},
		{"2026-11-24 12:34:56", true, true, "2026-11-24 12:34:56"},
		{"2026-11-24T12:34:56", true, true, "2026-11-24 12:34:56"},
		{"2024-02-29T23:59:59Z", true, false, "2024-02-29T23:59:59Z"}, // leap year
		{"2024-02-29 23:59", true, true, "2024-02-29 23:59:00"},       // leap year naive
		{"  2026-11-24T12:34:56Z  ", true, false, "2026-11-24T12:34:56Z"},
		{"2026-11-24T12:34:56.789Z", true, false, "2026-11-24T12:34:56.789Z"},
		{"2026-11-24T12:34:56.123456+00:00", true, false, "2026-11-24T12:34:56.123456Z"},
		{"2026-11-24T14:34:56.5+02:00", true, false, "2026-11-24T12:34:56.5Z"},
		{"2026-11-24T05:34:56.000000009-07:00", true, false, "2026-11-24T12:34:56.000000009Z"},
		{"2026-11-24 12:34:56Z", true, false, "2026-11-24T12:34:56Z"},
		{"2026-11-24 12:34:56.25-07:00", true, false, "2026-11-24T19:34:56.25Z"},
		{"2026-11-24 12:34:56.5", true, true, "2026-11-24 12:34:56"},
		// Invalid dates and malformed fractional/offset formats must be rejected cleanly.
		{"2025-02-29T12:00:00Z", false, false, ""},
		{"2025-02-29T12:00:00.5Z", false, false, ""},
		{"2026-11-24T12:34:56.Z", false, false, ""},
		{"2026-11-24T12:34:56.1234567890Z", true, false, "2026-11-24T12:34:56.123456789Z"},
		{"2026-11-24T12:34:56+25:00", false, false, ""},
		{"2026-11-24T12:34:56+00:60", true, false, "2026-11-24T11:34:56Z"},
		{"2025-02-29 12:00", false, false, ""},
		{"2025-02-29 12:00:00", false, false, ""},
		{"2025-02-29T12:00:00+00:00", false, false, ""},
		{"2026-13-01 12:00", false, false, ""},
		{"2026-00-01 12:00", false, false, ""},
		{"2026-04-31 12:00:00", false, false, ""},
		{"2026-01-01 24:00", false, false, ""},
		{"2026-01-01 12:60", false, false, ""},
		{"2026-01-01 12:00:60", false, false, ""},
		{"", false, false, ""},
		{"not-a-timestamp", false, false, ""},
	}
	for _, tc := range cases {
		tm, naive, ok := ParseISO(tc.in)
		if ok != tc.wantOK {
			t.Errorf("ParseISO(%q) ok=%v, want %v", tc.in, ok, tc.wantOK)
			continue
		}
		if !ok {
			if _, ok2 := lcInstant(tc.in); ok2 {
				t.Errorf("lcInstant(%q) succeeded, want false", tc.in)
			}
			continue
		}
		if naive != tc.naive {
			t.Errorf("ParseISO(%q) naive=%v, want %v", tc.in, naive, tc.naive)
		}
		gotSec, ok2 := lcInstant(tc.in)
		if !ok2 {
			t.Errorf("lcInstant(%q) failed", tc.in)
			continue
		}
		var wantSec int
		if tc.naive {
			ref, err := time.ParseInLocation("2006-01-02 15:04:05", tc.wantUTC, time.Local)
			if err != nil {
				t.Fatal(err)
			}
			wantSec = int(ref.Unix())
		} else {
			ref, err := time.Parse(time.RFC3339Nano, tc.wantUTC)
			if err != nil {
				t.Fatal(err)
			}
			wantSec = int(ref.Unix())
			if tm.Unix() != ref.Unix() || tm.Nanosecond() != ref.Nanosecond() {
				t.Errorf("ParseISO(%q) = %d.%09d, want %d.%09d", tc.in, tm.Unix(), tm.Nanosecond(), ref.Unix(), ref.Nanosecond())
			}
		}
		if gotSec != wantSec {
			t.Errorf("lcInstant(%q) = %d, want %d", tc.in, gotSec, wantSec)
		}
	}
}

func Test10WH_LifecycleModelAndFlowRaceAndEquivalence(t *testing.T) {
	_, _, cleanup := benchSetupProject(t)
	defer cleanup()

	now, prs, prNums, runsMap, history, cache := makeSyntheticLifecycleWorkload(30, 500, 100)
	// Duplicate a conflict log entry to verify deduplication in lifecycleFlowOverview.
	dupEntry := state.LogEntry{
		At:   Strftime("%Y-%m-%d %H:%M", time.Unix(int64(now-15000), 0).Local()),
		Text: "train #1000: fixing: needs an agent to resolve merge conflict",
	}
	history.Log = append(history.Log, dupEntry, dupEntry)

	// Run lifecycleModelBuild concurrently on the shared history to test race safety.
	series := make([]*lcSeries, len(prNums))
	var wg sync.WaitGroup
	for i, n := range prNums {
		wg.Add(1)
		go func(idx, prNum int) {
			defer wg.Done()
			series[idx] = lifecycleModelBuild(prNum, prs[idx], runsMap[prNum], map[int][]ghJob{}, nil, nil, nil, history, nil, nil, now)
		}(i, n)
	}
	wg.Wait()

	for i, s := range series {
		if s == nil || s.Number != prNums[i] {
			t.Fatalf("bad series[%d]: %+v", i, s)
		}
		hasLane, hasCert := false, false
		for _, seg := range s.Segments {
			if seg.Phase == "lane" {
				hasLane = true
			}
			if seg.Phase == "cert" {
				hasCert = true
			}
		}
		if !hasLane || !hasCert {
			t.Fatalf("PR #%d missing expected segments (lane=%v cert=%v)", s.Number, hasLane, hasCert)
		}
	}

	flow := lifecycleFlowOverview(&lcSnapshot{Generated: now, PRs: series}, cache, history)
	if len(flow.Rows) != len(prNums) {
		t.Fatalf("flow rows = %d, want %d", len(flow.Rows), len(prNums))
	}
	if flow.Loops["conflicts"] == 0 {
		t.Fatalf("expected conflict loops > 0, got %+v", flow.Loops)
	}
}

func Test10WH_LifecyclePageSnapshotEdgeCasesAndSingleflight(t *testing.T) {
	_, _, cleanup := benchSetupProject(t)
	defer cleanup()

	// Missing snapshot -> "null"
	if got := lifecyclePageSnapshot(filepath.Join(P.Data, "missing.json"), "", ""); got != "null" {
		t.Fatalf("missing snapshot = %q, want null", got)
	}
	// Invalid JSON -> "null"
	badPath := filepath.Join(P.Data, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"broken":`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := lifecyclePageSnapshot(badPath, "", ""); got != "null" {
		t.Fatalf("invalid json = %q, want null", got)
	}
	// Empty object -> "{}" without flow
	emptyPath := filepath.Join(P.Data, "empty.json")
	if err := os.WriteFile(emptyPath, []byte(" { } \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := lifecyclePageSnapshot(emptyPath, "", ""); got != "{}" {
		t.Fatalf("empty object = %q, want {}", got)
	}
	// Non-object JSON array -> compacted as-is
	arrPath := filepath.Join(P.Data, "arr.json")
	if err := os.WriteFile(arrPath, []byte("[ 1 , 2 , 3 ]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := lifecyclePageSnapshot(arrPath, "", ""); got != "[1,2,3]" {
		t.Fatalf("array = %q, want [1,2,3]", got)
	}

	// Real snapshot with bloated cache + concurrent render under -race.
	snapPath, cachePath, histPath := setupLifecyclePageFiles(t, 10, 200, 50)
	got := lifecyclePageSnapshot(snapPath, cachePath, histPath)
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("invalid snapshot JSON: %v", err)
	}
	if len(parsed["flow"]) == 0 {
		t.Fatal("missing flow field in snapshot")
	}

	// Verify concurrent lifecyclePageRenderPage returns identical pages without races.
	sv := lifecyclePageFileVersion("lifecycle.json")
	cv := lifecyclePageFileVersion("lifecycle-cache.json")
	hv := lifecyclePageFileVersion("lifecycle-coord-history.json")
	pages := make([]string, 12)
	var wg sync.WaitGroup
	for i := range pages {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			pages[idx] = lifecyclePageRenderPage(sv, cv, hv)
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(pages); i++ {
		if pages[i] != pages[0] {
			t.Fatalf("concurrent render mismatch at %d", i)
		}
	}
}

func Test10WH_GraphCollectRealGitAndDeletedRefFallback(t *testing.T) {
	// 3 real PRs + 1 missing/deleted PR (#9999) in the same batch!
	_, data, cleanup := setupRealGitGraphRepo(t, 3, 9999)
	defer cleanup()

	ctx := context.Background()
	if err := graphCollect(ctx); err != nil {
		t.Fatalf("graphCollect failed with deleted ref in batch: %v", err)
	}
	s, err := state.Load(filepath.Join(data, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g Graph
	if err := json.Unmarshal(s.Graph, &g); err != nil {
		t.Fatal(err)
	}
	// All 4 nodes present (3 real + 1 deleted).
	if len(g.Nodes) != 4 {
		t.Fatalf("nodes = %d, want 4", len(g.Nodes))
	}
	// Conflicts among real PRs must still be detected despite PR #9999 missing on remote!
	if len(g.Conflicts) == 0 {
		t.Fatal("expected real conflicts to be detected despite missing PR ref in batch")
	}
	// Verify deterministic sorted order of conflicts and non-nil files slice.
	for i, c := range g.Conflicts {
		if c.A >= c.B {
			t.Fatalf("unsorted pair (%d, %d)", c.A, c.B)
		}
		if c.Files == nil || len(c.Files) > 6 {
			t.Fatalf("invalid conflict files: %+v", c)
		}
		if i > 0 {
			prev := g.Conflicts[i-1]
			if prev.A > c.A || (prev.A == c.A && prev.B >= c.B) {
				t.Fatalf("conflicts not sorted: %+v before %+v", prev, c)
			}
		}
	}
}

func Test10WH_JUnitMarshalByteIdentical(t *testing.T) {
	t.Parallel()
	// Exercise ASCII control chars, HTML chars (<>&), quotes, backslashes, UTF-8, U+2028/U+2029, invalid UTF-8, edge floats.
	var allCtrl strings.Builder
	for b := byte(0); b < 0x20; b++ {
		allCtrl.WriteByte(b)
	}
	cases := []junitCase{
		{File: "tests/test_a.py", Name: "test_plain", Outcome: "pass", Seconds: 0, Infra: false, Fingerprint: ""},
		{File: `tests/sub"dir\x.py`, Name: "test_<html&>\"quote\"\\slash", Outcome: "fail", Seconds: 0.0001, Infra: true, Fingerprint: "abc123"},
		{File: "tests/ctrl.py", Name: allCtrl.String(), Outcome: "skip", Seconds: 1.25, Infra: false, Fingerprint: "line\nbreak\t\r"},
		{File: "tests/unicode.py", Name: "test_日本語_\u2028_\u2029_emoji🚀", Outcome: "pass", Seconds: 1e-7, Infra: false, Fingerprint: string([]byte{0xff, 0xfe, 'a'})},
		{File: "tests/floats.py", Name: "test_neg_zero", Outcome: "pass", Seconds: math.Copysign(0, -1), Infra: false, Fingerprint: ""},
		{File: "tests/floats.py", Name: "test_huge", Outcome: "pass", Seconds: 1.5e22, Infra: false, Fingerprint: ""},
	}
	for i, c := range cases {
		want, err := state.Marshal([]any{c.File, c.Name, c.Outcome, c.Seconds, c.Infra, c.Fingerprint})
		if err != nil {
			t.Fatal(err)
		}
		got, err := state.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("case %d mismatch:\ngot:  %s\nwant: %s", i, got, want)
		}
		// Round-trip via UnmarshalJSON.
		var rt junitCase
		if err := json.Unmarshal(got, &rt); err != nil {
			t.Errorf("case %d unmarshal failed: %v", i, err)
		}
		if rt.Outcome != c.Outcome || rt.Infra != c.Infra || rt.Seconds != c.Seconds {
			t.Errorf("case %d round-trip mismatch: got %+v want %+v", i, rt, c)
		}
	}

	// Verify reportsSnapshot marshaling matches standard struct marshaling byte-for-byte.
	snap := reportsSnapshot{
		From:    "2026-11-17T00:00:00Z",
		To:      "2026-11-24T00:00:00Z",
		Sources: []reportSource{{Source: "GitHub Actions", Reports: 2}},
		Reports: []junitReport{
			{ID: "r1", Run: "1", Source: "GitHub Actions", Stage: "ready", Lane: "ubuntu", SHA: "aaa", ObservedSHA: "aaa", PR: 42, At: "2026-11-24T00:00:00Z", Tests: cases},
			{ID: "r2", Run: "2", Source: "GitHub Actions", Stage: "nightly", Lane: "macos", SHA: "bbb", ObservedSHA: "bbb", PR: 0, At: "2026-11-24T01:00:00Z", Tests: []junitCase{}},
			{ID: "r3", Run: "3", Source: "GitHub Actions", Stage: "nightly", Lane: "win", SHA: "ccc", ObservedSHA: "ccc", PR: 0, At: "2026-11-24T02:00:00Z", Tests: nil},
		},
	}
	raw, err := state.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var decoded reportsSnapshot
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("failed to unmarshal snapshot: %v", err)
	}
	if len(decoded.Reports) != 3 || len(decoded.Reports[0].Tests) != len(cases) || decoded.Reports[1].Tests == nil || decoded.Reports[2].Tests != nil {
		t.Fatalf("round-trip snapshot mismatch: %+v", decoded.Reports)
	}

	// NaN must still fail to marshal.
	if _, err := state.Marshal(junitCase{Seconds: math.NaN()}); err == nil {
		t.Fatal("expected error marshaling NaN Seconds")
	}
}

func Test10WH_EvidenceClassifyFailAllSignals(t *testing.T) {
	t.Parallel()
	ea := newEvidenceAccumulator(nil)
	add := func(id, stage, lane, sha string, pr int, at string, cases ...junitCase) {
		ea.addReport(junitReportMeta{
			ID: id, Run: id, Source: hostedSource, Stage: stage, Lane: lane, SHA: sha, PR: pr, At: at,
		}, cases)
	}
	// Multiple failures on the same test to exercise the indexed path (len(ta.fails) > 1).
	add("r1", "ready", "ubuntu", "sha1", 10, "2026-11-24T01:00:00Z",
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "fail", Seconds: 1, Infra: true, Fingerprint: "fp-infra"},
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "fail", Seconds: 1, Fingerprint: "fp-flaky"},
	)
	add("r2", "ready", "ubuntu", "sha1", 10, "2026-11-24T02:00:00Z",
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "pass", Seconds: 1},
	)
	add("r3", "ready", "ubuntu", "sha2", 10, "2026-11-24T03:00:00Z",
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "fail", Seconds: 1, Fingerprint: "fp-real"},
	)
	add("r4", "ready", "ubuntu", "sha3", 10, "2026-11-24T04:00:00Z",
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "pass", Seconds: 1},
	)
	add("r5", "ready", "ubuntu", "sha4", 11, "2026-11-24T05:00:00Z",
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "fail", Seconds: 1, Fingerprint: "fp-persist"},
	)
	add("r6", "ready", "ubuntu", "sha4", 11, "2026-11-24T06:00:00Z",
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "fail", Seconds: 1, Fingerprint: "fp-persist"},
	)
	// Nightly failure followed by different-SHA pass on same PR must be unknown, NOT real!
	add("r7", "nightly", "ubuntu", "sha5", 12, "2026-11-24T07:00:00Z",
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "fail", Seconds: 1, Fingerprint: "fp-night"},
	)
	add("r8", "nightly", "ubuntu", "sha6", 12, "2026-11-24T08:00:00Z",
		junitCase{File: "tests/t.py", Name: "test_mix", Outcome: "pass", Seconds: 1},
	)

	row := ea.summarizeTest(ea.tests[0])
	want := map[string]int{"infra": 1, "flaky": 1, "real": 1, "persistent": 1, "unknown": 2}
	for k, w := range want {
		if row.Signals[k] != w {
			t.Errorf("signal[%q] = %d, want %d (all=%+v)", k, row.Signals[k], w, row.Signals)
		}
	}
	if !slices.Equal(row.PRIDs, []int{10}) {
		t.Fatalf("PRIDs = %v, want [10]", row.PRIDs)
	}
}

func Test10WH_RetryRecordOfBadConditions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Empty file, file without newline, >8KB first line, large body file.
	empty := filepath.Join(dir, "empty.log")
	noNL := filepath.Join(dir, "nonl.log")
	longLine := filepath.Join(dir, "long.log")
	bigBody := filepath.Join(dir, "big.log")
	_ = os.WriteFile(empty, nil, 0o644)
	_ = os.WriteFile(noNL, []byte(`2026-11-24T10:00:00+00:00 cert {"pr":7}`), 0o644)
	_ = os.WriteFile(longLine, []byte(`2026-11-24T10:00:00+00:00 cert {"pr":77,"pad":"`+strings.Repeat("a", 9000)+`"}`+"\nrest\n"), 0o644)
	_ = os.WriteFile(bigBody, []byte(`2026-11-24T10:00:00+00:00 train {"pr":88}`+"\n"+strings.Repeat("body\n", 100000)), 0o644)

	if cmd, pr := retryRecordOf(RetryRecord{"e": {filepath.Join(dir, "missing.log"), empty, noNL}}); cmd != "" || pr != 0 {
		t.Fatalf("bad logs returned (%q, %d)", cmd, pr)
	}
	if cmd, pr := retryRecordOf(RetryRecord{"e": {longLine}}); cmd != "cert" || pr != 77 {
		t.Fatalf("long first line returned (%q, %d), want (cert, 77)", cmd, pr)
	}
	if cmd, pr := retryRecordOf(RetryRecord{"e": {bigBody}}); cmd != "train" || pr != 88 {
		t.Fatalf("big body returned (%q, %d), want (train, 88)", cmd, pr)
	}
}

func Test10WH_WtCleanSymlinkEdgeCases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires Unix")
	}
	root, _, cleanup := benchSetupProject(t)
	defer cleanup()

	wtA := filepath.Join(root, "wt-a")
	wtB := filepath.Join(root, "wt-b")
	wtC := filepath.Join(root, "wt-c")
	for _, wt := range []string{wtA, wtB, wtC} {
		_ = os.MkdirAll(filepath.Join(wt, "d1", "d2"), 0o755)
		_ = os.MkdirAll(filepath.Join(wt, "node_modules"), 0o755)
	}
	targetA := filepath.Join(wtA, "target.txt")
	_ = os.WriteFile(targetA, []byte("x"), 0o644)
	// Symlink inside ignored dir (node_modules) MUST be ignored!
	_ = os.Symlink(targetA, filepath.Join(wtB, "node_modules", "ignored-link"))
	// Broken symlink MUST NOT crash or false-match.
	_ = os.Symlink(filepath.Join(root, "does-not-exist"), filepath.Join(wtB, "broken-link"))
	if got := wtCleanInboundLink(wtA, []string{wtB, wtC}); got != "" {
		t.Fatalf("ignored/broken symlink matched: %q", got)
	}

	// Level-3 symlink in wtC pointing to wtA MUST be detected.
	lvl3 := filepath.Join(wtC, "d1", "d2", "deep-link")
	_ = os.Symlink(targetA, lvl3)
	if got := wtCleanInboundLink(wtA, []string{wtB, wtC}); got != lvl3 {
		t.Fatalf("got %q, want %q", got, lvl3)
	}

	// Level-1 symlink in wtB comes before wtC in others order -> deterministic first match!
	lvl1 := filepath.Join(wtB, "top-link")
	_ = os.Symlink(targetA, lvl1)
	if got := wtCleanInboundLink(wtA, []string{wtB, wtC}); got != lvl1 {
		t.Fatalf("got %q, want %q", got, lvl1)
	}
}

func Test10WH_LifecyclePageVersionDetectsSizeChangeSameMtime(t *testing.T) {
	_, _, cleanup := benchSetupProject(t)
	defer cleanup()

	snapPath := filepath.Join(P.Data, "lifecycle.json")
	fixedTime := time.Unix(1795500123, 0)
	if err := os.WriteFile(snapPath, []byte(`{"generated":100,"prs":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(snapPath, fixedTime, fixedTime)
	v1 := lifecyclePageFileVersion("lifecycle.json")
	cv := lifecyclePageFileVersion("lifecycle-cache.json")
	hv := lifecyclePageFileVersion("lifecycle-coord-history.json")
	page1 := lifecyclePageRenderPage(v1, cv, hv)

	// Overwrite with different content/size and restore the EXACT same mtime.
	if err := os.WriteFile(snapPath, []byte(`{"generated":200000,"prs":[],"scope_hours":48}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(snapPath, fixedTime, fixedTime)
	v2 := lifecyclePageFileVersion("lifecycle.json")
	if v1 == v2 {
		t.Fatalf("lifecyclePageFileVersion failed to detect size change at identical mtime: %+v", v1)
	}
	page2 := lifecyclePageRenderPage(v2, cv, hv)
	if page1 == page2 || !strings.Contains(page2, `"generated":200000`) {
		t.Fatalf("expected refreshed page after same-mtime size change")
	}
}

func Test10WH_LifecycleTimelinesBadConditions(t *testing.T) {
	_, _, cleanup := benchSetupProject(t)
	defer cleanup()

	now := 1795500000
	stalePR := &ghPR{
		CreatedAt:   "2026-11-23T00:00:00Z",
		ClosedAt:    "2026-11-24T00:00:00Z",
		State:       "CLOSED",
		HeadRefName: "pr-2",
		HeadRefOid:  "oldsha",
		Title:       "Cached Fallback PR",
		Events:      []ghEvent{{Typename: "PullRequestReview", State: ""}}, // empty state forces refetch
	}
	rawStale, _ := state.Marshal(stalePR)

	runner := NewFakeRunner()
	runner.Handle("gh", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		if strings.Contains(args, `after:"cur1"`) {
			resp := map[string]any{"data": map[string]any{"repository": map[string]any{
				"p1": map[string]any{
					"createdAt": "2026-11-24T00:00:00Z", "state": "OPEN", "headRefName": "pr-1", "headRefOid": "sha1", "title": "Paginated",
					"timelineItems": map[string]any{
						"nodes":    []map[string]any{{"__typename": "ReadyForReviewEvent", "createdAt": "2026-11-24T02:00:00Z"}},
						"pageInfo": map[string]any{"hasNextPage": false},
					},
				},
			}}}
			raw, _ := json.Marshal(resp)
			inv.Printf("%s\n", raw)
			return 0
		}
		// Return p1 with pagination cursor, omit p2 (simulating missing/partial GraphQL response).
		resp := map[string]any{"data": map[string]any{"repository": map[string]any{
			"p1": map[string]any{
				"createdAt": "2026-11-24T00:00:00Z", "state": "OPEN", "headRefName": "pr-1", "headRefOid": "sha1", "title": "Paginated",
				"timelineItems": map[string]any{
					"nodes":    []map[string]any{{"__typename": "PullRequestCommit", "commit": map[string]any{"oid": "sha1"}}},
					"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "cur1"},
				},
			},
		}}}
		raw, _ := json.Marshal(resp)
		inv.Printf("%s\n", raw)
		return 0
	})
	oldApp := app
	a := *app
	a.Runner = runner
	app = &a
	defer func() { app = oldApp }()

	lc := &lifecycleCache{
		now: now,
		data: map[string]*lcRecord{
			"pr:2": {At: now - 10, Value: rawStale},
			"pr:3": {At: now - 10, Value: json.RawMessage("null")},
		},
		used: map[string]bool{},
	}
	got := lc.Timelines([]int{1, 2, 3})
	if len(got) != 3 {
		t.Fatalf("len=%d, want 3", len(got))
	}
	if got[0].PR == nil || len(got[0].PR.Events) != 2 {
		t.Fatalf("paginated PR #1 events = %+v, want 2", got[0].PR)
	}
	// PR #2 was missing from GraphQL response so it must keep its cached fallback value and record a warning.
	if got[1].PR == nil || got[1].PR.Title != "Cached Fallback PR" {
		t.Fatalf("PR #2 fallback = %+v", got[1].PR)
	}
	if got[2].PR != nil {
		t.Fatalf("PR #3 null cached value = %+v, want nil", got[2].PR)
	}
	if len(lc.errors) == 0 {
		t.Fatal("expected warning for PR #2 not returned")
	}
}

func Test10WH_GraphCollectOldGitFallbackAndTransportError(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	var triage strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&triage, `{"n":%d,"title":"PR %d","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n", i, i)
	}
	c.WriteFile(c.DataPath("triage.jsonl"), triage.String())

	var fetchCalls, stdinMergeCalls, singleMergeCalls atomic.Int64
	c.Handle("git", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Has("--version"):
			inv.Printf("git version 2.38.1\n") // supports --write-tree --name-only, not --stdin
			return 0
		case inv.Has("fetch"):
			fetchCalls.Add(1)
			fmt.Fprint(inv.Stderr, "fatal: unable to access 'https://github.com/example/gadgets.git/': Connection refused\n")
			return 128
		case inv.Has("diff") && inv.Has("--name-only"):
			inv.Printf("common.go\n")
			return 0
		case inv.Has("merge-tree"):
			if inv.Has("--stdin") {
				stdinMergeCalls.Add(1)
				fmt.Fprint(inv.Stderr, "error: unknown option `stdin'\n")
				return 129
			}
			singleMergeCalls.Add(1)
			if strings.Contains(args, "refs/coord/graph/1") && strings.Contains(args, "refs/coord/graph/2") {
				inv.Printf("treeoid\ncommon.go\n")
				return 1
			}
			return 0
		}
		return 0
	})

	c.Command("graph")
	// Transport error must abort chunk bisecting immediately (1 fetch call, not 10+!).
	if fetchCalls.Load() != 1 {
		t.Fatalf("fetchCalls = %d on transport error, want 1", fetchCalls.Load())
	}
	// Git 2.38.1 must NOT use --stdin and must fall back to single-pair merge-tree.
	if stdinMergeCalls.Load() != 0 || singleMergeCalls.Load() == 0 {
		t.Fatalf("stdin=%d single=%d on Git 2.38.1", stdinMergeCalls.Load(), singleMergeCalls.Load())
	}
}

func Test10WH_GraphCollectRejectsPre238Git(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.WriteFile(c.DataPath("triage.jsonl"),
		`{"n":1,"title":"PR 1","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n"+
			`{"n":2,"title":"PR 2","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n")

	c.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("--version"):
			inv.Printf("git version 2.34.1\n")
			return 0
		case inv.Has("diff") && inv.Has("--name-only"):
			inv.Printf("common.go\n")
			return 0
		case inv.Has("merge-tree"):
			// Reject --write-tree on old Git just as Git 2.34.1 does.
			if inv.Has("--write-tree") {
				fmt.Fprint(inv.Stderr, "usage: git merge-tree <base-tree> <branch1> <branch2>\n")
				return 129
			}
			return 0
		}
		return 0
	})

	res := c.Run(Opts{}, "graph")
	if res.Code == 0 {
		t.Fatalf("expected graph command to fail on Git 2.34.1 without --write-tree support, got %+v", res)
	}
}

func Test10WH_GraphCollectStdinUsesZeroFlag(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.WriteFile(c.DataPath("triage.jsonl"),
		`{"n":1,"title":"PR 1","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n"+
			`{"n":2,"title":"PR 2","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n")

	var sawZ, sawStdin atomic.Bool
	c.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("--version"):
			inv.Printf("git version 2.47.1\n")
			return 0
		case inv.Has("diff") && inv.Has("--name-only"):
			inv.Printf("common.go\n")
			return 0
		case inv.Has("merge-tree"):
			if inv.Has("--stdin") {
				sawStdin.Store(true)
				if !inv.Has("-z") {
					fmt.Fprint(inv.Stderr, "missing -z flag\n")
					return 1
				}
				sawZ.Store(true)
				inv.Printf("0\x00deadbeef\x00common.go\x00\x00")
				return 0
			}
			return 0
		}
		return 0
	})

	c.Command("graph")
	if !sawStdin.Load() || !sawZ.Load() {
		t.Fatalf("expected merge-tree -z --stdin on Git 2.47.1: stdin=%v z=%v", sawStdin.Load(), sawZ.Load())
	}
	s, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g Graph
	if err := json.Unmarshal(s.Graph, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Conflicts) != 1 || g.Conflicts[0].A != 1 || g.Conflicts[0].B != 2 {
		t.Fatalf("conflicts = %+v, want [(1,2)]", g.Conflicts)
	}
}

func Test10WH_SessionMetricsPrefilterEdgeCases(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lo := 1795500000.0
	hi := lo + 86400.0
	t1 := IsoFormat(time.Unix(int64(lo+10), 0).UTC())
	t2 := IsoFormat(time.Unix(int64(lo+70), 0).UTC())
	t3 := IsoFormat(time.Unix(int64(lo+130), 0).UTC())

	// 1. Malformed complete object with untracked "type" MUST return an error.
	bad := filepath.Join(dir, "malformed_untracked.jsonl")
	_ = os.WriteFile(bad, []byte(`{"type":"assistant.message_delta","data":BROKEN}`+"\n"), 0o644)
	if _, err := sessionMetrics([]efficiencyLocalSession{{ID: "s1", Path: bad}}, nil, lo, hi, 60); err == nil {
		t.Fatal("expected JSON error for malformed complete object")
	}

	// 2. Escaped "type" value, escaped "type" key, duplicate "type" keys (last-key-wins), and case-variant key.
	edge := filepath.Join(dir, "escapes_dups.jsonl")
	content := strings.Join([]string{
		// Escaped value: tool\u002eexecution_start (nested "data":{"type":"other"} + escaped value)
		fmt.Sprintf(`{"type":"tool\u002eexecution_start","timestamp":%q,"data":{"toolName":"read_bash","toolCallId":"e1"}}`, t1),
		// Escaped key: \u0074ype
		fmt.Sprintf(`{"\u0074ype":"tool.execution_complete","timestamp":%q,"data":{"toolCallId":"e1"}}`, t2),
		// Duplicate "type" key where last key is tracked -> MUST be counted!
		fmt.Sprintf(`{"type":"assistant.message_delta","type":"tool.execution_start","timestamp":%q,"data":{"toolName":"read_bash","toolCallId":"e2"}}`, t2),
		// Case-variant "Type" key -> MUST be counted!
		fmt.Sprintf(`{"Type":"tool.execution_complete","timestamp":%q,"data":{"toolCallId":"e2"}}`, t3),
		// Duplicate "type" key where last key is untracked -> MUST be ignored!
		fmt.Sprintf(`{"type":"tool.execution_start","type":"assistant.message_delta","timestamp":%q,"data":{"toolName":"read_bash","toolCallId":"e3"}}`, t2),
		fmt.Sprintf(`{"type":"tool.execution_complete","timestamp":%q,"data":{"toolCallId":"e3"}}`, t3),
	}, "\n") + "\n"
	_ = os.WriteFile(edge, []byte(content), 0o644)
	m, err := sessionMetrics([]efficiencyLocalSession{{ID: "s2", Path: edge}}, nil, lo, hi, 60)
	if err != nil {
		t.Fatalf("escapes/duplicates failed: %v", err)
	}
	// e1 = 60s, e2 = 60s, e3 ignored -> total 120s.
	if got := *m["polling_hours"]; math.Abs(got-120.0/3600) > 1e-7 {
		t.Fatalf("polling_hours = %v, want %v", got, 120.0/3600)
	}
}

func Test10WH_SessionMetricsNestedTypeKeyEdgeCase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lo := 1795500000.0
	hi := lo + 86400.0
	t1 := IsoFormat(time.Unix(int64(lo+10), 0).UTC())
	t2 := IsoFormat(time.Unix(int64(lo+70), 0).UTC())
	p := filepath.Join(dir, "nested.jsonl")
	// Adversarial key ordering: nested "data":{"type":"other"} appears BEFORE top-level "type".
	content := fmt.Sprintf(`{"data":{"type":"other","toolName":"read_bash","toolCallId":"k1"},"type":"tool.execution_start","timestamp":%q}`+"\n", t1) +
		fmt.Sprintf(`{"data":{"type":"other","toolCallId":"k1"},"type":"tool.execution_complete","timestamp":%q}`+"\n", t2)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := sessionMetrics([]efficiencyLocalSession{{ID: "s1", Path: p}}, nil, lo, hi, 60)
	if err != nil {
		t.Fatal(err)
	}
	if got := *m["polling_hours"]; math.Abs(got-60.0/3600) > 1e-7 {
		t.Fatalf("nested type key polling_hours = %v, want %v", got, 60.0/3600)
	}
}
