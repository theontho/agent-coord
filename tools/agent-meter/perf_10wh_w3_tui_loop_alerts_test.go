package meter

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------- helpers

func buildPerf5kFleetModel(now int64, numRecent, numLocalLeases, numFleetLeases int) *tuiModel {
	m := sampleTuiModel(now)
	m.fleetEnabled = true
	m.snap.host = "host-alpha"
	m.fleetPeers = []string{"host-alpha", "host-beta", "host-gamma"}
	m.snap.loadedStatus = true
	m.snap.loadedJobs = true
	m.snap.loadedFleet = true
	m.snap.loadedLive = true
	m.snap.jobsSince = m.sinceLabel()
	m.snap.jobsFleet = true

	localLeases := make([]any, numLocalLeases)
	for i := 0; i < numLocalLeases; i++ {
		localLeases[i] = map[string]any{
			"id":       fmt.Sprintf("L%04d", i),
			"agent":    fmt.Sprintf("worker-%d", i%12),
			"project":  fmt.Sprintf("repo-%d", i%16),
			"label":    fmt.Sprintf("build-job-%d", i),
			"cores":    float64(2 + i%6),
			"mem":      float64(2 << 30),
			"mem_used": float64(1 << 30),
			"granted":  float64(now - int64(i%3600)),
		}
	}
	localQueue := make([]any, 50)
	for i := 0; i < len(localQueue); i++ {
		localQueue[i] = map[string]any{
			"id":      fmt.Sprintf("Q%04d", i),
			"agent":   fmt.Sprintf("agent-%d", i%8),
			"project": fmt.Sprintf("repo-%d", i%10),
			"label":   fmt.Sprintf("queued-job-%d", i),
			"cores":   float64(4),
			"mem":     float64(4 << 30),
			"reason":  "waiting for cores",
		}
	}
	localLocks := map[string]any{}
	for i := 0; i < 20; i++ {
		localLocks[fmt.Sprintf("lock-%02d", i)] = map[string]any{
			"agent":  fmt.Sprintf("worker-%d", i%6),
			"reason": "exclusive resource",
		}
	}
	m.snap.status = map[string]any{
		"capacity": map[string]any{"cores": float64(16), "mem": float64(64 << 30)},
		"free":     map[string]any{"cores": float64(4), "mem": float64(24 << 30)},
		"leases":   localLeases,
		"queue":    localQueue,
		"locks":    localLocks,
	}

	fleetLeases := make([]map[string]any, numFleetLeases)
	for i := 0; i < numFleetLeases; i++ {
		host := "host-beta"
		if i%2 == 1 {
			host = "host-gamma"
		}
		fleetLeases[i] = map[string]any{
			"id":       fmt.Sprintf("FL%04d", i),
			"host":     host,
			"agent":    fmt.Sprintf("remote-%d", i%10),
			"project":  fmt.Sprintf("proj-%d", i%12),
			"label":    fmt.Sprintf("fleet-job-%d", i),
			"cores":    float64(4),
			"mem":      float64(4 << 30),
			"mem_used": float64(2 << 30),
			"granted":  float64(now - int64(i%1800)),
		}
	}
	fleetQueue := make([]map[string]any, 50)
	for i := 0; i < len(fleetQueue); i++ {
		fleetQueue[i] = map[string]any{
			"id":      fmt.Sprintf("FQ%04d", i),
			"host":    "host-beta",
			"agent":   fmt.Sprintf("remote-%d", i%8),
			"project": fmt.Sprintf("proj-%d", i%10),
			"label":   fmt.Sprintf("fleet-wait-%d", i),
			"cores":   float64(8),
			"mem":     float64(8 << 30),
		}
	}
	fleetLocks := make([]map[string]any, 20)
	for i := 0; i < len(fleetLocks); i++ {
		fleetLocks[i] = map[string]any{
			"name":   fmt.Sprintf("flock-%02d", i),
			"host":   "host-beta",
			"agent":  fmt.Sprintf("remote-%d", i%4),
			"reason": "gpu exclusive",
		}
	}
	fleetLive := make([]FleetLiveSession, 100)
	for i := 0; i < len(fleetLive); i++ {
		fleetLive[i] = FleetLiveSession{
			Host: "host-beta",
			LiveAgentSession: LiveAgentSession{
				Kind:  "claude",
				State: "working",
				Repo:  fmt.Sprintf("repo-%d", i%10),
				Model: "claude-opus-4-6",
				Usage: TokenUsage{Input: 10000, Output: 2000},
			},
		}
	}
	recent := make([]TuiJobSummary, numRecent)
	for i := 0; i < numRecent; i++ {
		host := "host-alpha"
		switch i % 3 {
		case 1:
			host = "host-beta"
		case 2:
			host = "host-gamma"
		}
		recent[i] = TuiJobSummary{
			ID:           fmt.Sprintf("J%05d", i),
			Host:         host,
			State:        "DONE",
			Agent:        fmt.Sprintf("worker-%d", i%16),
			Repo:         fmt.Sprintf("repo-%d", i%20),
			Label:        fmt.Sprintf("test-suite-%d", i),
			ResCores:     4,
			CoresAvg:     2.5,
			CoresMax:     3.8,
			ResMemBytes:  4 << 30,
			MemPeakBytes: 2 << 30,
			WallSec:      45.2,
			EndTS:        now - int64(i*10),
		}
	}
	m.snap.recentJobs = recent
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "host-alpha", Local: true, Online: true, CapacityCores: 16, FreeCores: 4, CapacityMem: 64 << 30, FreeMem: 24 << 30},
			{Host: "host-beta", Online: true, CapacityCores: 32, FreeCores: 12, CapacityMem: 128 << 30, FreeMem: 64 << 30},
			{Host: "host-gamma", Online: true, CapacityCores: 16, FreeCores: 8, CapacityMem: 64 << 30, FreeMem: 32 << 30},
		},
		Leases:     fleetLeases,
		Queue:      fleetQueue,
		Locks:      fleetLocks,
		Live:       fleetLive,
		RecentJobs: recent,
	}
	m.bumpSnapGen()
	return m
}

