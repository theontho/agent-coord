package meter

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

func makeHeavySessionFixture(numSubs, numJobs int) (*tuiModel, int, int) {
	baseTS := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).Unix()
	sess := makeRichTestSession(baseTS, numSubs, numJobs)
	// Spread jobs across the session span so they overlap subagents realistically.
	for i := range sess.CoordJobs {
		sub := sess.Subagents[i%len(sess.Subagents)]
		sess.CoordJobs[i].EndedAt = sub.FirstTS + int64(30+(i%600))
		sess.CoordJobs[i].RunSec = float64(15 + (i % 120))
	}
	nPts := 240
	tokRate := make([]float64, nPts)
	spendRate := make([]float64, nPts)
	cpu := make([]float64, nPts)
	mem := make([]float64, nPts)
	pwr := make([]float64, nPts)
	bucketTS := make([]int64, nPts)
	for i := 0; i < nPts; i++ {
		f := float64(i) / float64(nPts)
		tokRate[i] = 150000 + 120000*math.Sin(f*12)
		spendRate[i] = 4.5 + 3.0*math.Cos(f*10)
		cpu[i] = 4.0 + 3.5*math.Sin(f*8)
		mem[i] = float64(16*GiB) + float64(8*GiB)*math.Sin(f*6)
		pwr[i] = 45.0 + 30.0*math.Cos(f*9)
		bucketTS[i] = baseTS + int64(i*60)
	}
	series := &TuiSessionSeries{
		Loaded:           true,
		StartTS:          baseTS,
		EndTS:            baseTS + 4*3600,
		BucketSec:        60,
		BucketTS:         bucketTS,
		TokensPerMin:     tokRate,
		SpendPerHour:     spendRate,
		PeakTokensPerMin: 270000,
		PeakSpendPerHour: 7.5,
		HasCost:          true,
		HasHostTelemetry: true,
		HostCPUCores:     cpu,
		HostCPUMax:       7.5,
		HostMemBytes:     mem,
		HostMemMaxBytes:  float64(24 * GiB),
		HostPowerW:       pwr,
		HostPowerMaxW:    75.0,
		HostEnergyWh:     248.0,
	}
	m := newTuiModel(&Args{}, &ElasticConfig{})
	m.snap.now = baseTS + 4*3600
	m.snap.host = "workstation-1"
	m.snap.loadedStatus = true
	m.snap.loadedUsage = true
	m.openSessionViewFromTab(sess)
	m.sessionViewSeries = series
	m.sessionViewNeedsFetch = false
	m.renderFrame(150, 44, true)
	return m, 150, 44
}

func makeHeavyJobFixture(numSessions int) (*tuiModel, int, int) {
	baseTS := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).Unix()
	job := TuiJobSummary{
		ID:            "L900",
		Host:          "workstation-1",
		Label:         "cargo test --workspace",
		Unit:          "agent-coord-L900.scope",
		Agent:         "worker-1",
		Repo:          "monorepo",
		State:         "DONE",
		StartTS:       baseTS,
		EndTS:         baseTS + 1800,
		WallSec:       1800,
		ResCores:      8.0,
		ResMemBytes:   16 * GiB,
		CoresAvg:      5.2,
		CoresP95:      7.4,
		CoresMax:      7.9,
		MemAvgBytes:   9 * GiB,
		MemPeakBytes:  14 * GiB,
		EnergyCPUWh:   4.2,
		EnergyTotalWh: 4.2,
		CostUSD:       0.0024,
		Currency:      "$",
	}
	sessions := make([]LinkedSession, 0, numSessions)
	for i := 0; i < numSessions; i++ {
		s := makeRichTestSession(baseTS-600+int64(i*60), 6, 4)
		s.Session = fmt.Sprintf("sess-%03d", i)
		s.Repo = "monorepo"
		if i%3 == 0 {
			s.CoordJobs[0].ID = job.ID
		}
		sessions = append(sessions, s)
	}
	nPts := 240
	cpu := make([]float64, nPts)
	mem := make([]float64, nPts)
	pwr := make([]float64, nPts)
	for i := 0; i < nPts; i++ {
		f := float64(i) / float64(nPts)
		cpu[i] = 4.0 + 3.5*math.Sin(f*10)
		mem[i] = float64(8*GiB) + float64(6*GiB)*math.Cos(f*7)
		pwr[i] = 50.0 + 35.0*math.Sin(f*9)
	}
	series := &TuiJobSeries{
		JobID:       job.ID,
		Host:        job.Host,
		Loaded:      true,
		StartTS:     job.StartTS,
		EndTS:       job.EndTS,
		CPUCores:    cpu,
		CPUMax:      7.5,
		MemBytes:    mem,
		MemMaxBytes: float64(14 * GiB),
		PowerW:      pwr,
		PowerMaxW:   85.0,
	}
	m := newTuiModel(&Args{}, &ElasticConfig{})
	m.snap.now = baseTS + 1800
	m.snap.host = "workstation-1"
	m.snap.loadedStatus = true
	m.snap.loadedUsage = true
	m.snap.linked.Sessions = sessions
	m.openJobViewFromTab(job)
	m.jobViewSeries = series
	m.jobViewNeedsFetch = false
	m.renderFrame(150, 44, true)
	return m, 150, 44
}

