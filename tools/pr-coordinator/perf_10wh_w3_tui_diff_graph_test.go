package prcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// ---------------------------------------------------------------- benchmark setup helpers

func buildPerfTuiModel(tb testing.TB, nPRs, nIssues, nEvents int) *tuiModel {
	tb.Helper()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	buckets := []string{"queue", "ready", "conflict", "waiting-capacity", "draft", "done"}
	stages := []string{"queued", "ready", "conflict", "waiting-capacity", "draft", "merged"}
	eligs := []string{"ELIGIBLE", "PRIORITY", "ASSIGNED", "PARKED", "IN-PR", "ACTIVE", "CREATOR-ONLY"}
	kinds := []string{"owner_ask", "agent_ask", "event", "log"}

	prs := make([]tuiPRRow, nPRs)
	for i := range nPRs {
		b := buckets[i%len(buckets)]
		prs[i] = tuiPRRow{
			Number:         100 + i,
			Title:          fmt.Sprintf("Implement feature #%d for scheduler pipeline", i),
			Stage:          stages[i%len(stages)],
			Bucket:         b,
			Machine:        fmt.Sprintf("host-%02d", i%8),
			Author:         fmt.Sprintf("dev-%02d", i%12),
			Branch:         fmt.Sprintf("feat/pr-%d", 100+i),
			Head:           fmt.Sprintf("%012x", 0xabc000+i),
			Draft:          b == "draft",
			Merge:          "CLEAN",
			Priority:       i%7 == 0,
			ReviewRounds:   i % 6,
			CopilotOnHead:  i%2 == 0,
			CopilotReviews: i % 5,
			Labels:         []string{"area:core", fmt.Sprintf("machine:host-%02d", i%8)},
		}
		if i%5 == 0 {
			prs[i].Failing = []string{"CI / unit", "CI / lint"}
			prs[i].Rollup = "FAILURE"
		}
		if b == "conflict" {
			prs[i].Conflicts = []tuiPRConflict{{Other: 100 + ((i + 1) % nPRs), OtherTitle: "Other", Files: []string{"shared.go"}}}
		}
	}

	issues := make([]tuiIssueRow, nIssues)
	for i := range nIssues {
		issues[i] = tuiIssueRow{
			Number:      500 + i,
			Title:       fmt.Sprintf("Issue #%d: optimize pipeline throughput", 500+i),
			State:       "OPEN",
			Author:      fmt.Sprintf("dev-%02d", i%10),
			Eligibility: eligs[i%len(eligs)],
			Labels:      []string{"perf", "backend"},
		}
		if i%4 == 0 {
			issues[i].LinkedPRs = []int{100 + (i % max(1, nPRs))}
		}
	}

	events := make([]tuiEventRow, nEvents)
	for i := range nEvents {
		k := kinds[i%len(kinds)]
		events[i] = tuiEventRow{
			Kind:     k,
			ID:       fmt.Sprintf("ev-%d", i),
			At:       "2026-12-14T11:50:00Z",
			Severity: "info",
			Badge:    "EVENT",
			PR:       fmt.Sprintf("#%d", 100+(i%max(1, nPRs))),
			Title:    fmt.Sprintf("Event entry %d details", i),
		}
	}

	m := newTuiModel(nil, false, []string{"bench"}, tuiFlags{tab: "prs"})
	m.snap = tuiSnapshot{
		now:          now,
		projectName:  "bench",
		repo:         "acme/bench",
		baseBranch:   "main",
		loadedLocal:  true,
		state:        &state.State{Headline: "Steady landing"},
		journal:      &Journal{},
		prs:          prs,
		issues:       issues,
		issuesSource: "github",
		issuesLoaded: true,
		events:       events,
	}
	return m
}

func buildLargeLifecycleProject(tb testing.TB, nPRs, segsPerPR int) (*Project, time.Time) {
	tb.Helper()
	root := tb.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "locks"), 0o700); err != nil {
		tb.Fatal(err)
	}
	cfgPath := filepath.Join(root, "bench.toml")
	cfg := DefaultConfig(filepath.Join(root, "checkout"), root)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		tb.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	endT := int(now.Unix())

	st := &state.State{Updated: "2026-12-14 12:00", Headline: "Perf test"}
	for i := range min(nPRs, 40) {
		st.PRs = append(st.PRs, state.PR{
			Number: 100 + i,
			Title:  fmt.Sprintf("PR %d", 100+i),
			Stage:  "ready",
		})
	}
	if err := state.Save(filepath.Join(dataDir, "state.json"), st); err != nil {
		tb.Fatal(err)
	}

	lc := lcSnapshot{
		Generated:  endT,
		PRs:        make([]*lcSeries, nPRs),
		Warnings:   []string{"warning-1", "warning-2"},
		ScopeHours: 168,
	}
	rounds := make([]lcReviewRound, nPRs)
	for i := range nPRs {
		num := 100 + i
		rounds[i] = lcReviewRound{PR: num, Rounds: (i % 6) + 1}
		segs := make([]lcSegment, segsPerPR)
		for j := range segsPerPR {
			s := endT - (segsPerPR-j)*60
			e := s + 45
			segs[j] = lcSegment{
				Phase:    "cert",
				Start:    s,
				End:      &e,
				Label:    fmt.Sprintf("linux-unit-job-%03d", j),
				Activity: "running unit and integration tests for shard",
				Status:   "passed",
				URL:      fmt.Sprintf("https://github.com/acme/bench/actions/runs/%d/job/%d", 10000+i, j),
				Note:     "completed cleanly on runner host-01 without retries",
			}
		}
		lc.PRs[i] = &lcSeries{
			Number:      num,
			Title:       fmt.Sprintf("PR #%d large lifecycle series payload", num),
			URL:         fmt.Sprintf("https://github.com/acme/bench/pull/%d", num),
			State:       "open",
			First:       endT - 86400,
			FirstSource: "commit",
			Segments:    segs,
			Waste: []lcWaste{
				{Kind: "rerun", Label: "flaky-test", At: endT - 300, URL: "https://example.com/run/1", Count: 2},
			},
		}
	}
	lc.ReviewRounds = rounds
	if err := state.WriteJSON(filepath.Join(dataDir, "lifecycle.json"), lc); err != nil {
		tb.Fatal(err)
	}

	proj, err := NewProject("bench", ProjectOpts{ConfigFile: cfgPath, DataDir: dataDir, Required: true, ReadConfig: true})
	if err != nil {
		tb.Fatal(err)
	}
	return proj, now
}

// ---------------------------------------------------------------- Target 1 Benchmarks

