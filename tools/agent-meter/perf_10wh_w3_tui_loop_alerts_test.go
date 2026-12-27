package meter

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------- helpers

func buildPerfAlertHistoryFixture(tb testing.TB, now int64, rotatedFiles, linesPerFile int) (string, int) {
	tb.Helper()
	dir := tb.TempDir()
	histPath := filepath.Join(dir, "history.jsonl")

	writeLines := func(path string, baseTS int64, fileIdx int, gz bool) int {
		var buf bytes.Buffer
		buf.Grow(linesPerFile * 180)
		alerts := 0
		for i := 0; i < linesPerFile; i++ {
			ts := baseTS + int64(i)
			if i%500 == 0 {
				alerts++
				fmt.Fprintf(&buf, `{"time":%d,"since":%d,"event":"alert","kind":"stalled-lease","subject":"L%d-%d","detail":"stalled worker %d","agent":"worker-%d","lease":"L%d-%d"}`+"\n",
					ts, ts-60, fileIdx, i, i, i%8, fileIdx, i)
			} else if i%500 == 250 {
				alerts++
				fmt.Fprintf(&buf, `{"time":%d,"since":%d,"event":"alert-cleared","kind":"stalled-lease","subject":"L%d-%d","detail":"recovered %d","agent":"worker-%d","lease":"L%d-%d"}`+"\n",
					ts, ts-60, fileIdx, i-250, i, i%8, fileIdx, i-250)
			} else {
				fmt.Fprintf(&buf, `{"time":%d,"event":"lease-end","id":"L%d-%d","agent":"claude-%d","project":"repo-%d","label":"go test -race ./...","cores":4,"mem":4294967296,"wall":12.5}`+"\n",
					ts, fileIdx, i, i%8, i%16)
			}
		}
		if gz {
			var gbuf bytes.Buffer
			gw := gzip.NewWriter(&gbuf)
			if _, err := gw.Write(buf.Bytes()); err != nil {
				tb.Fatalf("gzip write: %v", err)
			}
			if err := gw.Close(); err != nil {
				tb.Fatalf("gzip close: %v", err)
			}
			if err := os.WriteFile(path, gbuf.Bytes(), 0o600); err != nil {
				tb.Fatalf("write %s: %v", path, err)
			}
		} else {
			if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
				tb.Fatalf("write %s: %v", path, err)
			}
		}
		return alerts
	}

	totalAlerts := 0
	for n := rotatedFiles; n >= 1; n-- {
		ext := ""
		gz := false
		if n == rotatedFiles && rotatedFiles >= 2 {
			ext = ".gz"
			gz = true
		}
		p := fmt.Sprintf("%s.%d%s", histPath, n, ext)
		totalAlerts += writeLines(p, now-int64((n+1)*linesPerFile)-1000, n, gz)
	}
	totalAlerts += writeLines(histPath, now-int64(linesPerFile)-500, 0, false)
	return histPath, totalAlerts
}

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

func buildPerfRollups(now int64, numHosts, days, numModels int) []UsageRollup {
	points, _ := makeContiguousDays(days, now)
	rollups := make([]UsageRollup, numHosts)
	modelNames := make([]string, numModels)
	for i := 0; i < numModels; i++ {
		modelNames[i] = fmt.Sprintf("provider-%d/model-v%03d-preview", i%5, i)
	}
	for h := 0; h < numHosts; h++ {
		rows := make([]UsageRollupRow, 0, days*numModels)
		for d := 0; d < days; d++ {
			day := points[d].Date
			for m := 0; m < numModels; m++ {
				rows = append(rows, UsageRollupRow{
					Day:     day,
					Kind:    "claude",
					Model:   modelNames[m],
					Repo:    fmt.Sprintf("repo-%d", (m+d)%12),
					Input:   int64(1000 + m*17 + d*3),
					Output:  int64(250 + m*5),
					Turns:   int64(1 + m%4),
					Cost:    0.01 * float64(1+m%20),
					HasCost: true,
				})
			}
		}
		rollups[h] = UsageRollup{
			Version:     usageRollupVersion,
			GeneratedAt: now,
			Host:        fmt.Sprintf("host-%d", h),
			Daily:       rows,
		}
	}
	return rollups
}

// ---------------------------------------------------------------- Benchmarks