func makeUsageTrendFixture() (*tuiModel, int, int) {
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	m := sampleTuiModel(now)
	m.tab = tuiTabUsage
	baseDay := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	daily := make([]DailyPoint, 30)
	var totTok int64
	var totCost float64
	for i := 0; i < 30; i++ {
		tok := int64(20_000_000 + i*10_000_000)
		cost := float64(tok) / 1e6 * 0.42
		daily[i] = DailyPoint{
			Date:    baseDay.AddDate(0, 0, i).Format("2006-01-02"),
			Tokens:  tok,
			Cost:    cost,
			HasCost: true,
			Turns:   int64(40 + i*5),
		}
		totTok += tok
		totCost += cost
	}
	m.snap.allAnalytics = ProviderAnalyticsSummary{
		Provider:         "all",
		Daily:            daily,
		Window30dTokens:  totTok,
		Window30dCost:    totCost,
		Window30dHasCost: true,
	}
	m.snap.loadedUsage = true
	m.usagePending = false
	m.renderFrame(140, 36, true)
	return m, 140, 36
}

// ---------------------------------------------------------------- Coalescing & Streaming Decoder Tests

func TestTuiDecodeKeys_MouseMotionCoalescingPreservesClicksReleasesAndKeys(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	// 50 rapid hover events -> should collapse to 1 (col=50, row=12).
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&sb, "\x1b[<35;%d;12M", i)
	}
	// Left press at (50, 12).
	sb.WriteString("\x1b[<0;50;12M")
	// 40 rapid left-drag events -> should collapse to 1 (col=90, row=12).
	for i := 51; i <= 90; i++ {
		fmt.Fprintf(&sb, "\x1b[<32;%d;12M", i)
	}
	// Left release at (90, 12).
	sb.WriteString("\x1b[<0;90;12m")
	// 10 more hover events -> should collapse to 1 (col=100, row=15).
	for i := 91; i <= 100; i++ {
		fmt.Fprintf(&sb, "\x1b[<35;%d;15M", i)
	}
	// Wheel down + keypress 'q'.
	sb.WriteString("\x1b[<65;100;15Mq")

	evs := tuiDecodeKeys(sb.String())
	if len(evs) != 7 {
		t.Fatalf("expected 7 coalesced events (hover, press, drag, release, hover, wheel, 'q'), got %d: %+v", len(evs), evs)
	}
	assertEq(t, evs[0], tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 50, mouseRow: 12})
	assertEq(t, evs[1], tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 50, mouseRow: 12})
	assertEq(t, evs[2], tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: 90, mouseRow: 12})
	assertEq(t, evs[3], tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 90, mouseRow: 12, mouseRelease: true})
	assertEq(t, evs[4], tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 100, mouseRow: 15})
	assertEq(t, evs[5], tuiKeyEvent{kind: keyMouse, mouseBtn: 65, mouseCol: 100, mouseRow: 15})
	assertEq(t, evs[6], tuiKeyEvent{kind: keyChar, ch: 'q'})
}

