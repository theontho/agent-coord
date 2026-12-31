package prcoord

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func seedParityReportsFixture(t *testing.T, c *Fixture) {
	t.Helper()
	fPtr := func(v float64) *float64 { return &v }

	r50 := efficiencyReport{
		Schema:          efficiencyReportSchema,
		Project:         c.Project,
		Repository:      "acme-corp/secret-engine",
		Week:            "2026-W50",
		StartUTC:        "2026-12-07T00:00:00Z",
		EndUTCExclusive: "2026-12-14T00:00:00Z",
		PreviousWeek:    "2026-W49",
		Metrics: metricRows{
			Keys: []string{"merged_prs", "review_rounds_p50", "cert_attempts", "lease_queue_hours"},
			Rows: map[string]metricRow{
				"merged_prs":        {Value: fPtr(7), Previous: fPtr(5), Delta: fPtr(2)},
				"review_rounds_p50": {Value: fPtr(1), Previous: fPtr(2), Delta: fPtr(-1), TargetMax: fPtr(2)},
				"cert_attempts":     {Value: fPtr(9), Previous: fPtr(11), Delta: fPtr(-2)},
				"lease_queue_hours": {Value: fPtr(1.5), Previous: fPtr(3.0), Delta: fPtr(-1.5), TargetMax: fPtr(4)},
			},
		},
		CoverageNotes: []string{"secret note on gpu-box-01 by alice-dev"},
	}
	r49 := efficiencyReport{
		Schema:          efficiencyReportSchema,
		Project:         c.Project,
		Repository:      "acme-corp/secret-engine",
		Week:            "2026-W49",
		StartUTC:        "2026-11-30T00:00:00Z",
		EndUTCExclusive: "2026-12-07T00:00:00Z",
		PartialWeek:     true,
		Metrics: metricRows{
			Keys: []string{"merged_prs"},
			Rows: map[string]metricRow{
				"merged_prs": {Value: fPtr(5), Previous: fPtr(4), Delta: fPtr(1)},
			},
		},
	}
	c.WriteFile(c.DataPath("efficiency", ".keep"), "")
	if err := state.WriteJSON(c.DataPath("efficiency", "2026-W50.json"), r50); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteJSON(c.DataPath("efficiency", "2026-W49.json"), r49); err != nil {
		t.Fatal(err)
	}
}

