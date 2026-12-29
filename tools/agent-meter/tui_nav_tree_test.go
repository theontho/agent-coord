package meter

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAssociateSessionJobsToSubagents_ExplicitTightestAndRoot(t *testing.T) {
	t.Parallel()
	baseTS := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC).Unix()

	sess := LinkedSession{
		Kind:    "claude",
		Session: "sess-root-alpha",
		Repo:    "agent-coord",
		Cwd:     "/Users/alice/src/agent-coord",
		FirstTS: baseTS,
		LastTS:  baseTS + 3600,
		Subagents: []LinkedSubagent{
			{
				Session: "sub-wide-worker",
				Model:   "claude-opus-4-6",
				Cwd:     "/Users/alice/src/agent-coord",
				Repo:    "agent-coord",
				FirstTS: baseTS + 100,
				LastTS:  baseTS + 900, // 800s window
			},
			{
				Session: "sub-tight-worker",
				Model:   "claude-sonnet-4-6",
				Cwd:     "/Users/alice/src/agent-coord",
				Repo:    "agent-coord",
				FirstTS: baseTS + 200,
				LastTS:  baseTS + 450, // tighter 250s window inside sub-wide-worker
			},
			{
				Session: "sub-explicit-wt",
				Model:   "claude-haiku-4-5",
				Cwd:     "/Users/alice/worktrees/sub-wt-99",
				Repo:    "agent-coord",
				FirstTS: baseTS + 1200,
				LastTS:  baseTS + 1400,
			},
			{
				Session: "sub-other-repo",
				Model:   "claude-haiku-4-5",
				Cwd:     "/Users/alice/src/unrelated-repo",
				Repo:    "unrelated-repo",
				FirstTS: baseTS + 2000,
				LastTS:  baseTS + 2400,
			},
		},
		CoordJobs: []LinkedCoordJob{
			// Tightest overlap inside sub-tight-worker ([250, 350]).
			{ID: "L101", Agent: "agent-coord", Label: "go test tight", Repo: "agent-coord", Cores: 4, Mem: 4 * GiB, RunSec: 100, EndedAt: baseTS + 350},
			// Only overlaps sub-wide-worker ([600, 750]).
			{ID: "L102", Agent: "agent-coord", Label: "go test wide", Repo: "agent-coord", Cores: 4, Mem: 4 * GiB, RunSec: 150, EndedAt: baseTS + 750},
			// Explicit worktree agent match to sub-explicit-wt even slightly outside its timestamps.
			{ID: "L103", Agent: "sub-wt-99", Label: "explicit wt job", Repo: "agent-coord", Cores: 2, Mem: 2 * GiB, RunSec: 60, EndedAt: baseTS + 1500},
			// Explicit session ID match to sub-explicit-wt.
			{ID: "L104", Agent: "sub-explicit-wt", Label: "explicit id job", Repo: "agent-coord", Cores: 2, Mem: 2 * GiB, RunSec: 40, EndedAt: baseTS + 1350},
			// Overlaps sub-other-repo in time ([2100, 2200]), but Repo mismatches -> stays at root!
			{ID: "L105", Agent: "agent-coord", Label: "root repo mismatch", Repo: "agent-coord", Cores: 2, Mem: 2 * GiB, RunSec: 100, EndedAt: baseTS + 2200},
			// Outside all subagent windows ([3000, 3120]) -> stays at root!
			{ID: "L106", Agent: "agent-coord", Label: "root standalone", Repo: "agent-coord", Cores: 4, Mem: 4 * GiB, RunSec: 120, EndedAt: baseTS + 3120},
		},
	}

	assoc := AssociateSessionJobsToSubagents(sess)

	assertEq(t, assoc.JobOwner["L101"], "sub-tight-worker")
	assertEq(t, assoc.JobOwner["L102"], "sub-wide-worker")
	assertEq(t, assoc.JobOwner["L103"], "sub-explicit-wt")
	assertEq(t, assoc.JobOwner["L104"], "sub-explicit-wt")
	assertEq(t, assoc.JobOwner["L105"], "")
	assertEq(t, assoc.JobOwner["L106"], "")

	assertEq(t, len(assoc.BySubagent["sub-tight-worker"]), 1)
	assertEq(t, len(assoc.BySubagent["sub-wide-worker"]), 1)
	assertEq(t, len(assoc.BySubagent["sub-explicit-wt"]), 2)
	assertEq(t, len(assoc.BySubagent["sub-other-repo"]), 0)
	assertEq(t, len(assoc.RootJobs), 2)
	assertEq(t, assoc.RootJobs[0].ID, "L105")
	assertEq(t, assoc.RootJobs[1].ID, "L106")
}