func TestTuiDecodeKeysStream_SplitAtEveryByteNeverLeaksDigitsOrEsc(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&sb, "\x1b[<65;105;%dM", 20+i)
	}
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&sb, "\x1b[<35;%d;38M", 10+i)
	}
	raw := []byte(sb.String())
	want := tuiDecodeKeys(sb.String())
	// Expected: 20 wheel events + 1 coalesced hover event = 21 events.
	if len(want) != 21 {
		t.Fatalf("expected 21 unsplit events (20 wheel + 1 coalesced hover), got %d", len(want))
	}

	// Test splitting raw at EVERY single byte boundary 1..len(raw)-1.
	for split := 1; split < len(raw); split++ {
		var got []tuiKeyEvent
		evs1, rest := tuiDecodeKeysStream(raw[:split], false)
		got = append(got, evs1...)
		buf2 := append(rest, raw[split:]...)
		evs2, rest2 := tuiDecodeKeysStream(buf2, false)
		got = append(got, evs2...)
		if len(rest2) > 0 {
			evs3, _ := tuiDecodeKeysStream(rest2, true)
			got = append(got, evs3...)
		}
		// Coalesce across chunk boundary just like dequeue does.
		var coalesced []tuiKeyEvent
		for _, ev := range got {
			if ev.kind == keyChar || ev.kind == keyEsc {
				t.Fatalf("split=%d leaked spurious key event %+v", split, ev)
			}
			coalesced = tuiAppendKeyEvent(coalesced, ev)
		}
		if len(coalesced) != len(want) {
			t.Fatalf("split=%d: got %d events, want %d", split, len(coalesced), len(want))
		}
		for i := range want {
			if coalesced[i] != want[i] {
				t.Fatalf("split=%d event[%d]: got %+v, want %+v", split, i, coalesced[i], want[i])
			}
		}
	}

	// Also verify 1-byte-at-a-time and 64-byte chunking produce zero Esc/digit leaks!
	for _, chunkSize := range []int{1, 7, 13, 64} {
		var pending []byte
		var coalesced []tuiKeyEvent
		for off := 0; off < len(raw); off += chunkSize {
			end := min(len(raw), off+chunkSize)
			pending = append(pending, raw[off:end]...)
			evs, rest := tuiDecodeKeysStream(pending, false)
			pending = rest
			for _, ev := range evs {
				if ev.kind == keyChar || ev.kind == keyEsc {
					t.Fatalf("chunk=%d leaked spurious key event %+v", chunkSize, ev)
				}
				coalesced = tuiAppendKeyEvent(coalesced, ev)
			}
		}
		if len(pending) != 0 {
			t.Fatalf("chunk=%d left unexpected trailing bytes: %q", chunkSize, pending)
		}
		if len(coalesced) != len(want) {
			t.Fatalf("chunk=%d: got %d events, want %d", chunkSize, len(coalesced), len(want))
		}
	}

	// Unknown complete CSI and SS3 sequences (e.g. modified arrows, focus, bracketed paste, F1-F4)
	// must be consumed cleanly rather than leaking digits '1'..'5' or Esc!
	unknown := "\x1b[1;5A\x1b[I\x1b[O\x1b[200~\x1b[3;2~\x1bOP\x1bOQ\x1bOR\x1bOS"
	if got := tuiDecodeKeys(unknown); len(got) != 0 {
		t.Fatalf("expected unknown complete CSI/SS3 sequences to be ignored, got %+v", got)
	}

	// Lone ESC held while !flush, then emitted as keyEsc on flush=true.
	evsHold, restHold := tuiDecodeKeysStream([]byte{0x1b}, false)
	if len(evsHold) != 0 || len(restHold) != 1 {
		t.Fatalf("lone ESC with flush=false: evs=%+v rest=%q", evsHold, restHold)
	}
	evsFlush, restFlush := tuiDecodeKeysStream(restHold, true)
	if len(evsFlush) != 1 || evsFlush[0].kind != keyEsc || len(restFlush) != 0 {
		t.Fatalf("lone ESC with flush=true: evs=%+v rest=%q", evsFlush, restFlush)
	}
}

func TestTuiScrollWheelAtBottomOfSessionsAndJobsNeverSwitchesTabs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	m := sampleTuiModel(now)
	m.snap.loadedUsage = true
	m.snap.loadedStatus = true

	for _, startTab := range []tuiTab{tuiTabSessions, tuiTabLeases} {
		m.switchTab(startTab)
		m.renderFrame(130, 34, true)

		// Build a 64-byte-crossing burst of 30 wheel-down events (including modified & horizontal wheels).
		var sb strings.Builder
		for i := 0; i < 20; i++ {
			sb.WriteString("\x1b[<65;105;38M")
		}
		// Shift/Ctrl wheel + horizontal wheel 66/67 must also NEVER switch tabs.
		sb.WriteString("\x1b[<69;105;38M\x1b[<81;105;38M\x1b[<66;105;38M\x1b[<67;105;38M")
		raw := []byte(sb.String())

		// Feed in 64-byte chunks (the exact size that used to tear SGR reports into tab digits!).
		var pending []byte
		for off := 0; off < len(raw); off += 64 {
			end := min(len(raw), off+64)
			pending = append(pending, raw[off:end]...)
			evs, rest := tuiDecodeKeysStream(pending, false)
			pending = rest
			for _, ev := range evs {
				m.handleKey(ev)
				if m.tab != startTab {
					t.Fatalf("tab snapped from %v to %v on wheel event %+v", startTab, m.tab, ev)
				}
			}
		}
		if len(pending) != 0 {
			t.Fatalf("unexpected trailing bytes after wheel burst: %q", pending)
		}
		// Horizontal wheels (66/67) return dirty=false.
		for _, btn := range []int{66, 67} {
			dirty, _, _, _ := m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: btn, mouseCol: 20, mouseRow: 10})
			if dirty {
				t.Fatalf("horizontal wheel btn=%d should be dirty=false", btn)
			}
		}
	}
}

