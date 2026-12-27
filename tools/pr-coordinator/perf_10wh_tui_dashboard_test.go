package prcoord

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

type perf10WHFixture struct {
	root    string
	dataDir string
	cfgFile string
	proj    *Project
	now     time.Time
	graph   *Graph
}

func build10WHHugeFixture(tb testing.TB, journalEvents int) *perf10WHFixture {
	tb.Helper()
	root := tb.TempDir()
	data := filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(data, "locks"), 0o700); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "format.json"), []byte("{\"version\":1}\n"), 0o644); err != nil {
		tb.Fatal(err)
	}

	var cfgBuf strings.Builder
	fmt.Fprintf(&cfgBuf, `
[github]
repo = "acme-corp/mega-engine"
owner = "alice-dev"
tracked_authors = ["bob-bot", "carol-dev"]
base_branch = "main"

[paths]
checkout = %s
worktree_root = %s

[dashboard]
runner_limit = 40
show_agent_questions = true
allow_answers = true

[labels]
priority = "priority"
land_asap = "land-asap"
hands_off = "hands-off"
machine_prefix = "machine:"
creator_only = "creator-only"

[events]
idle_minutes = 20
supervisor_idle_minutes = 30
`, jsonQuote(filepath.Join(root, "checkout")), jsonQuote(root))

	const numHosts = 50
	for i := 0; i < numHosts; i++ {
		fmt.Fprintf(&cfgBuf, `
[hosts.worker-%02d]
display = "Worker-Box-%02d"
platform = "linux/x86_64"
ssh = "worker-%02d.ts.net"
cores = 16
slots = 3
roles = ["cert", "rt", "agent"]
idle_alert = true
dashboard = true
`, i, i, i)
	}

	cfgFile := filepath.Join(root, "mega.toml")
	if err := os.WriteFile(cfgFile, []byte(cfgBuf.String()), 0o644); err != nil {
		tb.Fatal(err)
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	obsAt := float64(now.Add(-1 * time.Minute).Unix())

	const numPRs = 300
	const graphNodes = 150
	const graphConflicts = 1200

	g := &Graph{
		At:        "2026-12-14 11:58",
		Nodes:     make([]GraphNode, graphNodes),
		Conflicts: make([]GraphConflict, 0, graphConflicts),
		Waits:     make([]GraphWait, 0, 60),
	}
	for i := 0; i < graphNodes; i++ {
		n := 1000 + i
		node := GraphNode{
			N:     n,
			Title: fmt.Sprintf("Refactor subsystem %d pipeline and optimizer", i),
			Merge: ptr("CLEAN"),
		}
		switch {
		case i < 8:
			node.Queue = ptr("QUEUED")
			node.Labels = []string{"priority"}
		case i < 12:
			node.Holder = true
		case i%5 == 0:
			node.Merge = ptr("DIRTY")
		case i%7 == 0:
			node.Draft = true
		}
		g.Nodes[i] = node
	}
	// Deterministic 1,200 unique conflict edges across 150 nodes.
	for step := 1; len(g.Conflicts) < graphConflicts && step < graphNodes; step++ {
		for i := 0; i+step < graphNodes && len(g.Conflicts) < graphConflicts; i++ {
			g.Conflicts = append(g.Conflicts, GraphConflict{
				A:     1000 + i,
				B:     1000 + i + step,
				Files: []string{fmt.Sprintf("internal/mod%d/core.go", i%20), fmt.Sprintf("internal/mod%d/util.go", (i+step)%20)},
			})
		}
	}
	for i := 12; i < 72; i++ {
		g.Waits = append(g.Waits, GraphWait{From: 1000 + i, To: 1000 + (i % 12)})
	}
	graphRaw, err := json.Marshal(g)
	if err != nil {
		tb.Fatal(err)
	}

	st := &state.State{
		Updated:         "2026-12-14 11:59",
		Headline:        "Landing mega-engine release with alice@acme-corp.com on /Users/alice/src/mega",
		PRs:             make([]state.PR, numPRs),
		Certs:           make([]state.Cert, 400),
		Agents:          make([]state.Agent, 50),
		Runs:            make([]state.Run, 40),
		Machines:        make([]state.Machine, numHosts),
		Hosts:           make(map[string]*state.Host, numHosts),
		HostsAt:         "2026-12-14 11:58",
		HostsObservedAt: &obsAt,
		HostIdle:        make(map[string]*state.IdleEpisode, numHosts),
		Graph:           graphRaw,
		Runners: &state.RunnerUsage{
			Running:       map[string]float64{"linux": 22, "macos": 6, "windows": 4},
			Waiting:       map[string]float64{"linux": 3, "windows": 1},
			ByKind:        map[string]float64{"unit": 14, "e2e": 12, "lint": 6},
			OldestWaitMin: map[string]float64{"linux": 4},
			At:            "2026-12-14 11:58",
		},
		RunnerHistory: make([]state.RunnerSample, 120),
		Log:           make([]state.LogEntry, 200),
	}

	stages := []string{"queued", "ready", "conflict", "draft", "review", "merged"}
	for i := 0; i < numPRs; i++ {
		n := 1000 + i
		st.PRs[i] = state.PR{
			Number:  n,
			Title:   fmt.Sprintf("Implement feature %d on worker-%02d", n, i%numHosts),
			Stage:   stages[i%len(stages)],
			Machine: fmt.Sprintf("worker-%02d", i%numHosts),
			Note:    fmt.Sprintf("tracking PR #%d on worker-%02d.ts.net", n, i%numHosts),
		}
	}
	certStatuses := []string{"passed", "running", "queued", "failed"}
	for i := 0; i < 400; i++ {
		st.Certs[i] = state.Cert{
			PR:     1000 + (i % numPRs),
			Target: fmt.Sprintf("linux-suite-%d", i%4),
			Status: certStatuses[i%len(certStatuses)],
			SHA:    fmt.Sprintf("deadbeef%04x", i),
			Host:   fmt.Sprintf("worker-%02d", i%numHosts),
			At:     "2026-12-14 11:50",
			PID:    state.NumberID(4000 + i),
		}
	}
	for i := 0; i < 50; i++ {
		status := "working"
		if i%3 == 0 {
			status = "done"
		} else if i%5 == 0 {
			status = "waiting"
		}
		st.Agents[i] = state.Agent{
			Name:    fmt.Sprintf("claude-agent-%02d", i),
			Status:  status,
			Started: "2026-12-14 10:00",
			At:      "2026-12-14 11:58",
			PR:      fmt.Sprintf("#%d", 1000+i),
			Task:    fmt.Sprintf("Fixing module %d", i),
			Machine: fmt.Sprintf("worker-%02d", i%numHosts),
		}
	}
	for i := 0; i < 40; i++ {
		st.Runs[i] = state.Run{
			ID:      fmt.Sprintf("rt-%d", i),
			Status:  "ok",
			Started: "2026-12-14 11:45",
			At:      "2026-12-14 11:55",
			Host:    fmt.Sprintf("worker-%02d", i%numHosts),
			Cmd:     fmt.Sprintf("go test ./pkg/m%d/...", i),
			Label:   fmt.Sprintf("pr-%d-unit", 1000+i),
		}
	}
	for i := 0; i < numHosts; i++ {
		key := fmt.Sprintf("worker-%02d", i)
		busy := i%2 == 0
		status := "idle"
		if busy {
			status = "busy"
		}
		st.Machines[i] = state.Machine{
			Name:   fmt.Sprintf("Worker-Box-%02d", i),
			OS:     "linux/x86_64",
			Status: status,
			Task:   fmt.Sprintf("cert #%d", 1000+i),
		}
		h := &state.Host{
			Reachable: true,
			Summary:   fmt.Sprintf("%d leases active", i%3),
		}
		if busy {
			h.Leases = []state.Lease{
				{ID: fmt.Sprintf("L%d", i), State: "held", Cores: 8, Mem: "16G", Minutes: state.Minutes{N: 15 + i%20}, Label: fmt.Sprintf("cert-pr-%d", 1000+i), Unit: fmt.Sprintf("unit-%d", i)},
			}
		} else {
			idleSince := float64(now.Add(-10 * time.Minute).Unix())
			st.HostIdle[key] = &state.IdleEpisode{Since: &idleSince, ID: fmt.Sprintf("idle-%d", i)}
		}
		st.Hosts[key] = h
	}
	for i := 0; i < 120; i++ {
		st.RunnerHistory[i] = state.RunnerSample{
			At:      fmt.Sprintf("10:%02d", i%60),
			Running: float64(10 + i%20),
			Waiting: float64(i % 5),
		}
	}
	for i := 0; i < 200; i++ {
		st.Log[i] = state.LogEntry{
			At:   "2026-12-14 11:50",
			Text: fmt.Sprintf("Processed batch %d on worker-%02d.ts.net", i, i%numHosts),
		}
	}
	if err := state.Save(filepath.Join(data, "state.json"), st); err != nil {
		tb.Fatal(err)
	}

	// Questions: 150 owner questions (100 open, 50 answered) + 25 agent questions.
	qs := make([]state.Question, 150)
	for i := 0; i < 150; i++ {
		q := state.Question{
			ID:       state.NumberID(i + 1),
			PR:       fmt.Sprintf("#%d", 1000+i),
			Question: fmt.Sprintf("Approve rollout step %d for alice@acme-corp.com?", i+1),
			Default:  "hold",
			Blocks:   fmt.Sprintf("PR #%d merge", 1000+i),
			Asked:    "2026-12-14T11:30:00Z",
		}
		if i >= 100 {
			q.Answer = "approved"
			q.AnsweredAt = "2026-12-14 11:45"
		}
		qs[i] = q
	}
	if err := state.SaveQuestions(filepath.Join(data, "questions.json"), qs); err != nil {
		tb.Fatal(err)
	}
	aqs := make([]state.Question, 25)
	for i := 0; i < 25; i++ {
		aqs[i] = state.Question{
			ID:       state.TextID(fmt.Sprintf("aq-%d", i+1)),
			Agent:    fmt.Sprintf("claude-agent-%02d", i),
			PR:       fmt.Sprintf("#%d", 1000+i),
			Question: fmt.Sprintf("Should agent %d rebase onto main?", i),
			Asked:    "2026-12-14T11:40:00Z",
		}
	}
	if err := state.SaveQuestions(filepath.Join(data, "agent_questions.json"), aqs); err != nil {
		tb.Fatal(err)
	}

	// Triage rows (300 PRs).
	var triageBuf strings.Builder
	for i := 0; i < numPRs; i++ {
		n := 1000 + i
		row := TriageRow{
			N:              n,
			Author:         ptr(fmt.Sprintf("dev-user-%02d", i%10)),
			Title:          fmt.Sprintf("Implement feature %d on worker-%02d", n, i%numHosts),
			Merge:          "CLEAN",
			Mergeable:      "MERGEABLE",
			Head:           fmt.Sprintf("abcdef%08x", i),
			Branch:         fmt.Sprintf("feat/branch-%03d", i),
			Unresolved:     i % 3,
			CopilotOnHead:  i%2 == 0,
			CopilotReviews: i % 5,
			Local:          map[string]string{"local-ci/linux": "SUCCESS"},
			Rollup:         ptr("SUCCESS"),
			Labels:         []string{"bug", fmt.Sprintf("machine:worker-%02d", i%numHosts)},
			Issues:         []int{5000 + i},
		}
		if i%5 == 0 {
			row.Merge = "DIRTY"
		}
		if i < 10 {
			row.Queue = ptr("QUEUED")
		}
		b, _ := state.Marshal(row)
		triageBuf.Write(b)
		triageBuf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(data, "triage.jsonl"), []byte(triageBuf.String()), 0o644); err != nil {
		tb.Fatal(err)
	}

	// Train (50 entries).
	train := make([]state.TrainEntry, 50)
	for i := 0; i < 50; i++ {
		train[i] = state.TrainEntry{
			PR:       1000 + i,
			Head:     fmt.Sprintf("abcdef%08x", i),
			Worktree: fmt.Sprintf("/Users/alice/wt/pr-%d", 1000+i),
			Stage:    "waiting-capacity",
			Note:     "Waiting for spare readiness capacity",
		}
	}
	if err := state.SaveTrain(filepath.Join(data, "train.json"), train); err != nil {
		tb.Fatal(err)
	}

	// Lifecycle (300 review rounds).
	rounds := make([]lcReviewRound, numPRs)
	for i := 0; i < numPRs; i++ {
		rounds[i] = lcReviewRound{PR: 1000 + i, Rounds: i % 6}
	}
	if err := state.WriteJSON(filepath.Join(data, "lifecycle.json"), lcSnapshot{
		Generated:     int(now.Unix()),
		ReviewRounds:  rounds,
		WeeklyReviews: lcWeekly{PRs: 40, P90: ptr(4), FourOrMore: 8},
	}); err != nil {
		tb.Fatal(err)
	}

	// Journal with journalEvents entries.
	j := &Journal{
		Events:    make([]Event, journalEvents),
		Consumers: map[string]Consumer{"supervisor": {Cursor: max(0, journalEvents-10), LastConsumed: "2026-12-14T11:55:00Z"}},
		Supervisor: &Supervisor{
			LastHeartbeat: "2026-12-14T11:58:00Z",
		},
	}
	for i := 0; i < journalEvents; i++ {
		var msg string
		switch i % 4 {
		case 0:
			msg = fmt.Sprintf("MAIN RED: suite-%d failed on deadbeef%04x — https://github.com/acme-corp/mega-engine/runs/%d", i%20, i%4096, i)
		case 1:
			msg = fmt.Sprintf("IDLE: worker-%02d.ts.net idle for 25 min", i%numHosts)
		case 2:
			msg = fmt.Sprintf("REVIEW ESCALATION: PR #%d has 4 Copilot rounds", 1000+(i%numPRs))
		default:
			msg = fmt.Sprintf("EVENT: batch %d finished cleanly for alice@acme-corp.com", i)
		}
		j.Events[i] = Event{
			ID:      fmt.Sprintf("ev-id:%06d:%d", i, i%17),
			At:      "2026-12-14T11:50:00Z",
			Message: msg,
		}
	}
	if err := state.WriteJSON(filepath.Join(data, eventsJournal), j); err != nil {
		tb.Fatal(err)
	}

	proj, err := NewProject("mega", ProjectOpts{ConfigFile: cfgFile, DataDir: data, Required: true, ReadConfig: true})
	if err != nil {
		tb.Fatal(err)
	}
	return &perf10WHFixture{
		root:    root,
		dataDir: data,
		cfgFile: cfgFile,
		proj:    proj,
		now:     now,
		graph:   g,
	}
}

