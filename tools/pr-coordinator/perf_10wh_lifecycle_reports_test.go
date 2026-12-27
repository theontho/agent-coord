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
	"strconv"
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

func Benchmark10WH_ParseISO_And_lcInstant(b *testing.B) {
	samples := []string{
		"2026-11-24T12:34:56Z",
		"2026-11-24 12:34",
		"2026-11-24 12:34:56",
		"2026-11-24T12:34:56+00:00",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink int
	for b.Loop() {
		for _, s := range samples {
			n, ok := lcInstant(s)
			if !ok {
				b.Fatalf("failed to parse %q", s)
			}
			sink += n
		}
	}
	_ = sink
}

func Benchmark10WH_LifecycleModelBuild(b *testing.B) {
	_, _, cleanup := benchSetupProject(b)
	defer cleanup()

	now, prs, prNums, runsMap, history, _ := makeSyntheticLifecycleWorkload(200, 20000, 2000)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for i, n := range prNums {
			s := lifecycleModelBuild(n, prs[i], runsMap[n], map[int][]ghJob{}, nil, nil, nil, history, nil, nil, now)
			if s == nil {
				b.Fatal("nil series")
			}
		}
	}
}

func Benchmark10WH_LifecycleFlowOverview(b *testing.B) {
	_, _, cleanup := benchSetupProject(b)
	defer cleanup()

	now, prs, prNums, runsMap, history, cache := makeSyntheticLifecycleWorkload(200, 20000, 2000)
	series := make([]*lcSeries, len(prNums))
	for i, n := range prNums {
		series[i] = lifecycleModelBuild(n, prs[i], runsMap[n], map[int][]ghJob{}, nil, nil, nil, history, nil, nil, now)
	}
	snap := &lcSnapshot{Generated: now, PRs: series}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		flow := lifecycleFlowOverview(snap, cache, history)
		if len(flow.Rows) != len(prNums) {
			b.Fatalf("rows = %d, want %d", len(flow.Rows), len(prNums))
		}
	}
}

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

func Benchmark10WH_LifecyclePageSnapshot(b *testing.B) {
	_, _, cleanup := benchSetupProject(b)
	defer cleanup()
	// ~18-20 MB lifecycle-cache.json + 50 PRs + 10k logs
	snapPath, cachePath, histPath := setupLifecyclePageFiles(b, 50, 10000, 1600)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out := lifecyclePageSnapshot(snapPath, cachePath, histPath)
		if out == "null" || !strings.Contains(out, `"flow"`) {
			b.Fatalf("unexpected snapshot output len=%d", len(out))
		}
	}
}

func Benchmark10WH_LifecyclePageRenderConcurrent(b *testing.B) {
	_, _, cleanup := benchSetupProject(b)
	defer cleanup()
	snapPath, _, _ := setupLifecyclePageFiles(b, 50, 5000, 800)

	b.ReportAllocs()
	b.ResetTimer()
	var iter int64
	for b.Loop() {
		iter++
		// Advance mtime on each iteration to force cold render across 10 concurrent clients.
		ts := time.Unix(1795500000+iter, 0)
		_ = os.Chtimes(snapPath, ts, ts)
		sv := lifecyclePageFileVersion("lifecycle.json")
		cv := lifecyclePageFileVersion("lifecycle-cache.json")
		hv := lifecyclePageFileVersion("lifecycle-coord-history.json")

		var wg sync.WaitGroup
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				page := lifecyclePageRenderPage(sv, cv, hv)
				if !strings.Contains(page, `"flow"`) {
					b.Errorf("missing flow in rendered page")
				}
			}()
		}
		wg.Wait()
	}
}