func TestPRCoordTuiReportsAndAzureBudgetParity(t *testing.T) {
	c, _ := buildRichTuiFixture(t)
	seedParityReportsFixture(t, c)
	proj, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, Required: true, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	origEff := tuiRefreshEfficiencyFn
	origAz := tuiRefreshAzureBudgetFn
	t.Cleanup(func() {
		tuiRefreshEfficiencyFn = origEff
		tuiRefreshAzureBudgetFn = origAz
	})
	var calls []string
	tuiRefreshEfficiencyFn = func(_ context.Context, _ *Project, week string, _ time.Time) error {
		calls = append(calls, "eff:"+week)
		return nil
	}
	tuiRefreshAzureBudgetFn = func(_ context.Context, _ *Project, _ time.Time) error {
		calls = append(calls, "az")
		return nil
	}

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "reports"})
	m.loadLocalInitial(now)

	// 1. Efficiency Report + Azure Budget geometry across wide (150x42) and mobile (44x24)
	for _, sz := range [][2]int{{150, 42}, {44, 24}} {
		for _, color := range []bool{true, false} {
			frame := m.renderFrame(sz[0], sz[1], color)
			lbl := fmt.Sprintf("reports-eff/%dx%d/color=%v", sz[0], sz[1], color)
			assertFrameGeometry(t, lbl, frame, sz[0], sz[1])
			plain := stripANSI(frame)
			if sz[0] == 150 {
				for _, want := range []string{"Efficiency Report (2026-W50)", "Merged PRs", "Azure & Runner Budget", "$142.50", "linux:8r/2w"} {
					if !strings.Contains(plain, want) {
						t.Fatalf("%s: expected %q in:\n%s", lbl, want, plain)
					}
				}
			}
		}
	}

	// 2. Week switcher '[' -> 2026-W49
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '['})
	if got := stripANSI(m.renderFrame(150, 42, false)); !strings.Contains(got, "Efficiency Report (2026-W49)") {
		t.Fatalf("expected 2026-W49 after '[', got:\n%s", got)
	}

	// 3. Toggle Lifecycle Flow view via 'v'
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'v'})
	flowPlain := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(flowPlain, "Lifecycle Flow & Phase Timings") || !strings.Contains(flowPlain, "Refactor secret payment pipeline") {
		t.Fatalf("expected Lifecycle Flow view after 'v', got:\n%s", flowPlain)
	}
	assertFrameGeometry(t, "reports-flow-mobile", m.renderFrame(44, 24, true), 44, 24)

	// 4. Refreshing indicator shown while background refresh runs
	m.refreshingReport = true
	m.refreshingBudget = true
	refPlain := stripANSI(m.renderFrame(150, 42, false))
	if strings.Count(refPlain, "refreshing...") < 2 {
		t.Fatalf("expected refreshing markers on both panels, got:\n%s", refPlain)
	}
	m.refreshingReport, m.refreshingBudget = false, false

	// 5. Offline blocks 'R' and 'B' with explicit notices
	m.offline = true
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'R'})
	if m.refreshReportReq || !strings.Contains(m.notice, "offline") {
		t.Fatalf("offline R should not queue report refresh, got req=%v notice=%q", m.refreshReportReq, m.notice)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'B'})
	if m.refreshBudgetReq || !strings.Contains(m.notice, "offline") {
		t.Fatalf("offline B should not queue budget refresh, got req=%v notice=%q", m.refreshBudgetReq, m.notice)
	}

	// 6. Privacy level 1 & 2 redaction on 6:Reports (currency masked at privacy=2)
	for _, level := range []int{1, 2} {
		m.privacy = level
		m.reportsMode = 0
		m.reportWeekIdx = 0
		for _, mode := range []int{0, 1} {
			m.reportsMode = mode
			frame := m.renderFrame(150, 42, false)
			assertFrameGeometry(t, fmt.Sprintf("reports-priv=%d-mode=%d", level, mode), frame, 150, 42)
			plain := stripANSI(frame)
			for _, sec := range []string{"gpu-box-01", "alice-dev", "acme-corp", "secret-engine"} {
				if strings.Contains(plain, sec) {
					t.Errorf("privacy=%d mode=%d leaked %q:\n%s", level, mode, sec, plain)
				}
			}
			if level == 2 {
				for _, sec := range []string{"$142.50", "$200.00", "Refactor secret payment pipeline"} {
					if strings.Contains(plain, sec) {
						t.Errorf("privacy=2 mode=%d leaked %q:\n%s", mode, sec, plain)
					}
				}
			}
		}
	}

	// 7. Online --dump key replay exercises R + B hooks cleanly
	m.offline = false
	m.privacy = 0
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'R'})
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'B'})
	if !m.refreshReportReq || !m.refreshBudgetReq {
		t.Fatalf("expected online R & B to set refresh flags, got report=%v budget=%v", m.refreshReportReq, m.refreshBudgetReq)
	}
	if err := tuiRefreshEfficiencyFn(context.Background(), proj, "2026-W50", now); err != nil {
		t.Fatal(err)
	}
	if err := tuiRefreshAzureBudgetFn(context.Background(), proj, now); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "eff:2026-W50" || calls[1] != "az" {
		t.Fatalf("unexpected refresh calls: %v", calls)
	}
}