func Benchmark10WHW3_AlertHistoryAppend1Line(b *testing.B) {
	now := time.Now().Unix()
	// 2 rotated files + 1 active file * 30,000 lines (~16MB total).
	histPath, _ := buildPerfAlertHistoryFixture(b, now, 2, 30000)

	savedHist := HistoryFile
	b.Cleanup(func() {
		HistoryFile = savedHist
		alertHistoryCache.mu.Lock()
		alertHistoryCache.loaded = false
		alertHistoryCache.mu.Unlock()
	})
	HistoryFile = histPath
	alertHistoryCache.mu.Lock()
	alertHistoryCache.loaded = false
	alertHistoryCache.mu.Unlock()

	cutoff := float64(now - 200000)
	// Warm the cache before timing 1-line incremental appends.
	warm := loadLocalAlertHistoryCached(cutoff, "host-alpha")
	if len(warm) == 0 {
		b.Fatal("expected non-empty alert history during warm-up")
	}

	f, err := os.OpenFile(histPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		b.Fatalf("open active history for append: %v", err)
	}
	defer f.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		line := fmt.Sprintf(`{"time":%d,"event":"lease-end","id":"LB%d","agent":"claude","project":"repo","label":"tick","cores":2,"mem":1073741824}`+"\n", now+int64(i), i)
		if _, err := f.WriteString(line); err != nil {
			b.Fatalf("append line: %v", err)
		}
		got := loadLocalAlertHistoryCached(cutoff, "host-alpha")
		if len(got) < len(warm) {
			b.Fatalf("unexpected shrink: got %d < %d", len(got), len(warm))
		}
	}
}

func Benchmark10WHW3_InputBurstScrub500(b *testing.B) {
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.tab = tuiTabUsage
	m.renderFrame(140, 36, false)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.trendDayIdx = 0
		m.trendPinned = true
		ch := make(chan tuiKeyEvent, 512)
		for k := 0; k < 500; k++ {
			ch <- tuiKeyEvent{kind: keyChar, ch: ']'}
		}
		close(ch)
		var pending *tuiKeyEvent
		var deferredDirty bool
		draws := 0
		for {
			var first tuiKeyEvent
			if pending != nil {
				first = *pending
				pending = nil
			} else {
				var ok bool
				first, ok = <-ch
				if !ok {
					break
				}
			}
			shouldDraw, _, _, _, nextPending := tuiDispatchKeyBatch(m, first, ch, &deferredDirty)
			pending = nextPending
			if shouldDraw {
				_ = m.renderFrame(140, 36, false)
				draws++
			}
		}
		if draws == 0 {
			b.Fatal("expected at least 1 draw")
		}
	}
}

func Benchmark10WHW3_InputBurstMouse1000(b *testing.B) {
	m, w, h := makeHeavySessionFixture(4, 6)
	m.renderFrame(w, h, false)
	gRow := m.sessionViewTopRow + m.sessionViewLayout.GraphTopRow
	plotStart := 2
	plotW := max(10, m.sessionViewLayout.GraphWidth-2)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ch := make(chan tuiKeyEvent, 1024)
		for k := 0; k < 1000; k++ {
			ch <- tuiKeyEvent{
				kind:     keyMouse,
				mouseBtn: 35,
				mouseCol: plotStart + ((k + i) % plotW),
				mouseRow: gRow,
			}
		}
		close(ch)
		var pending *tuiKeyEvent
		var deferredDirty bool
		draws := 0
		for {
			var first tuiKeyEvent
			if pending != nil {
				first = *pending
				pending = nil
			} else {
				var ok bool
				first, ok = <-ch
				if !ok {
					break
				}
			}
			shouldDraw, _, _, _, nextPending := tuiDispatchKeyBatch(m, first, ch, &deferredDirty)
			pending = nextPending
			if shouldDraw {
				_ = m.renderFrame(w, h, false)
				draws++
			}
		}
		if draws == 0 {
			b.Fatal("expected at least 1 draw")
		}
	}
}

func Benchmark10WHW3_TuiRender5kLeases(b *testing.B) {
	now := time.Now().Unix()
	m := buildPerf5kFleetModel(now, 5000, 200, 500)
	m.tab = tuiTabLeases
	// Warm layout once.
	_ = m.renderFrame(150, 40, false)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		frame := m.renderFrame(150, 40, false)
		if len(frame) == 0 {
			b.Fatal("empty frame")
		}
	}
}

func Benchmark10WHW3_TuiRender5kOverviewFleet(b *testing.B) {
	now := time.Now().Unix()
	m := buildPerf5kFleetModel(now, 5000, 200, 500)
	m.tab = tuiTabOverview
	_ = m.renderFrame(150, 40, false)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		frame := m.renderFrame(150, 40, false)
		if len(frame) == 0 {
			b.Fatal("empty frame")
		}
	}
}

func Benchmark10WHW3_BuildDailySeriesFromRollups500Models(b *testing.B) {
	now := time.Now().Unix()
	rollups := buildPerfRollups(now, 3, 30, 500)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sum := BuildDailySeriesFromRollups(rollups, "all", 30, now)
		if sum.Window30dTokens == 0 || sum.TopModel == "" {
			b.Fatalf("unexpected empty summary: %+v", sum)
		}
	}
}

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