// ---------------------------------------------------------------- Benchmarks

// ---------------------------------------------------------------- Equivalence & Bad-Condition Tests

func Test10WHW3_AlertHistoryCacheBadConditions(t *testing.T) {
	now := time.Now().Unix()
	dir := t.TempDir()
	histPath := filepath.Join(dir, "history.jsonl")

	savedHist := HistoryFile
	t.Cleanup(func() {
		HistoryFile = savedHist
		alertHistoryCache.mu.Lock()
		alertHistoryCache.loaded = false
		alertHistoryCache.mu.Unlock()
	})
	HistoryFile = histPath
	resetCache := func() {
		alertHistoryCache.mu.Lock()
		alertHistoryCache.loaded = false
		alertHistoryCache.mu.Unlock()
	}
	resetCache()

	cutoff := float64(now - 3600)
	mkAlert := func(ts int64, subj, detail string) string {
		return fmt.Sprintf(`{"time":%d,"since":%d,"event":"alert","kind":"stalled-lease","subject":%q,"detail":%q}`+"\n", ts, ts-60, subj, detail)
	}
	mkNoise := func(ts int64, id string) string {
		return fmt.Sprintf(`{"time":%d,"event":"lease-end","id":%q,"agent":"claude","cores":2}`+"\n", ts, id)
	}

	// 1. Rotated archive (.1) + active file + corrupt JSON lines.
	rot1 := histPath + ".1"
	rotContent := mkAlert(now-2000, "L1", "rotated-alert") + "{corrupt json\n" + mkNoise(now-1990, "N1")
	if err := os.WriteFile(rot1, []byte(rotContent), 0o600); err != nil {
		t.Fatalf("write rot1: %v", err)
	}
	active1 := mkAlert(now-1000, "L2", "active-alert-1") + "not-json-at-all\n"
	if err := os.WriteFile(histPath, []byte(active1), 0o600); err != nil {
		t.Fatalf("write active1: %v", err)
	}
	got := loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 2)
	assertEq(t, got[0].Detail, "rotated-alert")
	assertEq(t, got[1].Detail, "active-alert-1")
	assertEq(t, got[0].Host, "local-box")

	// 2. Incremental 1-line append (noise line, then alert line) — no drops, no duplicates.
	f, err := os.OpenFile(histPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	if _, err := f.WriteString(mkNoise(now-900, "N2")); err != nil {
		t.Fatalf("append noise: %v", err)
	}
	if _, err := f.WriteString(mkAlert(now-800, "L3", "appended-alert")); err != nil {
		t.Fatalf("append alert: %v", err)
	}
	_ = f.Close()

	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 3)
	assertEq(t, got[2].Detail, "appended-alert")

	// 3. Partial trailing line (writer mid-flush without '\n'), then completed on next tick.
	partialFull := mkAlert(now-700, "L4", "partial-then-complete")
	splitAt := len(partialFull) / 2
	f, err = os.OpenFile(histPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open partial1: %v", err)
	}
	if _, err := f.WriteString(partialFull[:splitAt]); err != nil {
		t.Fatalf("write partial1: %v", err)
	}
	_ = f.Close()

	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 3) // partial JSON ignored cleanly

	f, err = os.OpenFile(histPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open partial2: %v", err)
	}
	if _, err := f.WriteString(partialFull[splitAt:]); err != nil {
		t.Fatalf("write partial2: %v", err)
	}
	_ = f.Close()

	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 4)
	assertEq(t, got[3].Detail, "partial-then-complete")

	// 4. Overwrite with EXACT SAME SIZE (and even forced identical mtime) but changed head64.
	fiBefore, err := os.Stat(histPath)
	if err != nil {
		t.Fatalf("stat before overwrite: %v", err)
	}
	origBytes, err := os.ReadFile(histPath)
	if err != nil {
		t.Fatalf("read before overwrite: %v", err)
	}
	// Replace the first alert's subject/detail with same-length strings inside the first 64 bytes
	// (change timestamp digits in the first 64 bytes AND detail text with identical byte length).
	replaced := strings.Replace(string(origBytes), fmt.Sprintf(`"time":%d`, now-1000), fmt.Sprintf(`"time":%d`, now-1001), 1)
	replaced = strings.Replace(replaced, "active-alert-1", "active-alert-X", 1)
	if len(replaced) != len(origBytes) {
		t.Fatalf("same-size overwrite setup error: %d != %d", len(replaced), len(origBytes))
	}
	if err := os.WriteFile(histPath, []byte(replaced), 0o600); err != nil {
		t.Fatalf("overwrite same size: %v", err)
	}
	// Force exact same mtime to prove head64 check catches it even within FS mtime granularity.
	_ = os.Chtimes(histPath, fiBefore.ModTime(), fiBefore.ModTime())

	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 4)
	assertEq(t, got[1].Detail, "active-alert-X")

	// 5. Truncation (active file shrinks to 1 alert).
	truncContent := mkAlert(now-500, "L9", "after-truncate")
	if err := os.WriteFile(histPath, []byte(truncContent), 0o600); err != nil {
		t.Fatalf("write truncated: %v", err)
	}
	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 2)
	assertEq(t, got[0].Detail, "rotated-alert")
	assertEq(t, got[1].Detail, "after-truncate")

	// 6. Rotation: active moves to .1, old .1 moves to .2, new active written (even if larger than previous active!).
	rot2 := histPath + ".2"
	if err := os.Rename(rot1, rot2); err != nil {
		t.Fatalf("rename rot1->rot2: %v", err)
	}
	if err := os.Rename(histPath, rot1); err != nil {
		t.Fatalf("rename active->rot1: %v", err)
	}
	newActive := mkAlert(now-100, "L10", "post-rotation-1") + mkAlert(now-50, "L11", "post-rotation-2")
	if err := os.WriteFile(histPath, []byte(newActive), 0o600); err != nil {
		t.Fatalf("write post-rotation active: %v", err)
	}
	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 4)
	assertEq(t, got[0].Detail, "rotated-alert")
	assertEq(t, got[1].Detail, "after-truncate")
	assertEq(t, got[2].Detail, "post-rotation-1")
	assertEq(t, got[3].Detail, "post-rotation-2")

	// 7. Cutoff widening after narrower cutoff (must not lose older cached events).
	narrow := loadLocalAlertHistoryCached(float64(now-200), "local-box")
	assertEq(t, len(narrow), 2)
	wide := loadLocalAlertHistoryCached(float64(now-3000), "local-box")
	assertEq(t, len(wide), 4)

	// 8. Same-prefix rotation: active file rotates to .1 and is replaced by a larger
	// file sharing the exact same first 64+ bytes. os.SameFile must reject both
	// fast paths and reread from offset 0 without duplicating or skipping alerts.
	sharedPrefix := mkNoise(now-400, "shared-prefix-1234567890-abcdefghijklmnopqrstuvwxyz-0123456789")
	if len(sharedPrefix) < 64 {
		t.Fatalf("sharedPrefix too short: %d", len(sharedPrefix))
	}
	preRot := sharedPrefix + "\n" + mkAlert(now-350, "L12", "pre-same-prefix-rot")
	if err := os.WriteFile(histPath, []byte(preRot), 0o600); err != nil {
		t.Fatalf("write preRot: %v", err)
	}
	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 3) // rot2("rotated-alert"), rot1("after-truncate"), active("pre-same-prefix-rot")

	// Rotate active -> .1 (moving .1->.2, .2->.3) and create a larger active file with identical head64.
	rot3 := histPath + ".3"
	if err := os.Rename(rot2, rot3); err != nil {
		t.Fatalf("rename rot2->rot3: %v", err)
	}
	if err := os.Rename(rot1, rot2); err != nil {
		t.Fatalf("rename rot1->rot2: %v", err)
	}
	if err := os.Rename(histPath, rot1); err != nil {
		t.Fatalf("rename active->rot1: %v", err)
	}
	postRotSamePrefix := sharedPrefix + "\n\n" +
		mkAlert(now-30, "L13", "new-file-alert-early") +
		mkAlert(now-20, "L14", "new-file-alert-late")
	if len(postRotSamePrefix) <= len(preRot) {
		t.Fatalf("expected larger replacement file: %d <= %d", len(postRotSamePrefix), len(preRot))
	}
	if err := os.WriteFile(histPath, []byte(postRotSamePrefix), 0o600); err != nil {
		t.Fatalf("write postRotSamePrefix: %v", err)
	}
	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 5)
	countPreRot := 0
	for _, it := range got {
		if it.Detail == "pre-same-prefix-rot" {
			countPreRot++
		}
	}
	assertEq(t, countPreRot, 1)
	assertEq(t, got[3].Detail, "new-file-alert-early")
	assertEq(t, got[4].Detail, "new-file-alert-late")

	// 9. Truncate active file to 0 bytes -> active alerts disappear cleanly while archives remain.
	if err := os.WriteFile(histPath, nil, 0o600); err != nil {
		t.Fatalf("truncate to zero: %v", err)
	}
	got = loadLocalAlertHistoryCached(cutoff, "local-box")
	assertEq(t, len(got), 3)
}