func TestTuiCoalesceKeyBatch_DrainsMotionsAndNavWithoutDroppingActions(t *testing.T) {
	t.Parallel()
	ch := make(chan tuiKeyEvent, 32)
	// 10 queued hovers + click press -> hovers collapse to 1, click returned in pending.
	for i := 2; i <= 11; i++ {
		ch <- tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: i, mouseRow: 5}
	}
	click := tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 11, mouseRow: 5}
	ch <- click

	batch, pending := tuiCoalesceKeyBatch(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 1, mouseRow: 5}, ch)
	if len(batch) != 1 || batch[0].mouseCol != 11 {
		t.Fatalf("expected 1 coalesced hover at col=11, got %+v", batch)
	}
	if pending == nil || *pending != click {
		t.Fatalf("expected click in pending, got %+v", pending)
	}

	// Queued drag motions + release -> coalesced drag + release paired in one batch.
	ch2 := make(chan tuiKeyEvent, 32)
	for i := 12; i <= 25; i++ {
		ch2 <- tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: i, mouseRow: 5}
	}
	rel := tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 25, mouseRow: 5, mouseRelease: true}
	ch2 <- rel
	batch2, pending2 := tuiCoalesceKeyBatch(tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: 11, mouseRow: 5}, ch2)
	if len(batch2) != 2 || batch2[0].mouseCol != 25 || !batch2[1].mouseRelease || pending2 != nil {
		t.Fatalf("expected [drag@25, release@25], got batch=%+v pending=%+v", batch2, pending2)
	}

	// Queued Down arrows + Enter -> all Down arrows batched together, Enter preserved in pending.
	ch3 := make(chan tuiKeyEvent, 32)
	for i := 0; i < 5; i++ {
		ch3 <- tuiKeyEvent{kind: keyDown}
	}
	ch3 <- tuiKeyEvent{kind: keyEnter}
	batch3, pending3 := tuiCoalesceKeyBatch(tuiKeyEvent{kind: keyDown}, ch3)
	if len(batch3) != 6 || pending3 == nil || pending3.kind != keyEnter {
		t.Fatalf("expected 6 keyDown batched + keyEnter pending, got len=%d pending=%+v", len(batch3), pending3)
	}
}

func TestTuiDispatchKeyBatch_DeferredDirtyPreservedAcrossNoOpPending(t *testing.T) {
	t.Parallel()
	m, _, _ := makeHeavySessionFixture(4, 6)
	gRow := m.sessionViewTopRow + m.sessionViewLayout.GraphTopRow

	ch := make(chan tuiKeyEvent, 8)
	// Queue a no-op horizontal wheel (btn=66) right behind a dirty hover motion.
	ch <- tuiKeyEvent{kind: keyMouse, mouseBtn: 66, mouseCol: 30, mouseRow: gRow}

	var deferredDirty bool
	shouldDraw1, _, _, _, pending := tuiDispatchKeyBatch(m, tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 30, mouseRow: gRow}, ch, &deferredDirty)
	assertEq(t, shouldDraw1, false)
	assertEq(t, deferredDirty, true)
	assertEq(t, m.sessionViewState.ScrubCol, 29)
	if pending == nil || pending.mouseBtn != 66 {
		t.Fatalf("expected horizontal wheel pending, got %+v", pending)
	}

	// Next dispatch processes the no-op pending event, MUST carry deferredDirty -> shouldDraw=true!
	shouldDraw2, _, _, _, pending2 := tuiDispatchKeyBatch(m, *pending, ch, &deferredDirty)
	assertEq(t, shouldDraw2, true)
	assertEq(t, deferredDirty, false)
	if pending2 != nil {
		t.Fatalf("expected nil pending2, got %+v", pending2)
	}

	// Same check for a stray mouseRelease when not dragging (also dirty=false).
	ch <- tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 40, mouseRow: gRow, mouseRelease: true}
	shouldDraw3, _, _, _, pending3 := tuiDispatchKeyBatch(m, tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 40, mouseRow: gRow}, ch, &deferredDirty)
	assertEq(t, shouldDraw3, true) // hover + release paired in one batch -> draws immediately!
	assertEq(t, deferredDirty, false)
	if pending3 != nil {
		t.Fatalf("expected nil pending3, got %+v", pending3)
	}
}

// ---------------------------------------------------------------- Graph Drag / Edge-Slam / Pin Tests (ALL 3 Graphs!)