func use10WHDashboardProject(tb testing.TB, fx *perf10WHFixture) {
	tb.Helper()
	oldP := P
	oldApp := app
	P = fx.proj
	a := *app
	a.Clock = NewFakeClock(fx.now)
	app = &a
	tb.Cleanup(func() {
		P = oldP
		app = oldApp
	})
}

func Benchmark10WH_TUIRenderFrame_Priv0_50k(b *testing.B) {
	fx := build10WHHugeFixture(b, 50000)
	m := newTuiModel(fx.proj, false, []string{fx.proj.Name}, tuiFlags{tab: "events", privacy: 0, offline: true})
	m.devBar = ""
	m.snap = tuiLoadLocalSnapshot(fx.proj, false, fx.now)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = m.renderFrame(120, 36, true)
	}
}

func Benchmark10WH_TUIRenderFrame_Priv1_50k(b *testing.B) {
	fx := build10WHHugeFixture(b, 50000)
	m := newTuiModel(fx.proj, false, []string{fx.proj.Name}, tuiFlags{tab: "events", privacy: 1, offline: true})
	m.devBar = ""
	m.snap = tuiLoadLocalSnapshot(fx.proj, false, fx.now)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = m.renderFrame(120, 36, true)
	}
}

func Benchmark10WH_TUIRenderFrame_Priv2_2k(b *testing.B) {
	fx := build10WHHugeFixture(b, 2000)
	m := newTuiModel(fx.proj, false, []string{fx.proj.Name}, tuiFlags{tab: "events", privacy: 2, offline: true})
	m.devBar = ""
	m.snap = tuiLoadLocalSnapshot(fx.proj, false, fx.now)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = m.renderFrame(120, 36, true)
	}
}

