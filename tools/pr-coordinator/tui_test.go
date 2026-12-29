package prcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func setTuiTestHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, ".local", "state"))
}

// buildRichTuiFixture populates a Fixture with realistic PRs, triage, train,
// graph conflicts, hosts, leases, certs, runs, agents, questions, events,
// runner history, lifecycle, azure budget, locks, and PR log files.
func buildRichTuiFixture(t *testing.T) (*Fixture, *Project) {
	t.Helper()
	c := NewFixture(t)
	c.WriteConfig(fmt.Sprintf(`
[github]
repo = "acme-corp/secret-engine"
owner = "alice-dev"
tracked_authors = ["bob-bot"]
base_branch = "main"

[paths]
checkout = %s
worktree_root = %s

[dashboard]
runner_limit = 20
show_agent_questions = true

[azure_budget]
subscription = "00000000-0000-0000-0000-000000000001"
monthly_credit_usd = 200.0
expected_burn_usd_per_day = 5.0

[labels]
priority = "priority"
land_asap = "land-asap"
hands_off = "hands-off"
machine_prefix = "machine:"
creator_only = "creator-only"

[events]
idle_minutes = 20
supervisor_idle_minutes = 30

[hosts.macbook]
display = "MacBook-Pro"
platform = "darwin/arm64"
cores = 12
slots = 2
roles = ["coord", "cert"]
cert_priority = "high"
remote_agents = true
idle_alert = false
dashboard = true

[hosts.gpu-box-01]
display = "GPU-Box-Alpha"
platform = "linux/x86_64"
ssh = "gpu-box-01.ts.net"
cores = 16
slots = 3
roles = ["cert", "rt", "agent"]
cert_priority = "high"
remote_agents = true
idle_alert = true
dashboard = true

[hosts.win-node-02]
display = "WinNode-Beta"
platform = "windows/x86_64"
ssh = "win-node-02.local"
cores = 8
slots = 1
roles = ["cert"]
idle_alert = true
dashboard = true
`, jsonQuote(c.Checkout), jsonQuote(c.Root)))

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c.Clock = NewFakeClock(now)
	c.Clock.Limit = 7 * 24 * time.Hour
	obsAt := float64(now.Add(-2 * time.Minute).Unix())
	idleSince := float64(now.Add(-18 * time.Minute).Unix())

	graphRaw, _ := json.Marshal(Graph{
		At: "2026-12-14 11:58",
		Nodes: []GraphNode{
			{N: 101, Title: "Refactor secret payment pipeline", Queue: ptr("QUEUED"), Merge: ptr("CLEAN"), Holder: true, Labels: []string{"priority"}},
			{N: 102, Title: "Fix flaky GPU memory allocator", Merge: ptr("DIRTY")},
			{N: 103, Title: "Add draft telemetry exporter", Draft: true, Merge: ptr("CLEAN")},
		},
		Conflicts: []GraphConflict{
			{A: 101, B: 102, Files: []string{"internal/billing/ledger.go", "internal/gpu/pool.go"}},
		},
		Waits: []GraphWait{
			{From: 102, To: 101},
		},
	})

	st := &state.State{
		Updated:  "2026-12-14 11:59",
		Headline: "Landing secret-engine release with alice@acme-corp.com on /Users/alice/src/secret",
		PRs: []state.PR{
			{Number: 101, Title: "Refactor secret payment pipeline", Stage: "queued", Machine: "gpu-box-01", Note: "In merge queue; retry log retry-101-cert.log"},
			{Number: 102, Title: "Fix flaky GPU memory allocator", Stage: "conflict", Machine: "win-node-02", Note: "Conflicts with #101 on ledger.go"},
			{Number: 103, Title: "Add draft telemetry exporter", Stage: "draft", Machine: "macbook", Note: "Waiting for Copilot review"},
			{Number: 104, Title: "Previously merged hotfix", Stage: "merged", Machine: "macbook", Note: "Landed cleanly"},
		},
		Certs: []state.Cert{
			{PR: 101, Target: "linux-unit", Status: "passed", SHA: "deadbeef1", Host: "gpu-box-01", At: "2026-12-14 11:50", PID: state.NumberID(4242)},
			{PR: 101, Target: "win-smoke", Status: "running", SHA: "deadbeef1", Host: "win-node-02", At: "2026-12-14 11:55", PID: state.NumberID(9001)},
			{PR: 102, Target: "linux-unit", Status: "failed", SHA: "cafe00001", Host: "gpu-box-01", At: "2026-12-14 11:40", PID: state.NumberID(3131)},
		},
		Agents: []state.Agent{
			{Name: "claude-worker-9", Status: "working", Started: "2026-12-14 11:00", At: "2026-12-14 11:58", PR: "#502", Task: "Implementing GPU fix", Machine: "gpu-box-01"},
		},
		Runs: []state.Run{
			{ID: "rt-77", Status: "running", Started: "2026-12-14 11:52", At: "2026-12-14 11:58", Host: "gpu-box-01", Cmd: "pytest tests/gpu", Label: "pr-102-gpu"},
		},
		Hosts: map[string]*state.Host{
			"macbook": {
				Reachable: true,
				Summary:   "coordinator active",
				Leases: []state.Lease{
					{ID: "L1", State: "held", Cores: 4, Mem: "8G", Minutes: state.Minutes{N: 12}, Label: "pr-coord dashboard", Unit: "coord-unit"},
				},
			},
			"gpu-box-01": {
				Reachable: true,
				Locks:     []string{"gpu0"},
				Leases: []state.Lease{
					{ID: "L2", State: "held", Cores: 12, Mem: "32G", Minutes: state.Minutes{N: 25}, Label: "cert-pr-101 linux", Detached: true, Warnings: []string{"high-mem"}},
				},
			},
			"win-node-02": {
				Reachable: true,
				Summary:   "idle",
			},
		},
		HostsAt:         "2026-12-14 11:58",
		HostsObservedAt: &obsAt,
		ControllerLocks: []string{"gpu-box-01"},
		HostIdle: map[string]*state.IdleEpisode{
			"win-node-02": {Since: &idleSince, ID: "idle-win-1"},
		},
		Graph: graphRaw,
		Runners: &state.RunnerUsage{
			Running: map[string]float64{"linux": 8, "windows": 3},
			Waiting: map[string]float64{"linux": 2},
			At:      "2026-12-14 11:58",
		},
		RunnerHistory: []state.RunnerSample{
			{At: "11:30", Running: 4, Waiting: 0},
			{At: "11:40", Running: 9, Waiting: 1},
			{At: "11:50", Running: 14, Waiting: 4},
			{At: "11:58", Running: 11, Waiting: 2},
		},
		Log: []state.LogEntry{
			{At: "2026-12-14 11:40", Text: "Started cert on gpu-box-01.ts.net for #101"},
			{At: "2026-12-14 11:55", Text: "Enqueued #101 by alice-dev"},
		},
	}
	if err := state.Save(c.DataPath("state.json"), st); err != nil {
		t.Fatal(err)
	}

	// triage.jsonl (with one intentionally partial trailing line to prove resilience).
	triageRows := []TriageRow{
		{
			N: 101, Author: ptr("alice-dev"), Title: "Refactor secret payment pipeline",
			Stack: &TriageStack{Number: 7, Position: 1, Size: 2},
			Merge: "CLEAN", Mergeable: "MERGEABLE", Head: "deadbeef123456", Branch: "feat/top-secret-algo",
			Unresolved: 0, CopilotOnHead: true, CopilotReviews: 2,
			Local:  map[string]string{"local-ci/linux-unit": "SUCCESS", "local-ci/win-smoke": "PENDING"},
			Rollup: ptr("SUCCESS"), Auto: true, Queue: ptr("QUEUED"),
			Labels: []string{"priority", "machine:gpu-box-01"}, Issues: []int{501},
		},
		{
			N: 102, Author: ptr("bob-bot"), Title: "Fix flaky GPU memory allocator",
			Merge: "DIRTY", Mergeable: "CONFLICTING", Head: "cafe0000123456", Branch: "fix/gpu-oom-secret",
			Unresolved: 2, CopilotOnHead: false, CopilotReviews: 5,
			Local:   map[string]string{"local-ci/linux-unit": "FAILURE"},
			Failing: []string{"CI / gpu-tests", "CI / lint"},
			Rollup:  ptr("FAILURE"), Labels: []string{"bug"}, Issues: []int{502},
		},
		{
			N: 103, Author: ptr("alice-dev"), Title: "Add draft telemetry exporter",
			Draft: true, Merge: "CLEAN", Head: "abcd1234999999", Branch: "draft/telemetry-secret",
			Rollup: ptr("PENDING"),
		},
	}
	var triageBuf strings.Builder
	for _, row := range triageRows {
		b, _ := state.Marshal(row)
		triageBuf.Write(b)
		triageBuf.WriteByte('\n')
	}
	triageBuf.WriteString(`{"n": 999, "title": "truncated partial line`) // partial writer tolerance
	c.WriteFile(c.DataPath("triage.jsonl"), triageBuf.String())

	// train.json
	if err := state.SaveTrain(c.DataPath("train.json"), []state.TrainEntry{
		{PR: 101, Head: "deadbeef123456", Worktree: "/Users/alice/wt/pr-101", Stage: "queued", Note: "see retry-101-cert.log"},
		{PR: 102, Head: "cafe0000123456", Worktree: "/Users/alice/wt/pr-102", Stage: "waiting-capacity", Note: "waiting on runner slot"},
	}); err != nil {
		t.Fatal(err)
	}

	// questions.json & agent_questions.json
	if err := state.SaveQuestions(c.DataPath("questions.json"), []state.Question{
		{ID: state.NumberID(1), PR: "#101", Question: "Approve $142.50 budget override for alice@acme-corp.com?", Default: "skip cloud run", Blocks: "PR #101 merge", Asked: "2026-12-14T11:30:00Z"},
		{ID: state.NumberID(2), PR: "#104", Question: "Use squash merge?", Answer: "yes", Asked: "2026-12-14T10:00:00Z", AnsweredAt: "2026-12-14 10:05"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveQuestions(c.DataPath("agent_questions.json"), []state.Question{
		{ID: state.TextID("aq-1"), Agent: "claude-worker-9", PR: "#102", Question: "Rebase onto main before cert?", Default: "rebase", Blocks: "cert-pr 102", Asked: "2026-12-14T11:45:00Z"},
	}); err != nil {
		t.Fatal(err)
	}

	// events_journal.json
	journal := Journal{
		Events: []Event{
			{ID: "main:abc:ci", At: "2026-12-14T11:10:00Z", Message: "MAIN RED: 'gpu-suite' failed on main deadbeef1 — https://github.com/acme-corp/secret-engine/runs/99"},
			{ID: "owner-resume:1", At: "2026-12-14T11:20:00Z", Message: "OWNER-RESUME: owner prompted the supervisor after 45 min without a heartbeat"},
			{ID: "review-rounds:102", At: "2026-12-14T11:50:00Z", Message: "REVIEW ESCALATION: PR #102 has 5 Copilot review rounds — https://github.com/acme-corp/secret-engine/pull/102"},
		},
		Consumers: map[string]Consumer{
			"supervisor": {Cursor: 1, LastConsumed: "2026-12-14T11:15:00Z"},
		},
		Supervisor: &Supervisor{
			LastHeartbeat: "2026-12-14T11:15:00Z", // 45 min stale (> 30m)
		},
	}
	if err := state.WriteJSON(c.DataPath(eventsJournal), journal); err != nil {
		t.Fatal(err)
	}

	// lifecycle.json
	endT := int(now.Unix())
	startT := endT - 900
	if err := state.WriteJSON(c.DataPath("lifecycle.json"), lcSnapshot{
		Generated: endT,
		ReviewRounds: []lcReviewRound{
			{PR: 101, Rounds: 2},
			{PR: 102, Rounds: 5},
		},
		PRs: []*lcSeries{
			{
				Number: 101,
				Title:  "Refactor secret payment pipeline",
				State:  "open",
				Segments: []lcSegment{
					{Phase: "cert", Start: startT, End: &endT, Status: "passed"},
				},
				Waste: []lcWaste{
					{Kind: "rerun", Label: "flaky", Count: 1},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// azure-budget.json
	remUSD := 142.50
	if err := state.WriteJSON(c.DataPath("azure-budget.json"), azureBudgetCache{
		Subscription:     "00000000-0000-0000-0000-000000000001",
		MonthlyCreditUSD: 200.0,
		RemainingUSD:     &remUSD,
		ResetDate:        "2026-12-28",
		FetchedAt:        "2026-12-14T10:00:00+00:00",
	}); err != nil {
		t.Fatal(err)
	}

	// locks/hold & locks/lane.holders
	c.WriteFile(c.DataPath("locks", "hold"), "fast-track #101\n")
	c.WriteFile(c.DataPath("locks", "lane.holders"), "101 1765710000\n")

	// Logs for PR #101.
	c.WriteFile(c.DataPath("logs", "cert-101-linux-unit-deadbeef1.log"),
		"step 1: preparing /Users/alice/src/secret on gpu-box-01.ts.net\nstep 2: running unit tests\nPASS: all 42 tests passed\n")
	c.WriteFile(c.DataPath("logs", "retry-101-cert.log"),
		"retry attempt 1: transient timeout on win-node-02.local\nWARN: retrying\n")
	c.WriteFile(c.DataPath("logs", "stack-merge-101-20261214.json"),
		`{"pr":101,"status":"queued"}`+"\n")

	proj, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, Required: true, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	return c, proj
}

func assertFrameGeometry(t *testing.T, label, frame string, w, h int) {
	t.Helper()
	lines := strings.Split(frame, "\n")
	if len(lines) != h {
		t.Fatalf("%s (%dx%d): got %d lines, want %d", label, w, h, len(lines), h)
	}
	for i, l := range lines {
		if got := tuiVisibleWidth(l); got != w {
			t.Fatalf("%s (%dx%d) line %d: visible width = %d, want %d\nline=%q", label, w, h, i+1, got, w, stripANSI(l))
		}
	}
}

// ---------------------------------------------------------------- 1. Braille & styling invariants

func TestTuiBrailleAndStylingInvariants(t *testing.T) {
	// tuiNiceTop
	for _, tc := range []struct{ in, want float64 }{
		{0, 1}, {-5, 1}, {math.NaN(), 1}, {1, 1}, {1.2, 2}, {2.1, 2.5}, {3.7, 5}, {7.5, 10}, {21, 25}, {65, 100},
	} {
		if got := tuiNiceTop(tc.in); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("tuiNiceTop(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}

	// ResampleSeries: NaN resilience, downsample peak preservation, upsample.
	down := ResampleSeries([]float64{1, 10, 2, math.NaN(), 3, 20}, 2)
	if len(down) != 2 || down[0] != 10 || down[1] != 20 {
		t.Fatalf("downsample peak preservation failed: %v", down)
	}
	up := ResampleSeries([]float64{0, 10}, 5)
	if len(up) != 5 || math.Abs(up[2]-5) > 1e-9 {
		t.Fatalf("upsample linear interpolation failed: %v", up)
	}

	// RenderBrailleGraph & cursor crosshair exact width/height.
	for _, useColor := range []bool{false, true} {
		lines := RenderBrailleGraphWithCursor([]float64{0, 2, 5, 10, 3, 8}, 10, 20, 4, tuiGradCPU, useColor, 7)
		if len(lines) != 4 {
			t.Fatalf("expected 4 rows, got %d", len(lines))
		}
		for i, l := range lines {
			if got := tuiVisibleWidth(l); got != 20 {
				t.Fatalf("braille color=%v row %d width=%d, want 20", useColor, i, got)
			}
		}
	}

	// tuiGradMeter exact width.
	for _, useColor := range []bool{false, true} {
		for _, frac := range []float64{-0.2, 0, 0.35, 0.5, 1.0, 1.4, math.NaN()} {
			m := tuiGradMeter(frac, 12, tuiGradQuotaRem, useColor)
			if got := tuiVisibleWidth(m); got != 12 {
				t.Fatalf("tuiGradMeter(%v, color=%v) width=%d, want 12", frac, useColor, got)
			}
		}
	}

	// tuiSectionRule exact width across tiny to wide widths.
	for _, useColor := range []bool{false, true} {
		for _, w := range []int{8, 16, 36, 80, 140} {
			r := tuiSectionRule("PR #101 · Refactor", "FOLLOW · 12KB", w, useColor)
			if got := tuiVisibleWidth(r); got != w {
				t.Fatalf("tuiSectionRule(w=%d, color=%v) visible width=%d", w, useColor, got)
			}
		}
	}

	// tuiSelectRow preserves inner ANSI codes.
	pal := makeTuiPalette(true)
	row := " #101  " + pal.green + "ready" + pal.reset + "  title"
	sel := tuiSelectRow(row, true, pal)
	if !strings.Contains(sel, "▸") || !strings.Contains(sel, pal.green+"ready"+pal.reset) {
		t.Fatalf("tuiSelectRow did not preserve inner ANSI color: %q", sel)
	}
}

// ---------------------------------------------------------------- 2. Mouse decoding & hit-testing

func TestTuiMouseParsingAndHitTesting(t *testing.T) {
	// SGR press + release + wheel + right-click.
	evs := tuiDecodeKeys("\x1b[<0;25;2M\x1b[<0;25;2m\x1b[<65;10;5M\x1b[<2;10;5M")
	if len(evs) != 4 {
		t.Fatalf("expected 4 SGR events, got %d", len(evs))
	}
	if evs[0].kind != keyMouse || evs[0].mouseBtn != 0 || evs[0].mouseCol != 25 || evs[0].mouseRow != 2 || evs[0].mouseRelease {
		t.Fatalf("unexpected SGR press: %+v", evs[0])
	}
	if !evs[1].mouseRelease {
		t.Fatalf("expected release on second event: %+v", evs[1])
	}
	if evs[2].mouseBtn != 65 {
		t.Fatalf("expected wheel down (65): %+v", evs[2])
	}
	if evs[3].mouseBtn != 2 {
		t.Fatalf("expected right click (2): %+v", evs[3])
	}

	// X10 mouse decoding.
	x10 := "\x1b[M" + string([]byte{32 + 0, 32 + 12, 32 + 4})
	xevs := tuiDecodeKeys(x10)
	if len(xevs) != 1 || xevs[0].kind != keyMouse || xevs[0].mouseCol != 12 || xevs[0].mouseRow != 4 || xevs[0].mouseRelease {
		t.Fatalf("unexpected X10 decode: %+v", xevs)
	}

	// End-to-end hit-testing on a rendered frame.
	_, proj := buildRichTuiFixture(t)
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview"})
	m.devBar = "" // deterministic tabRow
	m.snap = tuiLoadLocalSnapshot(proj, false, time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	_ = m.renderFrame(120, 36, false)

	// Click on tab 2:PRs.
	prZone := m.layout.tabZones[tuiTabPRs]
	if prZone.start <= 0 {
		t.Fatalf("tab 2 zone not populated: %+v", m.layout.tabZones)
	}
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: prZone.start, mouseRow: m.layout.tabRow})
	if m.tab != tuiTabPRs {
		t.Fatalf("click on tab 2 zone switched to %v, want PRs", m.tab)
	}

	// Re-render PRs tab, click second row to select, click again to open full-screen PR view.
	_ = m.renderFrame(120, 36, false)
	if m.layout.listCount < 2 {
		t.Fatalf("expected >=2 PR rows, got %d", m.layout.listCount)
	}
	secondRow := m.layout.listStartRow + 1
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 5, mouseRow: secondRow})
	if m.cursor[tuiTabPRs] != 1 || m.prViewOpen {
		t.Fatalf("first click should select row 1 without opening PR view: cursor=%d open=%v", m.cursor[tuiTabPRs], m.prViewOpen)
	}
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 5, mouseRow: secondRow})
	if !m.prViewOpen {
		t.Fatal("second click on selected PR row should open full-screen PR view")
	}

	// Wheel down inside PR log view pauses follow; right-click closes PR view.
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 65, mouseCol: 10, mouseRow: 10})
	if m.prViewFollow {
		t.Fatal("wheel scroll should pause log follow")
	}
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 2, mouseCol: 10, mouseRow: 10})
	if m.prViewOpen {
		t.Fatal("right-click should close full-screen PR view")
	}

	// Verify Events tab row click selects exact row (no off-by-one).
	m.tab = tuiTabEvents
	_ = m.renderFrame(120, 36, false)
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 5, mouseRow: m.layout.listStartRow + 1})
	if m.cursor[tuiTabEvents] != 1 {
		t.Fatalf("events row click cursor=%d, want 1", m.cursor[tuiTabEvents])
	}
}