func TestPRCoordTuiGraphTrainAndOpsModals(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	origSub := tuiRunPRCoordSubcmdFn
	origHold := tuiToggleHoldFn
	origProbe := tuiProbeRemoteEnvFn
	t.Cleanup(func() {
		tuiRunPRCoordSubcmdFn = origSub
		tuiToggleHoldFn = origHold
		tuiProbeRemoteEnvFn = origProbe
	})

	var cmdLog []string
	tuiRunPRCoordSubcmdFn = func(_ context.Context, _ *Project, args ...string) (string, int, error) {
		joined := strings.Join(args, " ")
		cmdLog = append(cmdLog, joined)
		if joined == "worktree-clean" {
			return "REMOVE /tmp/wt-pr-99 (merged)\n", 0, nil
		}
		if joined == "worktree-clean --apply" {
			return "REMOVED /tmp/wt-pr-99\n", 0, nil
		}
		return "ok: " + joined, 0, nil
	}
	var holdCalls []bool
	tuiToggleHoldFn = func(_ *Project, hold bool, _ string) error {
		holdCalls = append(holdCalls, hold)
		return defaultTuiToggleHold(proj, hold, "test")
	}
	tuiProbeRemoteEnvFn = func(_ context.Context, _ *Project, h tuiHostRow) tuiRemoteAgentProbe {
		return tuiRemoteAgentProbe{
			Output: "agent worker-win running on " + h.Key,
			At:     now,
		}
	}

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "graph"})
	m.loadLocalInitial(now)

	// 1. 7:Graph renders PR dependency graph, edges, and Merge Train in both wide & mobile
	for _, sz := range [][2]int{{150, 42}, {44, 24}} {
		for _, color := range []bool{true, false} {
			frame := m.renderFrame(sz[0], sz[1], color)
			assertFrameGeometry(t, fmt.Sprintf("graph/%dx%d/color=%v", sz[0], sz[1], color), frame, sz[0], sz[1])
			plain := stripANSI(frame)
			if sz[0] == 150 {
				for _, want := range []string{"PR Dependency Graph", "#101", "#102", "Merge Train & Landing Controls", "HOLD ACTIVE"} {
					if !strings.Contains(plain, want) {
						t.Fatalf("graph view missing %q:\n%s", want, plain)
					}
				}
			}
		}
	}

	// 2. Offline blocks network train/graph mutations cleanly, but allows local Hold toggle 'H'
	m.offline = true
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	if m.modal.open || !strings.Contains(m.notice, "offline") {
		t.Fatalf("expected offline to block 'a', got open=%v notice=%q", m.modal.open, m.notice)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'u'})
	if m.modal.open || !strings.Contains(m.notice, "offline") {
		t.Fatalf("expected offline to block 'u', got open=%v notice=%q", m.modal.open, m.notice)
	}
	// Hold toggle 'H' works locally (even offline) with guarded confirm
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'H'})
	if !m.modal.open || m.modal.kind != tuiModalConfirm || m.modal.pending.kind != "toggle-hold" {
		t.Fatalf("expected toggle-hold confirm modal, got %+v", m.modal)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'n'})
	if m.modal.open || len(holdCalls) != 0 {
		t.Fatalf("expected 'n' cancel without toggling hold, got open=%v calls=%v", m.modal.open, holdCalls)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'H'})
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'y'})
	res := m.executePendingOp(context.Background())
	m.applyOpResult(res)
	if len(holdCalls) != 1 || holdCalls[0] {
		t.Fatalf("expected release hold (false), got holdCalls=%v err=%q", holdCalls, res.err)
	}
	if err := defaultTuiToggleHold(proj, false, ""); err != nil {
		t.Fatal(err)
	}
	if Exists(filepath.Join(proj.Data, "locks", "hold")) {
		t.Fatal("expected locks/hold removed")
	}

	// 3. Online train remove & add guarded confirmation
	m.offline = false
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'v'}) // switch focus to Merge Train
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'x'}) // remove selected PR from train
	if !m.modal.open || m.modal.pending.kind != "train-remove" {
		t.Fatalf("expected train-remove confirm modal, got %+v", m.modal)
	}
	assertFrameGeometry(t, "train-remove-modal", m.renderFrame(150, 42, true), 150, 42)
	assertFrameGeometry(t, "train-remove-mobile", m.renderFrame(44, 24, false), 44, 24)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'y'})
	res = m.executePendingOp(context.Background())
	m.applyOpResult(res)
	if len(cmdLog) != 1 || !strings.HasPrefix(cmdLog[0], "train remove ") {
		t.Fatalf("expected train remove execution, got cmdLog=%v", cmdLog)
	}

	// 4. Maintenance modal ('M') -> worktree-clean dry-run first -> 'a' apply confirm
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'M'})
	if !m.modal.open || m.modal.kind != tuiModalMaintMenu {
		t.Fatalf("expected MaintMenu modal, got %+v", m.modal)
	}
	assertFrameGeometry(t, "maint-menu-wide", m.renderFrame(150, 42, true), 150, 42)
	assertFrameGeometry(t, "maint-menu-mobile", m.renderFrame(44, 24, false), 44, 24)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '1'}) // worktree-clean -> dry-run confirm
	if m.modal.kind != tuiModalConfirm || m.modal.pending.kind != "wt-clean-dry" {
		t.Fatalf("expected wt-clean-dry confirm, got %+v", m.modal)
	}
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	res = m.executePendingOp(context.Background())
	m.applyOpResult(res)
	if m.modal.kind != tuiModalOutput || !strings.Contains(m.modal.output, "REMOVE /tmp/wt-pr-99") {
		t.Fatalf("expected dry-run preview output, got %+v", m.modal)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'}) // promote to --apply confirm
	if m.modal.kind != tuiModalConfirm || m.modal.pending.kind != "wt-clean-apply" {
		t.Fatalf("expected wt-clean-apply confirm after 'a', got %+v", m.modal)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'y'})
	res = m.executePendingOp(context.Background())
	m.applyOpResult(res)
	if len(cmdLog) != 3 || cmdLog[1] != "worktree-clean" || cmdLog[2] != "worktree-clean --apply" {
		t.Fatalf("expected dry-run then apply sequence, got cmdLog=%v", cmdLog)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})

	// 5. 4:Hosts Remote Agent Environments: probe ('e') & guarded stop ('x')
	m.tab = tuiTabHosts
	m.cursor[tuiTabHosts] = 1 // ssh host win-node-02
	if !strings.Contains(stripANSI(m.renderFrame(150, 42, false)), "Workers, Remote Envs & Runs") {
		t.Fatalf("expected Remote Envs section on 4:Hosts")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'e'})
	if m.probingHostKey == "" {
		t.Fatalf("expected probingHostKey set after 'e' on SSH host")
	}
	for _, h := range m.snap.hosts {
		if h.Key == m.probingHostKey {
			m.remoteProbes = map[string]tuiRemoteAgentProbe{h.Key: tuiProbeRemoteEnvFn(context.Background(), proj, h)}
			m.snap.remoteProbes = m.remoteProbes
			m.snapSeq++
			break
		}
	}
	if got := stripANSI(m.renderFrame(150, 42, false)); !strings.Contains(got, "agent worker-win running") {
		t.Fatalf("expected probe output on 4:Hosts, got:\n%s", got)
	}
	// Privacy hides host key and agent name in probed output
	m.privacy = 2
	privHosts := stripANSI(m.renderFrame(150, 42, false))
	if strings.Contains(privHosts, "win-node-02") || strings.Contains(privHosts, "worker-win") {
		t.Fatalf("privacy=2 leaked probe details on 4:Hosts:\n%s", privHosts)
	}
	m.privacy = 0

	// Guarded stop modal via 'x' on 4:Hosts
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'x'})
	if !m.modal.open || m.modal.kind != tuiModalConfirm {
		t.Fatalf("expected stop confirm modal on 4:Hosts, got %+v", m.modal)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'y'})
	res = m.executePendingOp(context.Background())
	m.applyOpResult(res)
	if len(cmdLog) != 4 || (!strings.Contains(cmdLog[3], "remote-agent ") && !strings.Contains(cmdLog[3], "agent-env ")) {
		t.Fatalf("expected remote-agent/agent-env stop command, got cmdLog=%v", cmdLog)
	}
}
