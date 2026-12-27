package prcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func benchInProcessProject(tb testing.TB, extraCfg string) (*Project, string) {
	tb.Helper()
	root := tb.TempDir()
	data := filepath.Join(root, "data")
	checkout := filepath.Join(root, "checkout")
	if err := os.MkdirAll(filepath.Join(data, "locks"), 0o700); err != nil {
		tb.Fatal(err)
	}
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		tb.Fatal(err)
	}
	cfgPath := filepath.Join(root, "gadgets.toml")
	cfgText := DefaultConfig(checkout, root) + "\n" + extraCfg
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o644); err != nil {
		tb.Fatal(err)
	}
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: cfgPath, DataDir: data, ReadConfig: true})
	if err != nil {
		tb.Fatal(err)
	}
	if err := p.Prepare(); err != nil {
		tb.Fatal(err)
	}
	Patch(tb, &P, p)
	Patch(tb, &app, &App{
		Stdin:      strings.NewReader(""),
		Stdout:     io.Discard,
		Stderr:     io.Discard,
		Environ:    []string{},
		Runner:     NewFakeRunner(),
		Clock:      NewFakeClock(time.Unix(1_795_804_200, 0)),
		Executable: "pr-coord",
	})
	return p, root
}

// ---- 1. cert_policy.go + drafts.go benchmarks ----

func Benchmark10WHW2_CertPolicyStatuses(b *testing.B) {
	head := strings.Repeat("a", 40)
	contexts := []CertStatus{
		{"local-ci/generic", "success"},
		{"local-ci/linux-x64", "success"},
		{"local-ci/linux-arm64", "success"},
		{"local-ci/macos-arm64", "success"},
		{"local-ci/windows-x64", "success"},
		{"other/hosted", "success"},
	}

	for _, histRows := range []int{300, 900} {
		b.Run(fmt.Sprintf("rows=%d", histRows), func(b *testing.B) {
			benchInProcessProject(b, "[certification]\nstatus_prefix = \"local-ci/\"\n")

			// Build realistic paginated /statuses (30/page) and combined /status (1 page).
			var allRows []ghStatus
			for _, st := range contexts {
				allRows = append(allRows, ghStatus{Context: st.Context, State: st.State})
			}
			for len(allRows) < histRows {
				c := contexts[len(allRows)%len(contexts)]
				stateStr := "pending"
				if len(allRows)%3 == 0 {
					stateStr = "failure"
				}
				allRows = append(allRows, ghStatus{Context: c.Context, State: stateStr})
			}
			var legacyPages [][]ghStatus
			for chunk := range slices.Chunk(allRows, 30) {
				legacyPages = append(legacyPages, chunk)
			}
			legacyJSON := mustJSON(b, legacyPages)
			combinedLatest := make([]ghStatus, len(contexts))
			for i, st := range contexts {
				combinedLatest[i] = ghStatus{Context: st.Context, State: st.State}
			}
			combinedJSON := mustJSON(b, []struct {
				State    string     `json:"state"`
				Statuses []ghStatus `json:"statuses"`
			}{{State: "success", Statuses: combinedLatest}})

			var totalBytes int64
			var totalPages int64
			Patch(b, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
				ep := ""
				if len(args) > 1 {
					ep = args[1]
				}
				path, _, _ := strings.Cut(ep, "?")
				if strings.HasSuffix(path, "/status") {
					atomic.AddInt64(&totalBytes, int64(len(combinedJSON)))
					atomic.AddInt64(&totalPages, 1)
					return &Proc{Stdout: combinedJSON}, nil
				}
				if strings.HasSuffix(path, "/statuses") {
					atomic.AddInt64(&totalBytes, int64(len(legacyJSON)))
					atomic.AddInt64(&totalPages, int64(len(legacyPages)))
					return &Proc{Stdout: legacyJSON}, nil
				}
				b.Fatalf("unexpected gh args: %v", args)
				return nil, nil
			})

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := certPolicyStatuses(context.Background(), head)
				if err != nil {
					b.Fatal(err)
				}
				if len(got) != 5 || got.Get("local-ci/generic") != "success" {
					b.Fatalf("unexpected statuses: %v", got)
				}
			}
			b.ReportMetric(float64(totalBytes)/float64(b.N), "json-bytes/op")
			b.ReportMetric(float64(totalPages)/float64(b.N), "pages/op")
		})
	}
}

func Benchmark10WHW2_CertPolicyReviewState(b *testing.B) {
	head := strings.Repeat("a", 40)
	benchInProcessProject(b, "")
	row := landingOpenPR(head)
	// Build 180 reviews: 179 Bot reviews on current head (non-matching) + 1 matching Bot review at end.
	allReviews := make([]prReview, 180)
	for i := range 179 {
		allReviews[i] = prReview{
			CommitID: head,
			State:    "COMMENTED",
			User: &struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			}{Login: fmt.Sprintf("other-bot-%d[bot]", i), Type: "Bot"},
		}
	}
	allReviews[179] = prReview{
		CommitID: head,
		State:    "COMMENTED",
		User: &struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}{Login: "copilot-pull-request-reviewer[bot]", Type: "Bot"},
	}
	var pages30 [][]prReview
	for chunk := range slices.Chunk(allReviews, 30) {
		pages30 = append(pages30, chunk)
	}
	var pages100 [][]prReview
	for chunk := range slices.Chunk(allReviews, 100) {
		pages100 = append(pages100, chunk)
	}
	json30 := mustJSON(b, pages30)
	json100 := mustJSON(b, pages100)

	var totalPages int64
	Patch(b, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
		line := strings.Join(args, " ")
		if strings.Contains(line, "per_page=100") {
			atomic.AddInt64(&totalPages, int64(len(pages100)))
			return &Proc{Stdout: json100}, nil
		}
		atomic.AddInt64(&totalPages, int64(len(pages30)))
		return &Proc{Stdout: json30}, nil
	})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		st, err := certPolicyReviewState(context.Background(), 7, head, &row)
		if err != nil || st != ReviewStateSettled {
			b.Fatalf("state=%v err=%v", st, err)
		}
	}
	b.ReportMetric(float64(totalPages)/float64(b.N), "pages/op")
}

func Benchmark10WHW2_DraftsWatchAndAdmit(b *testing.B) {
	head := strings.Repeat("d", 40)
	base := strings.Repeat("e", 40)
	extra := `
[certification]
ready_router = ["echo"]
[drafts]
poll_seconds = 0.01
idle_seconds = 60
review_start_seconds = 60
`
	p, _ := benchInProcessProject(b, extra)
	// Write completed cert plan for (7, head, base).
	planPath := certPolicyPlannedPath(7, head, base)
	if err := os.MkdirAll(filepath.Dir(planPath), 0o700); err != nil {
		b.Fatal(err)
	}
	if err := state.WriteJSON(planPath, map[string]any{"outcome": "complete"}); err != nil {
		b.Fatal(err)
	}
	// Pre-populate draft marker with already-requested route attempt so watch ticks don't spawn cert-pr.
	if err := state.WriteJSON(certPolicyReviewMarker(7), draftMarker{
		Head:         head,
		RouteAttempt: &routeAttempt{Base: base, PID: 0, Requests: 2},
	}); err != nil {
		b.Fatal(err)
	}

	var ghCalls int64
	runner := app.Runner.(*FakeRunner)
	runner.Handle("capacity-gate", Reply("", 0))
	runner.Handle("gh", func(inv *Invocation) int {
		atomic.AddInt64(&ghCalls, 1)
		args := inv.Args[1:]
		switch {
		case inv.Prefix("api", "graphql"):
			q := args[len(args)-1]
			prMap := map[string]any{
				"id":                "PR_7",
				"state":             "OPEN",
				"isDraft":           true,
				"author":            map[string]any{"__typename": "User", "login": "owner"},
				"isCrossRepository": false,
				"baseRefName":       "trunk",
				"headRefName":       "feature",
				"headRefOid":        head,
				"mergeable":         "MERGEABLE",
				"mergeStateStatus":  "CLEAN",
				"reviewDecision":    "",
				"labels":            map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}},
				"reviewRequests":    map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}},
				"reviewThreads":     map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}},
			}
			if strings.Contains(q, "baseRefOid") {
				prMap["baseRefOid"] = base
			}
			inv.Printf(`{"data":{"repository":{"pullRequest":%s}}}`+"\n", mustJSON(b, prMap))
		case inv.Prefix("pr", "view"):
			inv.Printf(`{"baseRefOid":%q,"headRefOid":%q}`+"\n", base, head)
		case inv.Prefix("pr", "ready"):
			return 0
		case len(args) > 1 && strings.Contains(args[1], "/reviews"):
			inv.Printf(`[[{"commit_id":%q,"state":"COMMENTED","user":{"login":"copilot-pull-request-reviewer[bot]","type":"Bot"}}]]`+"\n", head)
		case len(args) > 1 && (strings.HasSuffix(strings.Split(args[1], "?")[0], "/status")):
			inv.Printf(`[{"state":"success","statuses":[{"context":"local-ci/generic","state":"success"}]}]` + "\n")
		case len(args) > 1 && strings.Contains(args[1], "/statuses"):
			inv.Printf(`[[{"context":"local-ci/generic","state":"success"}]]` + "\n")
		default:
			b.Errorf("unexpected gh args: %v", args)
			return 1
		}
		return 0
	})
	_ = p

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		gotHead, err := draftsWatch(context.Background(), 7, true)
		if err != nil || gotHead != head {
			b.Fatalf("watch: head=%q err=%v", gotHead, err)
		}
		reason, err := draftsAdmitLocked(context.Background(), 7, head, "feature", trainAlways, []string{"capacity-gate"})
		if err != nil || reason != "" {
			b.Fatalf("admit: reason=%q err=%v", reason, err)
		}
	}
	b.ReportMetric(float64(ghCalls)/float64(b.N), "gh-calls/op")
}