// ---------------------------------------------------------------- 3. Privacy redaction 0/1/2 + border alignment

func TestTuiPrivacyRedactionAndBorderAlignment(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview"})
	m.devBar = "prcoord-tui - abc1234* - 2026-12-14 12:00 UTC"
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	m.snap.issues = []tuiIssueRow{
		{
			Number: 501, Title: "Secret payment outage", Author: "alice-dev",
			Labels: []string{"priority", "machine:gpu-box-01"}, AssignedHost: "gpu-box-01",
			Eligibility: "PRIORITY", URL: "https://github.com/acme-corp/secret-engine/issues/501",
		},
	}
	m.snap.issuesSource = "github"
	m.snap.issuesLoaded = true

	origHeadline := m.snap.state.Headline
	origRepo := m.snap.repo

	level1Secrets := []string{
		"gadgets",
		"acme-corp",
		"secret-engine",
		"MacBook-Pro",
		"GPU-Box-Alpha",
		"gpu-box-01",
		"gpu-box-01.ts.net",
		"win-node-02.local",
		"feat/top-secret-algo",
		"alice-dev",
		"claude-worker-9",
		"alice@acme-corp.com",
		"/Users/alice/src/secret",
		"prcoord-tui",
		"abc1234",
	}
	level2Secrets := append(append([]string{}, level1Secrets...),
		"Refactor secret payment pipeline",
		"Secret payment outage",
		"Landing secret-engine release",
		"Approve $142.50 budget override",
		"deadbeef1",
		"$142.50",
		"all 42 tests passed",
	)

	checkPrivacy := func(level int, secrets []string) {
		m.privacy = level
		for _, tab := range []tuiTab{tuiTabOverview, tuiTabPRs, tuiTabIssues, tuiTabHosts, tuiTabEvents} {
			m.tab = tab
			m.detailOpen[tab] = true
			for _, useColor := range []bool{false, true} {
				frame := m.renderFrame(120, 36, useColor)
				assertFrameGeometry(t, fmt.Sprintf("privacy=%d tab=%d color=%v", level, tab, useColor), frame, 120, 36)
				plain := stripANSI(frame)
				for _, secret := range secrets {
					if strings.Contains(plain, secret) {
						t.Errorf("privacy=%d tab=%s leaked %q\nframe:\n%s", level, tuiTabNames[tab], secret, plain)
					}
				}
				// Verify every box line keeps a valid box border at exact width-1.
				for li, line := range strings.Split(plain, "\n") {
					if strings.HasPrefix(line, "│") && !strings.HasSuffix(line, "│") && !strings.HasSuffix(line, "╮") && !strings.HasSuffix(line, "╯") && !strings.HasSuffix(line, " ") {
						t.Errorf("privacy=%d tab=%s line %d box right border misaligned: %q", level, tuiTabNames[tab], li+1, line)
					}
					if strings.HasPrefix(line, "╭") && !strings.HasSuffix(line, "╮") && !strings.HasSuffix(line, "│") && !strings.HasSuffix(line, "╯") {
						t.Errorf("privacy=%d tab=%s line %d box top border misaligned: %q", level, tuiTabNames[tab], li+1, line)
					}
				}
			}
		}
		// Also check Full-Screen PR Log View under privacy.
		m.tab = tuiTabPRs
		m.openPRView(m.snap.prs[0])
		frame := m.renderFrame(120, 36, true)
		assertFrameGeometry(t, fmt.Sprintf("privacy=%d prview", level), frame, 120, 36)
		plain := stripANSI(frame)
		for _, secret := range secrets {
			if strings.Contains(plain, secret) {
				t.Errorf("privacy=%d prview leaked %q\nframe:\n%s", level, secret, plain)
			}
		}
		m.prViewOpen = false
	}

	checkPrivacy(1, level1Secrets)
	checkPrivacy(2, level2Secrets)

	// Live snapshot must remain completely unmutated.
	if m.snap.state.Headline != origHeadline || m.snap.repo != origRepo {
		t.Fatalf("privacy rendering mutated live snapshot: headline=%q repo=%q", m.snap.state.Headline, m.snap.repo)
	}

	// Verify tuiMaskMoneyLine preserves exact visible width.
	origLine := "│ Azure: ████████ $142.50 left │"
	masked := tuiMaskMoneyLine(origLine)
	if utf8.RuneCountInString(masked) != utf8.RuneCountInString(origLine) || strings.Contains(masked, "142.50") || !strings.Contains(masked, "$***") {
		t.Fatalf("tuiMaskMoneyLine width/mask mismatch: %q -> %q", origLine, masked)
	}
}