func TestFindSessionsForJob_DirectOverlapAndNestedSubagents(t *testing.T) {
	t.Parallel()
	baseTS := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	costA, costB, costSub := 12.50, 8.25, 3.40

	sessA := LinkedSession{
		Kind:       "claude",
		Session:    "sess-alpha-1111",
		Repo:       "agent-coord",
		Cwd:        "/Users/alice/src/agent-coord",
		Model:      "claude-opus-4-6",
		FirstTS:    baseTS,
		LastTS:     baseTS + 1800,
		TotalUsage: TokenUsage{Input: 500_000, Output: 100_000, Cost: &costA},
		Subagents: []LinkedSubagent{
			{
				Session: "sub-alpha-owner",
				Model:   "claude-sonnet-4-6",
				FirstTS: baseTS + 300,
				LastTS:  baseTS + 700,
				Usage:   TokenUsage{Input: 120_000, Output: 30_000, Cost: &costSub},
			},
			{
				Session: "sub-alpha-later",
				Model:   "claude-haiku-4-5",
				FirstTS: baseTS + 1200,
				LastTS:  baseTS + 1500,
				Usage:   TokenUsage{Input: 20_000, Output: 5_000},
			},
		},
		CoordJobCount: 1,
		CoordJobs: []LinkedCoordJob{
			{ID: "L500", Agent: "agent-coord", Label: "go test -race", Repo: "agent-coord", Cores: 4, Mem: 8 * GiB, RunSec: 180, EndedAt: baseTS + 600},
		},
	}

	sessB := LinkedSession{
		Kind:       "codex",
		Session:    "sess-beta-2222",
		Repo:       "agent-coord",
		Cwd:        "/Users/alice/src/agent-coord",
		Model:      "gpt-5",
		FirstTS:    baseTS + 200,
		LastTS:     baseTS + 900,
		TotalUsage: TokenUsage{Input: 300_000, Output: 50_000, Cost: &costB},
		Subagents: []LinkedSubagent{
			{
				Session: "sub-beta-overlap",
				Model:   "gpt-5-mini",
				FirstTS: baseTS + 400,
				LastTS:  baseTS + 650,
				Usage:   TokenUsage{Input: 80_000, Output: 15_000},
			},
		},
	}

	sessOtherRepo := LinkedSession{
		Kind:       "claude",
		Session:    "sess-other-repo",
		Repo:       "different-repo",
		FirstTS:    baseTS,
		LastTS:     baseTS + 1800,
		TotalUsage: TokenUsage{Input: 999_000},
	}

	sessOutOfWindow := LinkedSession{
		Kind:       "claude",
		Session:    "sess-old-window",
		Repo:       "agent-coord",
		FirstTS:    baseTS - 7200,
		LastTS:     baseTS - 3600,
		TotalUsage: TokenUsage{Input: 888_000},
	}

	job := TuiJobSummary{
		ID:      "L500",
		Label:   "go test -race",
		Agent:   "agent-coord",
		Repo:    "agent-coord",
		State:   "DONE",
		StartTS: baseTS + 420,
		EndTS:   baseTS + 600,
		WallSec: 180,
	}

	got := FindSessionsForJob(job, []LinkedSession{sessOutOfWindow, sessB, sessOtherRepo, sessA})
	if len(got) != 2 {
		t.Fatalf("expected 2 associated sessions (sessA direct + sessB overlap), got %d: %+v", len(got), got)
	}
	// Direct match always ranks first.
	assertEq(t, got[0].Session.Session, "sess-alpha-1111")
	assertEq(t, got[0].MatchKind, "direct")
	if len(got[0].Subagents) != 1 || got[0].Subagents[0].Subagent.Session != "sub-alpha-owner" || got[0].Subagents[0].MatchKind != "direct" {
		t.Fatalf("expected sub-alpha-owner direct subagent match, got %+v", got[0].Subagents)
	}

	// Overlapping sibling ranks second with overlapping subagent.
	assertEq(t, got[1].Session.Session, "sess-beta-2222")
	assertEq(t, got[1].MatchKind, "overlap")
	if len(got[1].Subagents) != 1 || got[1].Subagents[0].Subagent.Session != "sub-beta-overlap" || got[1].Subagents[0].MatchKind != "overlap" {
		t.Fatalf("expected sub-beta-overlap subagent match, got %+v", got[1].Subagents)
	}

	// Live active lease (not yet in completed CoordJobs) still matches via repo + time overlap.
	liveJob := TuiJobSummary{
		ID:      "L999-live",
		Label:   "cargo build",
		Agent:   "agent-coord",
		Repo:    "agent-coord",
		State:   "HELD",
		Active:  true,
		StartTS: baseTS + 450,
		EndTS:   baseTS + 550,
		WallSec: 100,
	}
	liveGot := FindSessionsForJob(liveJob, []LinkedSession{sessA, sessB, sessOtherRepo})
	if len(liveGot) != 2 {
		t.Fatalf("expected 2 overlap matches for active lease, got %d", len(liveGot))
	}
	assertEq(t, liveGot[0].MatchKind, "overlap")
	assertEq(t, liveGot[1].MatchKind, "overlap")
}