// ---- 2. landing.go (landingStackEnqueue) benchmark ----

var benchAliasPullRe = regexp.MustCompile(`(p\d+):pullRequest\(number:(\d+)\)`)

func Benchmark10WHW2_LandingStackEnqueue_Depth20(b *testing.B) {
	benchInProcessProject(b, "")
	P.Owner = "octocat"
	const depth = 20
	boundaryPR := 100 + depth
	head := strings.Repeat("b", 40)

	type restPR struct {
		Number   int     `json:"number"`
		State    string  `json:"state"`
		Draft    bool    `json:"draft"`
		MergedAt *string `json:"merged_at"`
		Head     struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
	}
	restPRs := make([]restPR, depth)
	for i := range depth {
		n := 101 + i
		rp := restPR{Number: n}
		rp.Head.Ref = fmt.Sprintf("stack-%d", n)
		rp.Head.SHA = fmt.Sprintf("%040x", n)
		if i < depth-1 {
			rp.State = "closed"
			rp.MergedAt = ptr("2026-11-27T18:00:00Z")
		} else {
			rp.State = "open"
			rp.Head.SHA = head
		}
		restPRs[i] = rp
	}
	restStack := map[string]any{
		"number":        42,
		"base":          map[string]string{"ref": "trunk"},
		"open":          true,
		"pull_requests": restPRs,
	}
	stackListJSON := mustJSON(b, []any{restStack})
	stackDetailJSON := mustJSON(b, restStack)
	stack, err := stackParse(json.RawMessage(stackDetailJSON), 42, boundaryPR)
	if err != nil {
		b.Fatal(err)
	}
	boundaryInfo := PullRequest{
		ID:               strconv.Itoa(boundaryPR),
		State:            "OPEN",
		Author:           ghActor{Login: "octocat"},
		BaseRefName:      "stack-119",
		HeadRefName:      fmt.Sprintf("stack-%d", boundaryPR),
		HeadRefOid:       head,
		Mergeable:        "MERGEABLE",
		MergeStateStatus: "CLEAN",
	}
	landingAdmit(b, boundaryPR, boundaryInfo)
	pendingJSON := mustJSON(b, map[string]any{
		"status": "pending",
		"details": map[string]any{
			"uuid":              "11111111-2222-3333-4444-555555555555",
			"merge_action":      "merge_queue",
			"expected_head_sha": head,
		},
	})
	enqueuedJSON := mustJSON(b, map[string]any{
		"status": "enqueued",
		"details": map[string]any{
			"uuid":              "11111111-2222-3333-4444-555555555555",
			"merge_action":      "merge_queue",
			"expected_head_sha": head,
		},
	})

	var mergedDone atomic.Bool
	var graphqlCalls int64

	ghMock := func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
		if len(args) > 1 && args[0] == "api" && args[1] == "graphql" {
			atomic.AddInt64(&graphqlCalls, 1)
			q := args[3]
			if strings.Contains(q, "mergeQueue(branch:") {
				return &Proc{Stdout: `{"data":{"repository":{"mergeQueue":{"id":"q1"}}}}`}, nil
			}
			prRow := func(n int) PullRequest {
				if n < boundaryPR {
					return PullRequest{ID: strconv.Itoa(n), State: "MERGED"}
				}
				row := boundaryInfo
				if mergedDone.Load() {
					row.MergeQueueEntry = &QueueEntry{Position: 1}
				}
				return row
			}
			if aliases := benchAliasPullRe.FindAllStringSubmatch(q, -1); len(aliases) > 0 {
				repo := make(map[string]PullRequest, len(aliases))
				for _, m := range aliases {
					n, _ := strconv.Atoi(m[2])
					repo[m[1]] = prRow(n)
				}
				return &Proc{Stdout: mustJSON(b, map[string]any{"data": map[string]any{"repository": repo}})}, nil
			}
			if m := stackPullRe.FindStringSubmatch(q); m != nil {
				n, _ := strconv.Atoi(m[1])
				return &Proc{Stdout: landingPullResponse(b, prRow(n))}, nil
			}
			b.Fatalf("unexpected graphql query: %s", q)
		}
		last := args[len(args)-1]
		switch {
		case strings.Contains(last, "/stacks?pull_request="):
			return &Proc{Stdout: "HTTP/2 200 OK\r\n\r\n" + stackListJSON}, nil
		case strings.HasSuffix(last, "/stacks/42"):
			return &Proc{Stdout: "HTTP/2 200 OK\r\n\r\n" + stackDetailJSON}, nil
		case strings.Contains(last, "/merge-async/"):
			mergedDone.Store(true)
			return &Proc{Stdout: "HTTP/2 200 OK\r\n\r\n" + enqueuedJSON}, nil
		case strings.HasSuffix(last, "/merge-async"):
			return &Proc{Stdout: "HTTP/2 202 Accepted\r\nRetry-After: 0\r\n\r\n" + pendingJSON}, nil
		default:
			b.Fatalf("unexpected gh args: %v", args)
		}
		return nil, nil
	}
	Patch(b, &landingGh, ghMock)
	Patch(b, &stackGh, ghMock)
	Patch(b, &stackSleep, noSleep)
	Patch(b, &stackTime, func() float64 { return 1_795_804_200 })
	Patch(b, &stackMonotonic, func() float64 { return 0 })

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		mergedDone.Store(false)
		logs, _ := filepath.Glob(filepath.Join(P.Data, "logs", "stack-merge-*.json"))
		for _, p := range logs {
			_ = os.Remove(p)
		}
		b.StartTimer()

		res, _, _, err := landingStackEnqueue(context.Background(), boundaryPR, head, stack, &boundaryInfo, trainAlways)
		if err != nil || res != EnqueueQueued {
			b.Fatalf("res=%v err=%v", res, err)
		}
	}
	b.ReportMetric(float64(graphqlCalls)/float64(b.N), "gql-calls/op")
}

// ---- 4. coord.go (coordFetch) benchmark ----

func Benchmark10WHW2_CoordFetch_100Missing(b *testing.B) {
	benchInProcessProject(b, "")
	prs := make([]state.PR, 100)
	for i := range 100 {
		prs[i] = state.PR{Number: 101 + i, Title: fmt.Sprintf("PR %d", 101+i), Stage: "review"}
	}
	if err := state.Save(statePath(), &state.State{PRs: prs}); err != nil {
		b.Fatal(err)
	}

	var ghCalls int64
	runner := app.Runner.(*FakeRunner)
	runner.Handle("gh", func(inv *Invocation) int {
		atomic.AddInt64(&ghCalls, 1)
		args := inv.Args[1:]
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf("[]\n")
		case inv.Prefix("api", "graphql"):
			q := args[len(args)-1]
			aliases := benchAliasPullRe.FindAllStringSubmatch(q, -1)
			repo := make(map[string]map[string]string, len(aliases))
			for _, m := range aliases {
				n, _ := strconv.Atoi(m[2])
				st := "MERGED"
				if n%2 == 0 {
					st = "CLOSED"
				}
				repo[m[1]] = map[string]string{"state": st}
			}
			inv.Printf("%s\n", mustJSON(b, map[string]any{"data": map[string]any{"repository": repo}}))
		case inv.Prefix("pr", "view"):
			n, _ := strconv.Atoi(args[2])
			if n%2 == 0 {
				inv.Printf("CLOSED\n")
			} else {
				inv.Printf("MERGED\n")
			}
		default:
			b.Errorf("unexpected gh args: %v", args)
			return 1
		}
		return 0
	})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		synced, err := coordFetch(context.Background())
		if err != nil {
			b.Fatal(err)
		}
		if len(synced.stages) != 100 {
			b.Fatalf("stages=%d, want 100", len(synced.stages))
		}
	}
	b.ReportMetric(float64(ghCalls)/float64(b.N), "gh-calls/op")
}