func Benchmark10WH_LifecycleTimelines(b *testing.B) {
	b.Run("AllFresh200PRs", func(b *testing.B) {
		_, _, cleanup := benchSetupProject(b)
		defer cleanup()
		now, _, prNums, _, _, cache := makeSyntheticLifecycleWorkload(200, 100, 10)
		if err := lifecycleWrite("lifecycle-cache.json", cache); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			lc := &lifecycleCache{now: now, data: cache, used: map[string]bool{}}
			res := lc.Timelines(prNums)
			if len(res) != len(prNums) {
				b.Fatalf("got %d, want %d", len(res), len(prNums))
			}
		}
	})

	b.Run("Stale36PRsSlowNet", func(b *testing.B) {
		_, _, cleanup := benchSetupProject(b)
		defer cleanup()
		now, prs, prNums, _, _, _ := makeSyntheticLifecycleWorkload(36, 10, 1)

		runner := NewFakeRunner()
		runner.Handle("gh", func(inv *Invocation) int {
			time.Sleep(15 * time.Millisecond)
			repo := map[string]any{}
			for i, n := range prNums {
				key := fmt.Sprintf("p%d:", n)
				if strings.Contains(strings.Join(inv.Args, " "), key) {
					p := prs[i]
					repo[fmt.Sprintf("p%d", n)] = map[string]any{
						"createdAt":     p.CreatedAt,
						"mergedAt":      p.MergedAt,
						"closedAt":      p.ClosedAt,
						"state":         p.State,
						"isDraft":       false,
						"headRefName":   p.HeadRefName,
						"headRefOid":    p.HeadRefOid,
						"title":         p.Title,
						"timelineItems": map[string]any{"nodes": p.Events, "pageInfo": map[string]any{"hasNextPage": false}},
					}
				}
			}
			raw, _ := json.Marshal(map[string]any{"data": map[string]any{"repository": repo}})
			inv.Printf("%s\n", raw)
			return 0
		})
		oldApp := app
		a := *app
		a.Runner = runner
		app = &a
		defer func() { app = oldApp }()

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			lc := &lifecycleCache{now: now, data: map[string]*lcRecord{}, used: map[string]bool{}}
			res := lc.Timelines(prNums)
			if len(res) != len(prNums) || len(lc.errors) != 0 {
				b.Fatalf("len=%d errors=%v", len(res), lc.errors)
			}
		}
	})
}

func runRealGit(tb testing.TB, dir string, args ...string) string {
	tb.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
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

	if err := os.MkdirAll(checkout, 0o755); err != nil {
		tb.Fatal(err)
	}
	runRealGit(tb, checkout, "init", "-q", "-b", "trunk")
	runRealGit(tb, checkout, "remote", "add", "origin", bare)

	// Seed 20 shared files in base commit.
	for i := range 20 {
		p := filepath.Join(checkout, fmt.Sprintf("mod_%02d.go", i))
		content := fmt.Sprintf("package mod\n\nvar V%02d = \"base\"\n", i)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	runRealGit(tb, checkout, "add", ".")
	runRealGit(tb, checkout, "commit", "-qm", "base")
	runRealGit(tb, checkout, "push", "-q", "origin", "trunk:refs/heads/trunk")
	runRealGit(tb, checkout, "fetch", "-q", "origin", "trunk:refs/remotes/origin/trunk")

	// Create numPRs PRs as refs/pull/<n>/head on the bare remote.
	// Groups of 4 PRs touch overlapping files (some cleanly, some conflicting).
	var triageLines []string
	baseOID := runRealGit(tb, checkout, "rev-parse", "trunk")
	for i := range numPRs {
		n := 100 + i
		group := i / 4
		fileIdx := group % 20
		runRealGit(tb, checkout, "checkout", "-q", "-B", fmt.Sprintf("tmp-%d", n), baseOID)
		target := filepath.Join(checkout, fmt.Sprintf("mod_%02d.go", fileIdx))
		if i%4 < 2 {
			// Conflicting edit on the same line.
			content := fmt.Sprintf("package mod\n\nvar V%02d = \"pr-%d\"\n", fileIdx, n)
			if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
				tb.Fatal(err)
			}
		} else {
			// Also edit a unique file plus touch the group file cleanly or conflict.
			uniq := filepath.Join(checkout, fmt.Sprintf("uniq_%d.go", n))
			if err := os.WriteFile(uniq, []byte(fmt.Sprintf("package mod\nvar U%d = %d\n", n, n)), 0o644); err != nil {
				tb.Fatal(err)
			}
			if i%4 == 2 {
				content := fmt.Sprintf("package mod\n\nvar V%02d = \"pr-%d-alt\"\n", fileIdx, n)
				if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
					tb.Fatal(err)
				}
			}
		}
		runRealGit(tb, checkout, "add", ".")
		runRealGit(tb, checkout, "commit", "-qm", fmt.Sprintf("PR %d", n))
		runRealGit(tb, checkout, "push", "-q", "origin", fmt.Sprintf("HEAD:refs/pull/%d/head", n))
		triageLines = append(triageLines, fmt.Sprintf(`{"n":%d,"title":"PR %d","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`, n, n))
	}
	if includeMissingPR > 0 {
		triageLines = append(triageLines, fmt.Sprintf(`{"n":%d,"title":"Deleted PR %d","draft":false,"queue":null,"merge":"UNKNOWN","labels":[]}`, includeMissingPR, includeMissingPR))
	}
	runRealGit(tb, checkout, "checkout", "-q", "trunk")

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