func Test10WHW3_FramePacerIdle0msAndContinuousBurst60FPS(t *testing.T) {
	t.Parallel()
	p := newTuiFramePacer(16 * time.Millisecond)
	defer p.Stop()

	t0 := time.Now()
	// 1. First event when idle renders immediately (0ms latency).
	drawNow, needReset := p.RequestDraw(t0, false)
	assertEq(t, drawNow, true)
	assertEq(t, needReset, false)
	if p.Channel() != nil {
		t.Fatal("expected nil channel after immediate draw")
	}

	// 2. Back-to-back burst within 16ms coalesces and arms timer once.
	for ms := 1; ms <= 15; ms++ {
		d, nr := p.RequestDraw(t0.Add(time.Duration(ms)*time.Millisecond), ms == 5)
		assertEq(t, d, false)
		assertEq(t, nr, false)
		if p.Channel() == nil {
			t.Fatalf("expected armed timer channel during burst at +%dms", ms)
		}
	}
	assertEq(t, p.pendingReset, true)

	// 3. Timer fires -> draws final state with preserved resetFlusher=true.
	shouldDraw, needReset := p.OnTimer(t0.Add(16 * time.Millisecond))
	assertEq(t, shouldDraw, true)
	assertEq(t, needReset, true)
	assertEq(t, p.pendingDraw, false)
	assertEq(t, p.pendingReset, false)
	if p.Channel() != nil {
		t.Fatal("expected nil channel after OnTimer flush")
	}

	// 4. After idle (>=16ms), next single resize/hover draws immediately again (0ms latency).
	drawNow, needReset = p.RequestDraw(t0.Add(40*time.Millisecond), true)
	assertEq(t, drawNow, true)
	assertEq(t, needReset, true)

	// 5. Non-paceable MarkDrawn preempts a pending paced resize and clears timer cleanly.
	d, _ := p.RequestDraw(t0.Add(42*time.Millisecond), true)
	assertEq(t, d, false)
	assertEq(t, p.pendingReset, true)
	p.MarkDrawn(t0.Add(43 * time.Millisecond))
	assertEq(t, p.pendingDraw, false)
	assertEq(t, p.pendingReset, false)
	if p.Channel() != nil {
		t.Fatal("expected nil channel after MarkDrawn preemption")
	}
}