// ---------------------------------------------------------------- 4. Multi-viewport matrix & resilience

func TestTuiViewportMatrixAndResilience(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	viewports := [][2]int{
		{36, 20},
		{44, 24},
		{80, 24},
		{120, 36},
		{160, 48},
	}

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)

	for _, vp := range viewports {
		w, h := vp[0], vp[1]
		for _, tab := range []tuiTab{tuiTabOverview, tuiTabPRs, tuiTabIssues, tuiTabHosts, tuiTabEvents} {
			m.tab = tab
			m.showHelp = false
			m.prViewOpen = false
			for _, openDrawer := range []bool{false, true} {
				m.detailOpen[tab] = openDrawer
				for _, useColor := range []bool{false, true} {
					frame := m.renderFrame(w, h, useColor)
					assertFrameGeometry(t, fmt.Sprintf("tab=%s drawer=%v color=%v", tuiTabNames[tab], openDrawer, useColor), frame, w, h)
				}
			}
		}
		// Help overlay
		m.showHelp = true
		assertFrameGeometry(t, "help", m.renderFrame(w, h, true), w, h)
		m.showHelp = false

		// Full-screen PR Log View
		m.openPRView(m.snap.prs[0])
		assertFrameGeometry(t, "prview", m.renderFrame(w, h, true), w, h)
		m.prViewOpen = false
	}

	// Verify scroll indicator '↕' appears on short viewport when Overview overflows.
	m.tab = tuiTabOverview
	m.scroll[tuiTabOverview] = 0
	shortOverview := stripANSI(m.renderFrame(44, 20, false))
	if !strings.Contains(shortOverview, "↕") {
		t.Fatalf("expected ↕ scroll indicator on short overview viewport:\n%s", shortOverview)
	}

	// Zero panics on empty, missing, and corrupt-partial data directories.
	corruptDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(corruptDir, "state.json"), []byte("{corrupt json"), 0o644)
	_ = os.WriteFile(filepath.Join(corruptDir, "triage.jsonl"), []byte("not-json\n{\"n\":5,\"title\":\"ok\"}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(corruptDir, eventsJournal), []byte("{"), 0o644)
	emptyProj, err := NewProject("empty", ProjectOpts{DataDir: corruptDir, ReadConfig: false})
	if err != nil {
		t.Fatal(err)
	}
	em := newTuiModel(emptyProj, true, nil, tuiFlags{})
	em.snap = tuiLoadLocalSnapshot(emptyProj, true, now)
	for _, vp := range viewports {
		for _, tab := range []tuiTab{tuiTabOverview, tuiTabPRs, tuiTabIssues, tuiTabHosts, tuiTabEvents} {
			em.tab = tab
			assertFrameGeometry(t, fmt.Sprintf("corrupt tab=%s", tuiTabNames[tab]), em.renderFrame(vp[0], vp[1], false), vp[0], vp[1])
		}
	}
}

// ---------------------------------------------------------------- 5. Honest Loading & Fake-gh Issue Eligibility

func TestTuiIssueLoadingAndFakeGHEligibility(t *testing.T) {
	c, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// Honest loading state never shows fake empty state.
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "issues"})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	m.snap.issues = nil
	m.snap.issuesSource = "loading"
	loadingFrame := stripANSI(m.renderFrame(100, 24, false))
	if !strings.Contains(loadingFrame, "Loading issue queue from GitHub...") {
		t.Fatalf("expected honest loading indicator, got:\n%s", loadingFrame)
	}
	if strings.Contains(loadingFrame, "No issues match") {
		t.Fatalf("loading frame should not show fake empty message:\n%s", loadingFrame)
	}

	// Fake gh returning all 6+ eligibility categories.
	fakeIssuesJSON := `[
	  {"number": 601, "title": "Clean eligible bug", "state": "OPEN", "labels": [{"name": "bug"}], "author": {"login": "alice-dev"}},
	  {"number": 602, "title": "Urgent priority task", "state": "OPEN", "labels": [{"name": "priority"}], "author": {"login": "alice-dev"}},
	  {"number": 603, "title": "Parked research item", "state": "OPEN", "labels": [{"name": "check-later"}], "author": {"login": "alice-dev"}},
	  {"number": 604, "title": "Assigned to host", "state": "OPEN", "labels": [{"name": "machine:gpu-box-01"}], "author": {"login": "alice-dev"}},
	  {"number": 605, "title": "Creator only other user", "state": "OPEN", "labels": [{"name": "creator-only"}], "author": {"login": "other-user"}},
	  {"number": 606, "title": "Creator only viewer matches", "state": "OPEN", "labels": [{"name": "creator-only"}], "author": {"login": "alice-dev"}},
	  {"number": 501, "title": "Already in PR 101", "state": "OPEN", "labels": [], "author": {"login": "alice-dev"}},
	  {"number": 502, "title": "Linked PR and active agent", "state": "OPEN", "labels": [], "author": {"login": "alice-dev"}}
	]`

	c.Handle("gh", func(inv *Invocation) int {
		if len(inv.Args) >= 3 && inv.Args[1] == "issue" && inv.Args[2] == "list" {
			fmt.Fprint(inv.Stdout, fakeIssuesJSON)
			return 0
		}
		if len(inv.Args) >= 3 && inv.Args[1] == "api" && inv.Args[2] == "user" {
			fmt.Fprint(inv.Stdout, "alice-dev\n")
			return 0
		}
		return 1
	})

	snap := tuiLoadLocalSnapshot(proj, false, now)
	issues, viewer, err := tuiFetchGitHubIssues(context.Background(), c.Runner, c.Env, proj, snap.triage, snap.state.Agents, "")
	if err != nil {
		t.Fatalf("tuiFetchGitHubIssues failed: %v", err)
	}
	if viewer != "alice-dev" {
		t.Fatalf("viewer = %q, want alice-dev", viewer)
	}
	byNum := map[int]tuiIssueRow{}
	for _, is := range issues {
		byNum[is.Number] = is
	}
	wantElig := map[int]string{
		601: "ELIGIBLE",
		602: "PRIORITY",
		603: "PARKED",
		604: "ASSIGNED",
		605: "CREATOR-ONLY",
		606: "ELIGIBLE",
		501: "IN-PR",
		502: "IN-PR",
	}
	for num, want := range wantElig {
		got := byNum[num].Eligibility
		if got != want {
			t.Errorf("issue #%d eligibility = %q, want %q (row=%+v)", num, got, want, byNum[num])
		}
	}
	if byNum[604].AssignedHost != "gpu-box-01" {
		t.Errorf("issue #604 AssignedHost = %q, want gpu-box-01", byNum[604].AssignedHost)
	}

	// Verify race-free concurrent local snapshot + GitHub fetch calls using immutable *Project.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = tuiLoadLocalSnapshot(proj, false, now)
		}()
		go func() {
			defer wg.Done()
			_, _, _ = tuiFetchGitHubIssues(context.Background(), c.Runner, c.Env, proj, snap.triage, snap.state.Agents, "")
		}()
	}
	wg.Wait()
}