func Benchmark10WH_GraphCollect(b *testing.B) {
	_, _, cleanup := setupRealGitGraphRepo(b, 40, 0)
	defer cleanup()

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := graphCollect(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func Benchmark10WH_WtClean(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("symlink benchmark requires Unix")
	}
	root, _, cleanup := benchSetupProject(b)
	defer cleanup()

	const numWT = 30
	const dirsPerWT = 20
	const filesPerDir = 100 // 30 * 20 * 100 = 60,000 files
	wts := make([]string, numWT)
	for i := range numWT {
		wt := filepath.Join(root, fmt.Sprintf("wt-%02d", i))
		wts[i] = wt
		for d := range dirsPerWT {
			sub := filepath.Join(wt, fmt.Sprintf("pkg_%02d", d))
			if err := os.MkdirAll(sub, 0o755); err != nil {
				b.Fatal(err)
			}
			for f := range filesPerDir {
				if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f_%03d.go", f)), nil, 0o644); err != nil {
					b.Fatal(err)
				}
			}
		}
		// Add ignored heavy dirs that must be skipped.
		for _, ign := range []string{".git", "node_modules", "out"} {
			if err := os.MkdirAll(filepath.Join(wt, ign), 0o755); err != nil {
				b.Fatal(err)
			}
		}
	}
	// Put an inbound symlink from wt-29 -> wt-05.
	target := filepath.Join(wts[5], "pkg_00", "f_000.go")
	if err := os.Symlink(target, filepath.Join(wts[29], "pkg_01", "shared_link")); err != nil {
		b.Fatal(err)
	}

	porcelainParts := make([]string, 0, numWT+1)
	porcelainParts = append(porcelainParts, "worktree "+P.Checkout)
	for _, wt := range wts {
		porcelainParts = append(porcelainParts, "worktree "+wt)
	}
	porcelain := strings.Join(porcelainParts, "\x00\x00") + "\x00\x00"

	runner := NewFakeRunner()
	runner.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("worktree") && inv.Has("list"):
			inv.Printf("%s", porcelain)
		case inv.Has("rev-parse"):
			inv.Printf("deadbeef\n")
		case inv.Has("for-each-ref"):
			inv.Printf("refs/remotes/origin/trunk\n")
		}
		return 0
	})
	oldApp := app
	a := *app
	a.Runner = runner
	var sink bytes.Buffer
	a.Stdout = &sink
	app = &a
	defer func() { app = oldApp }()

	targets := wts[:10]
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sink.Reset()
		if err := wtClean(ctx, targets, "", false); err != nil {
			b.Fatal(err)
		}
		if !strings.Contains(sink.String(), "depends on it") {
			b.Fatalf("expected inbound link skip for wt-05 in:\n%s", sink.String())
		}
	}
}