func Test10WHW3_LeasesVirtualRowAtDetailAndWidths(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	m := buildPerf5kFleetModel(now, 100, 3, 2)
	m.tab = tuiTabLeases
	m.detailOpen[tuiTabLeases] = true

	// Test cursor on HELD lease (0..4), WAIT queue item (5..104), and DONE recent job (105..204) across compact/medium/wide widths.
	for _, cursorIdx := range []int{0, 6, 110} {
		m.cursor[tuiTabLeases] = cursorIdx
		m.autoReveal = true
		for _, w := range []int{70, 96, 150} {
			frame := stripANSI(m.renderFrame(w, 60, false))
			if len(frame) == 0 {
				t.Fatalf("empty frame at cursor=%d width=%d", cursorIdx, w)
			}
			if cursorIdx < 105 && !strings.Contains(frame, "Lease Details") {
				t.Fatalf("expected Lease Details for cursor=%d width=%d:\n%s", cursorIdx, w, frame)
			}
			if cursorIdx >= 105 && !strings.Contains(frame, "Job Details") {
				t.Fatalf("expected Job Details for cursor=%d width=%d:\n%s", cursorIdx, w, frame)
			}
		}
	}
}

func Test10WHW3_TabSwitchBoundaryBeforePageDown(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()

	// Consecutive tab switches coalesce, while any tab-switch <-> paging transition breaks the batch.
	chTabBurst := make(chan tuiKeyEvent, 4)
	chTabBurst <- tuiKeyEvent{kind: keyTab}
	chTabBurst <- tuiKeyEvent{kind: keyPgDn}
	batch, pending := tuiCoalesceKeyBatch(tuiKeyEvent{kind: keyTab}, chTabBurst)
	assertEq(t, len(batch), 2)
	if pending == nil || pending.kind != keyPgDn {
		t.Fatalf("expected pending PageDown after consecutive tabs, got %+v", pending)
	}

	cases := []struct {
		name     string
		startTab tuiTab
		switchEv tuiKeyEvent
	}{
		{name: "Tab", startTab: tuiTabSessions, switchEv: tuiKeyEvent{kind: keyTab}},
		{name: "Right", startTab: tuiTabSessions, switchEv: tuiKeyEvent{kind: keyRight}},
		{name: "l", startTab: tuiTabSessions, switchEv: tuiKeyEvent{kind: keyChar, ch: 'l'}},
		{name: "Backtab", startTab: tuiTabInbox, switchEv: tuiKeyEvent{kind: keyBacktab}},
		{name: "Left", startTab: tuiTabInbox, switchEv: tuiKeyEvent{kind: keyLeft}},
		{name: "h", startTab: tuiTabInbox, switchEv: tuiKeyEvent{kind: keyChar, ch: 'h'}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := buildPerf5kFleetModel(now, 80, 2, 2)
			m.tab = tc.startTab
			m.renderFrame(100, 20, false)

			ch := make(chan tuiKeyEvent, 4)
			ch <- tc.switchEv
			ch <- tuiKeyEvent{kind: keyPgDn}
			close(ch)

			first := <-ch
			var deferredDirty bool
			shouldDraw, paceable, _, _, _, nextPending := tuiDispatchKeyBatchPaced(m, first, ch, &deferredDirty)
			assertEq(t, shouldDraw, true)
			assertEq(t, paceable, false)
			assertEq(t, m.tab, tuiTabLeases)
			if nextPending == nil || nextPending.kind != keyPgDn {
				t.Fatalf("expected PageDown to remain pending across tab switch, got %+v", nextPending)
			}

			// cmdTUI draws immediately after non-paceable tab switch, rebuilding destination viewport bounds.
			m.renderFrame(100, 20, false)
			if m.layout.viewTotalLines <= m.layout.viewBodyH || m.layout.viewBodyH <= 0 {
				t.Fatalf("expected overflowing Leases destination layout, got total=%d bodyH=%d",
					m.layout.viewTotalLines, m.layout.viewBodyH)
			}

			shouldDraw, paceable, _, _, _, nextPending = tuiDispatchKeyBatchPaced(m, *nextPending, ch, &deferredDirty)
			assertEq(t, shouldDraw, true)
			assertEq(t, paceable, false)
			if nextPending != nil {
				t.Fatalf("expected no pending event after PageDown, got %+v", nextPending)
			}
			if m.viewScroll[tuiTabLeases] <= 0 {
				t.Fatalf("expected PageDown to scroll destination viewport, got viewScroll=%d", m.viewScroll[tuiTabLeases])
			}
			assertEq(t, m.cursor[tuiTabLeases], 0)
		})
	}
}