func Benchmark10WH_TUIRedactSnapshot_Priv2_4k(b *testing.B) {
	fx := build10WHHugeFixture(b, 4000)
	snap := tuiLoadLocalSnapshot(fx.proj, false, fx.now)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = tuiRedactSnapshot(snap, 2)
	}
}

func Benchmark10WH_TUINavEventsJK_50k(b *testing.B) {
	fx := build10WHHugeFixture(b, 50000)
	m := newTuiModel(fx.proj, false, []string{fx.proj.Name}, tuiFlags{tab: "events", privacy: 0, offline: true})
	m.devBar = ""
	m.snap = tuiLoadLocalSnapshot(fx.proj, false, fx.now)
	_ = m.renderFrame(120, 36, true)
	evDown := tuiKeyEvent{kind: keyChar, ch: 'j'}
	evUp := tuiKeyEvent{kind: keyChar, ch: 'k'}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		m.handleKey(evDown)
		_ = m.renderFrame(120, 36, true)
		m.handleKey(evUp)
		_ = m.renderFrame(120, 36, true)
	}
}

func Benchmark10WH_TUILocalLoad_50k(b *testing.B) {
	fx := build10WHHugeFixture(b, 50000)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = tuiLoadLocalSnapshot(fx.proj, false, fx.now)
	}
}

func Benchmark10WH_TUISanitizeText_Clean(b *testing.B) {
	samples := []string{
		"MAIN RED: suite-1 failed on deadbeef0001 — https://github.com/acme-corp/mega-engine/runs/42",
		"Implement feature 1024 on worker-05",
		"2026-12-14T11:50:00Z",
		"tracking PR #1024 on worker-05.ts.net",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, s := range samples {
			_ = tuiSanitizeText(s)
		}
	}
}

func Benchmark10WH_DashboardGetRoot(b *testing.B) {
	fx := build10WHHugeFixture(b, 5000)
	use10WHDashboardProject(b, fx)
	h := dashboardHandler{readOnly: false}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RequestURI = "/"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func Benchmark10WH_DashboardGetRoot_Concurrent10(b *testing.B) {
	fx := build10WHHugeFixture(b, 5000)
	use10WHDashboardProject(b, fx)
	h := dashboardHandler{readOnly: false}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var wg sync.WaitGroup
		wg.Add(10)
		for range 10 {
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.RequestURI = "/"
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Errorf("status=%d", rec.Code)
				}
			}()
		}
		wg.Wait()
	}
}

func Benchmark10WH_DashboardGetRoot_Gzip(b *testing.B) {
	fx := build10WHHugeFixture(b, 5000)
	use10WHDashboardProject(b, fx)
	h := dashboardHandler{readOnly: false}
	var lastBytes int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RequestURI = "/"
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
		lastBytes = rec.Body.Len()
	}
	b.ReportMetric(float64(lastBytes), "wire-B")
}

func Benchmark10WH_DashboardGetRoot_ETag304(b *testing.B) {
	fx := build10WHHugeFixture(b, 5000)
	use10WHDashboardProject(b, fx)
	h := dashboardHandler{readOnly: false}
	initReq := httptest.NewRequest(http.MethodGet, "/", nil)
	initReq.RequestURI = "/"
	initRec := httptest.NewRecorder()
	h.ServeHTTP(initRec, initReq)
	etag := initRec.Header().Get("ETag")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RequestURI = "/"
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified && rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func Benchmark10WH_DashboardGetStateJSON(b *testing.B) {
	fx := build10WHHugeFixture(b, 5000)
	use10WHDashboardProject(b, fx)
	h := dashboardHandler{readOnly: false}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/state.json", nil)
		req.RequestURI = "/state.json"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func Benchmark10WH_DashboardGetStateJSON_Concurrent10(b *testing.B) {
	fx := build10WHHugeFixture(b, 5000)
	use10WHDashboardProject(b, fx)
	h := dashboardHandler{readOnly: false}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var wg sync.WaitGroup
		wg.Add(10)
		for range 10 {
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodGet, "/state.json", nil)
				req.RequestURI = "/state.json"
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Errorf("status=%d", rec.Code)
				}
			}()
		}
		wg.Wait()
	}
}

func Benchmark10WH_DashboardGraphSVG_150x1200(b *testing.B) {
	fx := build10WHHugeFixture(b, 100)
	use10WHDashboardProject(b, fx)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = dashboardGraphSvg(fx.graph)
	}
}

