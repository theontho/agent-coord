package prcoord

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPRCoordTuiColdFrame0AllTabs(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	tabs := []struct {
		tab  tuiTab
		name string
	}{
		{tuiTabOverview, "overview"},
		{tuiTabPRs, "prs"},
		{tuiTabIssues, "issues"},
		{tuiTabHosts, "hosts"},
		{tuiTabEvents, "events"},
		{tuiTabReports, "reports"},
		{tuiTabGraph, "graph"},
	}
	forbidden := []string{
		"No tracked PRs",
		"No unanswered",
		"No hosts configured",
		"No events or asks",
		"No issues match",
		"No retained weekly",
		"No dependency graph",
		"Merge train is empty",
		"0 issues",
		"✓",
	}

	for _, tc := range tabs {
		m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: tc.name})
		m.snap.now = now
		m.snap.projectName = proj.Name
		m.snap.repo = proj.Repo
		m.snap.loadedLocal = false

		if cnt := m.tabItemCount(tc.tab); cnt != 0 {
			t.Errorf("cold/%s: tabItemCount=%d, want 0", tc.name, cnt)
		}
		m.handleKey(tuiKeyEvent{kind: keyEnter})
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: ' '})
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'd'})
		if m.prViewOpen || m.detailOpen[tc.tab] {
			t.Errorf("cold/%s: Enter/Space/d on unloaded tab opened view/detail (prView=%v detail=%v)",
				tc.name, m.prViewOpen, m.detailOpen[tc.tab])
		}

		for _, sz := range [][2]int{{150, 42}, {44, 24}} {
			for _, color := range []bool{true, false} {
				label := fmt.Sprintf("cold/%s/color=%v", tc.name, color)
				frame := m.renderFrame(sz[0], sz[1], color)
				assertFrameGeometry(t, label, frame, sz[0], sz[1])
				plain := stripANSI(frame)
				if !strings.Contains(strings.ToLower(plain), "loading") {
					t.Errorf("%s (%dx%d): expected Loading text, got:\n%s", label, sz[0], sz[1], plain)
				}
				for _, bad := range forbidden {
					if strings.Contains(plain, bad) {
						t.Errorf("%s (%dx%d): unexpected fake empty text %q in:\n%s", label, sz[0], sz[1], bad, plain)
					}
				}
			}
		}
	}
}

func TestPRCoordTuiCorruptFilesSurfaceErrorsNeverDisguisedAsEmpty(t *testing.T) {
	c := NewFixture(t)
	c.WriteConfig(fmt.Sprintf(`
[github]
repo = "acme-corp/engine"
owner = "alice"
base_branch = "main"

[paths]
checkout = %s
worktree_root = %s

[hosts.macbook]
display = "MacBook"
platform = "darwin/arm64"
cores = 12
slots = 2
roles = ["coord", "cert"]
dashboard = true
`, jsonQuote(c.Checkout), jsonQuote(c.Root)))

	proj, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, Required: true, ReadConfig: true})
	if err != nil {
		t.Fatalf("NewProject: %v", err)
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// Corrupt every local state/dataset file to prove none are silently swallowed.
	mustWrite := func(rel, content string) {
		p := filepath.Join(proj.Data, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite("state.json", "{not-valid-json")
	mustWrite("triage.jsonl", "{broken line 1\n{broken line 2\n")
	mustWrite("questions.json", "{bad-questions")
	mustWrite("events_journal.json", "{bad-journal")
	mustWrite("lifecycle.json", "{bad-lifecycle")
	mustWrite("efficiency/2026-W50.json", "{bad-efficiency")
	mustWrite("locks/lane.holders", "{bad-locks")

	snap := tuiLoadLocalSnapshot(proj, false, now)
	if !snap.loadedLocal {
		t.Fatal("expected loadedLocal=true after tuiLoadLocalSnapshot")
	}
	for name, val := range map[string]string{
		"stateErr":      snap.stateErr,
		"triageErr":     snap.triageErr,
		"questionsErr":  snap.questionsErr,
		"journalErr":    snap.journalErr,
		"lifecycleErr":  snap.lifecycleErr,
		"efficiencyErr": snap.efficiencyErr,
		"locksErr":      snap.locksErr,
	} {
		if val == "" {
			t.Errorf("expected %s to be populated for corrupt file, got empty string", name)
		}
	}

	// Also verify corrupt state.Graph is captured when state.json itself is valid JSON.
	mustWrite("state.json", `{"version":1,"graph":"not-a-graph-object"}`)
	snapGraph := tuiLoadLocalSnapshot(proj, false, now)
	if snapGraph.graphErr == "" {
		t.Errorf("expected graphErr to be populated for corrupt state.Graph")
	}

	// Render every tab with the corrupt snapshot: ZERO fake empty states, ZERO green checkmark!
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{})
	m.snap = snap

	for _, tc := range []struct {
		tab tuiTab
		bad []string
	}{
		{tuiTabOverview, []string{"No tracked PRs", "No unanswered", "No hosts configured", "✓"}},
		{tuiTabPRs, []string{"No tracked PRs", "No PRs match"}},
		{tuiTabHosts, []string{"No hosts configured"}},
		{tuiTabEvents, []string{"No events or asks"}},
		{tuiTabReports, []string{"No retained weekly", "No lifecycle snapshot"}},
		{tuiTabGraph, []string{"No dependency graph", "Merge train is empty"}},
	} {
		m.tab = tc.tab
		for _, sz := range [][2]int{{150, 42}, {150, 22}, {44, 24}} {
			frame := m.renderFrame(sz[0], sz[1], false)
			assertFrameGeometry(t, fmt.Sprintf("corrupt-tab-%d", tc.tab), frame, sz[0], sz[1])
			plain := stripANSI(frame)
			if sz[0] == 150 && !strings.Contains(strings.ToLower(plain), "error") {
				t.Errorf("corrupt tab=%d (%dx%d): expected visible error indicator:\n%s", tc.tab, sz[0], sz[1], plain)
			}
			for _, bad := range tc.bad {
				if strings.Contains(plain, bad) {
					t.Errorf("corrupt tab=%d (%dx%d): disguised error as %q:\n%s", tc.tab, sz[0], sz[1], bad, plain)
				}
			}
		}
	}

	// PRView log discovery error: a regular file at logs/ makes os.ReadDir fail (non-ErrNotExist).
	logDataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(logDataDir, "logs"), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatalf("write fake logs file: %v", err)
	}
	logs, logErr := tuiDiscoverPRLogsWithErr(logDataDir, 101)
	if len(logs) != 0 || logErr == "" {
		t.Fatalf("expected non-empty logErr when logs path is not a directory, got logs=%d err=%q", len(logs), logErr)
	}
	prRow := tuiPRRow{Number: 101, Title: "Test PR", Bucket: "ready"}
	pal := makeTuiPalette(false)
	scroll := 0
	prLines := RenderFullScreenPRViewWithLogErr(
		prRow, "acme-corp/engine", nil, 0, nil, logErr,
		true, &scroll, 120, 30, pal,
	)
	prPlain := stripANSI(strings.Join(prLines, "\n"))
	if !strings.Contains(prPlain, "Error reading logs dir") {
		t.Errorf("PRView should display log dir error, got:\n%s", prPlain)
	}
	if strings.Contains(prPlain, "No log found") {
		t.Errorf("PRView must NOT say 'No log found' when ReadDir errored:\n%s", prPlain)
	}
}