func TestAllThreeGraphs_DragEdgeSlamLostReleasePinAndDirtyFalse(t *testing.T) {
	t.Parallel()
	type graphHarness struct {
		name      string
		setup     func() (*tuiModel, int, int, int, int) // m, gRow, plotStart, plotEnd, outsideRow
		getCol    func(*tuiModel) int
		getPinned func(*tuiModel) bool
	}

	harnesses := []graphHarness{
		{
			name: "SessionView",
			setup: func() (*tuiModel, int, int, int, int) {
				m, _, _ := makeHeavySessionFixture(8, 12)
				gRow := m.sessionViewTopRow + m.sessionViewLayout.GraphTopRow
				return m, gRow, 1, m.sessionViewLayout.GraphWidth, 1
			},
			getCol:    func(m *tuiModel) int { return m.sessionViewState.ScrubCol },
			getPinned: func(m *tuiModel) bool { return m.sessionViewState.ScrubPinned },
		},
		{
			name: "JobView",
			setup: func() (*tuiModel, int, int, int, int) {
				m, _, _ := makeHeavyJobFixture(6)
				gRow := m.jobViewTopRow + m.jobViewLayout.GraphTopRow
				return m, gRow, 1, m.jobViewLayout.GraphWidth, 1
			},
			getCol:    func(m *tuiModel) int { return m.jobViewState.ScrubCol },
			getPinned: func(m *tuiModel) bool { return m.jobViewState.ScrubPinned },
		},
		{
			name: "UsageTrend",
			setup: func() (*tuiModel, int, int, int, int) {
				m, _, _ := makeUsageTrendFixture()
				b, _, ok := m.layout.chartBounds()
				if !ok {
					t.Fatalf("missing 30-day trend bounds")
				}
				return m, b.topRow, b.plotStartCol, b.plotStartCol + b.plotWidth - 1, 1
			},
			getCol:    func(m *tuiModel) int { return m.trendHoverCol },
			getPinned: func(m *tuiModel) bool { return m.trendPinned },
		},
	}

	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			m, gRow, plotStart, plotEnd, outRow := h.setup()
			midCol := (plotStart + plotEnd) / 2
			plotW := plotEnd - plotStart + 1

			// 1. Drag -> slam past right edge -> release outside: NEVER gets stuck pinned!
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow})
			assertEq(t, h.getPinned(m), false) // press alone does not trap pin
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: plotEnd + 40, mouseRow: gRow})
			assertEq(t, h.getCol(m), plotW-1) // smoothly clamped to right edge during drag
			assertEq(t, h.getPinned(m), false)
			// Slam past left edge while still dragging -> clamps to 0.
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: plotStart - 5, mouseRow: gRow})
			assertEq(t, h.getCol(m), 0)
			// Slam back past right edge and release outside graph -> clears immediately and NOT pinned!
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: plotEnd + 30, mouseRow: gRow})
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: plotEnd + 30, mouseRow: gRow, mouseRelease: true})
			assertEq(t, h.getPinned(m), false)
			assertEq(t, h.getCol(m), -1)

			// Subsequent hover outside graph is a no-op (dirty=false).
			dirty, _, _, _ := m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: plotEnd + 30, mouseRow: outRow})
			assertEq(t, dirty, false)

			// 2. Drag inside graph -> release inside graph: leaves unpinned so hovering away clears!
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow})
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: midCol + 5, mouseRow: gRow})
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol + 5, mouseRow: gRow, mouseRelease: true})
			assertEq(t, h.getPinned(m), false)
			assertEq(t, h.getCol(m), (midCol+5)-plotStart)
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 1, mouseRow: outRow})
			assertEq(t, h.getCol(m), -1)

			// 3. Lost release event (drag -> slam outside window -> terminal sends btn=35 hover): recovers cleanly!
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow})
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: plotEnd + 10, mouseRow: gRow})
			assertEq(t, h.getCol(m), plotW-1)
			// No mouseRelease! Next event is plain hover btn=35 outside graph.
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 1, mouseRow: outRow})
			assertEq(t, h.getPinned(m), false)
			assertEq(t, h.getCol(m), -1)

			// 4. Clean single click (press + release at same cell) toggles pin ON, second click toggles OFF.
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow})
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow, mouseRelease: true})
			assertEq(t, h.getPinned(m), true)
			assertEq(t, h.getCol(m), midCol-plotStart)
			// Hover away keeps it pinned and returns dirty=false (no redraw needed!).
			dirtyHover, _, _, _ := m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 1, mouseRow: outRow})
			assertEq(t, dirtyHover, false)
			assertEq(t, h.getPinned(m), true)
			// Click same column again -> toggles pin OFF.
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow})
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow, mouseRelease: true})
			assertEq(t, h.getPinned(m), false)
			assertEq(t, h.getCol(m), -1)

			// 5. Left click outside graph unpins without needing right-click or Esc!
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow})
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow, mouseRelease: true})
			assertEq(t, h.getPinned(m), true)
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 1, mouseRow: outRow})
			assertEq(t, h.getPinned(m), false)
			assertEq(t, h.getCol(m), -1)

			// 6. Vertical hover motion within the SAME column returns dirty=false!
			dirtyEnter, _, _, _ := m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: midCol, mouseRow: gRow})
			assertEq(t, dirtyEnter, true)
			dirtySame, _, _, _ := m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: midCol, mouseRow: gRow + 1})
			assertEq(t, dirtySame, false)

			// 7. Right-click & Esc still unpin cleanly.
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow})
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: gRow, mouseRelease: true})
			assertEq(t, h.getPinned(m), true)
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 2, mouseCol: midCol, mouseRow: gRow})
			assertEq(t, h.getPinned(m), false)
			assertEq(t, h.getCol(m), -1)
		})
	}
}