// ---- 5. agent_liveness.go (collectHostsAgents) benchmark ----

func Benchmark10WHW2_CollectHostsAgents_DroppedHosts(b *testing.B) {
	var hostCfg strings.Builder
	hosts := map[string]*state.Host{}
	var agents []state.Agent
	launched := 1.0
	for h := range 20 {
		name := fmt.Sprintf("host-%02d", h)
		fmt.Fprintf(&hostCfg, "[hosts.%s]\nssh = %q\n", name, name)
		hosts[name] = &state.Host{Reachable: true}
		for a := range 5 {
			agents = append(agents, state.Agent{
				Name:       fmt.Sprintf("agent-%02d-%d", h, a),
				Status:     "working",
				Machine:    name,
				LaunchHost: name,
				LaunchedAt: &launched,
			})
		}
	}
	benchInProcessProject(b, hostCfg.String())
	if err := state.Save(statePath(), &state.State{Agents: agents}); err != nil {
		b.Fatal(err)
	}

	var totalProbes, deadProbes int64
	Patch(b, &collectHostsTime, func() float64 { return 1000 })
	Patch(b, &collectHostsRun, func(cmd []string, _ float64) string {
		atomic.AddInt64(&totalProbes, 1)
		host := ""
		for _, tok := range cmd {
			if strings.HasPrefix(tok, "host-") {
				host = tok
				break
			}
		}
		// Hosts 00 and 01 simulate dropped SSH peers timing out (15ms scaled).
		if host == "host-00" || host == "host-01" {
			atomic.AddInt64(&deadProbes, 1)
			time.Sleep(15 * time.Millisecond)
			return ""
		}
		// Healthy hosts simulate 2ms SSH roundtrip.
		time.Sleep(2 * time.Millisecond)
		var out strings.Builder
		out.WriteString("PRCOORD-TMUX\n")
		for a := range 5 {
			fmt.Fprintf(&out, "agent-%s-%d bash\n", strings.TrimPrefix(host, "host-"), a)
		}
		return out.String()
	})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		probe := collectHostsAgents(hosts)
		if len(probe.names) != 18 {
			b.Fatalf("answered hosts=%d, want 18", len(probe.names))
		}
	}
	b.ReportMetric(float64(totalProbes)/float64(b.N), "probes/op")
	b.ReportMetric(float64(deadProbes)/float64(b.N), "dead-probes/op")
}

// ---- 6. dashboard_page.go & lifecycle_page.go benchmarks ----

func buildBenchDenseGraph(n int) Graph {
	g := Graph{At: "2026-01-02 10:00"}
	for i := range n {
		num := 100 + i
		node := GraphNode{
			N:     num,
			Title: fmt.Sprintf("Implement feature subsystem %d with thorough coverage", num),
		}
		if i < 4 {
			q := "QUEUED"
			node.Queue = &q
		}
		g.Nodes = append(g.Nodes, node)
	}
	for i := 4; i < n && i < 44; i++ {
		g.Waits = append(g.Waits, GraphWait{From: 100 + i, To: 100 + (i % 4)})
	}
	for i := range n {
		for d := 1; d <= 8 && i+d < n; d++ {
			g.Conflicts = append(g.Conflicts, GraphConflict{
				A:     100 + i,
				B:     100 + i + d,
				Files: []string{fmt.Sprintf("pkg/mod%d/core.go", i%12), fmt.Sprintf("pkg/mod%d/core_test.go", i%12), "go.sum", "docs/index.md"},
			})
		}
	}
	return g
}

func Benchmark10WHW2_DashboardGraphHTML_80Conflicting(b *testing.B) {
	benchInProcessProject(b, "")
	g := buildBenchDenseGraph(80)
	var totalBytes int64
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		html := dashboardGraphSvg(&g)
		totalBytes += int64(len(html))
	}
	b.ReportMetric(float64(totalBytes)/float64(b.N), "html-bytes/op")
}

func buildBenchLifecycleSnapshot(numPRs, segsPerPR int) *lcSnapshot {
	now := 1_795_804_200
	snap := &lcSnapshot{
		Generated: now,
		Summary: lcSummary{
			Merged: numPRs,
			Phases: []lcPhaseRow{
				{Phase: "dev", PRs: numPRs, Running: 36000, Median: 600, P90: 1200},
				{Phase: "review", PRs: numPRs, Waiting: 18000, Median: 300, P90: 900},
				{Phase: "hosted", PRs: numPRs, Running: 54000, Median: 900, P90: 1800},
				{Phase: "queue", PRs: numPRs, Waiting: 9000, Median: 150, P90: 400},
			},
			Waste: map[string]int{"cancelled_runs": 4, "reruns": 7},
		},
	}
	phases := []string{"dev", "review", "cert", "hosted", "queue"}
	lanes := []string{"Linux x64", "Linux ARM64", "macOS", "Windows"}
	for i := range numPRs {
		num := 200 + i
		start := now - 24*3600 + i*60
		merged := start + 7200
		segs := make([]lcSegment, 0, segsPerPR)
		jobs := make([]lcSegment, 0, 10)
		for j := range segsPerPR {
			s := start + j*180
			e := s + 150
			act := "running"
			if j%3 == 0 {
				act = "waiting"
			}
			segs = append(segs, lcSegment{
				Phase:    phases[j%len(phases)],
				Label:    fmt.Sprintf("Step %d", j),
				Start:    s,
				End:      &e,
				Activity: act,
				Status:   "passed",
				Lane:     lanes[j%len(lanes)],
				URL:      fmt.Sprintf("https://github.com/example/gadgets/pull/%d", num),
			})
		}
		for j := range 10 {
			s := start + j*300
			e := s + 240
			jobs = append(jobs, lcSegment{
				Phase:    "hosted",
				Label:    fmt.Sprintf("test-job-%d", j),
				Job:      fmt.Sprintf("job-%d", j),
				Start:    s,
				End:      &e,
				Activity: "running",
				Status:   "passed",
				Lane:     lanes[j%len(lanes)],
				URL:      fmt.Sprintf("https://github.com/example/gadgets/actions/runs/%d", 1000+j),
			})
		}
		snap.PRs = append(snap.PRs, &lcSeries{
			Number:      num,
			Title:       fmt.Sprintf("PR #%d lifecycle benchmark item", num),
			URL:         fmt.Sprintf("https://github.com/example/gadgets/pull/%d", num),
			State:       "merged",
			First:       start,
			Merged:      &merged,
			FirstSource: "PR opened",
			Segments:    segs,
			Jobs:        jobs,
			Waste:       []lcWaste{{Kind: "reruns", Label: "ci", At: start + 1000, Count: 2, URL: fmt.Sprintf("https://github.com/example/gadgets/pull/%d", num)}},
		})
	}
	return snap
}

func runNodeScript(tb testing.TB, js string) string {
	tb.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		tb.Skip("node not available")
	}
	scriptPath := filepath.Join(tb.TempDir(), "script.js")
	if err := os.WriteFile(scriptPath, []byte(js), 0o600); err != nil {
		tb.Fatal(err)
	}
	cmd := exec.Command("node", scriptPath)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		tb.Fatalf("node failed: %v\n%s", err, out.String())
	}
	return strings.TrimSpace(out.String())
}

