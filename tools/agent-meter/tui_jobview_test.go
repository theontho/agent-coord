package meter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadRecentJobsForTUI_CoordBedsideMergeSortAndLimit(t *testing.T) {
	origJobs := readJobsFn
	origHist := readHistoryFn
	defer func() {
		readJobsFn = origJobs
		readHistoryFn = origHist
	}()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	t1 := now - 3600 // L10: overlaps with bedside
	t2 := now - 1800 // L11: coord-only OOM
	t3 := now - 900  // L12: coord-only FAIL
	t4 := now - 300  // L13: bedside-only DONE (newest)

	readJobsFn = func(since float64, _ string) []map[string]any {
		return []map[string]any{
			{
				"v": 1.0, "id": "L10", "t": float64(t1), "as": "wt1", "lb": "cargo test",
				"repo": "bedside", "c": 4.0, "m": float64(9 * GiB), "w": 12.0, "r": 374.0,
				"x": 0.0, "ca": 2.80, "cp": 4.02, "cu": 860.4, "cs": 186.4,
				"mu": float64(4300 * MiB),
			},
			{
				"v": 1.0, "id": "L11", "t": float64(t2), "as": "wt2", "lb": "train-xl",
				"repo": "ml", "c": 8.0, "m": float64(16 * GiB), "w": 0.0, "r": 120.0,
				"x": 137.0, "ok": 1.0, "why": "oom", "mu": float64(16 * GiB),
			},
			{
				"v": 1.0, "id": "L12", "t": float64(t3), "as": "wt3", "lb": "go test",
				"repo": "agent-coord", "c": 2.0, "m": float64(4 * GiB), "w": 5.0, "r": 45.0,
				"x": 1.0, "mu": float64(512 * MiB),
				"ps": map[string]any{"c": []any{1.5, 0.2}, "m": []any{0.3, 0.0}, "i": []any{0.7, 0.1}},
			},
		}
	}
	readHistoryFn = func(since float64, _ string) []map[string]any { return nil }

	bedDir := t.TempDir()
	bedLines := strings.Join([]string{
		`{"v":1,"lease":"L10","unit":"agent-coord-L10-42.scope","label":"cargo test","as":"wt1","repo":"/home/u/bedside","start":` +
			itoa64(t1-374) + `,"end":` + itoa64(t1) + `,"wall":374,"res_cores":4.0,"res_mem":9663676416,"cpu_user_s":860.4,"cpu_sys_s":186.4,"cores_avg":2.80,"cores_p95":4.00,"cores_max":4.02,"mem_peak":4617089843,"mem_avg":3006477107,"io_r":1048576,"io_w":2097152,"psi_cpu_s":10.8,"psi_mem_s":0.9,"psi_io_s":3.8,"vram_peak":null,"sm_avg":null,"e_cpu_wh":3.32,"e_gpu_wh":0.0,"e_wh":3.32,"cost":0.0018,"currency":"$"}`,
		`{"v":1,"lease":"L13","unit":"agent-coord-L13-99.scope","label":"gpu-bench","as":"wt4","repo":"/home/u/gpu-app","start":` +
			itoa64(t4-180) + `,"end":` + itoa64(t4) + `,"wall":180,"res_cores":4.0,"res_mem":8589934592,"cores_avg":3.10,"cores_p95":3.80,"cores_max":4.00,"mem_peak":2147483648,"mem_avg":1073741824,"io_r":0,"io_w":0,"psi_cpu_s":0.5,"psi_mem_s":0.1,"psi_io_s":0.2,"vram_peak":4294967296,"sm_avg":82.0,"gpu_active_s":160,"e_cpu_wh":1.10,"e_gpu_wh":4.50,"e_wh":5.60,"cost":0.0031,"currency":"$"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(bedDir, "2026-12.jsonl"), []byte(bedLines), 0o600); err != nil {
		t.Fatal(err)
	}

	got := LoadRecentJobsForTUI(86400, 50, bedDir, now)
	if len(got) != 4 {
		t.Fatalf("expected 4 deduplicated jobs, got %d: %+v", len(got), got)
	}
	// Newest-first order: L13, L12, L11, L10.
	wantOrder := []string{"L13", "L12", "L11", "L10"}
	for i, wantID := range wantOrder {
		if got[i].ID != wantID {
			t.Fatalf("order[%d]: got %q want %q", i, got[i].ID, wantID)
		}
	}

	// Verify L10 bedside enrichment (Unit, CoresP95, MemAvgBytes, Energy, Cost, PSI).
	l10 := got[3]
	if l10.State != "DONE" || l10.Active {
		t.Fatalf("L10 state=%q active=%v", l10.State, l10.Active)
	}
	if l10.Unit != "agent-coord-L10-42.scope" {
		t.Fatalf("L10 unit=%q", l10.Unit)
	}
	if !near(l10.CoresP95, 4.00) || l10.MemAvgBytes != 3006477107 {
		t.Fatalf("L10 p95/memAvg not enriched: p95=%.2f memAvg=%d", l10.CoresP95, l10.MemAvgBytes)
	}
	if !near(l10.EnergyCPUWh, 3.32) || !near(l10.EnergyTotalWh, 3.32) || !near(l10.CostUSD, 0.0018) || l10.Currency != "$" {
		t.Fatalf("L10 energy/cost mismatch: %+v", l10)
	}
	if !l10.HasPSI || !near(l10.PSICPUS, 10.8) || !near(l10.PSIMemS, 0.9) || !near(l10.PSIIOS, 3.8) {
		t.Fatalf("L10 PSI mismatch: %+v", l10)
	}
	if l10.StartTS != t1-374 || l10.EndTS != t1 {
		t.Fatalf("L10 timestamps: start=%d end=%d", l10.StartTS, l10.EndTS)
	}

	// Verify L13 (bedside-only GPU job).
	l13 := got[0]
	if !l13.HasGPU || !near(l13.GPUSMAvg, 82.0) || l13.VRAMPeakBytes != 4*GiB || !near(l13.EnergyGPUWh, 4.50) {
		t.Fatalf("L13 GPU fields mismatch: %+v", l13)
	}

	// Verify L11 (OOM) and L12 (FAIL + coord PSI).
	if got[2].State != "OOM" {
		t.Fatalf("L11 state=%q want OOM", got[2].State)
	}
	if got[1].State != "FAIL" || !got[1].HasPSI || !near(got[1].PSICPUS, 1.5) {
		t.Fatalf("L12 state/PSI mismatch: %+v", got[1])
	}

	// Verify limit capping.
	capped := LoadRecentJobsForTUI(86400, 2, bedDir, now)
	if len(capped) != 2 || capped[0].ID != "L13" || capped[1].ID != "L12" {
		t.Fatalf("limit cap failed: %+v", capped)
	}

	// Missing bedside directory is ignored silently.
	noBedside := LoadRecentJobsForTUI(86400, 10, filepath.Join(t.TempDir(), "does-not-exist"), now)
	if len(noBedside) != 3 {
		t.Fatalf("missing bedside dir should still return 3 coord jobs, got %d", len(noBedside))
	}
}

func TestJobViewSummaryFromActiveLease(t *testing.T) {
	t.Parallel()
	now := int64(1765710000)
	lease := map[string]any{
		"id":             "L205",
		"scope":          "agent-coord-L205-777.scope",
		"label":          "go test -race",
		"agent":          "claude-1",
		"repo":           "/Users/mac/src/agent-coord",
		"cores":          4.0,
		"mem":            float64(8 * GiB),
		"asked":          float64(now - 144),
		"granted":        float64(now - 134),
		"measured_cores": 2.65,
		"cores_peak":     3.90,
		"mem_used":       float64(2 * GiB),
		"mem_peak":       float64(3 * GiB),
		"io_read_bytes":  float64(50 * MiB),
		"io_write_bytes": float64(12 * MiB),
		"energy_wh":      1.42,
		"watts_avg":      38.1,
		"cost_usd":       0.0008,
		"currency":       "$",
		"gpu_pct_avg":    44.0,
		"peak_vram_mib":  2048.0,
		"psi_cpu_avg":    5.0,
		"psi_mem_avg":    1.0,
		"psi_io_avg":     2.0,
	}

	got := JobSummaryFromActiveLease(lease, now)
	if !got.Active || got.State != "HELD" {
		t.Fatalf("active lease state/flag mismatch: %+v", got)
	}
	if got.ID != "L205" || got.Unit != "agent-coord-L205-777.scope" || got.Repo != "agent-coord" {
		t.Fatalf("identity mismatch: %+v", got)
	}
	if got.StartTS != now-134 || got.EndTS != now || !near(got.WallSec, 134) || !near(got.WaitSec, 10) {
		t.Fatalf("timing mismatch: start=%d end=%d wall=%.1f wait=%.1f", got.StartTS, got.EndTS, got.WallSec, got.WaitSec)
	}
	if !got.HasGPU || !near(got.GPUSMAvg, 44.0) || got.VRAMPeakBytes != 2*GiB {
		t.Fatalf("GPU mismatch: %+v", got)
	}
	if !got.HasPSI || !near(got.PSICPUS, 6.7) || !near(got.PSIMemS, 1.34) {
		t.Fatalf("PSI conversion mismatch: %+v", got)
	}
}

func TestJobViewFetchTimeSeries(t *testing.T) {
	origQuery := jobViewHistoryQueryFn
	defer func() { jobViewHistoryQueryFn = origQuery }()

	var gotStart, gotEnd int64
	var gotStep uint32
	var gotMetrics []string

	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		gotStart, gotEnd, gotStep = start, end, step
		gotMetrics = append([]string(nil), metrics...)
		return &BedsideHistory{
			Start: start,
			Step:  step,
			NB:    4,
			Tier:  "1s",
			Series: []BedsideHistorySeries{
				{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 25.0},
					{Valid: true, Avg: 50.0},
					{Valid: true, Avg: 33.5},
					{Valid: false},
				}},
				{Name: "mem.used", Scale: 1, Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 2048},
					{Valid: true, Avg: 4096},
					{Valid: true, Avg: 3072},
					{Valid: true, Avg: 1024},
				}},
				{Name: "p.wall", Scale: 10, Buckets: []BedsideHistoryBucket{
					{Valid: false}, {Valid: false}, {Valid: false}, {Valid: false},
				}},
				{Name: "p.pkg", Scale: 10, Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 22.0},
					{Valid: true, Avg: 56.3},
					{Valid: true, Avg: 41.0},
					{Valid: true, Avg: 18.5},
				}},
				{Name: "g0.u", Scale: 10, Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 0},
					{Valid: true, Avg: 0},
					{Valid: true, Avg: 0},
					{Valid: true, Avg: 0},
				}},
			},
		}, nil
	}

	job := TuiJobSummary{ID: "L10", StartTS: 1000, EndTS: 2000, WallSec: 1000}
	ser := FetchJobTimeSeries(context.Background(), job, 100, 12.0, 64*GiB)

	if !ser.Loaded || ser.Err != "" {
		t.Fatalf("unexpected series status: loaded=%v err=%q", ser.Loaded, ser.Err)
	}
	if gotStart != 1000 || gotEnd != 2001 || gotStep != 5 {
		t.Fatalf("query args mismatch: start=%d end=%d step=%d", gotStart, gotEnd, gotStep)
	}
	wantMetrics := "cpu,mem.used,p.wall,p.pkg,p.cpu,g0.u,g0.pw,g0.mem"
	if strings.Join(gotMetrics, ",") != wantMetrics {
		t.Fatalf("metrics mismatch: got %q want %q", strings.Join(gotMetrics, ","), wantMetrics)
	}
	// 50% of 12 host cores == 6.0 cores.
	if ser.CPUIsPct || len(ser.CPUCores) != 4 || !near(ser.CPUMax, 6.0) || !near(ser.CPUCores[0], 3.0) {
		t.Fatalf("CPU conversion mismatch: %+v", ser)
	}
	// 4096 MiB == 4 GiB.
	if len(ser.MemBytes) != 4 || !near(ser.MemMaxBytes, float64(4*GiB)) {
		t.Fatalf("Mem conversion mismatch: %+v", ser)
	}
	// p.wall was all invalid -> fell back to p.pkg.
	if ser.PowerMetric != "p.pkg" || !near(ser.PowerMaxW, 56.3) {
		t.Fatalf("Power fallback mismatch: metric=%q max=%.1f", ser.PowerMetric, ser.PowerMaxW)
	}
	// g0.u was all zero -> GPUPct must remain nil.
	if len(ser.GPUPct) != 0 {
		t.Fatalf("expected nil GPUPct when all 0, got %+v", ser.GPUPct)
	}

	// When hostCores <= 0, CPU remains in %.
	serPct := FetchJobTimeSeries(context.Background(), job, 100, 0, 0)
	if !serPct.CPUIsPct || !near(serPct.CPUMax, 50.0) {
		t.Fatalf("CPU pct mode mismatch: isPct=%v max=%.1f", serPct.CPUIsPct, serPct.CPUMax)
	}

	// Error handling when daemon is unavailable.
	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return nil, errors.New("connect: no such file or directory")
	}
	serErr := FetchJobTimeSeries(context.Background(), job, 80, 12.0, 64*GiB)
	if !serErr.Loaded || !strings.Contains(serErr.Err, "no such file") {
		t.Fatalf("expected loaded error series, got %+v", serErr)
	}

	// Power priority (p.wall wins over p.pkg) and active GPU extraction (g0.u > 0).
	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return &BedsideHistory{
			Start: start, Step: step, NB: 2, Tier: "1s",
			Series: []BedsideHistorySeries{
				{Name: "p.wall", Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 88.5}, {Valid: true, Avg: 92.0}}},
				{Name: "p.pkg", Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 40.0}, {Valid: true, Avg: 45.0}}},
				{Name: "g0.u", Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 0}, {Valid: true, Avg: 75.0}}},
			},
		}, nil
	}
	serWallGPU := FetchJobTimeSeries(context.Background(), job, 80, 12.0, 64*GiB)
	if serWallGPU.PowerMetric != "p.wall" || !near(serWallGPU.PowerMaxW, 92.0) {
		t.Fatalf("expected p.wall priority, got metric=%q max=%.1f", serWallGPU.PowerMetric, serWallGPU.PowerMaxW)
	}
	if len(serWallGPU.GPUPct) != 2 || !near(serWallGPU.GPUMaxPct, 75.0) {
		t.Fatalf("expected GPUPct populated when g0.u > 0, got %+v", serWallGPU.GPUPct)
	}

	// Fallback to g0.pw when wall/pkg/cpu power metrics are absent.
	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return &BedsideHistory{
			Start: start, Step: step, NB: 2, Tier: "1s",
			Series: []BedsideHistorySeries{
				{Name: "g0.pw", Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 140.0}, {Valid: true, Avg: 210.5}}},
			},
		}, nil
	}
	serGPUPwr := FetchJobTimeSeries(context.Background(), job, 80, 12.0, 64*GiB)
	if serGPUPwr.PowerMetric != "g0.pw" || !near(serGPUPwr.PowerMaxW, 210.5) {
		t.Fatalf("expected g0.pw fallback, got metric=%q max=%.1f", serGPUPwr.PowerMetric, serGPUPwr.PowerMaxW)
	}
}

func sampleJobForViewTest(active bool) TuiJobSummary {
	end := time.Date(2026, 12, 14, 14, 22, 8, 0, time.Local).Unix()
	wall := 374.0 // 6m14s
	state := "DONE"
	if active {
		wall = 134.0 // 2m14s
		state = "HELD"
	}
	return TuiJobSummary{
		ID:            "L42",
		Unit:          "agent-coord-L42-9001.scope",
		Label:         "cargo test --workspace",
		Agent:         "wt-graph",
		Repo:          "agent-coord",
		State:         state,
		Active:        active,
		StartTS:       end - int64(wall),
		EndTS:         end,
		WallSec:       wall,
		WaitSec:       12,
		ResCores:      4.0,
		ResMemBytes:   9 * GiB,
		CoresAvg:      2.80,
		CoresP95:      4.00,
		CoresMax:      4.02,
		CPUUserS:      860.4,
		CPUSysS:       186.4,
		MemAvgBytes:   28 * GiB / 10,
		MemPeakBytes:  43 * GiB / 10,
		IOReadBytes:   0,
		IOWriteBytes:  0,
		EnergyCPUWh:   3.32,
		EnergyGPUWh:   0.00,
		EnergyTotalWh: 3.32,
		WattsAvg:      31.9,
		CostUSD:       0.0018,
		Currency:      "$",
		PSICPUS:       10.8,
		PSIMemS:       0.9,
		PSIIOS:        3.8,
		HasPSI:        true,
	}
}

func sampleSeriesForViewTest() *TuiJobSeries {
	return &TuiJobSeries{
		JobID:       "L42",
		Loaded:      true,
		Tier:        "1s",
		StepSec:     2,
		CPUCores:    []float64{0.8, 2.2, 3.6, 4.02, 3.8, 2.9, 1.5, 0.4},
		CPUMax:      4.02,
		MemBytes:    []float64{1e9, 2e9, 3.1e9, 4.3 * float64(GiB), 4.0 * float64(GiB), 3.2e9, 2.5e9, 1.8e9},
		MemMaxBytes: 4.3 * float64(GiB),
		PowerW:      []float64{18.2, 34.5, 51.0, 56.3, 49.8, 37.2, 24.0, 15.1},
		PowerMaxW:   56.3,
		PowerMetric: "p.wall",
	}
}

func containsBraille(s string) bool {
	for _, r := range s {
		if r >= 0x2800 && r <= 0x28FF {
			return true
		}
	}
	return false
}

func TestJobViewRenderFullScreen_AllStatesAndSizes(t *testing.T) {
	t.Parallel()
	sizes := [][2]int{{42, 20}, {80, 24}, {120, 36}, {200, 60}}

	// 1. Populated 3-graph view across mobile -> wide, color & plain.
	job := sampleJobForViewTest(false)
	ser := sampleSeriesForViewTest()
	for _, sz := range sizes {
		w, h := sz[0], sz[1]
		for _, color := range []bool{false, true} {
			pal := makeTuiPalette(color)
			lines := RenderFullScreenJobView(job, ser, "lin-omarchy", w, h, pal)
			if len(lines) != h {
				t.Fatalf("%dx%d color=%v: got %d lines, want %d", w, h, color, len(lines), h)
			}
			for i, ln := range lines {
				if vw := tuiVisibleWidth(ln); vw != w {
					t.Fatalf("%dx%d color=%v line %d: visible width %d != %d (%q)", w, h, color, i, vw, w, stripANSI(ln))
				}
			}
			joined := stripANSI(strings.Join(lines, "\n"))
			if !containsBraille(joined) {
				t.Fatalf("%dx%d color=%v: expected Braille graph glyphs", w, h, color)
			}
			for _, want := range []string{"cpu cores", "memory", "power W", "6m14s", "energy cpu 3.32Wh"} {
				if !strings.Contains(joined, want) {
					t.Fatalf("%dx%d color=%v: missing %q in:\n%s", w, h, color, want, joined)
				}
			}
			if color {
				rawJoined := strings.Join(lines, "\n")
				if !strings.Contains(rawJoined, "\x1b[38;2;246;196;83m") {
					t.Fatalf("%dx%d: expected warm amber #f6c453 on energy line", w, h)
				}
			}
		}
	}

	// Verify exact bedside wording on 120x36.
	wide := stripANSI(strings.Join(RenderFullScreenJobView(job, ser, "lin-omarchy", 120, 36, makeTuiPalette(false)), "\n"))
	for _, want := range []string{
		"lin-omarchy · jobs · cargo test --workspace",
		"ended 14:22:08 · 6m14s",
		"L42 · agent-coord-L42-9001.scope · agent wt-graph · repo agent-coord",
		"wall 6m14s · reserved 4.0 cores 9.0G",
		"max 4.02 · reserved 4.0 · top 5",
		"peak 4.3G · top 5.0G",
		"max 56.3W · 3.32Wh · top 100",
		"cores avg 2.80 · p95 4.00 · max 4.02 · cpu user 860.4s · sys 186.4s",
		"mem avg 2.8G · peak 4.3G · io read 0B · written 0B",
		"energy cpu 3.32Wh · gpu 0.00Wh · total 3.32Wh · power cost $0.0018",
		"pressure stalls cpu 10.8s · mem 0.9s · io 3.8s",
	} {
		if !strings.Contains(wide, want) {
			t.Fatalf("missing exact bedside text %q in:\n%s", want, wide)
		}
	}

	// 2. Loading state: never show fake empty graphs.
	for _, loadingSer := range []*TuiJobSeries{nil, {JobID: "L42", Loaded: false}} {
		lines := RenderFullScreenJobView(job, loadingSer, "lin-omarchy", 90, 26, makeTuiPalette(true))
		if len(lines) != 26 {
			t.Fatalf("loading lines=%d want 26", len(lines))
		}
		plain := stripANSI(strings.Join(lines, "\n"))
		if !strings.Contains(plain, "Loading time-series telemetry from bedside...") {
			t.Fatalf("missing loading text:\n%s", plain)
		}
		if containsBraille(plain) {
			t.Fatalf("loading state must not render fake Braille graphs")
		}
	}

	// 3. Bedside unavailable fallback panel (error vs empty buckets).
	for _, tc := range []struct {
		ser  *TuiJobSeries
		want string
	}{
		{&TuiJobSeries{JobID: "L42", Loaded: true, Err: "socket not found"}, "bedside error: socket not found"},
		{&TuiJobSeries{JobID: "L42", Loaded: true}, "no bedside time-series buckets in window"},
	} {
		lines := RenderFullScreenJobView(job, tc.ser, "lin-omarchy", 90, 26, makeTuiPalette(false))
		if len(lines) != 26 {
			t.Fatalf("fallback lines=%d want 26", len(lines))
		}
		for i, ln := range lines {
			if tuiVisibleWidth(ln) != 90 {
				t.Fatalf("fallback line %d width %d != 90", i, tuiVisibleWidth(ln))
			}
		}
		plain := stripANSI(strings.Join(lines, "\n"))
		if !strings.Contains(plain, tc.want) {
			t.Fatalf("missing expected note %q:\n%s", tc.want, plain)
		}
		if !strings.Contains(plain, "CPU") || !strings.Contains(plain, "MEM") {
			t.Fatalf("missing summary meters in fallback:\n%s", plain)
		}
	}

	// 4. GPU graph fallback when Power is absent and GPU is active + GPU footer line.
	gpuJob := sampleJobForViewTest(false)
	gpuJob.HasGPU = true
	gpuJob.GPUSMAvg = 78
	gpuJob.VRAMPeakBytes = 6 * GiB
	gpuSer := &TuiJobSeries{
		JobID:       "L42",
		Loaded:      true,
		CPUCores:    []float64{2.0, 3.0},
		CPUMax:      3.0,
		MemBytes:    []float64{2e9, 3e9},
		MemMaxBytes: 3e9,
		GPUPct:      []float64{60, 88},
		GPUMaxPct:   88,
	}
	gpuOut := stripANSI(strings.Join(RenderFullScreenJobView(gpuJob, gpuSer, "lin-omarchy", 120, 32, makeTuiPalette(false)), "\n"))
	if !strings.Contains(gpuOut, "gpu %") || !strings.Contains(gpuOut, "gpu sm 78% · vram 6.0G") {
		t.Fatalf("expected GPU graph & footer:\n%s", gpuOut)
	}

	// 5. Active lease live-window header ("running · 2m14s").
	liveJob := sampleJobForViewTest(true)
	liveOut := stripANSI(strings.Join(RenderFullScreenJobView(liveJob, ser, "lin-omarchy", 100, 28, makeTuiPalette(false)), "\n"))
	if !strings.Contains(liveOut, "running · 2m14s") {
		t.Fatalf("expected live header 'running · 2m14s':\n%s", liveOut)
	}
}

func TestJobViewPluggableBrailleHook(t *testing.T) {
	origBraille := jobBrailleRenderFn
	origRule := jobSectionRuleFn
	defer func() {
		jobBrailleRenderFn = origBraille
		jobSectionRuleFn = origRule
	}()

	brailleCalls := 0
	ruleCalls := 0
	jobBrailleRenderFn = func(values []float64, maxVal float64, width, height int, grad []jobViewGradStop, pal tuiPalette) []string {
		brailleCalls++
		out := make([]string, height)
		for i := range out {
			out[i] = strings.Repeat("⣿", width)
		}
		return out
	}
	jobSectionRuleFn = func(left, right string, width int, pal tuiPalette) string {
		ruleCalls++
		return jobViewSectionRule(left, right, width, pal)
	}

	lines := RenderFullScreenJobView(sampleJobForViewTest(false), sampleSeriesForViewTest(), "host", 80, 26, makeTuiPalette(false))
	if len(lines) != 26 || brailleCalls != 3 || ruleCalls != 3 {
		t.Fatalf("expected 3 hook calls each (got braille=%d rule=%d, lines=%d)", brailleCalls, ruleCalls, len(lines))
	}
}