func Benchmark10WH_JUnitMarshal(b *testing.B) {
	const numReports = 10
	const casesPerReport = 20000 // 200,000 junitCase total
	snap := reportsSnapshot{
		From:    "2026-11-17T00:00:00Z",
		To:      "2026-11-24T00:00:00Z",
		Sources: []reportSource{{Source: hostedSource, Reports: numReports}},
		Reports: make([]junitReport, numReports),
	}
	for r := range numReports {
		tests := make([]junitCase, casesPerReport)
		for i := range casesPerReport {
			outcome := "pass"
			fp := ""
			if i%50 == 0 {
				outcome = "fail"
				fp = "a1b2c3d4e5f60708"
			}
			tests[i] = junitCase{
				File:        fmt.Sprintf("tests/area_%02d/test_mod_%02d.py", i%20, i%50),
				Name:        fmt.Sprintf("TestSuite::test_case_%05d[param-%d]", i, i%7),
				Outcome:     outcome,
				Seconds:     float64(i%1000) / 1000.0,
				Infra:       i%500 == 0,
				Fingerprint: fp,
			}
		}
		snap.Reports[r] = junitReport{
			ID:          fmt.Sprintf("artifact:%d", 1000+r),
			Run:         fmt.Sprintf("%d", 50000+r),
			Source:      hostedSource,
			Stage:       "ready",
			Lane:        "ubuntu-x64",
			SHA:         fmt.Sprintf("%040x", r+1),
			ObservedSHA: fmt.Sprintf("%040x", r+1),
			PR:          100 + r,
			At:          "2026-11-24T12:00:00Z",
			Tests:       tests,
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		raw, err := state.Marshal(snap)
		if err != nil || len(raw) == 0 {
			b.Fatalf("marshal failed: err=%v len=%d", err, len(raw))
		}
	}
}

func Benchmark10WH_EvidenceClassifyFail(b *testing.B) {
	_, _, cleanup := benchSetupProject(b)
	defer cleanup()

	// Setup 20 areas and 1,000 tracked test files via fake git.
	var trackedLines []string
	for a := range 20 {
		for f := range 50 {
			trackedLines = append(trackedLines, fmt.Sprintf("tests/area_%02d/test_file_%02d.py", a, f))
		}
	}
	trackedOut := strings.Join(trackedLines, "\n") + "\n"
	runner := NewFakeRunner()
	runner.Handle("git", func(inv *Invocation) int {
		if inv.Has("ls-files") {
			inv.Printf("%s", trackedOut)
			return 0
		}
		return 0
	})
	oldApp := app
	a := *app
	a.Runner = runner
	app = &a
	defer func() { app = oldApp }()

	tp, err := newTestsPolicy(P)
	if err != nil {
		b.Fatal(err)
	}

	// Build 400 reports with 50 flaky tests (200 fail + 200 pass per test across same/different SHAs).
	const numReports = 400
	const numTests = 50
	type repData struct {
		meta  junitReportMeta
		cases []junitCase
	}
	reps := make([]repData, numReports)
	for r := range numReports {
		sha := fmt.Sprintf("sha-%02d", r%10)
		pr := 200 + (r % 15)
		at := IsoFormat(time.Unix(int64(1795500000+r*60), 0).UTC())
		cases := make([]junitCase, numTests)
		for ti := range numTests {
			outcome := "pass"
			fp := ""
			if (r+ti)%2 == 0 {
				outcome = "fail"
				fp = fmt.Sprintf("fp-%d", ti%5)
			}
			cases[ti] = junitCase{
				File:        fmt.Sprintf("tests/area_%02d/test_file_%02d.py", ti%20, ti%50),
				Name:        fmt.Sprintf("test_flaky_%02d", ti),
				Outcome:     outcome,
				Seconds:     0.25,
				Fingerprint: fp,
			}
		}
		reps[r] = repData{
			meta: junitReportMeta{
				ID:     fmt.Sprintf("artifact:%05d", r),
				Run:    fmt.Sprintf("%d", 1000+r),
				Source: hostedSource,
				Stage:  "ready",
				Lane:   "ubuntu",
				SHA:    sha,
				PR:     pr,
				At:     at,
			},
			cases: cases,
		}
	}

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ea := newEvidenceAccumulator(nil)
		for i := range reps {
			ea.addReport(reps[i].meta, reps[i].cases)
		}
		ev, err := ea.finish(ctx, tp, "2026-11-17T00:00:00Z", "2026-11-24T00:00:00Z", nil)
		if err != nil {
			b.Fatal(err)
		}
		if len(ev.Tests) != numTests {
			b.Fatalf("tests=%d, want %d", len(ev.Tests), numTests)
		}
	}
}

func Benchmark10WH_RetryRecordOf(b *testing.B) {
	dir := b.TempDir()
	const numLogs = 20
	body := strings.Repeat("INFO pytest failure stack trace line with details 0123456789abcdef\n", 4000) // ~260 KB each
	records := make([]RetryRecord, numLogs)
	for i := range numLogs {
		p := filepath.Join(dir, fmt.Sprintf("retry-cert-%02d.log", i))
		content := fmt.Sprintf("2026-11-24T10:00:00+00:00 cert {\"pr\":%d,\"target\":\"linux\"}\nInput fingerprint: abc\nexit-1: %s", 500+i, body)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
		records[i] = RetryRecord{"exit-1": {p}}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for i, rec := range records {
			cmd, pr := retryRecordOf(rec)
			if cmd != "cert" || pr != 500+i {
				b.Fatalf("got (%q, %d), want (cert, %d)", cmd, pr, 500+i)
			}
		}
	}
}