// ---------------------------------------------------------------- 6. Full-screen PR Detail & Bounded EOF Log Tail

func TestTuiPRLogDiscoveryAndBoundedTail(t *testing.T) {
	c, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// Discover multiple logs for PR #101 (cert-101-*, retry-101-cert.log, stack-merge-101-*).
	logs, logErr := tuiDiscoverPRLogsWithErr(c.Data, 101, "see retry-101-cert.log")
	if logErr != "" {
		t.Fatalf("unexpected log discovery error: %s", logErr)
	}
	if len(logs) != 3 {
		t.Fatalf("expected 3 logs for PR #101, got %d: %+v", len(logs), logs)
	}

	// Test switching logs with '[' and ']' inside PR view.
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "prs"})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	m.openPRView(m.snap.prs[0])
	firstLog := m.prViewLogs[m.prViewLogIdx].Name
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: ']'})
	secondLog := m.prViewLogs[m.prViewLogIdx].Name
	if firstLog == secondLog {
		t.Fatalf("expected ']' to switch log file, stayed on %q", firstLog)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '['})
	if m.prViewLogs[m.prViewLogIdx].Name != firstLog {
		t.Fatalf("expected '[' to switch back to %q, got %q", firstLog, m.prViewLogs[m.prViewLogIdx].Name)
	}

	// Large log file (>300KB) bounded EOF tail truncation.
	bigPath := filepath.Join(c.Data, "logs", "cert-103-linux-abcd.log")
	var big bytes.Buffer
	for i := 1; i <= 6000; i++ {
		fmt.Fprintf(&big, "line %05d: some certification output padding text to grow file beyond 256KB\n", i)
	}
	if err := os.WriteFile(bigPath, big.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	tail := tuiReadLogTail(bigPath, 64*1024, 500)
	if !tail.Truncated {
		t.Fatal("expected Truncated=true on large log file")
	}
	if len(tail.Lines) != 500 {
		t.Fatalf("expected 500 bounded lines, got %d", len(tail.Lines))
	}
	if !strings.Contains(tail.Lines[len(tail.Lines)-1], "line 06000:") {
		t.Fatalf("expected EOF tail to end with line 06000, got %q", tail.Lines[len(tail.Lines)-1])
	}

	// Missing log notice on PR with no logs (PR #102).
	m.openPRView(m.snap.prs[1])
	frame := stripANSI(m.renderFrame(100, 28, false))
	if !strings.Contains(frame, "No log found in ") || !strings.Contains(frame, "for PR #102") {
		t.Fatalf("expected missing log notice for PR #102, got:\n%s", frame)
	}
}