// ---------------------------------------------------------------- Line-Diff Flusher & Cache Invalidation Tests

func applyLineDiffToScreen(screen []string, payload string) []string {
	out := append([]string(nil), screen...)
	// Strip DEC Synchronized Output wrappers.
	payload = strings.TrimPrefix(payload, "\x1b[?2026h")
	payload = strings.TrimSuffix(payload, "\x1b[?2026l")
	if strings.HasPrefix(payload, "\x1b[H") {
		body := strings.TrimPrefix(payload, "\x1b[H")
		return strings.Split(body, "\r\n")
	}
	// Parse \x1b[<row>;1H\x1b[2K<line> segments (clear-before-write preserves rightmost column!).
	for len(payload) > 0 {
		if !strings.HasPrefix(payload, "\x1b[") {
			break
		}
		semi := strings.Index(payload, ";1H\x1b[2K")
		if semi < 0 {
			break
		}
		rowNum, err := strconv.Atoi(payload[2:semi])
		if err != nil || rowNum < 1 || rowNum > len(out) {
			break
		}
		rest := payload[semi+len(";1H\x1b[2K"):]
		nextIdx := strings.Index(rest, "\x1b[")
		// Advance past any SGR escape codes inside the line until the next cursor move \x1b[<digits>;1H\x1b[2K.
		endIdx := len(rest)
		searchFrom := 0
		for nextIdx >= 0 {
			pos := searchFrom + nextIdx
			if pos+2 < len(rest) {
				j := pos + 2
				for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
					j++
				}
				if j > pos+2 && strings.HasPrefix(rest[j:], ";1H\x1b[2K") {
					endIdx = pos
					break
				}
			}
			searchFrom = pos + 2
			nextIdx = strings.Index(rest[searchFrom:], "\x1b[")
		}
		out[rowNum-1] = rest[:endIdx]
		payload = rest[endIdx:]
	}
	return out
}

func TestTuiFrameFlusher_LineDiffMatchesFullRenderAndResetsCleanly(t *testing.T) {
	t.Parallel()
	m, w, h := makeHeavySessionFixture(20, 60)
	flusher := &tuiFrameFlusher{}

	frame1 := m.renderFrame(w, h, true)
	p1 := flusher.FormatFlush(frame1, w, h)
	if !strings.HasPrefix(p1, "\x1b[?2026h\x1b[H") || !strings.HasSuffix(p1, "\x1b[?2026l") {
		t.Fatalf("first flush missing DEC 2026 / home cursor wrapper")
	}
	screen := applyLineDiffToScreen(nil, p1)
	assertEq(t, strings.Join(screen, "\n"), frame1)

	// Identical frame emits zero bytes!
	if pSame := flusher.FormatFlush(frame1, w, h); pSame != "" {
		t.Fatalf("expected empty flush for unchanged frame, got %d bytes", len(pSame))
	}

	// Arrow Down by 1 row -> emits ONLY changed rows (< 2 KB vs full frame),
	// clearing each row BEFORE writing (\x1b[2K) and never emitting trailing \x1b[K!
	m.handleKey(tuiKeyEvent{kind: keyDown})
	frame2 := m.renderFrame(w, h, true)
	p2 := flusher.FormatFlush(frame2, w, h)
	if !strings.HasPrefix(p2, "\x1b[?2026h") || !strings.HasSuffix(p2, "\x1b[?2026l") || strings.Contains(p2, "\x1b[H") {
		t.Fatalf("expected incremental line-diff flush, got full or unwrapped payload")
	}
	if strings.Contains(p2, "\x1b[K") {
		t.Fatalf("incremental flush must not emit trailing ESC[K (would erase rightmost column at pending wrap)")
	}
	if !strings.Contains(p2, ";1H\x1b[2K") {
		t.Fatalf("expected clear-before-write ESC[<row>;1H ESC[2K sequence")
	}
	if len(p2) >= len(p1)/4 {
		t.Fatalf("expected tiny line-diff payload on single arrow down, got %d bytes vs full %d bytes", len(p2), len(p1))
	}
	screen2 := applyLineDiffToScreen(screen, p2)
	assertEq(t, strings.Join(screen2, "\n"), frame2)

	// Resize forces full redraw!
	frame3 := m.renderFrame(w-10, h-2, true)
	p3 := flusher.FormatFlush(frame3, w-10, h-2)
	if !strings.HasPrefix(p3, "\x1b[?2026h\x1b[H") {
		t.Fatalf("expected full redraw after resize")
	}
	screen3 := applyLineDiffToScreen(nil, p3)
	assertEq(t, strings.Join(screen3, "\n"), frame3)

	// Explicit Reset() forces full redraw even at same dimensions.
	flusher.Reset()
	p4 := flusher.FormatFlush(frame3, w-10, h-2)
	if !strings.HasPrefix(p4, "\x1b[?2026h\x1b[H") {
		t.Fatalf("expected full redraw after Reset()")
	}
}