func Benchmark10WH_SourceGitInfoUncached(b *testing.B) {
	_, rev, _, _ := defaultLookupSourceGitInfo("")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, _, _ = defaultLookupSourceGitInfo(rev)
	}
}

func Benchmark10WH_TUIRedactSnapshot_Priv2_50k(b *testing.B) {
	fx := build10WHHugeFixture(b, 50000)
	snap := tuiLoadLocalSnapshot(fx.proj, false, fx.now)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = tuiRedactSnapshot(snap, 2)
	}
}

func Benchmark10WH_TUIUnchangedTickReload_50k(b *testing.B) {
	fx := build10WHHugeFixture(b, 50000)
	m := newTuiModel(fx.proj, false, []string{fx.proj.Name}, tuiFlags{tab: "events", privacy: 1, offline: true})
	m.devBar = ""
	m.loadLocalInitial(fx.now)
	_ = m.renderFrame(120, 36, true)
	tickTime := fx.now
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		tickTime = tickTime.Add(2 * time.Second)
		if m.reloadOnTick(tickTime) {
			b.Fatal("expected unchanged tick to skip disk reload")
		}
	}
}

func Benchmark10WH_DashboardStateJSON_ColdSplice(b *testing.B) {
	fx := build10WHHugeFixture(b, 5000)
	use10WHDashboardProject(b, fx)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := dashboardStateJSONUncached(); err != nil {
			b.Fatal(err)
		}
	}
}

// ---------------------------------------------------------------- Normal & Bad-Condition Tests

func Test10WH_Privacy2_50kEvents_FastAndLeakFree(t *testing.T) {
	fx := build10WHHugeFixture(t, 50000)
	m := newTuiModel(fx.proj, false, []string{fx.proj.Name}, tuiFlags{tab: "events", privacy: 2, offline: true})
	m.devBar = "feat/secret-branch - abcdef1 - 2026-12-14T11:55:00Z"
	m.loadLocalInitial(fx.now)

	origHeadline := m.snap.state.Headline
	origRepo := m.snap.repo

	start := time.Now()
	frame1 := m.renderFrame(120, 36, true)
	firstDur := time.Since(start)
	if firstDur > 5*time.Second {
		t.Fatalf("50k events privacy=2 first render took %v (expected well under 5s)", firstDur)
	}
	assertFrameGeometry(t, "50k priv2 frame1", frame1, 120, 36)

	// Cached second frame (navigation keypress) should be sub-millisecond in normal builds.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'j'})
	frame2 := m.renderFrame(120, 36, true)
	assertFrameGeometry(t, "50k priv2 frame2", frame2, 120, 36)

	plain := stripANSI(frame1)
	for _, secret := range []string{
		"acme-corp", "mega-engine", "alice@acme-corp.com",
		"worker-00", "Worker-Box-00", "deadbeef0000", "feat/secret-branch",
	} {
		if strings.Contains(plain, secret) {
			t.Errorf("privacy=2 50k frame leaked %q", secret)
		}
	}
	if m.snap.state.Headline != origHeadline || m.snap.repo != origRepo {
		t.Fatal("renderFrame mutated live snapshot")
	}
	if !m.hasRedacted || len(m.redactedSnap.events) != len(m.snap.events) {
		t.Fatalf("redaction cache state invalid: has=%v got=%d want=%d", m.hasRedacted, len(m.redactedSnap.events), len(m.snap.events))
	}
	// Verify ephemeral event IDs were NOT added to r.replacements (preventing O(N^2 log N)).
	if len(m.redactor.replacements) > 2000 {
		t.Fatalf("r.replacements bloated to %d entries; ephemeral event IDs must not be remembered", len(m.redactor.replacements))
	}
}

func Test10WH_ScrubTextAndCursorEquivalence(t *testing.T) {
	setup := func(level int) *tuiPrivacyRedactor {
		r := newTuiPrivacyRedactor(level)
		r.project("mega")
		r.repo("acme-corp/mega-engine")
		r.registerHostAliases("gpu-box-01", "GPU-Box-Alpha", "gpu-box-01.ts.net")
		r.user("alice-dev")
		r.branch("feat/secret-algo")
		r.agent("claude-worker-9")
		r.redactDashURL("https://dash.internal:8443/secret/path?token=xyz#frag")
		return r
	}
	inputs := []string{
		"",
		"plain clean ascii message without secrets",
		"see https://github.com/acme-corp/mega-engine/pull/42 by alice@acme-corp.com",
		"path /Users/alice/src/mega and C:\\Users\\alice\\work on gpu-box-01.ts.net",
		"GPU-Box-Alpha running claude-worker-9 on feat/secret-algo commit deadbeef1234",
		"dashboard https://dash.internal:8443/secret/path?token=xyz#frag ok",
		"日本語と絵文字🚀 on gpu-box-01 by alice-dev",
	}
	for _, level := range []int{1, 2} {
		for _, in := range inputs {
			rFast := setup(level)
			rCur := setup(level)
			gotFast := rFast.scrubText(in)
			runes := []rune(in)
			for cur := 0; cur <= len(runes); cur++ {
				rCheck := setup(level)
				gotCur, mapped := rCheck.scrubTextWithCursor(in, cur)
				if gotCur != gotFast {
					t.Fatalf("level=%d in=%q cur=%d: scrubText=%q != scrubTextWithCursor=%q", level, in, cur, gotFast, gotCur)
				}
				outRunes := len([]rune(gotCur))
				if mapped < 0 || mapped > outRunes {
					t.Fatalf("level=%d in=%q cur=%d: mapped cursor %d out of [0,%d]", level, in, cur, mapped, outRunes)
				}
			}
			_ = rCur
		}
	}

	// Overlapping alias prefixes (e.g. user="user" -> "user-1", user="alice" -> "user-2")
	// must use non-recursive single-pass matching in both scrubText and scrubTextWithCursor,
	// and adding new entities must invalidate cached strings.Replacer instances.
	rOverlapFast := newTuiPrivacyRedactor(1)
	rOverlapFast.user("user")
	rOverlapFast.user("alice")
	if got := rOverlapFast.scrubText("alice"); got != "user-2" {
		t.Fatalf("scrubText overlapping alias = %q, want %q", got, "user-2")
	}
	rOverlapFast.user("charlie")
	if got := rOverlapFast.scrubText("alice and charlie"); got != "user-2 and user-3" {
		t.Fatalf("scrubText after replacer invalidation = %q, want %q", got, "user-2 and user-3")
	}
	for cur := 0; cur <= len("alice and charlie"); cur++ {
		rOverlapCur := newTuiPrivacyRedactor(1)
		rOverlapCur.user("user")
		rOverlapCur.user("alice")
		rOverlapCur.user("charlie")
		gotCur, _ := rOverlapCur.scrubTextWithCursor("alice and charlie", cur)
		if gotCur != "user-2 and user-3" {
			t.Fatalf("cur=%d scrubTextWithCursor = %q, want %q", cur, gotCur, "user-2 and user-3")
		}
	}
}