func Benchmark10WHW3_TuiFilteredLists(b *testing.B) {
	m := buildPerfTuiModel(b, 200, 200, 200)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		prs := m.filteredPRs()
		issues := m.filteredIssues()
		evs := m.filteredEvents()
		if len(prs) == 0 || len(issues) == 0 || len(evs) == 0 {
			b.Fatal("unexpected empty filtered list")
		}
	}
}

func Benchmark10WHW3_TuiRenderAndScroll(b *testing.B) {
	m := buildPerfTuiModel(b, 200, 200, 200)
	m.tab = tuiTabPRs
	m.devBar = ""
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if i%20 < 10 {
			m.handleKey(tuiKeyEvent{kind: keyDown})
		} else {
			m.handleKey(tuiKeyEvent{kind: keyUp})
		}
		frame := m.renderFrame(120, 36, true)
		if len(frame) == 0 {
			b.Fatal("empty frame")
		}
	}
}

// ---------------------------------------------------------------- Target 2 Benchmarks

func Benchmark10WHW3_TuiLoadLocalSnapshotLargeLifecycle(b *testing.B) {
	// ~3.5MB lifecycle.json with 120 PRs x 80 segments each.
	proj, now := buildLargeLifecycleProject(b, 120, 80)
	fi, err := os.Stat(filepath.Join(proj.Data, "lifecycle.json"))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		snap := tuiLoadLocalSnapshot(proj, false, now)
		if snap.lifecycleErr != "" || len(snap.prs) == 0 {
			b.Fatalf("load failed: err=%q prs=%d", snap.lifecycleErr, len(snap.prs))
		}
	}
	b.ReportMetric(float64(fi.Size())/(1024*1024), "lc_MB")
}

// ---------------------------------------------------------------- Target 3 Benchmarks

func Benchmark10WHW3_PRViewReloadUnchanged(b *testing.B) {
	root := b.TempDir()
	dataDir := filepath.Join(root, "data")
	logsDir := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		b.Fatal(err)
	}
	// Create 200 unrelated log files + 3 logs for PR #101.
	for i := range 200 {
		p := filepath.Join(logsDir, fmt.Sprintf("cert-%d-linux-abc%04d.log", 200+i, i))
		if err := os.WriteFile(p, []byte("ok\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	var logBuf bytes.Buffer
	for i := range 5000 {
		fmt.Fprintf(&logBuf, "2026-12-14T12:00:%02dZ [INFO] step %05d: running test suite shard worker\n", i%60, i)
	}
	if err := os.WriteFile(filepath.Join(logsDir, "cert-101-linux-deadbeef.log"), logBuf.Bytes(), 0o644); err != nil {
		b.Fatal(err)
	}

	m := newTuiModel(nil, false, []string{"bench"}, tuiFlags{tab: "prs"})
	m.snap.dataDir = dataDir
	pr := tuiPRRow{Number: 101, Title: "PR 101"}
	m.openPRView(pr)
	if m.prViewTail == nil || len(m.prViewTail.Lines) == 0 {
		b.Fatal("expected initial log tail")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		m.reloadPRViewLogs(pr)
		if m.prViewTail == nil || len(m.prViewTail.Lines) == 0 {
			b.Fatal("lost log tail")
		}
	}
}

func Benchmark10WHW3_PRViewColdLogTail(b *testing.B) {
	dir := b.TempDir()
	logPath := filepath.Join(dir, "cert-101-big.log")
	var logBuf bytes.Buffer
	for i := range 12000 {
		fmt.Fprintf(&logBuf, "2026-12-14T12:00:%02dZ [INFO] line %05d: compiling package github.com/acme/bench/pkg/mod%02d ok\n", i%60, i, i%30)
	}
	if err := os.WriteFile(logPath, logBuf.Bytes(), 0o644); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		tail := tuiReadLogTail(logPath, tuiDefaultLogMaxBytes, tuiDefaultLogMaxLines)
		if tail.Err != "" || len(tail.Lines) != tuiDefaultLogMaxLines {
			b.Fatalf("unexpected tail: err=%q lines=%d", tail.Err, len(tail.Lines))
		}
	}
}

func Benchmark10WHW3_SanitizeLogLineASCII(b *testing.B) {
	line := "2026-12-14T12:00:01Z [INFO] PASS TestSchedulerAdmission (0.04s) host=linux-01"
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if out := tuiSanitizeLogLine(line); len(out) == 0 {
			b.Fatal("empty")
		}
	}
}

// ---------------------------------------------------------------- Target 1 Extra Benchmarks (Line Diff & Burst Coalescing)

func Benchmark10WHW3_TuiLineDiffOutput(b *testing.B) {
	m := buildPerfTuiModel(b, 200, 200, 200)
	m.tab = tuiTabPRs
	m.devBar = ""
	const w, h = 120, 36
	frames := make([]string, 20)
	for i := range frames {
		if i > 0 {
			m.handleKey(tuiKeyEvent{kind: keyDown})
		}
		frames[i] = m.renderFrame(w, h, true)
	}

	b.Run("FullRepaint", func(b *testing.B) {
		var totalBytes int64
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			out := "\x1b[H" + strings.ReplaceAll(frames[i%len(frames)], "\n", "\r\n")
			totalBytes += int64(len(out))
		}
		b.ReportMetric(float64(totalBytes)/float64(b.N), "tty_B/op")
	})

	b.Run("LineDiff", func(b *testing.B) {
		var sb tuiScreenBuffer
		_ = sb.Diff(frames[0], w, h)
		var totalBytes int64
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			// Alternate adjacent rows (typical scroll / cursor step).
			out := sb.Diff(frames[i%2], w, h)
			totalBytes += int64(len(out))
		}
		b.ReportMetric(float64(totalBytes)/float64(b.N), "tty_B/op")
	})
}

func Benchmark10WHW3_TuiNavBurstCoalescing(b *testing.B) {
	const burst = 32
	const w, h = 120, 36

	b.Run("Unthrottled32Keys", func(b *testing.B) {
		m := buildPerfTuiModel(b, 200, 200, 200)
		m.tab = tuiTabPRs
		m.devBar = ""
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			m.cursor[tuiTabPRs] = 0
			m.scroll[tuiTabPRs] = 0
			for range burst {
				m.handleKey(tuiKeyEvent{kind: keyDown})
				_ = m.renderFrame(w, h, true)
			}
		}
	})

	b.Run("Coalesced32Keys", func(b *testing.B) {
		m := buildPerfTuiModel(b, 200, 200, 200)
		m.tab = tuiTabPRs
		m.devBar = ""
		keyCh := make(chan tuiKeyEvent, burst)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			m.cursor[tuiTabPRs] = 0
			m.scroll[tuiTabPRs] = 0
			for range burst - 1 {
				keyCh <- tuiKeyEvent{kind: keyDown}
			}
			pending, closed := tuiCoalesceNavBurst(m, tuiKeyEvent{kind: keyDown}, keyCh, 64)
			if pending != nil || closed {
				b.Fatalf("unexpected pending=%v closed=%v", pending, closed)
			}
			_ = m.renderFrame(w, h, true)
		}
	})
}