// ---------------------------------------------------------------- 7. CLI Wiring, Auto-Discovery & Read-Only Guarantee

func TestTuiCLIWiringAutoDiscoveryAndReadOnly(t *testing.T) {
	c, _ := buildRichTuiFixture(t)

	// 1. Piped no-args `pr-coord` prints usage and exits 0.
	r := c.Run(Opts{})
	if r.Code != 0 || !strings.Contains(r.Stdout, "usage: pr-coord") || !strings.Contains(r.Stdout, "tui") {
		t.Fatalf("piped no-args failed: code=%d stdout=%q stderr=%q", r.Code, r.Stdout, r.Stderr)
	}

	// 2. `pr-coord tui --help` and `pr-coord top --help` work without config.
	emptyHome := t.TempDir()
	setTuiTestHome(t, emptyHome)
	for _, cmd := range []string{"tui", "top"} {
		var out, errBuf bytes.Buffer
		code := run(context.Background(), []string{cmd, "--help"}, []string{
			"HOME=" + emptyHome,
			"USERPROFILE=" + emptyHome,
			"XDG_CONFIG_HOME=" + filepath.Join(emptyHome, ".config"),
			"XDG_STATE_HOME=" + filepath.Join(emptyHome, ".local", "state"),
		}, strings.NewReader(""), &out, &errBuf)
		if code != 0 || !strings.Contains(out.String(), "-dump") || !strings.Contains(out.String(), "-privacy") {
			t.Fatalf("%s --help failed: code=%d out=%q err=%q", cmd, code, out.String(), errBuf.String())
		}
	}

	// 3. `pr-coord --config ... --data-dir ... tui --dump 120x36 --keys 2\r` opens PR log view deterministically.
	r = c.Invoke("tui", "--dump", "120x36", "--keys", "2\r")
	if r.Code != 0 {
		t.Fatalf("tui --dump --keys failed: code=%d stderr=%q", r.Code, r.Stderr)
	}
	frame := strings.TrimSuffix(r.Stdout, "\n")
	assertFrameGeometry(t, "cli dump 2+enter", frame, 120, 36)
	if !strings.Contains(frame, "PR #101") || !strings.Contains(frame, "Certification & Checks") {
		t.Fatalf("expected full-screen PR #101 view:\n%s", frame)
	}

	// 4. `--dump-ansi` includes ANSI escapes; `--no-color` strips them.
	rANSI := c.Invoke("tui", "--dump-ansi", "80x24")
	if rANSI.Code != 0 || !strings.Contains(rANSI.Stdout, "\x1b[") {
		t.Fatalf("expected ANSI escapes in --dump-ansi: code=%d", rANSI.Code)
	}
	rNoClr := c.Invoke("tui", "--dump-ansi", "80x24", "--no-color")
	if rNoClr.Code != 0 || strings.Contains(rNoClr.Stdout, "\x1b[") {
		t.Fatalf("expected zero ANSI escapes with --no-color: code=%d", rNoClr.Code)
	}

	// 5. Read-only guarantee: fresh data dir with format-0 state + events_journal (cursor=0), NO locks/, NO format.json.
	roDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(roDir, "state.json"), []byte(`{"prs":[{"number":7,"title":"Read only test","stage":"ready"}],"machines":[],"log":[]}`), 0o644)
	origJournal := `{"events":[{"id":"e1","at":"2026-12-14T11:00:00Z","message":"IDLE: host"}],"consumers":{"supervisor":{"cursor":0,"last_consumed":""}},"legacy_seen":[]}`
	_ = os.WriteFile(filepath.Join(roDir, eventsJournal), []byte(origJournal), 0o644)

	var roOut, roErr bytes.Buffer
	roCode := run(context.Background(), []string{"--data-dir", roDir, "tui", "--tab", "events", "--dump", "100x28"}, []string{
		"HOME=" + emptyHome,
		"USERPROFILE=" + emptyHome,
		"XDG_CONFIG_HOME=" + filepath.Join(emptyHome, ".config"),
		"XDG_STATE_HOME=" + filepath.Join(emptyHome, ".local", "state"),
	}, strings.NewReader(""), &roOut, &roErr)
	if roCode != 0 {
		t.Fatalf("read-only format-0 tui failed: code=%d err=%q", roCode, roErr.String())
	}
	// Must display actionable migrate-data banner.
	if !strings.Contains(roOut.String(), "migrate-data") {
		t.Fatalf("expected format-0 migrate-data banner in TUI output:\n%s", roOut.String())
	}
	// Must NOT have created locks/ or format.json or mutated events_journal.json!
	if Exists(filepath.Join(roDir, "locks")) {
		t.Fatal("TUI created locks/ directory, violating read-only guarantee")
	}
	if Exists(filepath.Join(roDir, formatFile)) {
		t.Fatal("TUI created format.json, violating read-only guarantee")
	}
	gotJournal, err := os.ReadFile(filepath.Join(roDir, eventsJournal))
	if err != nil || string(gotJournal) != origJournal {
		t.Fatalf("TUI mutated events_journal.json: got=%q want=%q", string(gotJournal), origJournal)
	}

	// 6. Auto-discovery across ~/.config/pr-coordinator/*.toml when default.toml is absent + `P` switcher.
	discHome := t.TempDir()
	setTuiTestHome(t, discHome)
	cfgDir := filepath.Join(discHome, ".config", "pr-coordinator")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(cfgDir, "alpha.toml"), []byte("[github]\nrepo = \"org/alpha\"\nowner = \"me\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "beta.toml"), []byte("[github]\nrepo = \"org/beta\"\nowner = \"me\"\n"), 0o644)

	discEnv := []string{
		"HOME=" + discHome,
		"USERPROFILE=" + discHome,
		"XDG_CONFIG_HOME=" + filepath.Join(discHome, ".config"),
		"XDG_STATE_HOME=" + filepath.Join(discHome, ".local", "state"),
	}
	var dOut, dErr bytes.Buffer
	dCode := run(context.Background(), []string{"tui", "--dump", "110x26"}, discEnv, strings.NewReader(""), &dOut, &dErr)
	if dCode != 0 || !strings.Contains(dOut.String(), "pr-coord@alpha") {
		t.Fatalf("expected auto-discovery of alpha.toml: code=%d err=%q out:\n%s", dCode, dErr.String(), dOut.String())
	}
	// Press 'P' to switch to beta.
	var pOut, pErr bytes.Buffer
	pCode := run(context.Background(), []string{"tui", "--dump", "110x26", "--keys", "P"}, discEnv, strings.NewReader(""), &pOut, &pErr)
	if pCode != 0 || !strings.Contains(pOut.String(), "pr-coord@beta") {
		t.Fatalf("expected 'P' to switch to beta.toml: code=%d err=%q out:\n%s", pCode, pErr.String(), pOut.String())
	}
}