// nodeDOMPrelude provides a minimal synchronous DOM sufficient to execute and
// benchmark the exact inline JS from lifecycle_page.go and dashboard_page.go.
const nodeDOMPrelude = `
let __listenerCount = 0;
let __qsaCalls = 0;
let __replaceChildrenCalls = 0;
let __elCreated = 0;
class FakeClassList {
  constructor(el) { this.el = el; this.set = new Set(); }
  add(...cs) { for (const c of cs) for (const p of String(c).split(/\s+/)) if (p) this.set.add(p); }
  toggle(c, force) { if (force === undefined) force = !this.set.has(c); if (force) this.set.add(c); else this.set.delete(c); }
  contains(c) { return this.set.has(c); }
}
class FakeStyle {
  setProperty(k, v) { this[k] = String(v); }
}
class FakeNode {
  constructor(tag) {
    __elCreated++;
    this.tagName = tag;
    this.children = [];
    this.parentNode = null;
    this.attributes = {};
    this.dataset = {};
    this.style = new FakeStyle();
    this.classList = new FakeClassList(this);
    this.listeners = new Map();
    this.capListeners = new Map();
    this._text = "";
    this._innerHTML = "";
    this.id = "";
    this.hidden = false;
    this.open = false;
    this.clientWidth = 1200;
    this.offsetWidth = 200;
    this.offsetHeight = 60;
  }
  get className() { return [...this.classList.set].join(" "); }
  set className(v) { this.classList.set = new Set(String(v).split(/\s+/).filter(Boolean)); }
  get textContent() { return this._text; }
  set textContent(v) { this._text = String(v); }
  get innerHTML() { return this._innerHTML; }
  set innerHTML(v) { this._innerHTML = String(v); }
  setAttribute(k, v) {
    this.attributes[k] = String(v);
    if (k === "id") this.id = String(v);
    if (k === "class") this.className = String(v);
    if (k.startsWith("data-")) {
      const dk = k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
      this.dataset[dk] = String(v);
    }
  }
  getAttribute(k) { return this.attributes[k] ?? null; }
  append(...nodes) {
    for (const n of nodes) {
      if (!n) continue;
      if (n.tagName === "#fragment") {
        for (const c of [...n.children]) this.append(c);
        n.children = [];
      } else {
        if (n.parentNode) n.remove();
        n.parentNode = this;
        this.children.push(n);
      }
    }
  }
  after(...nodes) {
    if (!this.parentNode) return;
    const p = this.parentNode;
    const idx = p.children.indexOf(this);
    const flat = [];
    for (const n of nodes) {
      if (!n) continue;
      if (n.tagName === "#fragment") {
        for (const c of n.children) { c.parentNode = p; flat.push(c); }
        n.children = [];
      } else {
        if (n.parentNode) n.remove();
        n.parentNode = p;
        flat.push(n);
      }
    }
    p.children.splice(idx + 1, 0, ...flat);
  }
  remove() {
    if (!this.parentNode) return;
    const idx = this.parentNode.children.indexOf(this);
    if (idx >= 0) this.parentNode.children.splice(idx, 1);
    this.parentNode = null;
  }
  get nextElementSibling() {
    if (!this.parentNode) return null;
    const idx = this.parentNode.children.indexOf(this);
    return idx >= 0 && idx + 1 < this.parentNode.children.length ? this.parentNode.children[idx + 1] : null;
  }
  replaceChildren(...nodes) {
    __replaceChildrenCalls++;
    for (const c of this.children) c.parentNode = null;
    this.children = [];
    this.append(...nodes);
  }
  contains(t) {
    let cur = t;
    while (cur) { if (cur === this) return true; cur = cur.parentNode; }
    return false;
  }
  closest(sel) {
    let cur = this;
    while (cur) {
      if (matchesSel(cur, sel)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
  getBoundingClientRect() { return {left: 10, top: 10, bottom: 30, width: 50, height: 20}; }
  focus() {}
  addEventListener(type, fn, opts) {
    __listenerCount++;
    const cap = opts === true || (opts && opts.capture);
    const map = cap ? this.capListeners : this.listeners;
    if (!map.has(type)) map.set(type, []);
    map.get(type).push(fn);
  }
  dispatchEvent(ev) {
    ev.target = this;
    ev.stopPropagation = () => { ev._stopped = true; };
    ev.preventDefault = () => { ev._prevented = true; };
    const path = [];
    let cur = this;
    while (cur) { path.push(cur); cur = cur.parentNode; }
    // Capture phase
    for (let i = path.length - 1; i >= 0; i--) {
      const fns = path[i].capListeners.get(ev.type);
      if (fns) for (const fn of fns) fn(ev);
      if (ev._stopped) return;
    }
    // Target + bubble phase
    const limit = ev.bubbles === false ? 1 : path.length;
    for (let i = 0; i < limit; i++) {
      const fns = path[i].listeners.get(ev.type);
      if (fns) for (const fn of fns) fn(ev);
      if (ev._stopped) return;
    }
  }
  querySelectorAll(sel) {
    __qsaCalls++;
    const out = [];
    const walk = (n) => {
      for (const c of n.children) {
        if (matchesSel(c, sel)) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
}
function matchesSel(el, sel) {
  if (sel.startsWith(".")) return el.classList.contains(sel.slice(1));
  if (sel.startsWith("[data-pr=\"")) return String(el.dataset.pr) === sel.slice(10, -2);
  if (sel === "[data-hours]") return el.dataset.hours !== undefined;
  return el.tagName.toLowerCase() === sel.toLowerCase();
}
`

func Benchmark10WHW2_LifecycleJS_Node(b *testing.B) {
	if _, err := exec.LookPath("node"); err != nil {
		b.Skip("node not available")
	}
	benchInProcessProject(b, "")
	snap := buildBenchLifecycleSnapshot(60, 30)
	if err := state.WriteJSON(filepath.Join(P.Data, "lifecycle.json"), snap); err != nil {
		b.Fatal(err)
	}
	page := lifecyclePagePage()
	// Extract snapshot JSON and inline script body.
	snapStart := strings.Index(page, `<script id="snapshot" type="application/json">`)
	snapEnd := strings.Index(page[snapStart:], `</script>`)
	snapJSON := page[snapStart+len(`<script id="snapshot" type="application/json">`) : snapStart+snapEnd]
	scriptTag := strings.Index(page[snapStart+snapEnd:], `<script>`)
	scriptBody := page[snapStart+snapEnd+scriptTag+len(`<script>`) : strings.LastIndex(page, `</script>`)]

	harness := nodeDOMPrelude + `
const ids = new Map();
const rootDoc = new FakeNode("#document");
function makeId(tag, id) {
  const n = new FakeNode(tag);
  n.id = id;
  ids.set(id, n);
  rootDoc.append(n);
  return n;
}
for (const id of ["fresh","errors","errorTitle","scope","stack","stackLegend","waste","stats","range","timelineLegend","timeline","shell","detailedTraces","tip","flowCohort","flowTotals","flowStages","flowReturns","stripCount","stripViewport","stripRows"]) {
  makeId("div", id);
}
ids.get("errors").append(new FakeNode("ul"));
ids.get("timeline").append(ids.get("shell"));
ids.get("stripViewport").append(ids.get("stripRows"));
const snapEl = makeId("script", "snapshot");
snapEl.textContent = ` + mustJSON(b, snapJSON) + `;
globalThis.innerWidth = 1400;
globalThis.innerHeight = 900;
globalThis.addEventListener = () => {};
globalThis.requestAnimationFrame = fn => { fn(); return 1; };
globalThis.ResizeObserver = class { constructor(cb) { this.cb = cb; } observe() {} };
globalThis.document = {
  getElementById: id => ids.get(id) || null,
  createElement: tag => new FakeNode(tag),
  createElementNS: (_ns, tag) => new FakeNode(tag),
  createTextNode: txt => { const n = new FakeNode("#text"); n.textContent = txt; return n; },
  createDocumentFragment: () => new FakeNode("#fragment"),
  querySelectorAll: sel => rootDoc.querySelectorAll(sel),
  querySelector: sel => rootDoc.querySelector(sel),
  addEventListener: (t, fn, o) => rootDoc.addEventListener(t, fn, o),
};
const t0 = performance.now();
` + scriptBody + `
ids.get("detailedTraces").open = true;
ids.get("detailedTraces").dispatchEvent({type: "toggle", bubbles: false});
const afterRenderListeners = __listenerCount;
const afterRenderEls = __elCreated;
const tRender = performance.now();
// Toggle 1 PR open and closed 10 times (20 toggles).
const btns = ids.get("shell").querySelectorAll("button");
const prBtn = btns.find(b => b.dataset.pr !== undefined);
if (!prBtn) throw new Error("missing PR toggle button");
const tToggle0 = performance.now();
for (let i = 0; i < 20; i++) {
  const curBtn = ids.get("shell").querySelector('[data-pr="' + prBtn.dataset.pr + '"]');
  curBtn.dispatchEvent({type: "click", bubbles: true});
}
const tToggle1 = performance.now();
console.log(JSON.stringify({
  render_ms: tRender - t0,
  toggle20_ms: tToggle1 - tToggle0,
  listeners: afterRenderListeners,
  replace_children: __replaceChildrenCalls,
  els_created: __elCreated - afterRenderEls,
}));
`
	var totalToggleMS, totalListeners, totalReplaces float64
	b.ResetTimer()
	for b.Loop() {
		out := runNodeScript(b, harness)
		var res struct {
			RenderMS        float64 `json:"render_ms"`
			Toggle20MS      float64 `json:"toggle20_ms"`
			Listeners       float64 `json:"listeners"`
			ReplaceChildren float64 `json:"replace_children"`
			ElsCreated      float64 `json:"els_created"`
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			b.Fatalf("parse node output %q: %v", out, err)
		}
		totalToggleMS += res.Toggle20MS
		totalListeners += res.Listeners
		totalReplaces += res.ReplaceChildren
	}
	b.ReportMetric(totalToggleMS/float64(b.N), "toggle20-ms/op")
	b.ReportMetric(totalListeners/float64(b.N), "listeners/op")
	b.ReportMetric(totalReplaces/float64(b.N), "replaceChildren/op")
}