// ---------------------------------------------------------------- Equivalence & Bad-Condition Tests

// applyVirtualANSI applies our emitted ANSI stream (\x1b[H, \r\n, \x1b[<row>;1H)
// onto a virtual screen of lines to prove exact equivalence with full repaint.
func applyVirtualANSI(screen []string, seq string) []string {
	if seq == "" {
		return screen
	}
	row := 0
	out := append([]string(nil), screen...)
	i := 0
	for i < len(seq) {
		if strings.HasPrefix(seq[i:], "\x1b[H") {
			row = 0
			i += 3
			// Read lines separated by \r\n until next cursor move or EOF.
			for row < len(out) && i <= len(seq) {
				rn := strings.Index(seq[i:], "\r\n")
				if rn < 0 {
					out[row] = seq[i:]
					i = len(seq)
					break
				}
				out[row] = seq[i : i+rn]
				i += rn + 2
				row++
			}
			continue
		}
		if strings.HasPrefix(seq[i:], "\x1b[") {
			// Parse \x1b[<row>;1H
			semi := strings.IndexByte(seq[i+2:], ';')
			if semi > 0 && strings.HasPrefix(seq[i+2+semi:], ";1H") {
				var r int
				if _, err := fmt.Sscanf(seq[i+2:i+2+semi], "%d", &r); err == nil && r >= 1 && r <= len(out) {
					row = r - 1
					i += 2 + semi + 3
					// Line content runs until next \x1b[<row>;1H or EOF.
					nextMove := len(seq)
					for j := i; j < len(seq)-4; j++ {
						if seq[j] == 0x1b && seq[j+1] == '[' {
							k := j + 2
							for k < len(seq) && seq[k] >= '0' && seq[k] <= '9' {
								k++
							}
							if k > j+2 && strings.HasPrefix(seq[k:], ";1H") {
								nextMove = j
								break
							}
						}
					}
					out[row] = seq[i:nextMove]
					i = nextMove
					continue
				}
			}
		}
		break
	}
	return out
}

func Test10WHW3_TuiScreenBufferEquivalenceAndSIGWINCH(t *testing.T) {
	m := buildPerfTuiModel(t, 40, 20, 20)
	m.tab = tuiTabPRs
	m.devBar = ""

	var sb tuiScreenBuffer
	w, h := 120, 36
	virtual := make([]string, h)

	checkStep := func(name string, nw, nh int, reset bool) string {
		t.Helper()
		if reset {
			sb.Reset()
		}
		if nw != w || nh != h {
			w, h = nw, nh
			virtual = make([]string, h)
		}
		frame := m.renderFrame(w, h, true)
		diff := sb.Diff(frame, w, h)
		virtual = applyVirtualANSI(virtual, diff)
		want := strings.Split(frame, "\n")
		if len(want) != len(virtual) {
			t.Fatalf("%s: virtual len=%d want=%d", name, len(virtual), len(want))
		}
		for i := range want {
			if virtual[i] != want[i] {
				t.Fatalf("%s: row %d mismatch\ngot:  %q\nwant: %q", name, i+1, virtual[i], want[i])
			}
		}
		return diff
	}

	// 1. Initial alt-screen entry emits full repaint.
	d0 := checkStep("initial", 120, 36, false)
	if !strings.HasPrefix(d0, "\x1b[H") {
		t.Fatalf("initial draw should start with \\x1b[H, got prefix %q", d0[:min(8, len(d0))])
	}

	// 2. Identical frame emits zero bytes.
	if dSame := checkStep("unchanged", 120, 36, false); dSame != "" {
		t.Fatalf("unchanged frame should emit empty diff, got %d bytes", len(dSame))
	}

	// 3. Single cursor down emits compact incremental diff (<25% of full frame).
	m.handleKey(tuiKeyEvent{kind: keyDown})
	dStep := checkStep("cursor-down", 120, 36, false)
	if strings.HasPrefix(dStep, "\x1b[H") {
		t.Fatalf("incremental scroll should not emit full repaint")
	}
	if len(dStep) >= len(d0)/4 {
		t.Fatalf("expected compact diff (<25%% of %dB), got %dB", len(d0), len(dStep))
	}

	// 4. SIGWINCH (Reset) forces full repaint even when frame content is unchanged.
	dWinch := checkStep("sigwinch-same-size", 120, 36, true)
	if !strings.HasPrefix(dWinch, "\x1b[H") {
		t.Fatalf("SIGWINCH reset must force full repaint")
	}

	// 5. Resize to narrow viewport and back.
	dNarrow := checkStep("resize-narrow", 44, 20, false)
	if !strings.HasPrefix(dNarrow, "\x1b[H") {
		t.Fatalf("dimension change must force full repaint")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: ' '}) // open detail drawer
	_ = checkStep("detail-open", 44, 20, false)
	_ = checkStep("resize-wide", 120, 36, false)

	// 6. Explicit ForceClear (Ctrl+L) emits \x1b[2J\x1b[H full clear + repaint.
	evs := tuiDecodeKeys("\x0c")
	if len(evs) != 1 || evs[0].kind != keyCtrlL {
		t.Fatalf("expected keyCtrlL for 0x0c, got %+v", evs)
	}
	if act := m.handleKey(evs[0]); !act.fullRedraw {
		t.Fatal("expected Ctrl+L handleKey to set fullRedraw")
	}
	sb.ForceClear()
	dClear := checkStep("ctrl-l-clear", 120, 36, false)
	if !strings.HasPrefix(dClear, "\x1b[2J\x1b[H") {
		t.Fatalf("ForceClear diff should start with \\x1b[2J\\x1b[H, got %q", dClear[:min(12, len(dClear))])
	}
}