func Benchmark10WH_SessionMetrics(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	lo := 1795500000.0
	hi := lo + 86400.0

	var sb strings.Builder
	// ~15 MB JSONL: mostly noisy assistant.message_delta lines plus real polling & supervisor idle events.
	padding := strings.Repeat("x", 900)
	for i := range 15000 {
		ts := IsoFormat(time.Unix(int64(lo)+int64(i*4), 0).UTC())
		switch i % 100 {
		case 10:
			fmt.Fprintf(&sb, `{"type":"tool.execution_start","timestamp":%q,"data":{"toolName":"bash","toolCallId":"c%d","arguments":{"command":"sleep 30"}}}`+"\n", ts, i)
		case 11:
			fmt.Fprintf(&sb, `{"type":"tool.execution_complete","timestamp":%q,"data":{"toolCallId":"c%d"}}`+"\n", ts, i-1)
		case 50:
			fmt.Fprintf(&sb, `{"type":"assistant.message","timestamp":%q,"data":{"toolRequests":[]}}`+"\n", ts)
		case 55:
			fmt.Fprintf(&sb, `{"type":"user.message","timestamp":%q,"data":{"source":"user"}}`+"\n", ts)
		case 56:
			fmt.Fprintf(&sb, `{"type":"assistant.turn_start","timestamp":%q,"data":{}}`+"\n", ts)
		default:
			fmt.Fprintf(&sb, `{"type":"assistant.message_delta","timestamp":%q,"data":{"deltaContent":%q}}`+"\n", ts, padding)
		}
	}
	// Truncated final line without newline (concurrent writer in progress).
	sb.WriteString(`{"type":"assistant.message_delta","timestamp":"2026-11-24T`)
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		b.Fatal(err)
	}

	sessions := []efficiencyLocalSession{{ID: "sup-1", Path: path}}
	supervisors := map[string]bool{"sup-1": true}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		m, err := sessionMetrics(sessions, supervisors, lo, hi, 10)
		if err != nil {
			b.Fatal(err)
		}
		if m["polling_hours"] == nil || *m["polling_hours"] <= 0 {
			b.Fatalf("expected positive polling_hours, got %+v", m)
		}
	}
}