func Benchmark10WHW2_DashboardGraphJS_Node(b *testing.B) {
	if _, err := exec.LookPath("node"); err != nil {
		b.Skip("node not available")
	}
	benchInProcessProject(b, "")
	g := buildBenchDenseGraph(80)
	html := strings.ReplaceAll(dashboardGraphSvg(&g), "__REPO_WEB__", P.Web)
	scStart := strings.Index(html, `<script>`)
	scEnd := strings.Index(html[scStart:], `</script>`)
	scriptBody := html[scStart+len(`<script>`) : scStart+scEnd]

	// Build node + wait metadata arrays for the fake SVG DOM.
	nodeNums := make([]int, len(g.Nodes))
	for i, n := range g.Nodes {
		nodeNums[i] = n.N
	}
	type waitPair struct{ A, B int }
	waitPairs := make([]waitPair, len(g.Waits))
	for i, w := range g.Waits {
		waitPairs[i] = waitPair{w.From, w.To}
	}

	harness := nodeDOMPrelude + `
const ids = new Map();
const svg = new FakeNode("svg"); svg.id = "pg"; ids.set("pg", svg);
const det = new FakeNode("div"); det.id = "pgd"; ids.set("pgd", det);
const pgcm = new FakeNode("details"); pgcm.id = "pgcm"; ids.set("pgcm", pgcm);
const pgcmt = new FakeNode("div"); pgcmt.id = "pgcmt"; ids.set("pgcmt", pgcmt);
pgcm.append(pgcmt);
for (const n of ` + mustJSON(b, nodeNums) + `) {
  const gEl = new FakeNode("g");
  gEl.className = "node";
  gEl.dataset.n = String(n);
  svg.append(gEl);
}
for (const w of ` + mustJSON(b, waitPairs) + `) {
  const pEl = new FakeNode("path");
  pEl.className = "wait";
  pEl.dataset.a = String(w.A);
  pEl.dataset.b = String(w.B);
  svg.append(pEl);
}
globalThis.document = {
  getElementById: id => ids.get(id) || null,
};
` + scriptBody + `
const qsaBefore = __qsaCalls;
const nodes = svg.children.filter(c => c.classList.contains("node"));
const t0 = performance.now();
for (let r = 0; r < 5; r++) {
  for (const gEl of nodes) {
    gEl.dispatchEvent({type: "mouseenter", bubbles: false});
    gEl.dispatchEvent({type: "mouseleave", bubbles: false});
  }
}
const t1 = performance.now();
// Also toggle conflict matrix open if lazy container is wired.
pgcm.open = true;
pgcm.dispatchEvent({type: "toggle", bubbles: false});
console.log(JSON.stringify({
  hover400_ms: t1 - t0,
  qsa_during_hover: __qsaCalls - qsaBefore,
  det_has_github: det.innerHTML.includes("https://github.com/example/gadgets/pull/"),
  lazy_matrix_len: pgcmt.innerHTML.length,
}));
`
	var totalHoverMS, totalQSA float64
	b.ResetTimer()
	for b.Loop() {
		out := runNodeScript(b, harness)
		var res struct {
			Hover400MS     float64 `json:"hover400_ms"`
			QSADuringHover float64 `json:"qsa_during_hover"`
			DetHasGitHub   bool    `json:"det_has_github"`
			LazyMatrixLen  int     `json:"lazy_matrix_len"`
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			b.Fatalf("parse node output %q: %v", out, err)
		}
		if !res.DetHasGitHub {
			b.Fatal("hover did not populate detail card")
		}
		totalHoverMS += res.Hover400MS
		totalQSA += res.QSADuringHover
	}
	b.ReportMetric(totalHoverMS/float64(b.N), "hover400-ms/op")
	b.ReportMetric(totalQSA/float64(b.N), "qsa-hover/op")
}

// ---- Bad-condition, equivalence, and edge-case tests ----