func TestSessionTree_HierarchicalConnectorsFoldAndExpandAll(t *testing.T) {
	t.Parallel()
	baseTS := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC).Unix()
	c1, c2 := 9.00, 4.00
	sess := LinkedSession{
		Kind:          "claude",
		Session:       "sess-tree-001",
		Repo:          "agent-coord",
		Model:         "claude-opus-4-6",
		FirstTS:       baseTS,
		LastTS:        baseTS + 3600,
		OwnUsage:      TokenUsage{Input: 100_000, Output: 50_000, Cost: &c1},
		TotalUsage:    TokenUsage{Input: 300_000, Output: 100_000, Cost: &c1},
		SubagentCount: 2,
		Subagents: []LinkedSubagent{
			{
				Session: "sub-worker-1",
				Model:   "claude-opus-4-6",
				FirstTS: baseTS + 100,
				LastTS:  baseTS + 800,
				Usage:   TokenUsage{Input: 120_000, Output: 30_000, CacheRead: 900_000, Turns: 14, Cost: &c1},
			},
			{
				Session: "sub-worker-2",
				Model:   "claude-sonnet-4-6",
				FirstTS: baseTS + 1000,
				LastTS:  baseTS + 1500,
				Usage:   TokenUsage{Input: 80_000, Output: 20_000, Turns: 8, Cost: &c2},
			},
		},
		CoordJobCount: 3,
		CoordJobs: []LinkedCoordJob{
			{ID: "L201", Agent: "agent-coord", Label: "sub1-job-a", Repo: "agent-coord", Cores: 4, Mem: 4 * GiB, RunSec: 120, EndedAt: baseTS + 400},
			{ID: "L202", Agent: "agent-coord", Label: "sub1-job-b", Repo: "agent-coord", Cores: 6, Mem: 8 * GiB, RunSec: 180, EndedAt: baseTS + 700, Why: "oom"},
			{ID: "L203", Agent: "agent-coord", Label: "root-direct-job", Repo: "agent-coord", Cores: 2, Mem: 2 * GiB, RunSec: 90, EndedAt: baseTS + 3000},
		},
	}

	// Default expanded (2 nested jobs <= 20): sub-worker-1 -> [L202, L201], sub-worker-2, L203 (root).
	items := BuildSessionTreeItemsWithCollapse(sess, "all", "cost", nil)
	if len(items) != 5 {
		t.Fatalf("expected 5 tree items (2 subs + 2 nested jobs + 1 root job), got %d: %+v", len(items), items)
	}
	assertEq(t, items[0].Kind, sessionTreeKindSubagent)
	assertEq(t, items[0].ID, "sub-worker-1")
	assertEq(t, items[0].Depth, 0)
	assertEq(t, items[0].ChildJobCount, 2)
	assertEq(t, items[1].Kind, sessionTreeKindJob)
	assertEq(t, items[1].Depth, 1)
	assertEq(t, items[1].ParentSubID, "sub-worker-1")
	assertEq(t, items[2].Kind, sessionTreeKindJob)
	assertEq(t, items[2].Depth, 1)
	assertEq(t, items[2].ParentSubID, "sub-worker-1")
	assertEq(t, items[2].IsLastSibling, true)
	assertEq(t, items[3].ID, "sub-worker-2")
	assertEq(t, items[3].Depth, 0)
	assertEq(t, items[4].ID, "L203")
	assertEq(t, items[4].Depth, 0)
	assertEq(t, items[4].IsLastSibling, true)

	// Render and verify box-drawing connectors, child job badge, and inline inspector card with linked jobs.
	ser := TuiSessionSeries{SessionID: sess.Session, Loaded: true, StartTS: baseTS, EndTS: baseTS + 3600, TokensPerMin: []float64{1000, 2000}, PeakTokensPerMin: 2000}
	st := DefaultSessionViewState()
	st.ExpandedSubID = "sub-worker-1"
	lines := RenderFullScreenSessionView(sess, &ser, "macbook", 132, 34, &st, makeTuiPalette(false), nil)
	plain := stripANSI(strings.Join(lines, "\n"))
	for _, want := range []string{"├─▾", "2 jobs", "│ ├─•", "│ └─•", "└─•", "Linked Jobs (2):", "L201", "L202"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("hierarchical tree missing %q:\n%s", want, plain)
		}
	}

	// Interactive Space / Left / Right / 'e' collapse & expand on tuiModel.
	m := sampleTuiModel(baseTS + 3600)
	m.snap.linked.Sessions = []LinkedSession{sess}
	m.tab = tuiTabSessions
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	m.sessionViewSeries = &ser
	m.sessionViewNeedsFetch = false

	assertEq(t, len(m.sessionViewTreeItems()), 5)
	// Cursor is on sub-worker-1 (idx 0): Space collapses its 2 nested jobs -> 3 visible items!
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: ' '})
	assertEq(t, len(m.sessionViewTreeItems()), 3)
	assertEq(t, m.sessionViewTreeItems()[0].Collapsed, true)

	// Right arrow expands sub-worker-1 back -> 5 items.
	m.handleKey(tuiKeyEvent{kind: keyRight})
	assertEq(t, len(m.sessionViewTreeItems()), 5)
	assertEq(t, m.sessionViewTreeItems()[0].Collapsed, false)

	// Second Right arrow steps into first nested child job (idx 1).
	m.handleKey(tuiKeyEvent{kind: keyRight})
	assertEq(t, m.sessionViewState.Cursor, 1)
	assertEq(t, m.sessionViewTreeItems()[1].Depth, 1)

	// Left arrow on nested child job jumps cursor back to parent subagent (idx 0).
	m.handleKey(tuiKeyEvent{kind: keyLeft})
	assertEq(t, m.sessionViewState.Cursor, 0)

	// Left arrow on expanded subagent collapses it again.
	m.handleKey(tuiKeyEvent{kind: keyLeft})
	assertEq(t, len(m.sessionViewTreeItems()), 3)

	// 'e' toggles expand-all -> expands back to 5; second 'e' collapses all -> 3.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'e'})
	assertEq(t, len(m.sessionViewTreeItems()), 5)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'e'})
	assertEq(t, len(m.sessionViewTreeItems()), 3)

	// Default auto-collapse when > 20 nested jobs.
	manyJobs := make([]LinkedCoordJob, 0, 24)
	for i := 0; i < 24; i++ {
		manyJobs = append(manyJobs, LinkedCoordJob{
			ID: fmt.Sprintf("L%03d", 300+i), Agent: "agent-coord", Label: fmt.Sprintf("job-%d", i),
			Repo: "agent-coord", Cores: 2, Mem: 2 * GiB, RunSec: 20, EndedAt: baseTS + 150 + int64(i*20),
		})
	}
	heavySess := sess
	heavySess.CoordJobs = manyJobs
	heavySess.CoordJobCount = len(manyJobs)
	heavySt := DefaultSessionViewState()
	effCol := sessionViewEffectiveCollapsed(heavySess, &heavySt)
	if !effCol["sub-worker-1"] {
		t.Fatalf("expected >20 nested jobs to default-collapse sub-worker-1, got %+v", effCol)
	}
	collapsedItems := BuildSessionTreeItemsWithCollapse(heavySess, "all", "cost", effCol)
	assertEq(t, len(collapsedItems), 2) // only the 2 subagents shown when collapsed
}