func Test10WHW3_TuiNavBurstCoalescingAndNoOpMouse(t *testing.T) {
	m := buildPerfTuiModel(t, 50, 20, 20)
	m.tab = tuiTabPRs
	m.devBar = ""
	_ = m.renderFrame(120, 36, false)

	// Queue 20 Down keys + 2 no-op mouse events + Enter + 'q'.
	keyCh := make(chan tuiKeyEvent, 32)
	for range 10 {
		keyCh <- tuiKeyEvent{kind: keyDown}
	}
	keyCh <- tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 10, mouseRow: 5, mouseRelease: true}
	keyCh <- tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: 11, mouseRow: 5}
	for range 9 {
		keyCh <- tuiKeyEvent{kind: keyDown}
	}
	keyCh <- tuiKeyEvent{kind: keyEnter}
	keyCh <- tuiKeyEvent{kind: keyChar, ch: 'q'}

	pending, closed := tuiCoalesceNavBurst(m, tuiKeyEvent{kind: keyDown}, keyCh, 64)
	if closed {
		t.Fatal("unexpected closed")
	}
	if m.cursor[tuiTabPRs] != 20 {
		t.Fatalf("cursor=%d, want 20 after coalescing 20 Down events", m.cursor[tuiTabPRs])
	}
	if pending == nil || pending.kind != keyEnter {
		t.Fatalf("expected pending=keyEnter immediately after nav burst, got %+v", pending)
	}
	// Verify 'q' is still intact right behind Enter in keyCh (never lost or reordered).
	next := <-keyCh
	if next.kind != keyChar || next.ch != 'q' {
		t.Fatalf("expected 'q' still queued after Enter, got %+v", next)
	}

	// PR View, Help, and Overview clamp scroll during rendering, so they must NOT coalesce.
	m.tab = tuiTabOverview
	if m.isCoalescableNavEvent(tuiKeyEvent{kind: keyDown}) {
		t.Fatal("Overview must not coalesce navigation events")
	}
	m.tab = tuiTabPRs
	m.showHelp = true
	if m.isCoalescableNavEvent(tuiKeyEvent{kind: keyDown}) {
		t.Fatal("Help overlay must not coalesce navigation events")
	}
	m.showHelp = false
	m.prViewOpen = true
	if m.isCoalescableNavEvent(tuiKeyEvent{kind: keyEnd}) {
		t.Fatal("PR View must not coalesce navigation events")
	}
	// Verify End followed by Up in PR View with render-clamping between events moves 1 line above bottom.
	m.prViewTail = &tuiLogTail{Lines: make([]string, 100)}
	m.handleKey(tuiKeyEvent{kind: keyEnd})
	_ = m.renderFrame(120, 30, false)
	endScroll := m.prViewScroll
	m.handleKey(tuiKeyEvent{kind: keyUp})
	_ = m.renderFrame(120, 30, false)
	if endScroll > 0 && m.prViewScroll != endScroll-1 {
		t.Fatalf("PR View End+Up scroll=%d, want %d", m.prViewScroll, endScroll-1)
	}
	m.prViewOpen = false

	// Answer composer must NOT treat j/k/g/G as coalescable nav keys.
	m.answer.open = true
	for _, ch := range []rune{'j', 'k', 'g', 'G'} {
		if m.isCoalescableNavEvent(tuiKeyEvent{kind: keyChar, ch: ch}) {
			t.Fatalf("char %q must not coalesce while answer modal is open", ch)
		}
	}
	m.answer.open = false

	// No-op mouse events suppress redraw without changing model state.
	for _, ev := range []tuiKeyEvent{
		{kind: keyMouse, mouseBtn: 0, mouseCol: 5, mouseRow: 5, mouseRelease: true},
		{kind: keyMouse, mouseBtn: 32, mouseCol: 5, mouseRow: 5},
		{kind: keyMouse, mouseBtn: 35, mouseCol: 5, mouseRow: 5},
	} {
		if !tuiIsNoOpMouseEvent(ev) {
			t.Fatalf("expected no-op mouse event: %+v", ev)
		}
		act := m.handleMouse(ev)
		if !act.noRedraw {
			t.Fatalf("expected handleMouse noRedraw=true for %+v", ev)
		}
	}
	// Wheel event IS NOT a no-op and IS coalescable.
	wheelDn := tuiKeyEvent{kind: keyMouse, mouseBtn: 65, mouseCol: 5, mouseRow: 5}
	if tuiIsNoOpMouseEvent(wheelDn) || !m.isCoalescableNavEvent(wheelDn) {
		t.Fatalf("wheel event should be active & coalescable: %+v", wheelDn)
	}

	// Burst exceeding maxBurst (64) must not drop final navigation/quit keys.
	m.cursor[tuiTabPRs] = 0
	m.scroll[tuiTabPRs] = 0
	bigCh := make(chan tuiKeyEvent, 80)
	for range 29 {
		bigCh <- tuiKeyEvent{kind: keyDown}
	}
	bigCh <- tuiKeyEvent{kind: keyChar, ch: 'q'}
	var pEv *tuiKeyEvent
	first := tuiKeyEvent{kind: keyDown}
	for !m.quit {
		if pEv != nil {
			ev := *pEv
			pEv = nil
			if m.isCoalescableNavEvent(ev) {
				pEv, _ = tuiCoalesceNavBurst(m, ev, bigCh, 10)
			} else {
				m.handleKey(ev)
			}
			continue
		}
		if m.isCoalescableNavEvent(first) {
			pEv, _ = tuiCoalesceNavBurst(m, first, bigCh, 10)
			first = tuiKeyEvent{}
			continue
		}
		select {
		case ev := <-bigCh:
			if m.isCoalescableNavEvent(ev) {
				pEv, _ = tuiCoalesceNavBurst(m, ev, bigCh, 10)
			} else {
				m.handleKey(ev)
			}
		default:
			t.Fatal("burst loop terminated before processing final quit key")
		}
	}
	if m.cursor[tuiTabPRs] != 30 {
		t.Fatalf("cursor=%d, want 30 after >maxBurst coalescing", m.cursor[tuiTabPRs])
	}
}