func TestPRCoordTuiIssuesLoadingRefreshAndErrorStates(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// 1. Initial GitHub issues loading with no triage fallback: no fake "0 issues" or "No issues match".
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "issues"})
	m.snap.now = now
	m.snap.projectName = proj.Name
	m.snap.loadedLocal = true
	m.refreshingGH = true
	m.snap.issuesLoaded = false
	plain := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(strings.ToLower(plain), "loading") {
		t.Errorf("issues initial loading should show Loading:\n%s", plain)
	}
	for _, bad := range []string{"0 issues", "No issues match"} {
		if strings.Contains(plain, bad) {
			t.Errorf("issues initial loading must NOT show %q:\n%s", bad, plain)
		}
	}

	// 2. Loading with local triage rows available: shows triage rows + (showing local/triage).
	m.snap.issues = []tuiIssueRow{{Number: 42, Title: "Triage fallback issue", Eligibility: "ELIGIBLE"}}
	m.snap.issuesSource = "local/triage"
	plainFallback := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(plainFallback, "Triage fallback issue") || !strings.Contains(plainFallback, "showing local/triage") {
		t.Errorf("issues loading with triage fallback should show rows + showing local/triage:\n%s", plainFallback)
	}

	// 3. Refreshing ('R') with cached GitHub issues: shows refreshing indicator AND preserves cached rows!
	m.snap.issues = []tuiIssueRow{{Number: 77, Title: "Cached GitHub issue", Eligibility: "ELIGIBLE"}}
	m.snap.issuesSource = "github"
	m.snap.issuesLoaded = true
	m.refreshingGH = true
	plainRefresh := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(plainRefresh, "Refreshing GitHub issues") || !strings.Contains(plainRefresh, "Cached GitHub issue") {
		t.Errorf("issues refresh should preserve cached GitHub issues with refreshing banner:\n%s", plainRefresh)
	}

	// 4. Error with cached GitHub issues preserved: shows error + cached rows.
	m.refreshingGH = false
	m.snap.issuesErr = "gh api rate limit exceeded"
	plainErrCached := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(plainErrCached, "gh api rate limit exceeded") || !strings.Contains(plainErrCached, "Cached GitHub issue") {
		t.Errorf("issues refresh error with cached data should show error and cached row:\n%s", plainErrCached)
	}

	// 5. Error with 0 issues: shows error, NEVER "0 issues" or "No issues match filter".
	m.snap.issues = nil
	m.snap.issuesSource = "error"
	plainErrEmpty := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(plainErrEmpty, "gh api rate limit exceeded") {
		t.Errorf("issues error with 0 rows should display error:\n%s", plainErrEmpty)
	}
	for _, bad := range []string{"0 issues", "No issues match"} {
		if strings.Contains(plainErrEmpty, bad) {
			t.Errorf("issues error must NOT show %q:\n%s", bad, plainErrEmpty)
		}
	}
}