func TestJobView_AssociatedSessionsSmoothCrosshairAndPrivacy(t *testing.T) {
	t.Parallel()
	baseTS := time.Date(2026, 12, 14, 14, 15, 0, 0, time.UTC).Unix()
	costA, costSub := 42.75, 11.20
	job := sampleJobForViewTest(false)
	job.ID = "L24767"
	job.Label = "secret-build-pipeline"
	job.Agent = "secret-wt-agent"
	job.Repo = "secret-monorepo"
	job.StartTS = baseTS
	job.EndTS = baseTS + 374
	ser := sampleSeriesForViewTest()
	ser.JobID = job.ID
	ser.StartTS = job.StartTS
	ser.EndTS = job.EndTS

	linked := []TuiJobLinkedSession{
		{
			Session: LinkedSession{
				Kind:       "claude",
				Session:    "sess-secret-alpha99",
				Repo:       "secret-monorepo",
				Branch:     "feat/secret-99",
				Model:      "claude-opus-4-6",
				FirstTS:    baseTS - 300,
				LastTS:     baseTS + 600,
				TotalUsage: TokenUsage{Input: 1_500_000, Output: 250_000, Cost: &costA},
			},
			Subagents: []TuiJobLinkedSubagent{
				{
					Subagent: LinkedSubagent{
						Session: "sub-secret-child77",
						Model:   "claude-sonnet-4-6",
						FirstTS: baseTS + 10,
						LastTS:  baseTS + 360,
						Usage:   TokenUsage{Input: 400_000, Output: 90_000, Cost: &costSub},
					},
					MatchKind: "direct",
				},
			},
			MatchKind: "direct",
			Overlap:   374,
		},
		{
			Session: LinkedSession{
				Kind:       "codex",
				Session:    "sess-secret-beta88",
				Repo:       "secret-monorepo",
				Model:      "gpt-5",
				FirstTS:    baseTS + 50,
				LastTS:     baseTS + 500,
				TotalUsage: TokenUsage{Input: 600_000, Output: 120_000},
			},
			MatchKind: "overlap",
			Overlap:   324,
		},
	}

	viewports := [][2]int{{160, 48}, {132, 32}, {90, 26}, {44, 24}}
	for _, vp := range viewports {
		w, h := vp[0], vp[1]
		for _, color := range []bool{false, true} {
			for _, priv := range []int{0, 1, 2} {
				st := DefaultJobViewState()
				st.Privacy = priv
				st.ScrubCol = min(15, w-1)
				st.ScrubPinned = true
				var lay TuiJobViewLayout
				lines := RenderFullScreenJobViewWithState(job, ser, linked, "MacBookPro.localdomain", w, h, &st, makeTuiPalette(color), &lay)
				if len(lines) != h {
					t.Fatalf("%dx%d color=%v priv=%d: got %d lines want %d", w, h, color, priv, len(lines), h)
				}
				for i, ln := range lines {
					if vw := tuiVisibleWidth(ln); vw != w {
						t.Fatalf("%dx%d color=%v priv=%d line %d: width %d != %d (%q)", w, h, color, priv, i, vw, w, stripANSI(ln))
					}
					plainLine := stripANSI(ln)
					if strings.HasPrefix(plainLine, "│") && !strings.HasSuffix(plainLine, "│") {
						t.Fatalf("%dx%d color=%v priv=%d line %d broken right border: %q", w, h, color, priv, i, plainLine)
					}
				}
				plain := stripANSI(strings.Join(lines, "\n"))
				if !strings.Contains(plain, "◆ ") {
					t.Fatalf("%dx%d color=%v priv=%d: missing synchronized crosshair readout:\n%s", w, h, color, priv, plain)
				}
				if lay.GraphTopRow < 0 || lay.GraphBotRow < lay.GraphTopRow {
					t.Fatalf("%dx%d: invalid graph hit bounds %+v", w, h, lay)
				}
				if lay.AssocStartRow < 0 || len(lay.AssocRowMap) == 0 {
					t.Fatalf("%dx%d: invalid associated sessions hit bounds %+v", w, h, lay)
				}
				if priv == 0 {
					if w >= 90 {
						wants := []string{"Associated Sessions & Subagents", "[direct]", "[overlap]", "sess-secret-alph", "sub-secret-child77"}
						if w >= 132 {
							wants = append(wants, "sess-secret-alpha99")
						}
						for _, want := range wants {
							if !strings.Contains(plain, want) {
								t.Fatalf("%dx%d priv=0 missing %q:\n%s", w, h, want, plain)
							}
						}
					} else {
						if !strings.Contains(plain, "Assoc Sessions") || !strings.Contains(plain, "[dir]") {
							t.Fatalf("%dx%d priv=0 compact missing assoc panel:\n%s", w, h, plain)
						}
					}
				}
				if priv >= 1 {
					for _, leak := range []string{
						"MacBookPro.localdomain",
						"secret-monorepo",
						"secret-build-pipeline",
						"secret-wt-agent",
						"sess-secret-alpha99",
						"sess-secret-beta88",
						"sub-secret-child77",
					} {
						if strings.Contains(plain, leak) {
							t.Fatalf("%dx%d priv=%d leaked %q:\n%s", w, h, priv, leak, plain)
						}
					}
				}
				if priv >= 2 {
					for _, leak := range []string{"L24767", "$42.75", "$11.20", "$0.0018"} {
						if strings.Contains(plain, leak) {
							t.Fatalf("%dx%d priv=2 leaked %q:\n%s", w, h, leak, plain)
						}
					}
				}
			}
		}
	}
}