func Test10WHW3_TuiFilteredListsCacheEquivalence(t *testing.T) {
	m := buildPerfTuiModel(t, 60, 40, 30)
	// Verify every PR filter + sort combination updates cache cleanly.
	for fi := range tuiPRFilters {
		m.prFilterIdx = fi
		for si := range tuiPRSorts {
			m.prSortIdx = si
			r1 := m.filteredPRs()
			r2 := m.filteredPRs() // cache hit
			if len(r1) != len(r2) {
				t.Fatalf("PR filter=%d sort=%d len mismatch %d vs %d", fi, si, len(r1), len(r2))
			}
			for i := range r1 {
				if r1[i].Number != r2[i].Number {
					t.Fatalf("PR filter=%d sort=%d row %d mismatch", fi, si, i)
				}
			}
		}
	}

	// Direct mutation of m.snap.issues (like async GitHub issue arrival) must invalidate cache.
	m.issueFilterIdx = 1 // all
	before := m.filteredIssues()
	if len(before) != 40 {
		t.Fatalf("expected 40 issues, got %d", len(before))
	}
	m.snap.issues = []tuiIssueRow{{Number: 999, Title: "Fresh GitHub issue", Eligibility: "ELIGIBLE"}}
	after := m.filteredIssues()
	if len(after) != 1 || after[0].Number != 999 {
		t.Fatalf("expected cache invalidation on m.snap.issues replacement, got %+v", after)
	}

	// Privacy rendering swaps m.snap to redactedSnap and restores origSnap; verify no cross-contamination.
	m.prFilterIdx = 1 // all
	m.privacy = 0
	plainFrame := stripANSI(m.renderFrame(120, 36, false))
	m.privacy = 2
	privFrame := stripANSI(m.renderFrame(120, 36, false))
	if plainFrame == privFrame {
		t.Fatal("privacy=2 frame unexpectedly identical to plain frame")
	}
	m.privacy = 0
	plainAgain := stripANSI(m.renderFrame(120, 36, false))
	if plainAgain != plainFrame {
		t.Fatal("plain frame after privacy toggle did not match original plain frame")
	}
}