// ---------------------------------------------------------------- 8. Regression tests for Copilot review findings

func TestTuiReviewFindingsFixes(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c, proj := buildRichTuiFixture(t)

	t.Run("HelpRendersOverFullScreenPRView", func(t *testing.T) {
		m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "prs"})
		m.snap = tuiLoadLocalSnapshot(proj, false, now)
		m.openPRView(m.snap.prs[0])

		m.handleKey(tuiKeyEvent{kind: keyChar, ch: '?'})
		if !m.showHelp || !m.prViewOpen {
			t.Fatalf("expected showHelp=true and prViewOpen=true, got %v/%v", m.showHelp, m.prViewOpen)
		}
		helpFrame := stripANSI(m.renderFrame(100, 28, false))
		assertFrameGeometry(t, "help over prview", helpFrame, 100, 28)
		if !strings.Contains(helpFrame, "pr-coord TUI Help") {
			t.Fatalf("expected Help overlay over PR view, got:\n%s", helpFrame)
		}

		// Esc closes Help and returns straight back to the PR view.
		m.handleKey(tuiKeyEvent{kind: keyEsc})
		if m.showHelp || !m.prViewOpen {
			t.Fatalf("Esc from Help should return to PR view: showHelp=%v prViewOpen=%v", m.showHelp, m.prViewOpen)
		}
		prFrame := stripANSI(m.renderFrame(100, 28, false))
		if !strings.Contains(prFrame, "Certification & Checks") {
			t.Fatalf("expected PR view after closing Help, got:\n%s", prFrame)
		}
	})

	t.Run("PreserveSelectedLogPathAcrossRediscovery", func(t *testing.T) {
		m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "prs"})
		m.snap = tuiLoadLocalSnapshot(proj, false, now)
		m.openPRView(m.snap.prs[0])
		if len(m.prViewLogs) < 2 {
			t.Fatalf("expected >=2 logs, got %d", len(m.prViewLogs))
		}
		// Switch to second log file and remember its path.
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: ']'})
		selectedPath := m.prViewLogs[m.prViewLogIdx].Path
		otherIdx := (m.prViewLogIdx + 1) % len(m.prViewLogs)
		otherPath := m.prViewLogs[otherIdx].Path

		// Make the other log file strictly newer so rediscovery reorders it to index 0.
		future := time.Now().Add(2 * time.Hour)
		if err := os.Chtimes(otherPath, future, future); err != nil {
			t.Fatal(err)
		}
		m.reloadPRViewLogs(m.snap.prs[0])
		if got := m.prViewLogs[m.prViewLogIdx].Path; got != selectedPath {
			t.Fatalf("rediscovery switched selected log from %q to %q", selectedPath, got)
		}

		// Opening a PR view fresh should clear previous selection and pick newest (otherPath).
		m.openPRView(m.snap.prs[0])
		if got := m.prViewLogs[m.prViewLogIdx].Path; got != otherPath {
			t.Fatalf("fresh openPRView expected newest log %q, got %q", otherPath, got)
		}
	})

	t.Run("RedactBaseBranchAndPreserveSHAMatchAtPrivacy2", func(t *testing.T) {
		cfgText := strings.Replace(c.ReadFile(c.Config), `base_branch = "main"`, `base_branch = "release/customer-secret"`, 1)
		c.WriteConfig(cfgText)
		proj2, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, Required: true, ReadConfig: true})
		if err != nil {
			t.Fatal(err)
		}
		m := newTuiModel(proj2, false, []string{proj2.Name}, tuiFlags{tab: "overview"})
		m.snap = tuiLoadLocalSnapshot(proj2, false, now)

		for _, lvl := range []int{1, 2} {
			m.privacy = lvl
			m.tab = tuiTabOverview
			ov := stripANSI(m.renderFrame(120, 36, false))
			if strings.Contains(ov, "release/customer-secret") {
				t.Fatalf("privacy=%d leaked base_branch in Overview:\n%s", lvl, ov)
			}
		}

		// At privacy=2, PR #101 (head deadbeef123456, cert SHA deadbeef1) must still show '✓', not '≠'.
		m.privacy = 2
		m.tab = tuiTabPRs
		m.openPRView(m.snap.prs[0])
		pv := stripANSI(m.renderFrame(120, 36, false))
		if strings.Contains(pv, "deadbeef1") {
			t.Fatalf("privacy=2 leaked cert SHA:\n%s", pv)
		}
		if !strings.Contains(pv, "linux-unit") || !strings.Contains(pv, "✓") || strings.Contains(pv, "≠") {
			t.Fatalf("privacy=2 broke cert SHA match indicator (expected ✓, no ≠):\n%s", pv)
		}
	})

	t.Run("SanitizeUntrustedDisplayText", func(t *testing.T) {
		st, err := state.Load(c.DataPath("state.json"))
		if err != nil {
			t.Fatal(err)
		}
		payload := "\x1b[2J\x1b]0;pwned\x07Evil\r\n\tTitle"
		st.Headline = payload
		st.PRs[0].Title = payload
		if err := state.Save(c.DataPath("state.json"), st); err != nil {
			t.Fatal(err)
		}
		m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{noColor: true})
		m.snap = tuiLoadLocalSnapshot(proj, false, now)
		for _, tab := range []tuiTab{tuiTabOverview, tuiTabPRs, tuiTabEvents} {
			m.tab = tab
			frame := m.renderFrame(100, 28, false)
			assertFrameGeometry(t, "sanitized "+tuiTabNames[tab], frame, 100, 28)
			if strings.Contains(frame, "\x1b") || strings.Contains(frame, "\x07") || strings.Contains(frame, "\r") || strings.Contains(frame, "\t") {
				t.Fatalf("tab %s emitted unsanitized terminal control bytes:\n%q", tuiTabNames[tab], frame)
			}
		}
		// Defense-in-depth inside tuiFit itself: non-SGR CSI like ESC[2J is stripped while SGR color is preserved.
		fitted := tuiFit("\x1b[2J\x1b[32mok\x1b[0m\x1b]0;x\x07\n", 10)
		if strings.Contains(fitted, "\x1b[2J") || strings.Contains(fitted, "\x1b]") || strings.Contains(fitted, "\n") {
			t.Fatalf("tuiFit leaked control sequence: %q", fitted)
		}
		if tuiVisibleWidth(fitted) != 10 {
			t.Fatalf("tuiFit width = %d, want 10", tuiVisibleWidth(fitted))
		}
	})

	t.Run("UnknownActivityProbeNotIdle", func(t *testing.T) {
		st, err := state.Load(c.DataPath("state.json"))
		if err != nil {
			t.Fatal(err)
		}
		unknownAct := false
		st.Certs = nil
		st.Hosts["win-node-02"] = &state.Host{
			Reachable:     true,
			ActivityKnown: &unknownAct,
			Summary:       "agent-coord unreachable; fallback probe only",
		}
		if err := state.Save(c.DataPath("state.json"), st); err != nil {
			t.Fatal(err)
		}
		snap := tuiLoadLocalSnapshot(proj, false, now)
		found := false
		for _, h := range snap.hosts {
			if h.Key == "win-node-02" {
				found = true
				if h.Status != "unknown" {
					t.Fatalf("win-node-02 with ActivityKnown=false got status %q, want unknown", h.Status)
				}
			}
		}
		if !found {
			t.Fatal("win-node-02 missing from hosts")
		}
	})

	t.Run("TerminalCellWidthsCJKAndEmoji", func(t *testing.T) {
		cjk := "日本語テスト" // 6 wide runes = 12 terminal cells
		if got := tuiStringWidth(cjk); got != 12 {
			t.Fatalf("tuiStringWidth(%q) = %d, want 12", cjk, got)
		}
		comb := "cafe\u0301" // 'e' + combining acute = 4 cells
		if got := tuiStringWidth(comb); got != 4 {
			t.Fatalf("tuiStringWidth(%q) = %d, want 4", comb, got)
		}
		emoji := "🚀🔥" // 2 wide emoji = 4 cells
		if got := tuiStringWidth(emoji); got != 4 {
			t.Fatalf("tuiStringWidth(%q) = %d, want 4", emoji, got)
		}
		if got := tuiStringWidth(truncateRunes(cjk, 7)); got > 7 {
			t.Fatalf("truncateRunes CJK exceeded 7 cells: %d (%q)", got, truncateRunes(cjk, 7))
		}
		// Box and section rule containing CJK + emoji + combining marks must stay exact cell width.
		pal := makeTuiPalette(true)
		rule := tuiSectionRule("PR #1 · 日本語🚀 cafe\u0301", "状態", 44, true)
		if got := tuiVisibleWidth(rule); got != 44 {
			t.Fatalf("tuiSectionRule cell width = %d, want 44", got)
		}
		box := tuiBox("日本語 🚀", "cafe\u0301", []string{" " + cjk + " " + emoji + " " + comb}, 44, pal)
		for i, l := range box {
			if got := tuiVisibleWidth(l); got != 44 {
				t.Fatalf("tuiBox line %d cell width = %d, want 44: %q", i, got, stripANSI(l))
			}
		}
	})

	t.Run("BufferedSplitEscapeSequences", func(t *testing.T) {
		// Split arrow up: "\x1b[" then "A".
		evs, rest := tuiDecodeKeysStream([]byte("\x1b["), false)
		if len(evs) != 0 || string(rest) != "\x1b[" {
			t.Fatalf("expected incomplete ESC[ buffered, got evs=%+v rest=%q", evs, rest)
		}
		evs, rest = tuiDecodeKeysStream(append(rest, 'A'), false)
		if len(evs) != 1 || evs[0].kind != keyUp || len(rest) != 0 {
			t.Fatalf("expected keyUp after completing chunk, got evs=%+v rest=%q", evs, rest)
		}

		// Split PgUp: "\x1b[5" then "~".
		evs, rest = tuiDecodeKeysStream([]byte("\x1b[5"), false)
		if len(evs) != 0 || string(rest) != "\x1b[5" {
			t.Fatalf("expected incomplete ESC[5 buffered, got evs=%+v rest=%q", evs, rest)
		}
		evs, rest = tuiDecodeKeysStream(append(rest, '~'), false)
		if len(evs) != 1 || evs[0].kind != keyPgUp || len(rest) != 0 {
			t.Fatalf("expected keyPgUp, got evs=%+v rest=%q", evs, rest)
		}

		// Split SGR mouse: "\x1b[<0;12;" then "5M".
		evs, rest = tuiDecodeKeysStream([]byte("\x1b[<0;12;"), false)
		if len(evs) != 0 || string(rest) != "\x1b[<0;12;" {
			t.Fatalf("expected incomplete SGR mouse buffered, got evs=%+v rest=%q", evs, rest)
		}
		evs, rest = tuiDecodeKeysStream(append(rest, []byte("5M")...), false)
		if len(evs) != 1 || evs[0].kind != keyMouse || evs[0].mouseCol != 12 || evs[0].mouseRow != 5 || len(rest) != 0 {
			t.Fatalf("expected completed SGR mouse event, got evs=%+v rest=%q", evs, rest)
		}

		// Split X10 mouse: "\x1b[M " then "!#".
		evs, rest = tuiDecodeKeysStream([]byte("\x1b[M "), false)
		if len(evs) != 0 || len(rest) != 4 {
			t.Fatalf("expected incomplete X10 mouse buffered, got evs=%+v rest=%q", evs, rest)
		}
		evs, rest = tuiDecodeKeysStream(append(rest, '!', '#'), false)
		if len(evs) != 1 || evs[0].kind != keyMouse || evs[0].mouseCol != 1 || evs[0].mouseRow != 3 || len(rest) != 0 {
			t.Fatalf("expected completed X10 mouse event, got evs=%+v rest=%q", evs, rest)
		}

		// Standalone ESC buffers until flush=true.
		evs, rest = tuiDecodeKeysStream([]byte{0x1b}, false)
		if len(evs) != 0 || len(rest) != 1 {
			t.Fatalf("expected lone ESC buffered when flush=false, got evs=%+v rest=%q", evs, rest)
		}
		evs, rest = tuiDecodeKeysStream(rest, true)
		if len(evs) != 1 || evs[0].kind != keyEsc || len(rest) != 0 {
			t.Fatalf("expected keyEsc on flush=true, got evs=%+v rest=%q", evs, rest)
		}
	})
}