func Test10WHW3_PrivacyToggle0120WithCachedFleetStatus(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	m := buildPerf5kFleetModel(now, 20, 4, 4)
	m.snap.host = "secret-mac.internal"
	m.snap.fleet.Hosts[0].Host = "secret-mac.internal"
	m.snap.fleet.Hosts[1].Host = "secret-linux.internal"
	m.snap.fleet.Leases[0]["host"] = "secret-linux.internal"
	m.snap.fleet.Leases[0]["label"] = "top-secret-build"
	m.snap.fleet.Leases[0]["id"] = "L9988"
	m.snap.status["leases"].([]any)[0].(map[string]any)["label"] = "local-secret-job"
	m.snap.status["leases"].([]any)[0].(map[string]any)["id"] = "L7766"
	m.bumpSnapGen()

	// Level 0: real hostnames, labels, and lease IDs visible.
	m.tab = tuiTabLeases
	f0 := stripANSI(m.renderFrame(150, 40, false))
	if !strings.Contains(f0, "local-secret-job") || !strings.Contains(f0, "L7766") {
		t.Fatalf("privacy=0 should show local-secret-job and L7766:\n%s", f0)
	}

	// Toggle 0 -> 1: names redacted, lease IDs still visible (privacy=1 redacts names, privacy=2 also redacts lease IDs).
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'p'})
	assertEq(t, m.privacy, 1)
	f1 := stripANSI(m.renderFrame(150, 40, false))
	if strings.Contains(f1, "local-secret-job") || strings.Contains(f1, "top-secret-build") || strings.Contains(f1, "secret-linux") {
		t.Fatalf("privacy=1 leaked sensitive names:\n%s", f1)
	}
	if !strings.Contains(f1, "L7766") {
		t.Fatalf("privacy=1 should preserve lease ID L7766:\n%s", f1)
	}

	// Toggle 1 -> 2: MUST invalidate cached fleetMergeStatusItems even though snapGen didn't change!
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'p'})
	assertEq(t, m.privacy, 2)
	f2 := stripANSI(m.renderFrame(150, 40, false))
	if strings.Contains(f2, "L7766") || strings.Contains(f2, "L9988") {
		t.Fatalf("privacy=2 leaked lease IDs (stale fleetMergeStatusItems cache?):\n%s", f2)
	}
	if !strings.Contains(f2, "PRIV:all") {
		t.Fatalf("privacy=2 missing PRIV:all badge:\n%s", f2)
	}

	// Also check Overview tab at privacy=2.
	m.tab = tuiTabOverview
	ov2 := stripANSI(m.renderFrame(150, 40, false))
	if strings.Contains(ov2, "L7766") || strings.Contains(ov2, "local-secret-job") {
		t.Fatalf("overview privacy=2 leaked lease ID or label:\n%s", ov2)
	}

	// Toggle 2 -> 0: real data restored cleanly.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'p'})
	assertEq(t, m.privacy, 0)
	m.tab = tuiTabLeases
	f0Again := stripANSI(m.renderFrame(150, 40, false))
	if !strings.Contains(f0Again, "local-secret-job") || !strings.Contains(f0Again, "L7766") {
		t.Fatalf("privacy=0 after cycle should restore local-secret-job and L7766:\n%s", f0Again)
	}
}

func Test10WHW3_ModelSliceDeterministicOrderAcrossSizes(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	for _, numModels := range []int{1, 8, 9, 16, 17, 500} {
		t.Run(fmt.Sprintf("models=%d", numModels), func(t *testing.T) {
			rollups := buildPerfRollups(now, 2, 7, numModels)
			// Add a deliberate tie between two models on the last day to verify deterministic tie-breaking.
			lastDay := time.Unix(now, 0).Local().Format("2006-01-02")
			rollups[0].Daily = append(rollups[0].Daily,
				UsageRollupRow{Day: lastDay, Kind: "claude", Model: "z-tie-model", Repo: "r1", Input: 999999999, Cost: 50.0, HasCost: true, Turns: 10},
				UsageRollupRow{Day: lastDay, Kind: "claude", Model: "a-tie-model", Repo: "r1", Input: 999999999, Cost: 50.0, HasCost: true, Turns: 10},
			)
			s1 := BuildDailySeriesFromRollups(rollups, "all", 7, now)
			s2 := BuildDailySeriesFromRollups(rollups, "all", 7, now)
			assertEq(t, s1.TopModel, "a-tie-model")
			assertEq(t, s1.Today.TopModel, "a-tie-model")
			assertEq(t, s1.Today.TopModelTokens, int64(999999999))
			assertEq(t, s1.Window30dTokens, s2.Window30dTokens)
			assertEq(t, len(s1.Daily), len(s2.Daily))
			for i := range s1.Daily {
				assertEq(t, s1.Daily[i].TopModel, s2.Daily[i].TopModel)
				assertEq(t, s1.Daily[i].TopModelTokens, s2.Daily[i].TopModelTokens)
				assertEq(t, s1.Daily[i].TopModelCost, s2.Daily[i].TopModelCost)
			}
		})
	}
}