func TestSessionAndJobCaches_InvalidateOnStateAndDataChanges(t *testing.T) {
	// SessionView cache invalidation: metric, host expand, filter, sort, privacy, collapse.
	m, w, h := makeHeavySessionFixture(10, 40)
	fTok := stripANSI(m.renderFrame(w, h, true))
	if !strings.Contains(fTok, "tokens / min") {
		t.Fatalf("expected tokens / min graph initially")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'c'})
	fSpend := stripANSI(m.renderFrame(w, h, true))
	if !strings.Contains(fSpend, "token spend ($/h)") {
		t.Fatalf("cache failed to invalidate on metric toggle 'c'")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'g'})
	fHost := stripANSI(m.renderFrame(w, h, true))
	if !strings.Contains(fHost, "host memory (bedside)") {
		t.Fatalf("cache failed to invalidate on host expand 'g'")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	fFilt := stripANSI(m.renderFrame(w, h, true))
	if !strings.Contains(fFilt, "[SUBAGENTS") {
		t.Fatalf("cache failed to invalidate on filter 'f'")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 's'})
	fSort := stripANSI(m.renderFrame(w, h, true))
	if !strings.Contains(fSort, "sort:tokens") {
		t.Fatalf("cache failed to invalidate on sort 's'")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'p'})
	fPriv := stripANSI(m.renderFrame(w, h, true))
	if strings.Contains(fPriv, "secret-monorepo") {
		t.Fatalf("cache failed to invalidate on privacy toggle 'p'")
	}

	// JobView cache invalidation: privacy toggle and new linked session data.
	jm, jw, jh := makeHeavyJobFixture(6)
	jf1 := stripANSI(jm.renderFrame(jw, jh, true))
	if !strings.Contains(jf1, "cargo test --workspace") {
		t.Fatalf("expected job label in JobView")
	}
	jm.handleKey(tuiKeyEvent{kind: keyChar, ch: 'p'})
	jfPriv := stripANSI(jm.renderFrame(jw, jh, true))
	if strings.Contains(jfPriv, "cargo test --workspace") {
		t.Fatalf("JobView cache failed to invalidate on privacy toggle 'p'")
	}

	// BrailleGrid matches RenderBrailleGraphWithCursor byte-for-byte across all cursorCols.
	samples := []float64{0, 12.5, 45.0, 90.0, 30.0, 0, 75.0, 100.0}
	grid := buildBrailleGrid(samples, 100, 48, 5, tuiGradCPU, true)
	for _, col := range []int{-1, 0, 1, 23, 47} {
		got := grid.RenderWithCursor(col)
		want := RenderBrailleGraphWithCursor(samples, 100, 48, 5, tuiGradCPU, true, col)
		if len(got) != len(want) {
			t.Fatalf("col=%d: len %d != %d", col, len(got), len(want))
		}
		for r := range want {
			if got[r] != want[r] {
				t.Fatalf("col=%d row=%d mismatch:\ngot:  %q\nwant: %q", col, r, got[r], want[r])
			}
		}
	}
}