func Test10WHW2_CertPolicyStatusesFallbackAndErrors(t *testing.T) {
	head := strings.Repeat("a", 40)
	benchInProcessProject(t, "[certification]\nstatus_prefix = \"local-ci/\"\n")

	cases := []struct {
		name    string
		stdout  string
		code    int
		stderr  string
		want    CertStatuses
		wantErr bool
	}{
		{
			name: "combined multi-page with duplicates and non-prefix",
			stdout: `[{"state":"pending","statuses":[
				{"context":"local-ci/generic","state":"success"},
				{"context":"other/ci","state":"failure"},
				{"context":"local-ci/macos","state":"pending"}
			]},{"state":"failure","statuses":[
				{"context":"local-ci/generic","state":"failure"},
				{"context":"local-ci/linux","state":"success"}
			]}]`,
			want: CertStatuses{
				{"local-ci/generic", "success"},
				{"local-ci/macos", "pending"},
				{"local-ci/linux", "success"},
			},
		},
		{
			name:   "legacy raw slurped array fallback",
			stdout: `[[{"context":"local-ci/generic","state":"success"},{"context":"local-ci/generic","state":"failure"}]]`,
			want:   CertStatuses{{"local-ci/generic", "success"}},
		},
		{
			name:   "single combined object",
			stdout: `{"state":"success","statuses":[{"context":"local-ci/generic","state":"success"}]}`,
			want:   CertStatuses{{"local-ci/generic", "success"}},
		},
		{
			name:   "unslurped flat array",
			stdout: `[{"context":"local-ci/generic","state":"error"}]`,
			want:   CertStatuses{{"local-ci/generic", "error"}},
		},
		{
			name:    "http 500 error",
			code:    1,
			stderr:  "gh: HTTP 500 Internal Server Error",
			wantErr: true,
		},
		{
			name:    "malformed json",
			stdout:  `{not-json`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotEndpoint string
			Patch(t, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
				if len(args) > 1 {
					gotEndpoint = args[1]
				}
				return &Proc{Code: tc.code, Stdout: tc.stdout, Stderr: tc.stderr}, nil
			})
			got, err := certPolicyStatuses(context.Background(), head)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !strings.Contains(gotEndpoint, "/status?per_page=100") {
				t.Fatalf("endpoint = %q, want /status?per_page=100", gotEndpoint)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func Test10WHW2_CertPolicyReviewStateAndDraftsAdmitFailClosed(t *testing.T) {
	head := strings.Repeat("d", 40)
	base := strings.Repeat("e", 40)
	benchInProcessProject(t, "[certification]\nready_router = [\"echo\"]\n")
	planPath := certPolicyPlannedPath(7, head, base)
	if err := os.MkdirAll(filepath.Dir(planPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteJSON(planPath, map[string]any{"outcome": "complete"}); err != nil {
		t.Fatal(err)
	}

	// 1. Invalid reviewer_pattern still returns drafts.reviewer_pattern error.
	savedPattern := P.Cfg.Drafts.ReviewerPattern
	P.Cfg.Drafts.ReviewerPattern = `[unclosed`
	Patch(t, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
		if len(args) > 1 && !strings.Contains(args[1], "/reviews?per_page=100") {
			t.Errorf("reviews endpoint = %q, want ?per_page=100", args[1])
		}
		return &Proc{Stdout: `[[{"commit_id":` + jsonQuote(head) + `,"state":"COMMENTED","user":{"login":"bot","type":"Bot"}}]]`}, nil
	})
	row := landingOpenPR(head)
	if _, err := certPolicyReviewState(context.Background(), 7, head, &row); err == nil || !strings.Contains(err.Error(), "drafts.reviewer_pattern") {
		t.Fatalf("invalid pattern err = %v", err)
	}
	P.Cfg.Drafts.ReviewerPattern = savedPattern

	// 2. draftsBaseHeadFromRow uses BaseRefOid when set, fails on head mismatch, falls back to pr view when empty.
	rowWithBase := &PullRequest{HeadRefOid: head, BaseRefOid: base}
	if got, err := draftsBaseHeadFromRow(context.Background(), 7, head, rowWithBase); err != nil || got != base {
		t.Fatalf("fromRow=%q err=%v", got, err)
	}
	if _, err := draftsBaseHeadFromRow(context.Background(), 7, strings.Repeat("f", 40), rowWithBase); err == nil {
		t.Fatal("expected head mismatch error")
	}
	prViewCalled := 0
	Patch(t, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
		if len(args) > 1 && args[0] == "pr" && args[1] == "view" {
			prViewCalled++
			return &Proc{Stdout: fmt.Sprintf(`{"baseRefOid":%q,"headRefOid":%q}`, base, head)}, nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	})
	if got, err := draftsBaseHeadFromRow(context.Background(), 7, head, &PullRequest{HeadRefOid: head}); err != nil || got != base || prViewCalled != 1 {
		t.Fatalf("fallback got=%q err=%v prViewCalled=%d", got, err, prViewCalled)
	}

	// 3. draftsAdmitLocked unconditionally runs draftsStillSettled for both ReviewStateSettled
	//    and ReviewStateStartTimeout, and fails closed if head, base, or review changes during status fetching.
	for _, tc := range []struct {
		name        string
		reviewState ReviewState
		wantComment bool
	}{
		{"settled still runs stillSettled recheck", ReviewStateSettled, false},
		{"start-timeout runs stillSettled after comment", ReviewStateStartTimeout, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			landingCnt, commentCnt := 0, 0
			runner := app.Runner.(*FakeRunner)
			runner.Handle("capacity-gate", Reply("", 0))
			runner.Handle("gh", func(inv *Invocation) int {
				if inv.Prefix("pr", "comment") {
					commentCnt++
				}
				return 0
			})
			Patch(t, &draftsLandingPr, func(context.Context, int, bool) (*PullRequest, error) {
				landingCnt++
				return &PullRequest{HeadRefOid: head, BaseRefOid: base, HeadRefName: "feature"}, nil
			})
			Patch(t, &draftsReviewState, func(context.Context, int, string, *PullRequest) (ReviewState, error) {
				return tc.reviewState, nil
			})
			Patch(t, &draftsEvidence, func(context.Context, int, string, ReviewState) (DraftsEvidence, error) {
				return DraftsEvidence{Accepted: true, Statuses: CertStatuses{{"local-ci/generic", "success"}}}, nil
			})
			reason, err := draftsAdmitLocked(context.Background(), 7, head, "feature", trainAlways, []string{"capacity-gate"})
			if err != nil || reason != "" {
				t.Fatalf("admit: reason=%q err=%v", reason, err)
			}
			if landingCnt != 2 {
				t.Fatalf("draftsLandingPr calls = %d, want 2", landingCnt)
			}
			if (commentCnt > 0) != tc.wantComment {
				t.Fatalf("comment calls = %d, wantComment=%v", commentCnt, tc.wantComment)
			}
		})
	}

	for _, tc := range []struct {
		name         string
		secondHead   string
		secondBase   string
		secondReview ReviewState
	}{
		{"head changes during status fetching", strings.Repeat("f", 40), base, ReviewStateSettled},
		{"base changes during status fetching", head, strings.Repeat("a", 40), ReviewStateSettled},
		{"review becomes blocked during status fetching", head, base, ReviewStateBlocked},
	} {
		t.Run("settled fails closed when "+tc.name, func(t *testing.T) {
			landingCnt, reviewCnt, readyCalled := 0, 0, false
			runner := app.Runner.(*FakeRunner)
			runner.Handle("capacity-gate", Reply("", 0))
			runner.Handle("gh", func(inv *Invocation) int {
				if inv.Prefix("pr", "ready") {
					readyCalled = true
				}
				return 0
			})
			Patch(t, &draftsLandingPr, func(context.Context, int, bool) (*PullRequest, error) {
				landingCnt++
				if landingCnt == 1 {
					return &PullRequest{HeadRefOid: head, BaseRefOid: base, HeadRefName: "feature"}, nil
				}
				return &PullRequest{HeadRefOid: tc.secondHead, BaseRefOid: tc.secondBase, HeadRefName: "feature"}, nil
			})
			Patch(t, &draftsReviewState, func(context.Context, int, string, *PullRequest) (ReviewState, error) {
				reviewCnt++
				if reviewCnt == 1 {
					return ReviewStateSettled, nil
				}
				return tc.secondReview, nil
			})
			Patch(t, &draftsEvidence, func(context.Context, int, string, ReviewState) (DraftsEvidence, error) {
				return DraftsEvidence{Accepted: true, Statuses: CertStatuses{{"local-ci/generic", "success"}}}, nil
			})
			if _, err := draftsAdmitLocked(context.Background(), 7, head, "feature", trainAlways, []string{"capacity-gate"}); err == nil {
				t.Fatal("expected draftsAdmitLocked to fail closed")
			}
			if readyCalled {
				t.Fatal("gh pr ready must not be called when head/base/review changed during status fetching")
			}
			if landingCnt != 2 {
				t.Fatalf("draftsLandingPr calls = %d, want 2", landingCnt)
			}
		})
	}
}

func Test10WHW2_LandingStackPullsFallbackOmissionAndOutage(t *testing.T) {
	benchInProcessProject(t, "")

	t.Run("partial omission falls back only for omitted PR", func(t *testing.T) {
		var singleCalls []int
		Patch(t, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
			q := args[3]
			if aliases := benchAliasPullRe.FindAllStringSubmatch(q, -1); len(aliases) > 0 {
				// Omit p102 deliberately; return null for p103 (nonexistent PR).
				return &Proc{Stdout: `{"data":{"repository":{"p101":{"state":"MERGED"},"p103":null}}}`}, nil
			}
			m := stackPullRe.FindStringSubmatch(q)
			n, _ := strconv.Atoi(m[1])
			singleCalls = append(singleCalls, n)
			return &Proc{Stdout: landingPullResponse(t, PullRequest{State: "OPEN", HeadRefOid: "abc"})}, nil
		})
		got, err := landingStackPulls(context.Background(), []int{101, 102, 103, 101}, 102, "state headRefOid")
		if err != nil {
			t.Fatal(err)
		}
		if got[101].State != "MERGED" || got[102].State != "OPEN" || got[102].HeadRefOid != "abc" || got[103].State != "" {
			t.Fatalf("unexpected pulls: %+v", got)
		}
		if !slices.Equal(singleCalls, []int{102}) {
			t.Fatalf("single fallback calls = %v, want [102]", singleCalls)
		}
	})

	t.Run("legacy stub rejecting aliases falls back cleanly", func(t *testing.T) {
		var singleCalls []int
		Patch(t, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
			q := args[3]
			if strings.Contains(q, "p101:") {
				return &Proc{Code: 1, Stderr: "stub does not support aliases"}, nil
			}
			m := stackPullRe.FindStringSubmatch(q)
			n, _ := strconv.Atoi(m[1])
			singleCalls = append(singleCalls, n)
			return &Proc{Stdout: landingPullResponse(t, PullRequest{State: "MERGED"})}, nil
		})
		got, err := landingStackPulls(context.Background(), []int{101, 102}, 102, "state")
		if err != nil || got[101].State != "MERGED" || got[102].State != "MERGED" {
			t.Fatalf("got=%+v err=%v", got, err)
		}
		if !slices.Equal(singleCalls, []int{101, 102}) {
			t.Fatalf("singleCalls = %v", singleCalls)
		}
	})

	t.Run("outage fails fast without serial fallback", func(t *testing.T) {
		calls := 0
		Patch(t, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
			calls++
			return &Proc{Code: 1, Stderr: "gh: HTTP 503 Service Unavailable"}, nil
		})
		_, err := landingStackPulls(context.Background(), []int{101, 102, 103}, 103, "state")
		if err == nil || calls != 1 {
			t.Fatalf("calls=%d err=%v, want 1 call and outage error", calls, err)
		}
	})
}