func Benchmark10WH_CertificationEvidence(b *testing.B) {
	dir := b.TempDir()
	lo := 1795500000.0
	hi := lo + 86400.0
	tStart := IsoFormat(time.Unix(int64(lo+100), 0).UTC())
	tEnd := IsoFormat(time.Unix(int64(lo+400), 0).UTC())

	// 4 files × ~2.5 MB = ~10 MB total cert logs.
	noise := strings.Repeat("PASSED tests/unit/test_component.py::test_feature_behavior_001 [ 42%]\n", 36000)
	for i := range 4 {
		p := filepath.Join(dir, fmt.Sprintf("cert-%d-linux-%09x.log", 300+i, 300+i))
		var sb strings.Builder
		fmt.Fprintf(&sb, "CERT START %s\n", tStart)
		sb.WriteString(noise)
		if i == 3 {
			sb.WriteString("No available certification host right now\n")
		}
		fmt.Fprintf(&sb, "CERT END %s\n", tEnd)
		if i == 3 {
			sb.WriteString("EXIT 1\n")
		} else {
			sb.WriteString("EXIT 0\n")
		}
		if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
			b.Fatal(err)
		}
		mt := time.Unix(int64(lo+500), 0)
		_ = os.Chtimes(p, mt, mt)
	}

	markers := []string{"No available certification host"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		byPR, metrics, _, err := certificationEvidence(dir, lo, hi, markers)
		if err != nil {
			b.Fatal(err)
		}
		if len(byPR) != 3 || *metrics["cert_busy_refusals"] != 1 || *metrics["cert_attempts"] != 4 {
			b.Fatalf("unexpected results: byPR=%d metrics=%+v", len(byPR), metrics)
		}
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
	// 12 real PRs + 1 missing/deleted PR (#9999) in the same batch!
	_, data, cleanup := setupRealGitGraphRepo(t, 12, 9999)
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
	// All 13 nodes present (12 real + 1 deleted).
	if len(g.Nodes) != 13 {
		t.Fatalf("nodes = %d, want 13", len(g.Nodes))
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

func Test10WH_SessionMetricsAndCertEvidenceBadConditions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lo := 1795500000.0
	hi := lo + 86400.0

	// 1. Invalid UTF-8 in sessionMetrics must return an error.
	badUTF8 := filepath.Join(dir, "bad_utf8.jsonl")
	_ = os.WriteFile(badUTF8, []byte("{\"type\":\"info\"}\n\xff\xfe\n"), 0o644)
	if _, err := sessionMetrics([]efficiencyLocalSession{{ID: "s1", Path: badUTF8}}, nil, lo, hi, 60); err == nil {
		t.Fatal("expected UTF-8 error in sessionMetrics")
	}

	// 2. Corrupt complete middle line must return an error.
	corruptMid := filepath.Join(dir, "corrupt.jsonl")
	_ = os.WriteFile(corruptMid, []byte("{\"type\":\"tool.execution_start\",\"timestamp\":\"2026-11-24T00:00:00Z\"}\nnot-json\n{\"type\":\"info\"}\n"), 0o644)
	if _, err := sessionMetrics([]efficiencyLocalSession{{ID: "s2", Path: corruptMid}}, nil, lo, hi, 60); err == nil {
		t.Fatal("expected error for corrupt middle JSONL line")
	}

	// 3. Very long (>128 KiB) JSONL line + CRLF + truncated final line must succeed.
	longPath := filepath.Join(dir, "long.jsonl")
	t1 := IsoFormat(time.Unix(int64(lo+10), 0).UTC())
	t2 := IsoFormat(time.Unix(int64(lo+130), 0).UTC())
	content := fmt.Sprintf(`{"type":"assistant.message_delta","timestamp":%q,"data":{"blob":%q}}`+"\r\n", t1, strings.Repeat("z", 200*1024)) +
		fmt.Sprintf(`{"type":"tool.execution_start","timestamp":%q,"data":{"toolName":"read_bash","toolCallId":"1"}}`+"\r", t1) +
		fmt.Sprintf(`{"type":"tool.execution_complete","timestamp":%q,"data":{"toolCallId":"1"}}`+"\n", t2) +
		`{"type":"tool.execution_start","timestamp":"truncated`
	_ = os.WriteFile(longPath, []byte(content), 0o644)
	m, err := sessionMetrics([]efficiencyLocalSession{{ID: "s3", Path: longPath}}, nil, lo, hi, 60)
	if err != nil {
		t.Fatalf("long/CRLF/truncated session failed: %v", err)
	}
	if got := *m["polling_hours"]; math.Abs(got-120.0/3600) > 1e-7 {
		t.Fatalf("polling_hours = %v, want %v", got, 120.0/3600)
	}

	// 4. certificationEvidence with invalid UTF-8 bytes and CRLF / bare CR universal newlines.
	certDir := filepath.Join(dir, "certs")
	_ = os.MkdirAll(certDir, 0o755)
	certFile := filepath.Join(certDir, "cert-42-linux-abcdef1.log")
	certText := "CERT START " + t1 + "\r\nbinary \xff\xfe noise\rNo available certification host\r\nCERT END " + t2 + "\r\nEXIT 1\n" +
		"CERT START " + t1 + "\nCERT END " + t2 + "\nEXIT 0\n"
	_ = os.WriteFile(certFile, []byte(certText), 0o644)
	_ = os.Chtimes(certFile, time.Unix(int64(lo+200), 0), time.Unix(int64(lo+200), 0))
	byPR, cm, legacy, err := certificationEvidence(certDir, lo, hi, []string{"No available certification host"})
	if err != nil {
		t.Fatalf("certificationEvidence failed: %v", err)
	}
	if len(byPR[42]) != 1 || *cm["cert_busy_refusals"] != 1 || *cm["cert_attempts"] != 2 || legacy != 0 {
		t.Fatalf("unexpected cert evidence: byPR=%+v cm=%+v legacy=%d", byPR, cm, legacy)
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

// Keep strconv referenced if needed by future tests.
var _ = strconv.Itoa