func TestSeamlessBidirectionalNavStack_RoundTripAndCap16(t *testing.T) {
	baseTS := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	costA, costB, costSub := 18.00, 12.00, 5.00

	sessA := LinkedSession{
		Kind:          "claude",
		Session:       "sess-A-1000",
		Repo:          "secret-repo",
		Model:         "claude-opus-4-6",
		FirstTS:       baseTS,
		LastTS:        baseTS + 1800,
		OwnUsage:      TokenUsage{Input: 200_000, Output: 50_000, Cost: &costA},
		TotalUsage:    TokenUsage{Input: 300_000, Output: 80_000, Cost: &costA},
		SubagentCount: 1,
		Subagents: []LinkedSubagent{
			{
				Session: "sub-A1",
				Model:   "claude-sonnet-4-6",
				FirstTS: baseTS + 200,
				LastTS:  baseTS + 800,
				Usage:   TokenUsage{Input: 100_000, Output: 30_000, Cost: &costSub},
			},
		},
		CoordJobCount: 1,
		CoordJobs: []LinkedCoordJob{
			{ID: "L1", Agent: "secret-repo", Label: "cargo test", Repo: "secret-repo", Cores: 4, Mem: 8 * GiB, RunSec: 180, EndedAt: baseTS + 600},
		},
	}

	sessB := LinkedSession{
		Kind:          "codex",
		Session:       "sess-B-2000",
		Repo:          "secret-repo",
		Model:         "gpt-5",
		FirstTS:       baseTS + 100,
		LastTS:        baseTS + 1200,
		OwnUsage:      TokenUsage{Input: 150_000, Output: 40_000, Cost: &costB},
		TotalUsage:    TokenUsage{Input: 220_000, Output: 60_000, Cost: &costB},
		SubagentCount: 1,
		Subagents: []LinkedSubagent{
			{
				Session: "sub-B1",
				Model:   "gpt-5-mini",
				FirstTS: baseTS + 400,
				LastTS:  baseTS + 650,
				Usage:   TokenUsage{Input: 70_000, Output: 20_000},
			},
		},
	}

	jobL1 := TuiJobSummary{
		ID: "L1", Label: "cargo test", Agent: "secret-repo", Repo: "secret-repo",
		State: "DONE", StartTS: baseTS + 420, EndTS: baseTS + 600, WallSec: 180,
		ResCores: 4, ResMemBytes: 8 * GiB, CoresAvg: 3.1, CoresMax: 4.0, MemPeakBytes: 4 * GiB,
	}

	m := sampleTuiModel(baseTS + 1800)
	m.snap.host = "dev-box"
	m.snap.linked.Sessions = []LinkedSession{sessA, sessB}
	m.snap.recentJobs = []TuiJobSummary{jobL1}

	// 1. Start on Sessions tab -> Enter opens Session A.
	m.tab = tuiTabSessions
	m.cursor[tuiTabSessions] = 0
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.sessionViewOpen, true)
	assertEq(t, m.sessionViewSession.Session, "sess-A-1000")
	assertEq(t, len(m.navStack), 0)

	sessASeries := &TuiSessionSeries{SessionID: "sess-A-1000", Loaded: true, StartTS: baseTS, EndTS: baseTS + 1800, TokensPerMin: []float64{500, 1200}, PeakTokensPerMin: 1200}
	m.sessionViewSeries = sessASeries
	m.sessionViewNeedsFetch = false

	// 2. Navigate to nested Job L1 under Subagent sub-A1 (row 0 = sub-A1, row 1 = nested L1) -> Enter opens Job L1!
	items := m.sessionViewTreeItems()
	if len(items) < 2 || items[1].Kind != sessionTreeKindJob || items[1].ID != "L1" || items[1].Depth != 1 {
		t.Fatalf("expected nested job L1 at index 1 under sub-A1, got %+v", items)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'j'})
	assertEq(t, m.sessionViewState.Cursor, 1)
	m.handleKey(tuiKeyEvent{kind: keyEnter})

	assertEq(t, m.jobViewOpen, true)
	assertEq(t, m.sessionViewOpen, false)
	assertEq(t, m.jobViewJob.ID, "L1")
	assertEq(t, len(m.navStack), 1)
	assertEq(t, m.navStackTopKind(), tuiNavSession)

	jobL1Series := sampleSeriesForViewTest()
	jobL1Series.JobID = "L1"
	jobL1Series.StartTS = jobL1.StartTS
	jobL1Series.EndTS = jobL1.EndTS
	m.jobViewSeries = jobL1Series
	m.jobViewNeedsFetch = false

	// Render Job L1 and verify breadcrumb trail + associated sessions + smooth per-column mouse hover!
	frameL1 := stripANSI(m.renderFrame(132, 34, false))
	for _, want := range []string{"4:Sessions › sess-A-1000 › L1", "sess-A-1000", "sess-B-2000", "sub-B1", "Esc back to session"} {
		if !strings.Contains(frameL1, want) {
			t.Fatalf("Job L1 frame missing %q:\n%s", want, frameL1)
		}
	}

	// Smooth 1-column mouse hover across Job L1 Braille graphs.
	gRow := m.jobViewTopRow + m.jobViewLayout.GraphTopRow
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 20, mouseRow: gRow})
	assertEq(t, m.jobViewState.ScrubCol, 19)
	assertEq(t, m.jobViewState.ScrubPinned, false)
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 21, mouseRow: gRow})
	assertEq(t, m.jobViewState.ScrubCol, 20) // smooth 1-col step!
	// Left click (press + release) pins; Esc clears scrub without leaving Job View!
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 21, mouseRow: gRow})
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 21, mouseRow: gRow, mouseRelease: true})
	assertEq(t, m.jobViewState.ScrubPinned, true)
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.jobViewOpen, true)
	assertEq(t, m.jobViewState.ScrubCol, -1)

	// 3. Navigate in Associated Sessions to nested Subagent sub-B1 under Session B -> Enter opens Session B with sub-B1 focused & expanded!
	assocRows := BuildJobAssocRows(m.jobViewAssocSessions())
	subB1Idx := -1
	for i, r := range assocRows {
		if r.Kind == "subagent" && r.Subagent != nil && r.Subagent.Session == "sub-B1" {
			subB1Idx = i
			break
		}
	}
	if subB1Idx < 0 {
		t.Fatalf("expected sub-B1 in Job L1 associated rows, got %+v", assocRows)
	}
	for i := 0; i < subB1Idx; i++ {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'j'})
	}
	assertEq(t, m.jobViewState.Cursor, subB1Idx)
	m.handleKey(tuiKeyEvent{kind: keyEnter})

	assertEq(t, m.sessionViewOpen, true)
	assertEq(t, m.jobViewOpen, false)
	assertEq(t, m.sessionViewSession.Session, "sess-B-2000")
	assertEq(t, m.sessionViewState.ExpandedSubID, "sub-B1")
	assertEq(t, len(m.navStack), 2)
	assertEq(t, m.navStackTopKind(), tuiNavJob)

	// Verify live breadcrumb at depth 2 (and privacy redaction on breadcrumb!).
	frameB := stripANSI(m.renderFrame(132, 34, false))
	if !strings.Contains(frameB, "4:Sessions › sess-A-1000 › L1 › sess-B-2000") {
		t.Fatalf("expected 3-hop breadcrumb trail:\n%s", frameB)
	}
	if !strings.Contains(frameB, "Esc back to job") {
		t.Fatalf("expected footer 'Esc back to job':\n%s", frameB)
	}
	m.privacy = 2
	frameBPriv := stripANSI(m.renderFrame(132, 34, false))
	for _, leak := range []string{"sess-A-1000", "sess-B-2000", "sub-B1", "secret-repo", "L1"} {
		if strings.Contains(frameBPriv, leak) {
			t.Fatalf("breadcrumb/session view at privacy=2 leaked %q:\n%s", leak, frameBPriv)
		}
	}
	m.privacy = 0

	// 4. Backspace pops back to Job L1 (preserving cursor on sub-B1 and loaded jobL1Series!).
	m.handleKey(tuiKeyEvent{kind: keyBackspace})
	assertEq(t, m.jobViewOpen, true)
	assertEq(t, m.sessionViewOpen, false)
	assertEq(t, m.jobViewJob.ID, "L1")
	assertEq(t, m.jobViewState.Cursor, subB1Idx)
	if m.jobViewSeries == nil {
		t.Fatal("popping back to Job L1 should restore loaded jobViewSeries")
	}
	assertEq(t, len(m.navStack), 1)

	// 5. Esc pops back to Session A (preserving cursor on nested L1 and loaded sessASeries!).
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.sessionViewOpen, true)
	assertEq(t, m.jobViewOpen, false)
	assertEq(t, m.sessionViewSession.Session, "sess-A-1000")
	assertEq(t, m.sessionViewState.Cursor, 1)
	if m.sessionViewSeries == nil {
		t.Fatal("popping back to Session A should restore loaded sessionViewSeries")
	}
	assertEq(t, len(m.navStack), 0)

	// 6. Final Esc returns cleanly to 4:Sessions tab!
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.sessionViewOpen, false)
	assertEq(t, m.jobViewOpen, false)
	assertEq(t, m.tab, tuiTabSessions)

	// 7. Reverse entry from 5:Jobs tab -> Job L1 -> Session A -> Esc -> Job L1 -> Esc -> 5:Jobs!
	m.snap.status["leases"] = nil
	m.snap.status["queue"] = nil
	m.tab = tuiTabLeases
	m.cursor[tuiTabLeases] = 0
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.jobViewOpen, true)
	assertEq(t, m.jobViewJob.ID, "L1")
	assertEq(t, m.navOriginTab, tuiTabLeases)
	m.handleKey(tuiKeyEvent{kind: keyEnter}) // row 0 is sess-A-1000
	assertEq(t, m.sessionViewOpen, true)
	assertEq(t, m.sessionViewSession.Session, "sess-A-1000")
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.jobViewOpen, true)
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.jobViewOpen, false)
	assertEq(t, m.tab, tuiTabLeases)

	// 8. Cyclic hops beyond 16 are capped cleanly at tuiNavStackMax (16) and elide cleanly on narrow terminals!
	m.tab = tuiTabSessions
	m.openSessionViewFromTab(sessA)
	for i := 0; i < 25; i++ {
		m.jumpSessionToJob(jobL1)
		m.jumpJobToSession(sessB, "")
	}
	if len(m.navStack) != tuiNavStackMax {
		t.Fatalf("expected navStack capped at %d, got %d", tuiNavStackMax, len(m.navStack))
	}
	narrowFrame := m.renderFrame(44, 24, false)
	for i, ln := range strings.Split(narrowFrame, "\n") {
		if vw := tuiVisibleWidth(ln); vw != 44 {
			t.Fatalf("capped cyclic narrow frame line %d width %d != 44 (%q)", i, vw, ln)
		}
	}
	if !strings.Contains(stripANSI(narrowFrame), "…") {
		t.Fatalf("expected elided breadcrumb '…' on narrow 44-col deep stack:\n%s", stripANSI(narrowFrame))
	}

	// Verify Backspace key decoding for both 0x7f and 0x08.
	evs := tuiDecodeKeys("\x7f\x08")
	if len(evs) != 2 || evs[0].kind != keyBackspace || evs[1].kind != keyBackspace {
		t.Fatalf("expected 0x7f and 0x08 to decode as keyBackspace, got %+v", evs)
	}
}