func TestTuiDevBannerLocalTimeAndLiveAge(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	pst := time.FixedZone("PST", -8*3600)
	built := time.Date(2026, 12, 15, 5, 55, 7, 0, time.UTC)
	now1 := built.Add(time.Hour + 35*time.Minute) // 2026-12-15T07:30:07Z

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview"})
	m.devBar = "main - fb6b09a - 2026-12-15T05:55:07Z"
	m.devBarLoc = pst
	m.snap = tuiLoadLocalSnapshot(proj, false, now1)

	// Wide (150x42): full local datetime + build age, exact width on every line.
	wide1 := m.renderFrame(150, 42, true)
	wLines1 := strings.Split(wide1, "\n")
	if len(wLines1) != 42 {
		t.Fatalf("wide frame got %d lines, want 42", len(wLines1))
	}
	for i, line := range wLines1 {
		if vis := tuiVisibleWidth(line); vis != 150 {
			t.Fatalf("wide line %d visible width = %d, want 150: %q", i, vis, stripANSI(line))
		}
	}
	wideBar1 := stripANSI(wLines1[0])
	wantWide1 := "DEV  main - fb6b09a - 2026-12-14 21:55 PST (1h35m ago)"
	if !strings.Contains(wideBar1, wantWide1) {
		t.Fatalf("wide dev bar = %q, want substring %q", wideBar1, wantWide1)
	}
	if strings.Contains(wideBar1, "UTC") {
		t.Fatalf("wide dev bar should show local time (PST), not UTC: %q", wideBar1)
	}

	// Narrow (44x24): compact fallback keeps commit/branch + local HH:MM + live age at exact width.
	narrow1 := m.renderFrame(44, 24, true)
	nLines1 := strings.Split(narrow1, "\n")
	if len(nLines1) != 24 {
		t.Fatalf("narrow frame got %d lines, want 24", len(nLines1))
	}
	for i, line := range nLines1 {
		if vis := tuiVisibleWidth(line); vis != 44 {
			t.Fatalf("narrow line %d visible width = %d, want 44: %q", i, vis, stripANSI(line))
		}
	}
	narrowBar1 := stripANSI(nLines1[0])
	if !strings.Contains(narrowBar1, "fb6b09a") || !strings.Contains(narrowBar1, "21:55") || !strings.Contains(narrowBar1, "(1h35m ago)") {
		t.Fatalf("narrow dev bar should keep commit + local time + age: %q", narrowBar1)
	}

	// Long branch on narrow (44x24) still keeps commit + local time + age without clipping age.
	m.devBar = "feat-dev-banner-local-age - fb6b09a - 2026-12-15T05:55:07Z"
	narrowLong := strings.Split(m.renderFrame(44, 24, false), "\n")
	if vis := tuiVisibleWidth(narrowLong[0]); vis != 44 {
		t.Fatalf("narrow long-branch dev bar width = %d, want 44", vis)
	}
	if !strings.Contains(narrowLong[0], "fb6b09a · 21:55 (1h35m ago)") {
		t.Fatalf("narrow long-branch dev bar = %q, want commit · HH:MM (age)", narrowLong[0])
	}

	// Advancing snap.now updates the rendered build age live (wide + narrow).
	m.devBar = "main - fb6b09a - 2026-12-15T05:55:07Z"
	m.snap.now = built.Add(2*time.Hour + 5*time.Minute)
	wideBar2 := stripANSI(strings.Split(m.renderFrame(150, 42, false), "\n")[0])
	if !strings.Contains(wideBar2, "2026-12-14 21:55 PST (2h5m ago)") {
		t.Fatalf("wide dev bar after tick = %q, want (2h5m ago)", wideBar2)
	}
	narrowBar2 := stripANSI(strings.Split(m.renderFrame(44, 24, false), "\n")[0])
	if !strings.Contains(narrowBar2, "21:55 (2h5m ago)") {
		t.Fatalf("narrow dev bar after tick = %q, want 21:55 (2h5m ago)", narrowBar2)
	}
}

func TestTuiPRCertCellCanonicalPassAndFail(t *testing.T) {
	pal := tuiPalette{}
	passRow := tuiPRRow{Certs: []state.Cert{{Status: "pass"}}}
	if got := stripANSI(tuiPRCertCell(passRow, pal)); got != "1✓" {
		t.Fatalf("tuiPRCertCell(pass) = %q, want 1✓", got)
	}
	failRow := tuiPRRow{Certs: []state.Cert{{Status: "fail"}}}
	if got := stripANSI(tuiPRCertCell(failRow, pal)); got != "1✗" {
		t.Fatalf("tuiPRCertCell(fail) = %q, want 1✗", got)
	}
}