func Test10WH_FilteredSlicesCachingAndConsistency(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "events", offline: true})
	m.loadLocalInitial(now)

	// Verify filteredEvents("all") returns the backing slice directly without copying.
	m.eventFilterIdx = 0
	allEvs := m.filteredEvents()
	if len(allEvs) != len(m.snap.events) || (len(allEvs) > 0 && &allEvs[0] != &m.snap.events[0]) {
		t.Fatal("filteredEvents('all') should return m.snap.events directly without copying")
	}

	// Cycle through all event filters, PR filters/sorts, and issue filters under privacy 0, 1, 2.
	for _, priv := range []int{0, 1, 2} {
		m.privacy = priv
		for f := range tuiEventFilters {
			m.eventFilterIdx = f
			evs1 := m.filteredEvents()
			evs2 := m.filteredEvents()
			if len(evs1) != len(evs2) {
				t.Fatalf("priv=%d eventFilter=%d inconsistent lengths", priv, f)
			}
			_ = m.renderFrame(120, 36, false)
		}
		for f := range tuiPRFilters {
			for s := range tuiPRSorts {
				m.prFilterIdx = f
				m.prSortIdx = s
				p1 := m.filteredPRs()
				p2 := m.filteredPRs()
				if len(p1) != len(p2) {
					t.Fatalf("priv=%d prFilter=%d sort=%d inconsistent lengths", priv, f, s)
				}
			}
		}
		for f := range tuiIssueFilters {
			m.issueFilterIdx = f
			i1 := m.filteredIssues()
			i2 := m.filteredIssues()
			if len(i1) != len(i2) {
				t.Fatalf("priv=%d issueFilter=%d inconsistent lengths", priv, f)
			}
		}
	}
}