func TestNavTree_CopilotReviewRegressions(t *testing.T) {
	t.Parallel()
	baseTS := time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC).Unix()

	// 1. Long 14-char tail breadcrumb segments on 44-col terminal keep full current-view label unclipped.
	m := sampleTuiModel(baseTS + 1800)
	m.tab = tuiTabSessions
	s1 := LinkedSession{Kind: "claude", Session: "sess-alpha-1234", Repo: "repo-a", FirstTS: baseTS, LastTS: baseTS + 600}
	s2 := LinkedSession{Kind: "claude", Session: "sess-final-9876", Repo: "repo-a", FirstTS: baseTS, LastTS: baseTS + 600}
	j1 := TuiJobSummary{ID: "JOB-LONG-99999", Label: "build", Repo: "repo-a", StartTS: baseTS, EndTS: baseTS + 200, WallSec: 200}
	m.openSessionViewFromTab(s1)
	m.jumpSessionToJob(j1)
	m.jumpJobToSession(s2, "")
	bc := stripANSI(m.renderBreadcrumbBar(44, makeTuiPalette(false), nil))
	if vw := tuiVisibleWidth(bc); vw != 44 {
		t.Fatalf("44-col breadcrumb width=%d want 44 (%q)", vw, bc)
	}
	if !strings.Contains(bc, "sess-final-987") {
		t.Fatalf("expected full current-view label preserved in 44-col breadcrumb, got %q", bc)
	}

	// 2. Shared per-frame redactor at privacy=2 keeps identical alias across breadcrumb and detail header.
	mPriv := sampleTuiModel(baseTS + 1800)
	mPriv.devBar = ""
	mPriv.snap.status = nil
	mPriv.snap.host = "secret-host"
	mPriv.snap.linked.Sessions = []LinkedSession{
		{Kind: "claude", Session: "first-secret-sess", Repo: "repo-a", FirstTS: baseTS, LastTS: baseTS + 600},
		{Kind: "claude", Session: "second-secret-sess", Repo: "repo-a", FirstTS: baseTS, LastTS: baseTS + 600},
	}
	mPriv.snap.recentJobs = []TuiJobSummary{
		{ID: "L100", Label: "first-job", Repo: "repo-a", StartTS: baseTS, EndTS: baseTS + 100, WallSec: 100},
		{ID: "L200", Label: "second-job", Repo: "repo-a", StartTS: baseTS + 100, EndTS: baseTS + 200, WallSec: 100},
	}
	mPriv.privacy = 2
	mPriv.tab = tuiTabLeases
	mPriv.openJobViewFromTab(mPriv.snap.recentJobs[1]) // L200 is aliased J-2 in snapshot redactor!
	mPriv.jobViewSeries = sampleSeriesForViewTest()
	jLines := strings.Split(stripANSI(mPriv.renderFrame(120, 30, false)), "\n")
	if !strings.Contains(jLines[0], "J-2") || !strings.Contains(jLines[2], "J-2") {
		t.Fatalf("expected shared redactor alias J-2 in BOTH breadcrumb (%q) and job header (%q)", jLines[0], jLines[2])
	}
	if strings.Contains(jLines[2], "J-1") {
		t.Fatalf("job header must not reset redactor to J-1 when breadcrumb is J-2:\n%s", strings.Join(jLines[:4], "\n"))
	}

	mPriv.openSessionViewFromTab(mPriv.snap.linked.Sessions[1]) // second-secret-sess is sess-2!
	mPriv.sessionViewSeries = &TuiSessionSeries{SessionID: "second-secret-sess", Loaded: true, StartTS: baseTS, EndTS: baseTS + 600}
	sLines := strings.Split(stripANSI(mPriv.renderFrame(120, 30, false)), "\n")
	if !strings.Contains(sLines[0], "sess-2") || !strings.Contains(sLines[2], "sess-2") {
		t.Fatalf("expected shared redactor alias sess-2 in BOTH breadcrumb (%q) and session header (%q)", sLines[0], sLines[2])
	}

	// 3. Keyboard scrubbing in Job View steps strictly 1 column at a time at 132 & 160 widths.
	for _, w := range []int{132, 160} {
		st := DefaultJobViewState()
		JobViewStepScrub(&st, w, 1)
		assertEq(t, st.ScrubCol, 0)
		JobViewStepScrub(&st, w, 1)
		assertEq(t, st.ScrubCol, 1)
		JobViewStepScrub(&st, w, 1)
		assertEq(t, st.ScrubCol, 2)
		JobViewStepScrub(&st, w, -1)
		assertEq(t, st.ScrubCol, 1)
	}

	// 4. Hovering along GraphBotRow in Job View keeps GraphTopRow/GraphBotRow stable (zero flicker).
	mHover := sampleTuiModel(baseTS + 600)
	mHover.snap.linked.Sessions = []LinkedSession{s1}
	job := sampleJobForViewTest(false)
	job.StartTS = baseTS
	job.EndTS = baseTS + 374
	ser := sampleSeriesForViewTest()
	ser.StartTS = job.StartTS
	ser.EndTS = job.EndTS
	mHover.openJobViewFromTab(job)
	mHover.jobViewSeries = ser
	mHover.jobViewNeedsFetch = false

	mHover.renderFrame(120, 30, false)
	topBefore := mHover.jobViewLayout.GraphTopRow
	botBefore := mHover.jobViewLayout.GraphBotRow
	if topBefore < 0 || botBefore < topBefore {
		t.Fatalf("invalid initial graph bounds: %+v", mHover.jobViewLayout)
	}
	botScreenRow := mHover.jobViewTopRow + botBefore
	// Move horizontally along the exact bottom graph row across consecutive columns.
	for col := 10; col <= 13; col++ {
		mHover.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: col, mouseRow: botScreenRow})
		assertEq(t, mHover.jobViewState.ScrubCol, col-1)
		mHover.renderFrame(120, 30, false)
		assertEq(t, mHover.jobViewLayout.GraphTopRow, topBefore)
		assertEq(t, mHover.jobViewLayout.GraphBotRow, botBefore)
	}

	// 5. FindSessionsForJob compatibility gate reuses subagentExplicitMatch (live lease with embedded subagent ID & empty Repo).
	sessWithSub := LinkedSession{
		Kind:    "claude",
		Session: "sess-parent-1",
		Repo:    "repo-a",
		FirstTS: baseTS,
		LastTS:  baseTS + 1000,
		Subagents: []LinkedSubagent{
			{
				Session: "sub-worker-42",
				Repo:    "repo-a",
				FirstTS: baseTS + 100,
				LastTS:  baseTS + 500,
			},
			{
				Session: "sub-other-repo-99",
				Repo:    "repo-b",
				FirstTS: baseTS + 100,
				LastTS:  baseTS + 500,
			},
		},
	}
	liveExplicit := TuiJobSummary{
		ID:      "L-live-explicit",
		Agent:   "swarm-sub-worker-42",
		Repo:    "",
		Active:  true,
		State:   "HELD",
		StartTS: baseTS + 200,
		EndTS:   baseTS + 300,
		WallSec: 100,
	}
	gotExplicit := FindSessionsForJob(liveExplicit, []LinkedSession{sessWithSub})
	if len(gotExplicit) != 1 || gotExplicit[0].Session.Session != "sess-parent-1" {
		t.Fatalf("expected explicit subagent agent match to include sess-parent-1, got %+v", gotExplicit)
	}
	if len(gotExplicit[0].Subagents) == 0 || gotExplicit[0].Subagents[0].Subagent.Session != "sub-worker-42" || gotExplicit[0].Subagents[0].MatchKind != "direct" {
		t.Fatalf("expected direct sub-worker-42 match, got %+v", gotExplicit[0].Subagents)
	}

	// 6. Reverse lookup rejects simultaneous subagent from a mismatched repo (repo-b inside repo-a session).
	repoAJob := TuiJobSummary{
		ID:      "L-repo-a",
		Agent:   "repo-a",
		Repo:    "repo-a",
		State:   "DONE",
		StartTS: baseTS + 200,
		EndTS:   baseTS + 300,
		WallSec: 100,
	}
	gotRepoA := FindSessionsForJob(repoAJob, []LinkedSession{sessWithSub})
	if len(gotRepoA) != 1 {
		t.Fatalf("expected 1 session match for repoAJob, got %d", len(gotRepoA))
	}
	for _, sub := range gotRepoA[0].Subagents {
		if sub.Subagent.Session == "sub-other-repo-99" {
			t.Fatalf("reverse lookup must not match simultaneous subagent from mismatched repo-b: %+v", gotRepoA[0].Subagents)
		}
	}
	if len(gotRepoA[0].Subagents) != 1 || gotRepoA[0].Subagents[0].Subagent.Session != "sub-worker-42" {
		t.Fatalf("expected only repo-a sub-worker-42, got %+v", gotRepoA[0].Subagents)
	}
}