func Test10WHW3_LifecycleTailSeekAndLazyPRSegments(t *testing.T) {
	// 1. Huge (>3MB) standard lifecycle.json: tail-seek matches full decode,
	//    normal snapshot skips PR segments, and PR View lazily loads them.
	proj, now := buildLargeLifecycleProject(t, 120, 80)
	lcPath := filepath.Join(proj.Data, "lifecycle.json")
	raw, err := os.ReadFile(lcPath)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(raw)) <= tuiLifecycleTailBytes {
		t.Fatalf("expected >128KB fixture, got %d bytes", len(raw))
	}
	var full lcSnapshot
	if err := json.Unmarshal(raw, &full); err != nil {
		t.Fatal(err)
	}
	gotRounds, err := tuiLoadLifecycleReviewRounds(lcPath)
	if err != nil {
		t.Fatalf("tail seek failed: %v", err)
	}
	if len(gotRounds) != len(full.ReviewRounds) {
		t.Fatalf("review_rounds len=%d, want %d", len(gotRounds), len(full.ReviewRounds))
	}
	for i := range full.ReviewRounds {
		if gotRounds[i] != full.ReviewRounds[i] {
			t.Fatalf("round[%d]=%+v, want %+v", i, gotRounds[i], full.ReviewRounds[i])
		}
	}

	snap := tuiLoadLocalSnapshot(proj, false, now)
	if snap.lifecycleErr != "" {
		t.Fatalf("unexpected lifecycleErr: %s", snap.lifecycleErr)
	}
	if snap.prs[0].Lifecycle != nil {
		t.Fatal("expected PR.Lifecycle to be lazily nil during regular snapshot load")
	}
	// Opening PR View lazily loads segments & waste and renders the Lifecycle line.
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "prs"})
	m.snap = snap
	m.openPRView(snap.prs[0])
	if m.prViewLifecycle == nil || len(m.prViewLifecycle.Segments) != 80 || len(m.prViewLifecycle.Waste) != 1 {
		t.Fatalf("expected lazily loaded lifecycle for PR #%d, got %+v", snap.prs[0].Number, m.prViewLifecycle)
	}
	frame := stripANSI(m.renderFrame(120, 36, false))
	if !strings.Contains(frame, "Lifecycle:") || !strings.Contains(frame, "waste:1") {
		t.Fatalf("expected rendered PR View to include lazy Lifecycle summary, got:\n%s", frame)
	}

	// 2. Small (<128KB) lifecycle.json.
	dir := t.TempDir()
	smallPath := filepath.Join(dir, "small.json")
	if err := os.WriteFile(smallPath, []byte(`{"generated":1,"review_rounds":[{"pr":7,"rounds":3}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	smallRounds, err := tuiLoadLifecycleReviewRounds(smallPath)
	if err != nil || len(smallRounds) != 1 || smallRounds[0].PR != 7 || smallRounds[0].Rounds != 3 {
		t.Fatalf("small file decode: rounds=%+v err=%v", smallRounds, err)
	}

	// 3. Reordered keys (>200KB) with review_rounds at the START (outside 128KB tail),
	//    plus a decoy "review_rounds" string inside a PR note near the tail!
	reorderedPath := filepath.Join(dir, "reordered.json")
	var reord bytes.Buffer
	reord.WriteString(`{"review_rounds":[{"pr":42,"rounds":5},{"pr":43,"rounds":2}],"prs":[`)
	for i := range 400 {
		if i > 0 {
			reord.WriteByte(',')
		}
		fmt.Fprintf(&reord, `{"number":%d,"title":"padding %s","note":"decoy \"review_rounds\": [{\"pr\":999,\"rounds\":99}]"}`,
			1000+i, strings.Repeat("x", 500))
	}
	reord.WriteString(`],"scope_hours":168}`)
	if err := os.WriteFile(reorderedPath, reord.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	reordRounds, err := tuiLoadLifecycleReviewRounds(reorderedPath)
	if err != nil {
		t.Fatalf("reordered file decode failed: %v", err)
	}
	if len(reordRounds) != 2 || reordRounds[0].PR != 42 || reordRounds[0].Rounds != 5 || reordRounds[1].PR != 43 {
		t.Fatalf("reordered rounds mismatch (decoy fooled parser?): %+v", reordRounds)
	}

	// 4. Huge >128KB review_rounds section itself (exceeds 128KB tail window -> fallback).
	hugeRoundsPath := filepath.Join(dir, "huge-rounds.json")
	hugeRounds := make([]lcReviewRound, 6000)
	for i := range hugeRounds {
		hugeRounds[i] = lcReviewRound{PR: i + 1, Rounds: (i % 7) + 1}
	}
	if err := state.WriteJSON(hugeRoundsPath, lcSnapshot{Generated: 1, ReviewRounds: hugeRounds}); err != nil {
		t.Fatal(err)
	}
	gotHuge, err := tuiLoadLifecycleReviewRounds(hugeRoundsPath)
	if err != nil || len(gotHuge) != len(hugeRounds) || gotHuge[0].PR != 1 || gotHuge[5999].PR != 6000 {
		t.Fatalf("huge rounds fallback failed: len=%d err=%v", len(gotHuge), err)
	}

	// 5. Corrupt JSON files (small, large truncated, large corrupt prefix, and large valid-tail with corrupt prs).
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"small-corrupt", []byte(`{bad-lifecycle`)},
		{"large-truncated", append([]byte(`{"prs":["`+strings.Repeat("a", 200*1024)+`"],"review_rounds":[{"pr":1`), []byte{}...)},
		{"large-bad-prefix", []byte("NOT-JSON " + strings.Repeat("x", 200*1024) + `,"review_rounds":[{"pr":1,"rounds":2}]}`)},
		{"large-corrupt-prs-valid-tail", []byte(`{"prs":[BAD-JSON "` + strings.Repeat("x", 200*1024) + `"],"review_rounds":[{"pr":1,"rounds":2}]}`)},
	} {
		p := filepath.Join(dir, tc.name+".json")
		if err := os.WriteFile(p, tc.data, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := tuiLoadLifecycleReviewRounds(p); err == nil {
			t.Fatalf("%s: expected JSON error, got nil", tc.name)
		}
	}
}

func refSanitizeLogLine(s string) string {
	s = stripAllEscapes(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteString("    ")
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func refReadLogTail(path string, maxBytes int64, maxLines int) tuiLogTail {
	tail := tuiLogTail{Path: path, Name: filepath.Base(path)}
	data, err := os.ReadFile(path)
	if err != nil {
		tail.Err = err.Error()
		return tail
	}
	tail.TotalBytes = int64(len(data))
	var start int64
	if int64(len(data)) > maxBytes {
		start = int64(len(data)) - maxBytes
		tail.Truncated = true
		data = data[start:]
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			data = data[nl+1:]
		}
	}
	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	raw = strings.TrimSuffix(raw, "\n")
	var lines []string
	if raw != "" {
		lines = strings.Split(raw, "\n")
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
		tail.Truncated = true
	}
	for i, l := range lines {
		lines[i] = refSanitizeLogLine(l)
	}
	tail.Lines = lines
	return tail
}

func Test10WHW3_PRViewStatSkipAndColdLogTailEquivalence(t *testing.T) {
	// 1. tuiSanitizeLogLine parity across ASCII, tabs, ANSI, C0/C1, UTF-8, invalid UTF-8.
	samples := []string{
		"",
		"plain ASCII log line 12345 !@#$%^&*()_+-=[]{}|;:',.<>/?~",
		"with\ttabs\tand\x00null\x07bell\x7fdel",
		"\x1b[31mRED\x1b[0m and \x1b]0;title\x07 and \x1bPignored\x1b\\ok",
		"UTF-8 café 日本語 🚀 combining e\u0301",
		"C1 controls \u0080\u0085\u009b\u009f kept:\u00a0end",
		string([]byte{'b', 'a', 'd', 0xff, 0xfe, 'u', 't', 'f', '8'}),
	}
	for _, s := range samples {
		got := tuiSanitizeLogLine(s)
		want := refSanitizeLogLine(s)
		if got != want {
			t.Fatalf("tuiSanitizeLogLine(%q) = %q, want %q", s, got, want)
		}
	}

	// 2. tuiReadLogTail byte-for-byte parity across tricky line endings & truncation cases.
	dir := t.TempDir()
	cases := []struct {
		name     string
		content  string
		maxBytes int64
		maxLines int
	}{
		{"empty", "", 1024, 10},
		{"single-lf", "\n", 1024, 10},
		{"double-lf-max1", "\n\n", 1024, 1},
		{"no-trailing-lf", "a\nb\nc", 1024, 10},
		{"crlf", "one\r\ntwo\r\nthree\r\n", 1024, 10},
		{"bare-cr", "progress 10%\rprogress 50%\rprogress 100%\r", 1024, 10},
		{"cr-cr-lf", "a\r\r\nb\r\nc\r\n", 1024, 2},
		{"max-lines-trunc", "l1\nl2\nl3\nl4\nl5\n", 1024, 3},
		{"max-bytes-trunc", strings.Repeat("0123456789abcdef\n", 100), 200, 50},
		{"ansi-utf8-crlf", "\x1b[32mPASS\x1b[0m café\r\n\tindented\r\nline3\n", 1024, 10},
	}
	for _, tc := range cases {
		p := filepath.Join(dir, tc.name+".log")
		if err := os.WriteFile(p, []byte(tc.content), 0o644); err != nil {
			t.Fatal(err)
		}
		got := tuiReadLogTail(p, tc.maxBytes, tc.maxLines)
		want := refReadLogTail(p, tc.maxBytes, tc.maxLines)
		if got.Truncated != want.Truncated || got.TotalBytes != want.TotalBytes || len(got.Lines) != len(want.Lines) {
			t.Fatalf("%s: meta mismatch got=(trunc=%v bytes=%d lines=%d) want=(trunc=%v bytes=%d lines=%d)",
				tc.name, got.Truncated, got.TotalBytes, len(got.Lines), want.Truncated, want.TotalBytes, len(want.Lines))
		}
		for i := range want.Lines {
			if got.Lines[i] != want.Lines[i] {
				t.Fatalf("%s line %d: got=%q want=%q", tc.name, i, got.Lines[i], want.Lines[i])
			}
		}
	}

	// 3. Stat-skip behavior on reloadPRViewLogs.
	dataDir := t.TempDir()
	logsDir := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	log1 := filepath.Join(logsDir, "cert-101-linux-aaa.log")
	if err := os.WriteFile(log1, []byte("line 1\nline 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newTuiModel(nil, false, []string{"test"}, tuiFlags{tab: "prs"})
	m.snap.dataDir = dataDir
	pr := tuiPRRow{Number: 101, Title: "PR 101"}
	m.openPRView(pr)
	firstTailPtr := m.prViewTail
	if firstTailPtr == nil || len(firstTailPtr.Lines) != 2 {
		t.Fatalf("unexpected initial tail: %+v", firstTailPtr)
	}

	// Unchanged tick must skip re-reading (exact same prViewTail pointer).
	m.reloadPRViewLogs(pr)
	if m.prViewTail != firstTailPtr {
		t.Fatal("expected stat-skip to reuse prViewTail pointer on unchanged tick")
	}

	// Appending to log file must trigger re-read even when logsDir mtime is unchanged.
	f, err := os.OpenFile(log1, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("line 3\n")
	_ = f.Close()
	m.reloadPRViewLogs(pr)
	if len(m.prViewTail.Lines) != 3 || m.prViewTail.Lines[2] != "line 3" {
		t.Fatalf("expected appended line 3 after reload, got %+v", m.prViewTail.Lines)
	}

	// Truncating log file to a shorter size must trigger re-read cleanly.
	if err := os.WriteFile(log1, []byte("short\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.reloadPRViewLogs(pr)
	if len(m.prViewTail.Lines) != 1 || m.prViewTail.Lines[0] != "short" {
		t.Fatalf("expected truncated log reload, got %+v", m.prViewTail.Lines)
	}

	// External retry log referenced in PR note outside logsDir created later must be discovered.
	retrySubdir := filepath.Join(dataDir, "retries")
	if err := os.MkdirAll(retrySubdir, 0o700); err != nil {
		t.Fatal(err)
	}
	extRetry := filepath.Join(retrySubdir, "retry-delayed.log")
	prWithRetry := tuiPRRow{Number: 101, Title: "PR 101", Note: "see " + extRetry}
	m.reloadPRViewLogs(prWithRetry)
	if len(m.prViewLogs) != 1 {
		t.Fatalf("expected 1 log before external retry creation, got %d", len(m.prViewLogs))
	}
	if err := os.WriteFile(extRetry, []byte("retry log line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.reloadPRViewLogs(prWithRetry)
	if len(m.prViewLogs) != 2 {
		t.Fatalf("expected external retry log to be discovered even when logsDir unchanged, got %d", len(m.prViewLogs))
	}
	_ = os.Remove(extRetry)
	m.reloadPRViewLogs(pr)

	// Verify Windows drive-letter paths (with and without prefix label) match reRetryLogRef.
	for _, tc := range []struct {
		note string
		want string
	}{
		{`see C:\Users\dev\data\retries\retry-delayed.log`, `C:\Users\dev\data\retries\retry-delayed.log`},
		{`log:C:\Users\dev\data\retries\retry-win.log`, `C:\Users\dev\data\retries\retry-win.log`},
		{`see D:/work/data/retries/retry-fwd.log`, `D:/work/data/retries/retry-fwd.log`},
	} {
		m := reRetryLogRef.FindStringSubmatch(tc.note)
		if len(m) < 2 || m[0] != tc.want {
			t.Fatalf("reRetryLogRef(%q) = %q, want %q", tc.note, m, tc.want)
		}
	}

	// Adding a second log file updates logsDir mtime -> rediscovery picks it up.
	// Bump logsDir mtime explicitly after creating log2 to avoid coarse filesystem mtime granularity.
	log2 := filepath.Join(logsDir, "cert-101-win-bbb.log")
	if err := os.WriteFile(log2, []byte("win line 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(logsDir, future, future)
	m.reloadPRViewLogs(pr)
	if len(m.prViewLogs) != 2 {
		t.Fatalf("expected 2 discovered logs after new file added, got %d", len(m.prViewLogs))
	}

	// Deleting the currently active log file must fall through stat-skip and recover cleanly.
	activePath := m.prViewLogPath
	if err := os.Remove(activePath); err != nil {
		t.Fatal(err)
	}
	m.reloadPRViewLogs(pr)
	if len(m.prViewLogs) != 1 || m.prViewLogPath == activePath || m.prViewTail == nil || m.prViewTail.Err != "" {
		t.Fatalf("expected clean fallback after deleting active log, logs=%d path=%q tail=%+v", len(m.prViewLogs), m.prViewLogPath, m.prViewTail)
	}
}

func Test10WHW3_GraphCollectFakeFallbacksAndHardening(t *testing.T) {
	// 1. Cache pruning enforces hard cap even when active pairs exceed maxEntries.
	bigCache := graphMergeCache{
		Version: graphMergeCacheVersion,
		Entries: make(map[string]graphMergeCacheEntry, graphMergeCacheMaxEntries+50),
	}
	active := make(map[string]bool, graphMergeCacheMaxEntries+50)
	for i := range graphMergeCacheMaxEntries + 40 {
		k := fmt.Sprintf("active-%05d", i)
		active[k] = true
		bigCache.Entries[k] = graphMergeCacheEntry{At: int64(i + 100)}
	}
	for i := range 10 {
		k := fmt.Sprintf("inactive-%05d", i)
		bigCache.Entries[k] = graphMergeCacheEntry{At: int64(i + 1)}
	}
	pruneGraphMergeCache(&bigCache, active)
	if len(bigCache.Entries) != graphMergeCacheMaxEntries {
		t.Fatalf("pruned cache len=%d, want %d", len(bigCache.Entries), graphMergeCacheMaxEntries)
	}
	for i := range 10 {
		if _, ok := bigCache.Entries[fmt.Sprintf("inactive-%05d", i)]; ok {
			t.Fatalf("inactive entry %d should be evicted before active entries", i)
		}
	}

	// 2. Fallback when ls-remote fails (offline/error) or returns empty (fake git).
	for _, lsCode := range []int{128, 0} {
		c := NewFixture(t)
		c.WriteFile(c.DataPath("triage.jsonl"),
			`{"n":10,"title":"A","draft":false,"queue":"QUEUED","merge":"CLEAN","labels":[]}`+"\n"+
				`{"n":11,"title":"B","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n")
		fetchCalls := 0
		var fetchedRefs int
		c.Handle("git", func(inv *Invocation) int {
			args := strings.Join(inv.Args, " ")
			switch {
			case inv.Has("ls-remote"):
				return lsCode
			case inv.Has("fetch"):
				fetchCalls++
				for _, a := range inv.Args {
					if strings.Contains(a, ":refs/coord/graph/") {
						fetchedRefs++
					}
				}
				return 0
			case inv.Has("diff") && inv.Has("--name-only"):
				inv.Printf("shared.go\n")
				return 0
			case inv.Has("merge-tree"):
				if strings.Contains(args, "refs/coord/graph/10") && strings.Contains(args, "refs/coord/graph/11") {
					inv.Printf("tree\nshared.go\n")
					return 1
				}
				return 0
			}
			return 0
		})
		c.Command("graph")
		if fetchCalls != 1 || fetchedRefs != 2 {
			t.Fatalf("lsCode=%d: expected batched fallback fetch of 2 refs in 1 call, got calls=%d refs=%d", lsCode, fetchCalls, fetchedRefs)
		}
		st, err := state.Load(c.DataPath("state.json"))
		if err != nil {
			t.Fatal(err)
		}
		var g Graph
		if err := json.Unmarshal(st.Graph, &g); err != nil {
			t.Fatal(err)
		}
		if len(g.Conflicts) != 1 || len(g.Waits) != 1 || g.Waits[0].From != 11 || g.Waits[0].To != 10 {
			t.Fatalf("lsCode=%d: unexpected fallback graph: %+v", lsCode, g)
		}
	}

	// 3. Chunked fetch partial failure (one bad PR in chunk) falls back per-PR cleanly.
	c := NewFixture(t)
	c.WriteFile(c.DataPath("triage.jsonl"),
		`{"n":20,"title":"Good1","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n"+
			`{"n":21,"title":"Deleted","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n"+
			`{"n":22,"title":"Good2","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n")
	var batchFetches, singleFetches atomic.Int32
	c.Handle("git", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Has("ls-remote"):
			inv.Printf("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\trefs/pull/20/head\n")
			inv.Printf("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\trefs/pull/22/head\n")
			return 0
		case inv.Has("fetch"):
			refs := 0
			for _, a := range inv.Args {
				if strings.Contains(a, ":refs/coord/graph/") {
					refs++
				}
			}
			if refs > 1 {
				batchFetches.Add(1)
				return 1
			}
			singleFetches.Add(1)
			if strings.Contains(args, "pull/21/head") {
				return 1
			}
			return 0
		case inv.Has("diff") && inv.Has("--name-only"):
			if strings.Contains(args, "refs/coord/graph/20") || strings.Contains(args, "refs/coord/graph/22") {
				inv.Printf("overlap.go\n")
			}
			return 0
		case inv.Has("merge-tree"):
			inv.Printf("tree\noverlap.go\n")
			return 1
		}
		return 0
	})
	c.Command("graph")
	if batchFetches.Load() != 1 || singleFetches.Load() != 3 {
		t.Fatalf("expected 1 failed batch fetch + 3 per-PR fallback fetches, got batch=%d single=%d", batchFetches.Load(), singleFetches.Load())
	}
	st, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g Graph
	if err := json.Unmarshal(st.Graph, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Conflicts) != 1 || g.Conflicts[0].A != 20 || g.Conflicts[0].B != 22 {
		t.Fatalf("expected conflict (20,22) after partial fetch fallback, got %+v", g.Conflicts)
	}

	// 4. Execution failure (startup/timeout error from Runner) must NOT be treated
	//    as a merge conflict and must NOT be cached in graph-merge-cache.json.
	cErr := NewFixture(t)
	cErr.WriteFile(cErr.DataPath("triage.jsonl"),
		`{"n":30,"title":"P30","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n"+
			`{"n":31,"title":"P31","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n")
	cErr.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("--version"):
			inv.Printf("git version 2.38.1\n")
			return 0
		case inv.Has("for-each-ref"):
			inv.Printf("refs/coord/graph/30 1111111111111111111111111111111111111111\n")
			inv.Printf("refs/coord/graph/31 2222222222222222222222222222222222222222\n")
			return 0
		case inv.Has("ls-remote"):
			inv.Printf("1111111111111111111111111111111111111111\trefs/pull/30/head\n")
			inv.Printf("2222222222222222222222222222222222222222\trefs/pull/31/head\n")
			return 0
		case inv.Has("diff") && inv.Has("--name-only"):
			inv.Printf("shared.go\n")
			return 0
		}
		return 0
	})
	var stdout, stderr bytes.Buffer
	code := runApp(context.Background(), &App{
		Stdin:      strings.NewReader(""),
		Stdout:     &stdout,
		Stderr:     &stderr,
		Environ:    cErr.Env,
		Runner:     mergeTreeFailRunner{inner: cErr.Runner, err: errors.New("simulated git timeout")},
		Clock:      cErr.Clock,
		Executable: "pr-coord",
	}, cErr.Argv("graph"))
	if code == 0 {
		t.Fatalf("expected graph to fail on merge-tree execution error, stdout=%s stderr=%s", stdout.String(), stderr.String())
	}
	if _, statErr := os.Stat(cErr.DataPath(graphMergeCacheFile)); !os.IsNotExist(statErr) {
		t.Fatalf("expected no graph-merge-cache.json after execution error, statErr=%v", statErr)
	}

	// 5. Worktree unpushed head restoration must compare against post-fetch ref
	//    (even when pre-fetch local ref already held the unpushed worktree SHA).
	cWT := NewFixture(t)
	wt30 := filepath.Join(cWT.Root, "wt-30")
	cWT.WriteFile(cWT.DataPath("triage.jsonl"),
		`{"n":40,"title":"P40","draft":false,"queue":"QUEUED","merge":"CLEAN","labels":[]}`+"\n"+
			`{"n":41,"title":"P41","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n")
	cWT.WriteJSON(cWT.DataPath("train.json"), []state.TrainEntry{{PR: 40, Worktree: wt30}})
	const pushed40 = "aaaa000000000000000000000000000000000000"
	const resolved40 = "bbbb000000000000000000000000000000000000"
	const pushed41 = "cccc000000000000000000000000000000000000"
	ref40 := resolved40 // simulate prior run having promoted wt40 head
	cWT.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("--version"):
			inv.Printf("git version 2.38.1\n")
			return 0
		case inv.Has("for-each-ref"):
			inv.Printf("refs/coord/graph/40 %s\nrefs/coord/graph/41 %s\n", ref40, pushed41)
			return 0
		case inv.Has("ls-remote"):
			inv.Printf("%s\trefs/pull/40/head\n%s\trefs/pull/41/head\n", pushed40, pushed41)
			return 0
		case inv.Has("fetch"):
			ref40 = pushed40 // fetch overwrites refs/coord/graph/40 back to pushed head
			return 0
		case inv.Has("rev-parse"):
			inv.Printf("%s\n", resolved40)
			return 0
		case inv.Has("merge-base") && inv.Has("--is-ancestor"):
			return 0
		case inv.Has("update-ref"):
			ref40 = resolved40
			return 0
		case inv.Has("diff") && inv.Has("--name-only"):
			inv.Printf("shared.go\n")
			return 0
		case inv.Has("merge-tree"):
			// Clean only when PR 40 uses resolved40.
			if ref40 != resolved40 {
				inv.Printf("tree\nshared.go\n")
				return 1
			}
			return 0
		}
		return 0
	})
	cWT.Command("graph")
	if ref40 != resolved40 {
		t.Fatalf("expected post-fetch ref40 to be restored to resolved40, got %s", ref40)
	}
	stWT, err := state.Load(cWT.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var gWT Graph
	if err := json.Unmarshal(stWT.Graph, &gWT); err != nil {
		t.Fatal(err)
	}
	if len(gWT.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts with restored resolved40 head, got %+v", gWT.Conflicts)
	}
}

type mergeTreeFailRunner struct {
	inner Runner
	err   error
}

func (r mergeTreeFailRunner) Start(ctx context.Context, c *Cmd) (Process, error) {
	for _, a := range c.Args {
		if a == "merge-tree" {
			return nil, r.err
		}
	}
	return r.inner.Start(ctx, c)
}