func Test10WH_TickReloadSkipsUnchangedAndDetectsUpdates(t *testing.T) {
	c, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview", privacy: 1, offline: true})
	m.loadLocalInitial(now)
	_ = m.renderFrame(120, 36, false)

	// Unchanged files: reloadOnTick must skip disk reload and advance m.snap.now.
	t2 := now.Add(2 * time.Second)
	if m.reloadOnTick(t2) {
		t.Fatal("expected reloadOnTick to return false when dataset files are unchanged")
	}
	if !m.snap.now.Equal(t2) || !m.redactedSnap.now.Equal(t2) {
		t.Fatalf("expected now=%v on snap and redactedSnap, got %v / %v", t2, m.snap.now, m.redactedSnap.now)
	}

	// Modify ONLY state.json: reloadOnTick must detect change, reload state.json, and keep cached journal pointer.
	origJournalPtr := m.snap.journal
	st, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	st.Headline = "Updated headline after tick"
	t3 := now.Add(4 * time.Second)
	if err := state.Save(c.DataPath("state.json"), st); err != nil {
		t.Fatal(err)
	}
	// Ensure mtime differs even on coarse filesystems.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(c.DataPath("state.json"), future, future)

	if !m.reloadOnTick(t3) {
		t.Fatal("expected reloadOnTick to return true after state.json changed")
	}
	if m.snap.state.Headline != "Updated headline after tick" {
		t.Fatalf("headline = %q, want updated headline", m.snap.state.Headline)
	}
	if m.snap.journal != origJournalPtr {
		t.Fatal("expected unchanged events_journal.json to be served from per-file cache")
	}

	// PR log view unchanged skip + update detection.
	m.openPRView(m.snap.prs[0])
	origLogLines := slices.Clone(m.prViewTail.Lines)
	if m.reloadOnTick(t3.Add(2 * time.Second)) {
		t.Fatal("expected unchanged dataset on tick")
	}
	// Append to active log file and bump mtime.
	logPath := m.prViewLogPath
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("PASS: extra line appended\n")
	_ = f.Close()
	future2 := future.Add(2 * time.Second)
	_ = os.Chtimes(logPath, future2, future2)
	_ = m.reloadOnTick(t3.Add(4 * time.Second))
	if len(m.prViewTail.Lines) <= len(origLogLines) {
		t.Fatalf("expected PR log tail to reload after log append: got %d lines, had %d", len(m.prViewTail.Lines), len(origLogLines))
	}

	// Corrupt state.json mid-session: surfaces error cleanly without panic, recovers when fixed.
	if err := os.WriteFile(c.DataPath("state.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	future3 := future2.Add(2 * time.Second)
	_ = os.Chtimes(c.DataPath("state.json"), future3, future3)
	if !m.reloadOnTick(t3.Add(6 * time.Second)) {
		t.Fatal("expected reloadOnTick to detect corrupted state.json")
	}
	if m.snap.stateErr == "" {
		t.Fatal("expected non-empty stateErr for corrupt state.json")
	}
	_ = m.renderFrame(120, 36, false)

	// Restore valid state.json -> recovers cleanly.
	if err := state.Save(c.DataPath("state.json"), st); err != nil {
		t.Fatal(err)
	}
	future4 := future3.Add(2 * time.Second)
	_ = os.Chtimes(c.DataPath("state.json"), future4, future4)
	if !m.reloadOnTick(t3.Add(8 * time.Second)) {
		t.Fatal("expected reloadOnTick to detect restored state.json")
	}
	if m.snap.stateErr != "" {
		t.Fatalf("expected stateErr cleared after restore, got %q", m.snap.stateErr)
	}
}

func Test10WH_SanitizeTextBadConditionsAndZeroAlloc(t *testing.T) {
	refSanitize := func(s string) string {
		if s == "" {
			return ""
		}
		s = stripAllEscapes(s)
		var b strings.Builder
		b.Grow(len(s))
		for _, r := range s {
			switch {
			case r == '\n' || r == '\r' || r == '\t':
				b.WriteByte(' ')
			case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			default:
				b.WriteRune(r)
			}
		}
		return b.String()
	}

	cases := []string{
		"",
		"clean ASCII 0123456789 !@#$%^&*()_+-=[]{}|;:',.<>/?",
		"clean UTF-8: MAIN RED — PR #42 → ready · 日本語 🚀",
		"\x1b[2J\x1b[31mEvil\x1b[0m\x1b]0;title\x07\x1bPfoo\x1b\\ok",
		"line1\nline2\r\n\tindented\x00\x07\x7fend",
		"c1 control \u0080\u0085\u009f stripped",
		string([]byte{'a', 0xff, 0xfe, 'b'}), // invalid UTF-8
	}
	for _, tc := range cases {
		got := tuiSanitizeText(tc)
		want := refSanitize(tc)
		if got != want {
			t.Errorf("tuiSanitizeText(%q) = %q, want %q", tc, got, want)
		}
	}

	// Verify zero heap allocations on clean ASCII and clean UTF-8 inputs.
	cleanASCII := "Implement feature 1024 on worker-05"
	cleanUTF8 := "MAIN RED: suite-1 failed — PR #42 → worker-05"
	if allocs := testing.AllocsPerRun(100, func() { _ = tuiSanitizeText(cleanASCII) }); allocs != 0 {
		t.Errorf("clean ASCII tuiSanitizeText allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = tuiSanitizeText(cleanUTF8) }); allocs != 0 {
		t.Errorf("clean UTF-8 tuiSanitizeText allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = tuiSanitizeLogLine(cleanASCII) }); allocs != 0 {
		t.Errorf("clean ASCII tuiSanitizeLogLine allocs = %v, want 0", allocs)
	}
}

func Test10WH_DashboardCacheETagGzipSingleflightAndBadConditions(t *testing.T) {
	fx := build10WHHugeFixture(t, 500)
	use10WHDashboardProject(t, fx)
	h := dashboardHandler{readOnly: false}

	// 1. ETag, Cache-Control, Vary, 304 Not Modified, and gzip across all 5 routes.
	for _, route := range []string{"/", "/state.json", "/lifecycle", "/tests", "/efficiency"} {
		req := httptest.NewRequest(http.MethodGet, route, nil)
		req.RequestURI = route
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d", route, rec.Code)
		}
		etag := rec.Header().Get("ETag")
		if !strings.HasPrefix(etag, `W/"`) {
			t.Fatalf("%s ETag=%q, want weak W/\"...\" validator", route, etag)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("%s Cache-Control=%q, want no-cache", route, cc)
		}
		if vary := rec.Header().Get("Vary"); vary != "Accept-Encoding" {
			t.Errorf("%s Vary=%q, want Accept-Encoding", route, vary)
		}
		plainBody := rec.Body.String()

		// 304 on weak ETag, strong-form ETag, comma-list ETag, and wildcard.
		strongForm := strings.TrimPrefix(etag, "W/")
		for _, inm := range []string{etag, strongForm, `"other", ` + etag, "*"} {
			r304 := httptest.NewRequest(http.MethodGet, route, nil)
			r304.RequestURI = route
			r304.Header.Set("If-None-Match", inm)
			rec304 := httptest.NewRecorder()
			h.ServeHTTP(rec304, r304)
			if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
				t.Fatalf("%s If-None-Match=%q: code=%d bodyLen=%d", route, inm, rec304.Code, rec304.Body.Len())
			}
		}

		// Gzip response matches uncompressed body byte-for-byte (when body >= 256B).
		if len(plainBody) >= dashboardGzipMinBytes {
			rGz := httptest.NewRequest(http.MethodGet, route, nil)
			rGz.RequestURI = route
			rGz.Header.Set("Accept-Encoding", "br, gzip;q=1.0, deflate")
			recGz := httptest.NewRecorder()
			h.ServeHTTP(recGz, rGz)
			if recGz.Code != http.StatusOK || recGz.Header().Get("Content-Encoding") != "gzip" {
				t.Fatalf("%s gzip: code=%d enc=%q", route, recGz.Code, recGz.Header().Get("Content-Encoding"))
			}
			if recGz.Body.Len() >= len(plainBody) {
				t.Errorf("%s gzip did not shrink payload: gz=%d plain=%d", route, recGz.Body.Len(), len(plainBody))
			}
			gr, err := gzip.NewReader(bytes.NewReader(recGz.Body.Bytes()))
			if err != nil {
				t.Fatalf("%s gzip.NewReader: %v", route, err)
			}
			decoded, err := io.ReadAll(gr)
			_ = gr.Close()
			if err != nil || string(decoded) != plainBody {
				t.Fatalf("%s gunzipped body mismatch (err=%v)", route, err)
			}

			// gzip;q=0 must NOT send gzip.
			rNoGz := httptest.NewRequest(http.MethodGet, route, nil)
			rNoGz.RequestURI = route
			rNoGz.Header.Set("Accept-Encoding", "gzip;q=0")
			recNoGz := httptest.NewRecorder()
			h.ServeHTTP(recNoGz, rNoGz)
			if recNoGz.Header().Get("Content-Encoding") != "" {
				t.Errorf("%s gzip;q=0 unexpectedly compressed: %q", route, recNoGz.Header().Get("Content-Encoding"))
			}
		}
	}

	// 2. Open question minute-bucket expiry: advancing fake clock by 60s updates displayed age.
	clk := app.Clock.(*FakeClock)
	reqBefore := httptest.NewRequest(http.MethodGet, "/", nil)
	reqBefore.RequestURI = "/"
	recBefore := httptest.NewRecorder()
	h.ServeHTTP(recBefore, reqBefore)
	if !strings.Contains(recBefore.Body.String(), "Open 30m") {
		t.Fatalf("expected 'Open 30m' at initial clock")
	}
	clk.Sleep(time.Minute)
	reqAfter := httptest.NewRequest(http.MethodGet, "/", nil)
	reqAfter.RequestURI = "/"
	recAfter := httptest.NewRecorder()
	h.ServeHTTP(recAfter, reqAfter)
	if !strings.Contains(recAfter.Body.String(), "Open 31m") {
		t.Fatalf("expected 'Open 31m' after 1m clock advance")
	}

	// 3. Abruptly closed client (canceled context) + concurrent 10-client burst on cold cache.
	dashboardInvalidateCache()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var wg sync.WaitGroup
	wg.Add(11)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(canceledCtx)
		req.RequestURI = "/"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
	}()
	for range 10 {
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RequestURI = "/"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent GET / status=%d", rec.Code)
			}
		}()
	}
	wg.Wait()

	// 4. Corrupt state.json returns 500 without poisoning cache; restoring recovers immediately.
	origStateRaw, err := os.ReadFile(statePath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath(), []byte("{broken json"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(statePath(), future, future)

	reqErr := httptest.NewRequest(http.MethodGet, "/state.json", nil)
	reqErr.RequestURI = "/state.json"
	recErr := httptest.NewRecorder()
	h.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("corrupt state.json status=%d, want 500", recErr.Code)
	}

	if err := os.WriteFile(statePath(), origStateRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	future2 := future.Add(2 * time.Second)
	_ = os.Chtimes(statePath(), future2, future2)
	reqOK := httptest.NewRequest(http.MethodGet, "/state.json", nil)
	reqOK.RequestURI = "/state.json"
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("restored state.json status=%d, want 200", recOK.Code)
	}

	// 5. Minimal state.json ({}) falls back cleanly to typed loader with default empty arrays,
	// and null lists normalize to [], while schema-invalid state.json returns 500.
	if err := os.WriteFile(statePath(), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	future3 := future2.Add(2 * time.Second)
	_ = os.Chtimes(statePath(), future3, future3)
	reqMin := httptest.NewRequest(http.MethodGet, "/state.json", nil)
	reqMin.RequestURI = "/state.json"
	recMin := httptest.NewRecorder()
	h.ServeHTTP(recMin, reqMin)
	if recMin.Code != http.StatusOK || !strings.Contains(recMin.Body.String(), `"prs":[]`) {
		t.Fatalf("minimal state.json fallback failed: code=%d body=%q", recMin.Code, recMin.Body.String())
	}

	if err := os.WriteFile(statePath(), []byte(`{"prs":null,"machines":null,"log":null}`), 0o644); err != nil {
		t.Fatal(err)
	}
	future4 := future3.Add(2 * time.Second)
	_ = os.Chtimes(statePath(), future4, future4)
	reqNull := httptest.NewRequest(http.MethodGet, "/state.json", nil)
	reqNull.RequestURI = "/state.json"
	recNull := httptest.NewRecorder()
	h.ServeHTTP(recNull, reqNull)
	if recNull.Code != http.StatusOK || !strings.Contains(recNull.Body.String(), `"prs":[]`) ||
		!strings.Contains(recNull.Body.String(), `"machines":[]`) || !strings.Contains(recNull.Body.String(), `"log":[]`) {
		t.Fatalf("null lists normalization failed: code=%d body=%q", recNull.Code, recNull.Body.String())
	}

	if err := os.WriteFile(statePath(), []byte(`{"prs":{},"machines":[],"log":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	future5 := future4.Add(2 * time.Second)
	_ = os.Chtimes(statePath(), future5, future5)
	reqBadType := httptest.NewRequest(http.MethodGet, "/state.json", nil)
	reqBadType.RequestURI = "/state.json"
	recBadType := httptest.NewRecorder()
	h.ServeHTTP(recBadType, reqBadType)
	if recBadType.Code != http.StatusInternalServerError {
		t.Fatalf("schema-invalid state.json status=%d, want 500", recBadType.Code)
	}

	// Restore original state.json for subsequent checks.
	if err := os.WriteFile(statePath(), origStateRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	future6 := future5.Add(2 * time.Second)
	_ = os.Chtimes(statePath(), future6, future6)
}

func Test10WH_DashboardAndTUIExpiryAndTickSynchronization(t *testing.T) {
	c, proj := buildRichTuiFixture(t)
	const subID = "00000000-0000-0000-0000-000000000001"
	proj.Cfg.AzureBudget.Subscription = subID
	proj.Cfg.AzureBudget.MonthlyCreditUSD = 150
	proj.Cfg.AzureBudget.ExpectedBurnUSDPerDay = 5
	proj.Cfg.Events.IdleMinutes = 20

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	rem := 100.0
	if err := state.WriteJSON(azureBudgetPath(proj), azureBudgetCache{
		Subscription:     subID,
		MonthlyCreditUSD: 150,
		RemainingUSD:     &rem,
		ResetDate:        "2026-12-24",
		FetchedAt:        "2026-12-14T10:00:00Z", // expires at 2026-12-15T10:00:00Z (mid-day)
	}); err != nil {
		t.Fatal(err)
	}

	// Also mark an idle host with idleSince 14m before now (warn threshold = 15m).
	st, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.Cfg.Hosts) == 0 {
		t.Fatal("expected hosts in rich fixture")
	}
	hostKey := proj.Cfg.Hosts[0].Key
	proj.Cfg.Hosts[0].IdleAlert = true
	idleSince := float64(now.Add(-14 * time.Minute).Unix())
	if st.HostIdle == nil {
		st.HostIdle = map[string]*state.IdleEpisode{}
	}
	st.HostIdle[hostKey] = &state.IdleEpisode{Since: &idleSince, ID: "idle-test"}
	if st.Hosts[hostKey] != nil {
		st.Hosts[hostKey].Reachable = true
		st.Hosts[hostKey].Leases = nil
	}
	for i := range st.Certs {
		if st.Certs[i].Host == hostKey && st.Certs[i].Status == "running" {
			st.Certs[i].Status = "pass"
		}
	}
	for i := range st.Runs {
		if st.Runs[i].Host == hostKey && st.Runs[i].Status == "running" {
			st.Runs[i].Status = "ok"
		}
	}
	for i := range st.Agents {
		if st.Agents[i].Machine == hostKey && agentWorking(&st.Agents[i]) {
			st.Agents[i].Status = "done"
		}
	}
	if err := state.Save(c.DataPath("state.json"), st); err != nil {
		t.Fatal(err)
	}

	// 1. Dashboard Azure 24h freshness expiry (same UTC day before/after 10:00Z on 2026-12-15,
	// with no open questions or active agents so minute-bucket is off).
	if err := state.SaveQuestions(c.DataPath("questions.json"), []state.Question{}); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveQuestions(c.DataPath("agent_questions.json"), []state.Question{}); err != nil {
		t.Fatal(err)
	}
	oldP := P
	oldApp := app
	P = proj
	a := *app
	clk := NewFakeClock(time.Date(2026, 12, 15, 9, 59, 0, 0, time.UTC))
	a.Clock = clk
	app = &a
	t.Cleanup(func() {
		P = oldP
		app = oldApp
	})
	dashboardInvalidateCache()
	h := dashboardHandler{readOnly: true}
	req1 := httptest.NewRequest(http.MethodGet, "/", nil)
	req1.RequestURI = "/"
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if !strings.Contains(rec1.Body.String(), "Azure: estimated") {
		t.Fatalf("expected estimated Azure credit at 09:59Z, got body without it")
	}
	clk.Sleep(2 * time.Minute) // 10:01Z: still same UTC day, past 24h freshness deadline!
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RequestURI = "/"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if !strings.Contains(rec2.Body.String(), "Azure credit estimate: stale") {
		t.Fatalf("expected stale Azure estimate after 24h freshness expiry on same UTC day")
	}

	// 2. TUI unchanged-file ticks update idle h.Task, IdleWarn, redactedSnap.hosts, and snap.azure.
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview", privacy: 1, offline: true})
	m.devBar = ""
	m.loadLocalInitial(now)
	_ = m.renderFrame(120, 36, false)

	// Advance 2m -> idle 16m (>= 15m warn threshold), unchanged files.
	tWarn := now.Add(2 * time.Minute)
	if m.reloadOnTick(tWarn) {
		t.Fatal("expected unchanged tick")
	}
	if m.snap.hosts[0].Task != "idle 16m" || !m.snap.hosts[0].IdleWarn {
		t.Fatalf("snap host[0] not updated: task=%q warn=%v", m.snap.hosts[0].Task, m.snap.hosts[0].IdleWarn)
	}
	if m.redactedSnap.hosts[0].Task != "idle 16m" || !m.redactedSnap.hosts[0].IdleWarn {
		t.Fatalf("redactedSnap host[0] not synced: task=%q warn=%v", m.redactedSnap.hosts[0].Task, m.redactedSnap.hosts[0].IdleWarn)
	}
	if m.snap.azure.DaysToReset != 10 {
		t.Fatalf("initial azure DaysToReset=%d, want 10", m.snap.azure.DaysToReset)
	}

	// Advance past midnight (2026-12-15T09:00:00Z): DaysToReset drops 10 -> 9 without file change.
	tNextDay := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	if m.reloadOnTick(tNextDay) {
		t.Fatal("expected unchanged tick")
	}
	if m.snap.azure.Status != "estimated" || m.snap.azure.DaysToReset != 9 || m.redactedSnap.azure.DaysToReset != 9 {
		t.Fatalf("day-boundary azure refresh failed: snap=%+v redacted=%+v", m.snap.azure, m.redactedSnap.azure)
	}

	// Advance past 24h freshness (2026-12-15T10:01:00Z): Status becomes stale without file change.
	tStale := time.Date(2026, 12, 15, 10, 1, 0, 0, time.UTC)
	if m.reloadOnTick(tStale) {
		t.Fatal("expected unchanged tick")
	}
	if m.snap.azure.Status != "stale" || m.redactedSnap.azure.Status != "stale" {
		t.Fatalf("freshness-boundary azure refresh failed: snap=%+v redacted=%+v", m.snap.azure, m.redactedSnap.azure)
	}

	// 3. PR view log rediscovery when state.json adds a reference to an existing retry-*.log
	// without modifying the logs directory mtime.
	logsDir := c.DataPath("logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	retryLog := filepath.Join(logsDir, "retry-existing.log")
	if err := os.WriteFile(retryLog, []byte("retry log line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.openPRView(m.snap.prs[0])
	origLogCount := len(m.prViewLogs)
	st.PRs[0].Note = "see retry-existing.log"
	if err := state.Save(c.DataPath("state.json"), st); err != nil {
		t.Fatal(err)
	}
	futureState := time.Now().Add(4 * time.Second)
	_ = os.Chtimes(c.DataPath("state.json"), futureState, futureState)
	if !m.reloadOnTick(tStale.Add(2 * time.Second)) {
		t.Fatal("expected reloadOnTick to detect state.json note update")
	}
	if len(m.prViewLogs) <= origLogCount {
		t.Fatalf("expected PR view logs to rediscover retry-existing.log after note update: got %d, had %d", len(m.prViewLogs), origLogCount)
	}
}

func Test10WH_GitHeadPureGoWorktreeAndEdgeCases(t *testing.T) {
	// 1. Standard .git directory with loose ref.
	repoDir := t.TempDir()
	subDir := filepath.Join(repoDir, "a", "b")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, ".git", "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	const fullSHA = "0123456789abcdef0123456789abcdef01234567"
	_ = os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("ref: refs/heads/feat/fast-start\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, ".git", "refs", "heads", "feat"), nil, 0o644) // ensure nested branch works
	_ = os.Remove(filepath.Join(repoDir, ".git", "refs", "heads", "feat"))
	_ = os.MkdirAll(filepath.Join(repoDir, ".git", "refs", "heads", "feat"), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, ".git", "refs", "heads", "feat", "fast-start"), []byte(fullSHA+"\n"), 0o644)

	br, sha, ok := lookupGitHeadInDir(subDir, "")
	if !ok || br != "feat/fast-start" || sha != fullSHA[:12] {
		t.Fatalf("standard repo: got (%q, %q, %v)", br, sha, ok)
	}
	br2, sha2, ok2 := lookupGitHeadInDir(subDir, fullSHA[:12])
	if !ok2 || br2 != "feat/fast-start" || sha2 != "" {
		t.Fatalf("standard repo expectedRev match: got (%q, %q, %v)", br2, sha2, ok2)
	}
	if _, _, ok3 := lookupGitHeadInDir(subDir, "deadbeef0000"); ok3 {
		t.Fatal("expected expectedRev mismatch to return ok=false")
	}

	// 2. Linked worktree (.git file with gitdir: + commondir + packed-refs).
	mainGit := filepath.Join(t.TempDir(), "main.git")
	wtGit := filepath.Join(mainGit, "worktrees", "wt1")
	wtDir := filepath.Join(t.TempDir(), "my-wt")
	if err := os.MkdirAll(wtGit, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	const packedSHA = "fedcba9876543210fedcba9876543210fedcba98"
	_ = os.WriteFile(filepath.Join(mainGit, "packed-refs"), []byte("# pack-refs with: peeled\n"+packedSHA+" refs/heads/perf/packed-branch\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGit, "commondir"), []byte("../..\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGit, "HEAD"), []byte("ref: refs/heads/perf/packed-branch\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGit+"\n"), 0o644)

	wbr, wsha, wok := lookupGitHeadInDir(filepath.Join(wtDir, "nested"), "")
	if !wok || wbr != "perf/packed-branch" || wsha != packedSHA[:12] {
		t.Fatalf("linked worktree packed-refs: got (%q, %q, %v)", wbr, wsha, wok)
	}

	// 3. Detached HEAD.
	_ = os.WriteFile(filepath.Join(wtGit, "HEAD"), []byte(fullSHA+"\n"), 0o644)
	dbr, dsha, dok := lookupGitHeadInDir(wtDir, "")
	if !dok || dbr != "" || dsha != fullSHA[:12] {
		t.Fatalf("detached HEAD: got (%q, %q, %v)", dbr, dsha, dok)
	}

	// 4. Corrupt .git file & non-git directory degrade cleanly.
	badDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(badDir, ".git"), []byte("not-a-gitdir-pointer\n"), 0o644)
	if _, _, ok := lookupGitHeadInDir(badDir, ""); ok {
		t.Fatal("corrupt .git file should return ok=false")
	}
	nonGit := t.TempDir()
	if _, _, ok := lookupGitHeadInDir(nonGit, ""); ok {
		t.Fatal("non-git temp dir should return ok=false")
	}

	// 5. Dirty detection fallback in a real temp git repo + traversal guard.
	if _, _, ok := lookupGitHeadInDir(repoDir, ""); ok {
		// Ensure path-traversal ref names are rejected.
		_ = os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("ref: ../outside\n"), 0o644)
		if _, _, badOK := lookupGitHeadInDir(subDir, ""); badOK {
			t.Fatal("expected traversal ref name to fail")
		}
		_ = os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("ref: refs\\heads\\main\n"), 0o644)
		if _, _, badOK := lookupGitHeadInDir(subDir, ""); badOK {
			t.Fatal("expected backslash ref name to fail")
		}
	}
	if _, err := exec.LookPath("git"); err == nil {
		realRepo := t.TempDir()
		runGit := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", realRepo}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v (%s)", args, err, out)
			}
		}
		runGit("init", "-b", "main")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test")
		tracked := filepath.Join(realRepo, "hello.txt")
		_ = os.WriteFile(tracked, []byte("v1\n"), 0o644)
		runGit("add", "hello.txt")
		runGit("commit", "-m", "init")
		if lookupGitDirtyInDir(realRepo) {
			t.Fatal("clean repo reported dirty")
		}
		_ = os.WriteFile(tracked, []byte("v2\n"), 0o644)
		if !lookupGitDirtyInDir(realRepo) {
			t.Fatal("modified tracked file not detected as dirty")
		}
	}
}