func TestTuiGraphMouseCopilotReviewRegressions(t *testing.T) {
	t.Parallel()
	// 1. Escape flush timer only arms for lone 0x1b, NEVER for partial SGR/CSI/SS3/X10/UTF-8.
	assertEq(t, tuiShouldArmEscFlushTimer([]byte{0x1b}), true)
	for _, partial := range [][]byte{
		nil,
		[]byte("\x1b["),
		[]byte("\x1b[<65;10"),
		[]byte("\x1b[M "),
		[]byte("\x1bO"),
		[]byte{0xe2, 0x80},
	} {
		if tuiShouldArmEscFlushTimer(partial) {
			t.Fatalf("tuiShouldArmEscFlushTimer(%q) = true, want false", partial)
		}
	}

	// 2. Coalesced out-and-back drag (press@col -> drag@col -> release@col) must NOT pin!
	m, _, _ := makeHeavySessionFixture(4, 6)
	gRow := m.sessionViewTopRow + m.sessionViewLayout.GraphTopRow
	// Decode-time coalesced burst: press@20, drag@40, drag@20, release@20.
	burst := "\x1b[<0;20;" + strconv.Itoa(gRow) + "M" +
		"\x1b[<32;40;" + strconv.Itoa(gRow) + "M" +
		"\x1b[<32;20;" + strconv.Itoa(gRow) + "M" +
		"\x1b[<0;20;" + strconv.Itoa(gRow) + "m"
	for _, ev := range tuiDecodeKeys(burst) {
		m.handleKey(ev)
	}
	assertEq(t, m.sessionViewState.ScrubPinned, false)

	// 3. JobView cache invalidates on interior associated-session change (same len, same first/last ID).
	jm, jw, jh := makeHeavyJobFixture(4)
	// Make all 4 sessions match the job directly (without subagents) so all 4 fit on page 1.
	for i := range jm.snap.linked.Sessions {
		jm.snap.linked.Sessions[i].Subagents = nil
		jm.snap.linked.Sessions[i].CoordJobs[0].ID = jm.jobViewJob.ID
	}
	jm.bumpSnapGen()
	jfBefore := stripANSI(jm.renderFrame(jw, jh, true))
	if !strings.Contains(jfBefore, "sess-001") {
		t.Fatalf("expected interior session sess-001 in JobView:\n%s", jfBefore)
	}
	// Replace interior session ID while keeping slice len & first/last IDs identical
	// AND keeping the same tuiJobViewCache instance to prove lookupVer invalidates redacted cache!
	jm.snap.linked.Sessions[1].Session = "sess-interior-renamed"
	jm.snapGen++
	jfAfter := stripANSI(jm.renderFrame(jw, jh, true))
	if !strings.Contains(jfAfter, "sess-interior-renamed") {
		t.Fatalf("JobView cache failed to invalidate on interior session change:\n%s", jfAfter)
	}

	// 4. SessionView cache invalidates when refreshActiveSessionFromSnap updates session cost/metadata.
	sm, sw, sh := makeHeavySessionFixture(4, 6)
	sm.snap.linked.Sessions = []LinkedSession{sm.sessionViewSession}
	sfBefore := stripANSI(sm.renderFrame(sw, sh, true))
	updated := sm.sessionViewSession
	newCost := 999.99
	updated.TotalUsage.Cost = &newCost
	sm.snap.linked.Sessions[0] = updated
	sm.refreshActiveSessionFromSnap()
	sfAfter := stripANSI(sm.renderFrame(sw, sh, true))
	if sfBefore == sfAfter || !strings.Contains(sfAfter, "$999.99") {
		t.Fatalf("SessionView cache failed to invalidate on refreshActiveSessionFromSnap cost change")
	}

	// 5. Daily trend cache never collides on distinct ordered curves with identical sum/max/dates!
	pal := makeTuiPalette(true)
	cache := &tuiDailyTrendCache{}
	ptsA := []DailyPoint{
		{Date: "2026-12-01", Tokens: 100},
		{Date: "2026-12-02", Tokens: 200},
		{Date: "2026-12-03", Tokens: 300},
	}
	ptsB := []DailyPoint{
		{Date: "2026-12-01", Tokens: 200},
		{Date: "2026-12-02", Tokens: 100},
		{Date: "2026-12-03", Tokens: 300},
	}
	linesA, _, _ := cache.Render(ptsA, false, 60, 5, -1, -1, pal)
	linesB, _, _ := cache.Render(ptsB, false, 60, 5, -1, -1, pal)
	if strings.Join(linesA, "\n") == strings.Join(linesB, "\n") {
		t.Fatalf("tuiDailyTrendCache collided on distinct series with same sum/max/dates!")
	}
}

// ---------------------------------------------------------------- Benchmarks

func BenchmarkSessionViewScrubRedraw(b *testing.B) {
	m, w, h := makeHeavySessionFixture(55, 1806)
	gRow := m.sessionViewTopRow + m.sessionViewLayout.GraphTopRow
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		col := 1 + (i % w)
		m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: col, mouseRow: gRow})
		_ = m.renderFrame(w, h, true)
	}
}

func BenchmarkSessionViewArrowDown_55Subs1806Jobs(b *testing.B) {
	m, w, h := makeHeavySessionFixture(55, 1806)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%40 < 20 {
			m.handleKey(tuiKeyEvent{kind: keyDown})
		} else {
			m.handleKey(tuiKeyEvent{kind: keyUp})
		}
		_ = m.renderFrame(w, h, true)
	}
}

func BenchmarkJobViewScrubRedraw(b *testing.B) {
	m, w, h := makeHeavyJobFixture(30)
	gRow := m.jobViewTopRow + m.jobViewLayout.GraphTopRow
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		col := 1 + (i % w)
		m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: col, mouseRow: gRow})
		_ = m.renderFrame(w, h, true)
	}
}

func BenchmarkJobViewArrowDown(b *testing.B) {
	m, w, h := makeHeavyJobFixture(30)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%20 < 10 {
			m.handleKey(tuiKeyEvent{kind: keyDown})
		} else {
			m.handleKey(tuiKeyEvent{kind: keyUp})
		}
		_ = m.renderFrame(w, h, true)
	}
}

func BenchmarkUsageTrendHoverRedraw(b *testing.B) {
	m, w, h := makeUsageTrendFixture()
	bounds, _, ok := m.layout.chartBounds()
	if !ok {
		b.Fatal("missing chart bounds")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		col := bounds.plotStartCol + (i % bounds.plotWidth)
		m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: col, mouseRow: bounds.topRow})
		_ = m.renderFrame(w, h, true)
	}
}