func TestPRCoordTuiTrueEmptyStatesWhenLoadedCleanly(t *testing.T) {
	c := NewFixture(t)
	c.WriteConfig(fmt.Sprintf(`
[github]
repo = "acme-corp/clean"
owner = "alice"
base_branch = "main"

[paths]
checkout = %s
worktree_root = %s
`, jsonQuote(c.Checkout), jsonQuote(c.Root)))
	proj, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, Required: true, ReadConfig: true})
	if err != nil {
		t.Fatalf("NewProject: %v", err)
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := tuiLoadLocalSnapshot(proj, false, now)
	if !snap.loadedLocal {
		t.Fatal("expected loadedLocal=true")
	}
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{})
	m.snap = snap
	m.snap.issuesLoaded = true

	checks := []struct {
		tab  tuiTab
		want string
	}{
		{tuiTabOverview, "No unanswered"},
		{tuiTabPRs, "No PRs match"},
		{tuiTabIssues, "No issues match"},
		{tuiTabHosts, "No hosts configured"},
		{tuiTabEvents, "No items match"},
	}
	for _, tc := range checks {
		m.tab = tc.tab
		for _, sz := range [][2]int{{150, 42}, {44, 24}} {
			frame := m.renderFrame(sz[0], sz[1], false)
			assertFrameGeometry(t, fmt.Sprintf("clean-empty-tab-%d", tc.tab), frame, sz[0], sz[1])
			plain := stripANSI(frame)
			if sz[0] == 150 && !strings.Contains(plain, tc.want) {
				t.Errorf("clean-empty tab=%d: expected %q, got:\n%s", tc.tab, tc.want, plain)
			}
		}
	}
}

func TestPRCoordTuiLoadingAndErrorPrivacyRedaction(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	secrets := []string{
		"gpu-box-01",
		"acme-corp/secret-engine",
		"alice-dev",
		"/Users/alice",
		"alice@corp-secret.io",
	}

	for _, level := range []int{1, 2} {
		m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{privacy: level})
		m.snap = tuiSnapshot{
			now:           now,
			projectName:   proj.Name,
			repo:          "acme-corp/secret-engine",
			loadedLocal:   true,
			loadErr:       "failed opening /Users/alice/.local/state/acme-corp/secret-engine on gpu-box-01",
			stateErr:      "corrupt state.json at /Users/alice/state.json for alice-dev",
			triageErr:     "corrupt triage.jsonl on gpu-box-01 for alice@corp-secret.io",
			questionsErr:  "questions.json unreadable at /Users/alice/questions.json",
			trainErr:      "train error on gpu-box-01 for acme-corp/secret-engine",
			journalErr:    "events_journal.json failed at /Users/alice/events.json",
			lifecycleErr:  "lifecycle.json failed for alice-dev",
			efficiencyErr: "efficiency/2026-W50.json failed for acme-corp/secret-engine",
			graphErr:      "graph decode failed for acme-corp/secret-engine",
			locksErr:      "lane.holders locked by alice@corp-secret.io on gpu-box-01",
			issuesErr:     "gh api error for acme-corp/secret-engine as alice-dev (/Users/alice/.config/gh)",
			issuesLoaded:  true,
			hosts: []tuiHostRow{
				{Key: "gpu-box-01", Display: "GPU-Box-Alpha"},
			},
			prs: []tuiPRRow{
				{Number: 101, Author: "alice-dev", Title: "Secret PR"},
			},
		}
		m.prViewLogErr = "open /Users/alice/logs on gpu-box-01: permission denied"

		redSnap, _ := tuiRedactSnapshot(m.snap, level)
		for _, field := range []string{
			redSnap.loadErr, redSnap.stateErr, redSnap.triageErr, redSnap.questionsErr,
			redSnap.trainErr, redSnap.journalErr, redSnap.lifecycleErr, redSnap.efficiencyErr, redSnap.graphErr, redSnap.locksErr,
			redSnap.issuesErr,
		} {
			for _, sec := range secrets {
				if strings.Contains(field, sec) {
					t.Errorf("privacy=%d redacted snapshot field leaked %q: %q", level, sec, field)
				}
			}
		}

		for _, tab := range []tuiTab{tuiTabOverview, tuiTabPRs, tuiTabIssues, tuiTabHosts, tuiTabEvents, tuiTabReports, tuiTabGraph} {
			m.tab = tab
			plain := stripANSI(m.renderFrame(150, 42, false))
			for _, sec := range secrets {
				if strings.Contains(plain, sec) {
					t.Errorf("privacy=%d tab=%d leaked secret %q in:\n%s", level, tab, sec, plain)
				}
			}
		}
	}
}