func Test10WHW3_MixedBatchableAndActionQuitKeys(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()

	// Apply events one-by-one (reference) vs via tuiDispatchKeyBatch (batched) and assert identical final state.
	seq := []tuiKeyEvent{
		{kind: keyChar, ch: ']'},
		{kind: keyChar, ch: ']'},
		{kind: keyChar, ch: ']'},
		{kind: keyChar, ch: '['},
		{kind: keyTab},
		{kind: keyTab},
		{kind: keyBacktab},
		{kind: keyChar, ch: 'l'},
		{kind: keyChar, ch: 'h'},
		{kind: keyChar, ch: 'p'}, // non-batchable action: toggle privacy
		{kind: keyRight},
		{kind: keyLeft},
		{kind: keyChar, ch: 'q'}, // quit: must stop cleanly
		{kind: keyChar, ch: 'p'}, // after quit: must NOT execute
	}

	// Reference: one-by-one.
	ref := sampleTuiModel(now)
	ref.tab = tuiTabUsage
	ref.renderFrame(140, 36, false)
	for _, ev := range seq {
		ref.handleKeyDirty(ev)
		if ref.quit {
			break
		}
	}

	// Batched via tuiDispatchKeyBatch.
	batched := sampleTuiModel(now)
	batched.tab = tuiTabUsage
	batched.renderFrame(140, 36, false)
	ch := make(chan tuiKeyEvent, len(seq))
	for _, ev := range seq {
		ch <- ev
	}
	close(ch)
	var pending *tuiKeyEvent
	var deferredDirty bool
	for !batched.quit {
		var first tuiKeyEvent
		if pending != nil {
			first = *pending
			pending = nil
		} else {
			var ok bool
			first, ok = <-ch
			if !ok {
				break
			}
		}
		_, _, _, _, nextPending := tuiDispatchKeyBatch(batched, first, ch, &deferredDirty)
		pending = nextPending
	}

	assertEq(t, batched.quit, ref.quit)
	assertEq(t, batched.tab, ref.tab)
	assertEq(t, batched.privacy, ref.privacy)
	assertEq(t, batched.trendDayIdx, ref.trendDayIdx)
	assertEq(t, batched.trendPinned, ref.trendPinned)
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

func Test10WHW3_BatchableNavAndMaxDrain4096(t *testing.T) {
	t.Parallel()
	// Verify all newly added scrub & tab nav keys are batchable, while action/quit keys are not.
	batchable := []tuiKeyEvent{
		{kind: keyChar, ch: '['},
		{kind: keyChar, ch: ']'},
		{kind: keyChar, ch: ','},
		{kind: keyChar, ch: '.'},
		{kind: keyLeft},
		{kind: keyRight},
		{kind: keyChar, ch: 'h'},
		{kind: keyChar, ch: 'l'},
		{kind: keyTab},
		{kind: keyBacktab},
	}
	for _, ev := range batchable {
		if !tuiIsBatchableNav(ev) {
			t.Fatalf("expected %+v to be batchable", ev)
		}
	}
	nonBatchable := []tuiKeyEvent{
		{kind: keyChar, ch: 'q'},
		{kind: keyChar, ch: 'p'},
		{kind: keyChar, ch: 'r'},
		{kind: keyEnter},
		{kind: keyEsc},
		{kind: keyCtrlC},
	}
	for _, ev := range nonBatchable {
		if tuiIsBatchableNav(ev) {
			t.Fatalf("expected %+v NOT to be batchable", ev)
		}
	}

	// Verify 1500 queued ']' keys + trailing 'q' drain in a single batch and stop cleanly at 'q'.
	ch := make(chan tuiKeyEvent, 1600)
	for i := 0; i < 1499; i++ {
		ch <- tuiKeyEvent{kind: keyChar, ch: ']'}
	}
	ch <- tuiKeyEvent{kind: keyChar, ch: 'q'}
	batch, pending := tuiCoalesceKeyBatch(tuiKeyEvent{kind: keyChar, ch: ']'}, ch)
	assertEq(t, len(batch), 1500)
	if pending == nil || pending.kind != keyChar || pending.ch != 'q' {
		t.Fatalf("expected pending 'q', got %+v", pending)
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