func Test10WHW2_CoordFetchChunkingOmissionAndOutage(t *testing.T) {
	t.Run("65 missing PRs with duplicate uses 2 GraphQL chunks and 0 pr view", func(t *testing.T) {
		benchInProcessProject(t, "")
		var prs []state.PR
		for i := range 65 {
			prs = append(prs, state.PR{Number: 100 + i, Stage: "todo"})
		}
		// Duplicate PR number in corrupt state must not produce duplicate GraphQL alias.
		prs = append(prs, state.PR{Number: 100, Stage: "todo"})
		if err := state.Save(statePath(), &state.State{PRs: prs}); err != nil {
			t.Fatal(err)
		}
		gqlCalls, viewCalls := 0, 0
		runner := app.Runner.(*FakeRunner)
		runner.Handle("gh", func(inv *Invocation) int {
			switch {
			case inv.Prefix("pr", "list"):
				inv.Printf("[]\n")
			case inv.Prefix("api", "graphql"):
				gqlCalls++
				q := inv.Args[len(inv.Args)-1]
				aliases := benchAliasPullRe.FindAllStringSubmatch(q, -1)
				seen := map[string]bool{}
				repo := map[string]map[string]string{}
				for _, m := range aliases {
					if seen[m[1]] {
						t.Errorf("duplicate GraphQL alias %s", m[1])
					}
					seen[m[1]] = true
					repo[m[1]] = map[string]string{"state": "MERGED"}
				}
				inv.Printf("%s\n", mustJSON(t, map[string]any{"data": map[string]any{"repository": repo}}))
			case inv.Prefix("pr", "view"):
				viewCalls++
				inv.Printf("MERGED\n")
			default:
				t.Errorf("unexpected gh %v", inv.Args)
				return 1
			}
			return 0
		})
		synced, err := coordFetch(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if gqlCalls != 2 || viewCalls != 0 || len(synced.stages) != 65 {
			t.Fatalf("gql=%d view=%d stages=%d", gqlCalls, viewCalls, len(synced.stages))
		}
	})

	t.Run("partial omission falls back only for omitted PR not null PR", func(t *testing.T) {
		benchInProcessProject(t, "")
		if err := state.Save(statePath(), &state.State{PRs: []state.PR{
			{Number: 1, Stage: "todo"},
			{Number: 2, Stage: "todo"},
			{Number: 3, Stage: "todo"},
		}}); err != nil {
			t.Fatal(err)
		}
		var viewed []string
		var mu sync.Mutex
		runner := app.Runner.(*FakeRunner)
		runner.Handle("gh", func(inv *Invocation) int {
			switch {
			case inv.Prefix("pr", "list"):
				inv.Printf("[]\n")
			case inv.Prefix("api", "graphql"):
				// p1 present, p2 null (deleted PR), p3 omitted -> only #3 should fall back.
				inv.Printf(`{"data":{"repository":{"p1":{"state":"MERGED"},"p2":null}}}` + "\n")
			case inv.Prefix("pr", "view"):
				mu.Lock()
				viewed = append(viewed, inv.Args[3])
				mu.Unlock()
				inv.Printf("CLOSED\n")
			}
			return 0
		})
		synced, err := coordFetch(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if synced.stages[1].to != "merged" || synced.stages[3].to != "closed" {
			t.Fatalf("stages=%+v", synced.stages)
		}
		if _, has2 := synced.stages[2]; has2 {
			t.Fatalf("null PR #2 should not have a stage: %+v", synced.stages)
		}
		if !slices.Equal(viewed, []string{"3"}) {
			t.Fatalf("pr view fallback = %v, want [3]", viewed)
		}
	})

	t.Run("outage on GraphQL fails fast without pr view storm", func(t *testing.T) {
		benchInProcessProject(t, "")
		if err := state.Save(statePath(), &state.State{PRs: []state.PR{
			{Number: 1, Stage: "todo"}, {Number: 2, Stage: "todo"},
		}}); err != nil {
			t.Fatal(err)
		}
		viewCalls := 0
		runner := app.Runner.(*FakeRunner)
		runner.Handle("gh", func(inv *Invocation) int {
			switch {
			case inv.Prefix("pr", "list"):
				inv.Printf("[]\n")
			case inv.Prefix("api", "graphql"):
				inv.Errorf("gh: HTTP 503 Service Unavailable\n")
				return 1
			case inv.Prefix("pr", "view"):
				viewCalls++
				return 0
			}
			return 0
		})
		if _, err := coordFetch(context.Background()); err == nil || viewCalls != 0 {
			t.Fatalf("err=%v viewCalls=%d, want outage error and 0 viewCalls", err, viewCalls)
		}
	})
}

func Test10WHW2_CollectHostsAgentsDeadHostProbedOnce(t *testing.T) {
	var hostCfg strings.Builder
	hosts := map[string]*state.Host{}
	var agents []state.Agent
	launched := 1.0
	for h := range 19 {
		name := fmt.Sprintf("host-%02d", h)
		fmt.Fprintf(&hostCfg, "[hosts.%s]\nssh = %q\n", name, name)
		hosts[name] = &state.Host{Reachable: true}
		for a := range 5 {
			agents = append(agents, state.Agent{
				Name:       fmt.Sprintf("a-%02d-%d", h, a),
				Status:     "working",
				Machine:    name,
				LaunchHost: name,
				LaunchedAt: &launched,
			})
		}
	}
	// Also include a Windows host with 5 agents whose transport fails.
	hostCfg.WriteString("[hosts.win-dead]\nssh = \"win-dead\"\nwindows = true\nagent_root = \"C:\\\\agents\"\n")
	hosts["win-dead"] = &state.Host{Reachable: true}
	for a := range 5 {
		agents = append(agents, state.Agent{
			Name:       fmt.Sprintf("w-%d", a),
			Status:     "working",
			Machine:    "win-dead",
			LaunchHost: "win-dead",
			LaunchedAt: &launched,
		})
	}
	benchInProcessProject(t, hostCfg.String())
	if err := state.Save(statePath(), &state.State{Agents: agents}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	probeCounts := map[string]int{}
	Patch(t, &collectHostsTime, func() float64 { return 500 })
	Patch(t, &collectHostsRun, func(cmd []string, _ float64) string {
		host := ""
		for _, tok := range cmd {
			if strings.HasPrefix(tok, "host-") {
				host = tok
				break
			}
		}
		mu.Lock()
		probeCounts[host]++
		mu.Unlock()
		if host == "host-00" || host == "host-01" {
			return "" // dead/timed-out SSH peer
		}
		return "PRCOORD-TMUX\nagent-a-" + strings.TrimPrefix(host, "host-") + "-0 bash\n"
	})
	Patch(t, &remoteAgentsWindowsTransport, func(_ context.Context, host, _ string, _ bool, _ time.Duration) (*Proc, error) {
		mu.Lock()
		probeCounts[host]++
		mu.Unlock()
		return &Proc{Code: 255, Stderr: "ssh: connect to host win-dead: Connection timed out"}, nil
	})

	probe := collectHostsAgents(hosts)
	if len(probe.names) != 17 {
		t.Fatalf("answered hosts = %d, want 17", len(probe.names))
	}
	for _, dead := range []string{"host-00", "host-01", "win-dead"} {
		if _, present := probe.names[dead]; present {
			t.Errorf("dead host %s must be omitted from probe.names", dead)
		}
		if probeCounts[dead] != 1 {
			t.Errorf("dead host %s probed %d times, want exactly 1", dead, probeCounts[dead])
		}
	}
	if len(probeCounts) != 20 {
		t.Fatalf("total unique hosts probed = %d, want 20", len(probeCounts))
	}
	for host, count := range probeCounts {
		if count != 1 {
			t.Errorf("host %s probed %d times, want 1", host, count)
		}
	}
}

func Test10WHW2_WindowsListScriptUsesListAndSkipsGetFactsWhenFinished(t *testing.T) {
	body := remoteAgentsWindowsListBodySrc
	if strings.Contains(body, "$agents = @()") || strings.Contains(body, "$agents +=") {
		t.Fatal("PowerShell list script still uses O(N^2) array concatenation")
	}
	if !strings.Contains(body, "[Collections.Generic.List[object]]::new()") {
		t.Fatal("PowerShell list script missing Generic.List")
	}
	privIdx := strings.Index(body, "Test-Private")
	stopIdx := strings.Index(body, "stopped.json")
	rcIdx := strings.Index(body, "exit.code")
	factsIdx := strings.Index(body, "Get-Facts")
	if !(privIdx >= 0 && privIdx < stopIdx && stopIdx < factsIdx && rcIdx < factsIdx) {
		t.Fatalf("unexpected check order: Test-Private=%d stopped=%d exit.code=%d Get-Facts=%d", privIdx, stopIdx, rcIdx, factsIdx)
	}
	// Verify windowsAgent.State() still classifies stopped & exited without Get-Facts output.
	stoppedAgent := windowsAgent{Name: "a1", Stopped: true}
	if got := stoppedAgent.State(); got != "stopped" {
		t.Fatalf("stopped state = %q", got)
	}
	exitedZero := windowsAgent{Name: "a2", RC: "0"}
	if got := exitedZero.State(); got != "exited 0" {
		t.Fatalf("exited state = %q", got)
	}
}

func Test10WHW2_BrowserJSFunctionalEquivalence_Node(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	benchInProcessProject(t, "")

	t.Run("lifecycle delegated tooltip, incremental toggle, and rAF resize", func(t *testing.T) {
		snap := buildBenchLifecycleSnapshot(4, 5)
		if err := state.WriteJSON(filepath.Join(P.Data, "lifecycle.json"), snap); err != nil {
			t.Fatal(err)
		}
		page := lifecyclePagePage()
		snapStart := strings.Index(page, `<script id="snapshot" type="application/json">`)
		snapEnd := strings.Index(page[snapStart:], `</script>`)
		snapJSON := page[snapStart+len(`<script id="snapshot" type="application/json">`) : snapStart+snapEnd]
		scriptTag := strings.Index(page[snapStart+snapEnd:], `<script>`)
		scriptBody := page[snapStart+snapEnd+scriptTag+len(`<script>`) : strings.LastIndex(page, `</script>`)]

		js := nodeDOMPrelude + `
const ids = new Map();
const rootDoc = new FakeNode("#document");
function makeId(tag, id) {
  const n = new FakeNode(tag); n.id = id; ids.set(id, n); rootDoc.append(n); return n;
}
for (const id of ["fresh","errors","errorTitle","scope","stack","stackLegend","waste","stats","range","timelineLegend","timeline","shell","detailedTraces","tip","flowCohort","flowTotals","flowStages","flowReturns","stripCount","stripViewport","stripRows"]) {
  makeId("div", id);
}
ids.get("errors").append(new FakeNode("ul"));
ids.get("timeline").append(ids.get("shell"));
ids.get("stripViewport").append(ids.get("stripRows"));
const snapEl = makeId("script", "snapshot");
snapEl.textContent = ` + mustJSON(t, snapJSON) + `;
let rafQueue = [];
let roCallback = null;
globalThis.innerWidth = 1400;
globalThis.innerHeight = 900;
globalThis.addEventListener = () => {};
globalThis.requestAnimationFrame = fn => { rafQueue.push(fn); return rafQueue.length; };
globalThis.ResizeObserver = class { constructor(cb) { roCallback = cb; } observe() {} };
globalThis.document = {
  getElementById: id => ids.get(id) || null,
  createElement: tag => new FakeNode(tag),
  createElementNS: (_ns, tag) => new FakeNode(tag),
  createTextNode: txt => { const n = new FakeNode("#text"); n.textContent = txt; return n; },
  createDocumentFragment: () => new FakeNode("#fragment"),
  querySelectorAll: sel => rootDoc.querySelectorAll(sel),
  querySelector: sel => rootDoc.querySelector(sel),
  addEventListener: (t, fn, o) => rootDoc.addEventListener(t, fn, o),
};
` + scriptBody + `
// 1. Test non-bubbling pointerenter on #stripRows (same as browser_smoke.py).
const stripPiece = ids.get("stripRows").querySelector(".strip-piece");
if (!stripPiece) throw new Error("missing strip piece");
stripPiece.dispatchEvent({type: "pointerenter", bubbles: false});
if (ids.get("tip").hidden) throw new Error("tip hidden after strip pointerenter");
stripPiece.dispatchEvent({type: "pointerleave", bubbles: false});
if (!ids.get("tip").hidden) throw new Error("tip not hidden after strip pointerleave");

// 2. Open detailedTraces and test SVG segment delegation + pinning.
ids.get("detailedTraces").open = true;
ids.get("detailedTraces").dispatchEvent({type: "toggle", bubbles: false});
const seg = ids.get("shell").querySelector(".segment");
if (!seg) throw new Error("missing SVG segment");
seg.dispatchEvent({type: "pointerenter", bubbles: false});
if (ids.get("tip").hidden) throw new Error("tip hidden after SVG pointerenter");
seg.dispatchEvent({type: "click", bubbles: true});
if (!ids.get("tip").classList.contains("pinned")) throw new Error("tip not pinned on click");
rootDoc.dispatchEvent({type: "keydown", key: "Escape", bubbles: true});
if (!ids.get("tip").hidden) throw new Error("Escape did not hide pinned tip");

// 3. Test incremental PR expand/collapse without shell.replaceChildren.
const replacesBefore = __replaceChildrenCalls;
const btn0 = ids.get("shell").querySelector('[data-pr="200"]');
const btn1 = ids.get("shell").querySelector('[data-pr="201"]');
btn0.dispatchEvent({type: "click", bubbles: true});
btn1.dispatchEvent({type: "click", bubbles: true});
if (__replaceChildrenCalls !== replacesBefore) throw new Error("expand triggered replaceChildren");
const details200 = ids.get("shell").children.filter(c => c.dataset.detailFor === "200").length;
const details201 = ids.get("shell").children.filter(c => c.dataset.detailFor === "201").length;
if (details200 === 0 || details201 === 0) throw new Error("missing expanded details");
btn0.dispatchEvent({type: "click", bubbles: true});
const afterCollapse200 = ids.get("shell").children.filter(c => c.dataset.detailFor === "200").length;
const afterCollapse201 = ids.get("shell").children.filter(c => c.dataset.detailFor === "201").length;
if (afterCollapse200 !== 0 || afterCollapse201 !== details201) throw new Error("collapse damaged sibling details");

// 4. Test ResizeObserver coalescing via rAF.
ids.get("shell").clientWidth = 1000;
for (let i = 0; i < 10; i++) roCallback();
if (rafQueue.length !== 1) throw new Error("expected 1 coalesced rAF, got " + rafQueue.length);
rafQueue.shift()();
if (__replaceChildrenCalls !== replacesBefore + 1) throw new Error("rAF did not render once");
console.log("ok");
`
		if out := runNodeScript(t, js); out != "ok" {
			t.Fatalf("unexpected output: %q", out)
		}
	})

	t.Run("dashboard graph pre-indexed hover and lazy XSS-safe conflict matrix", func(t *testing.T) {
		g := Graph{
			At: "2026-01-02 10:00",
			Nodes: []GraphNode{
				{N: 7, Title: `Fix <script>'alert("x")'</script> & more`},
				{N: 8, Title: "Other PR"},
			},
			Waits:     []GraphWait{{From: 8, To: 7}},
			Conflicts: []GraphConflict{{A: 7, B: 8, Files: []string{`a'b"c<d>&e.go`}}},
		}
		html := strings.ReplaceAll(dashboardGraphSvg(&g), "__REPO_WEB__", P.Web)
		scStart := strings.Index(html, `<script>`)
		if strings.Contains(html[:scStart], "<td") {
			t.Fatal("conflict matrix should be lazily rendered, not pre-rendered in initial HTML")
		}
		scEnd := strings.Index(html[scStart:], `</script>`)
		scriptBody := html[scStart+len(`<script>`) : scStart+scEnd]

		js := nodeDOMPrelude + `
const ids = new Map();
const svg = new FakeNode("svg"); svg.id = "pg"; ids.set("pg", svg);
const det = new FakeNode("div"); det.id = "pgd"; ids.set("pgd", det);
const pgcm = new FakeNode("details"); pgcm.id = "pgcm"; ids.set("pgcm", pgcm);
const pgcmt = new FakeNode("div"); pgcmt.id = "pgcmt"; ids.set("pgcmt", pgcmt);
pgcm.append(pgcmt);
for (const n of [7, 8]) { const gEl = new FakeNode("g"); gEl.className = "node"; gEl.dataset.n = String(n); svg.append(gEl); }
const pEl = new FakeNode("path"); pEl.className = "wait"; pEl.dataset.a = "8"; pEl.dataset.b = "7"; svg.append(pEl);
globalThis.document = { getElementById: id => ids.get(id) || null };
` + scriptBody + `
if (pgcmt.innerHTML !== "") throw new Error("matrix rendered before toggle");
svg.children[0].dispatchEvent({type: "mouseenter", bubbles: false});
if (!det.innerHTML.includes("Blocking") || !det.innerHTML.includes("#8") || det.innerHTML.includes("<script>")) {
  throw new Error("bad detail HTML: " + det.innerHTML);
}
pgcm.open = true;
pgcm.dispatchEvent({type: "toggle", bubbles: false});
const firstHTML = pgcmt.innerHTML;
if (!firstHTML.includes("#7") || !firstHTML.includes("#8") || !firstHTML.includes("&#39;") || !firstHTML.includes("&quot;") || firstHTML.includes("<script>")) {
  throw new Error("bad matrix HTML: " + firstHTML);
}
// Second toggle does not rebuild.
pgcmt.innerHTML = "MARKER";
pgcm.dispatchEvent({type: "toggle", bubbles: false});
if (pgcmt.innerHTML !== "MARKER") throw new Error("matrix rebuilt unnecessarily");
console.log("ok");
`
		if out := runNodeScript(t, js); out != "ok" {
			t.Fatalf("unexpected output: %q", out)
		}
	})
}
