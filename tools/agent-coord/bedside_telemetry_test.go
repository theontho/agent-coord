package main

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeBedsideSource struct {
	mu      sync.Mutex
	snap    BedsideLiveSnapshot
	hasSnap bool
	procs   []BedsideProc
	procErr error
	queries int
}

func (f *fakeBedsideSource) LiveSnapshot() (BedsideLiveSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, f.hasSnap
}

func (f *fakeBedsideSource) QueryProcs(_ context.Context, _ []int) ([]BedsideProc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries++
	return append([]BedsideProc(nil), f.procs...), f.procErr
}

func (f *fakeBedsideSource) QueryHistory(_ context.Context, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
	return nil, nil
}

func (f *fakeBedsideSource) Close() error { return nil }

func TestBedsideEnergyAndPerPIDGPUAttribution(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wall := 1_800_000_000.0
	mono := 1000.0

	cpuSec := 0.0
	cgStats := map[string]int64{
		"usage_usec":  0,
		"user_usec":   0,
		"system_usec": 0,
		"memory_peak": 2 * GiB,
		"rbytes":      100 * MiB,
		"wbytes":      50 * MiB,
		"cpu_some":    200_000, // 0.2s
		"cpu_full":    0,
		"memory_some": 100_000, // 0.1s
		"memory_full": 0,
		"io_some":     400_000, // 0.4s
		"io_full":     50_000,
	}

	gpuPct := 80.0
	vram := int64(4 * GiB)
	bs := &fakeBedsideSource{
		hasSnap: true,
		snap: BedsideLiveSnapshot{
			SampleTS:    time.Unix(int64(wall), 0),
			Connected:   true,
			CPUPct:      50.0, // 50% of 8 cores = 4 busy cores
			HasCPU:      true,
			Cores:       8,
			PkgW:        80.0, // 80W CPU package
			HasPkgW:     true,
			GPUW:        200.0, // 200W GPU
			HasGPUW:     true,
			WallW:       340.0,
			HasWallW:    true,
			PricePerKWh: 0.30,
			HasPrice:    true,
			Currency:    "$",
		},
		procs: []BedsideProc{
			{PID: 5001, GPUPct: &gpuPct, GPUMemBytes: &vram},
		},
	}

	jt := true
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:          func() float64 { return wall },
		Mono:         func() float64 { return mono },
		Capacity:     func() (float64, int64) { return 8, 32 * GiB },
		Measure:      func() Sample { return Sample{Busy: 4, Available: 24 * GiB} },
		Footprint:    func(int) int64 { return 1 * GiB },
		CPUSeconds:   func(int) (float64, bool) { return cpuSec, true },
		TreePIDs:     func(pid int) []int { return []int{pid} },
		ScopeMemory:  func(int) (int64, *int64, bool) { return 0, nil, false },
		GPUSample:    func() (float64, bool) { return 0, false },
		GPUStats:     func() (float64, int64, bool) { return 0, 0, false },
		LeaseCgroups: func(int, bool) map[string]bool { return map[string]bool{"/user.slice/agent-coord-L1-5001.scope": true} },
		CgroupStats:  func(string) map[string]int64 { return cgStats },
		DiskFree:     func(string) int64 { return 100 * GiB },
		JobTelemetry: &jt,
		Bedside:      bs,
	})
	t.Cleanup(func() {
		c.signalWG.Wait()
		c.Flush()
	})
	c.alive = func(int) bool { return true }
	c.processStart = func(int) string { return "start-5001" }

	r := c.Handle(map[string]any{
		"op": "acquire", "agent": "wt1", "pid": 5001.0,
		"cores": 4.0, "mem": float64(4 * GiB), "label": "train", "locks": []any{"gpu"},
	})
	id := str(r["id"])
	if id == "" || r["state"] != "granted" {
		t.Fatalf("acquire failed: %+v", r)
	}

	// Tick 1: establishes energy baseline and queries bedside p <pids> for GPU/VRAM.
	c.Tick()
	if bs.queries != 1 {
		t.Fatalf("expected 1 bedside proc query, got %d", bs.queries)
	}

	// Advance 10 s: job uses 20 CPU-seconds (= 2 cores of 4 busy host cores => 50% of 80W = 40W CPU)
	// + 100% of 200W GPU (sole GPU job with 80% SM) => total 240W over 10s = 2400 J = 0.6667 Wh.
	wall += 10
	mono += 10
	cpuSec = 20.0
	cgStats["usage_usec"] = 20_000_000
	cgStats["user_usec"] = 18_000_000
	cgStats["system_usec"] = 2_000_000
	bs.mu.Lock()
	bs.snap.SampleTS = time.Unix(int64(wall), 0)
	bs.mu.Unlock()
	c.Tick()

	// Check live status exposes watts, energy_wh, cost_usd, peak_vram_mib, gpu_pct, IO, PSI, and bedside.
	st := c.Handle(map[string]any{"op": "status"})
	if st["bedside"] == nil {
		t.Fatalf("expected bedside summary in status: %+v", st)
	}
	leases := st["leases"].([]map[string]any)
	if len(leases) != 1 {
		t.Fatalf("leases: %+v", leases)
	}
	lm := leases[0]
	wantWh := 240.0 * 10.0 / 3600.0
	wantCost := (wantWh / 1000.0) * 0.30
	if math.Abs(fv(lm["watts"])-240.0) > 0.2 {
		t.Fatalf("status watts=%v want ~240", lm["watts"])
	}
	if math.Abs(fv(lm["energy_wh"])-wantWh) > 0.002 {
		t.Fatalf("status energy_wh=%v want ~%.4f", lm["energy_wh"], wantWh)
	}
	if math.Abs(fv(lm["cost_usd"])-wantCost) > 0.0002 {
		t.Fatalf("status cost_usd=%v want ~%.5f", lm["cost_usd"], wantCost)
	}
	if math.Abs(fv(lm["peak_vram_mib"])-4096.0) > 0.5 || !near(fv(lm["gpu_pct"]), 80.0) {
		t.Fatalf("status GPU/VRAM mismatch: %+v", lm)
	}
	if int64(fv(lm["io_read_bytes"])) != 100*MiB || int64(fv(lm["io_write_bytes"])) != 50*MiB {
		t.Fatalf("status IO mismatch: %+v", lm)
	}
	if math.Abs(fv(lm["psi_cpu_avg"])-2.0) > 0.1 || math.Abs(fv(lm["psi_io_avg"])-4.0) > 0.1 {
		t.Fatalf("status PSI mismatch: %+v", lm)
	}

	// Verify status text tag formatting works cleanly.
	tag := formatLeaseTelemetryTag(lm)
	if !strings.Contains(tag, "240.0W") || !strings.Contains(tag, "gpu 80% 4.0G") || !strings.Contains(tag, "io 100M/50M") {
		t.Fatalf("status tag unexpected: %q", tag)
	}

	// Tick 3 with a STALE snapshot (>10s old) must NOT add any energy!
	wall += 15
	mono += 15
	cpuSec = 50.0
	cgStats["usage_usec"] = 50_000_000
	// Notice bs.snap.SampleTS was NOT updated -> now 15s stale!
	c.Tick()
	if math.Abs(c.tel[id].EnergyWh-wantWh) > 1e-6 {
		t.Fatalf("stale bedside snapshot must not accumulate energy: got %.6f want %.6f", c.tel[id].EnergyWh, wantWh)
	}

	// Verify savedPeaks -> restorePeaks round-trip preserves accumulated energy/VRAM/GPU across restart.
	c.mu.Lock()
	data, err := c.encodeState()
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var stObj State
	if err := json.Unmarshal(data, &stObj); err != nil {
		t.Fatal(err)
	}
	if stObj.Peaks[id] == nil || math.Abs(stObj.Peaks[id].EnergyWh-wantWh) > 0.001 || stObj.Peaks[id].PeakVRAMBytes != 4*GiB {
		t.Fatalf("savedPeaks mismatch: %+v", stObj.Peaks[id])
	}

	// Release the lease and verify both history.jsonl ("ended") and jobs/YYYY-MM.jsonl records!
	c.Handle(map[string]any{"op": "release", "id": id, "agent": "wt1", "code": 0.0})
	c.FinishJobs()

	events := readHistory(0, filepath.Join(dir, "history.jsonl"))
	var ended map[string]any
	for _, ev := range events {
		if ev["event"] == "ended" && str(ev["id"]) == id {
			ended = ev
		}
	}
	if ended == nil {
		t.Fatal("missing ended event in history.jsonl")
	}
	if math.Abs(fv(ended["energy_wh"])-wantWh) > 0.002 || math.Abs(fv(ended["watts_avg"])-240.0) > 0.2 ||
		math.Abs(fv(ended["peak_vram_mib"])-4096.0) > 0.5 || !near(fv(ended["gpu_pct_avg"]), 80.0) ||
		int64(fv(ended["io_read_bytes"])) != 100*MiB {
		t.Fatalf("ended history event missing telemetry: %+v", ended)
	}

	// Verify history formatting helpers produce crisp tags.
	hparts := formatHistoryTelemetryParts(ended)
	joined := strings.Join(hparts, ", ")
	if !strings.Contains(joined, "0.67Wh") || !strings.Contains(joined, "240.0W") || !strings.Contains(joined, "gpu 80% 4.0G vram") {
		t.Fatalf("history telemetry parts: %q", joined)
	}

	jobRecs := readJobs(0, filepath.Join(dir, "jobs"))
	if len(jobRecs) != 1 {
		t.Fatalf("expected 1 job record, got %d", len(jobRecs))
	}
	jr := jobRecs[0]
	if math.Abs(fv(jr["ew"])-wantWh) > 0.002 || math.Abs(fv(jr["wa"])-240.0) > 0.2 ||
		int64(fv(jr["gm"])) != 4*GiB || !near(fv(jr["gu"]), 80.0) ||
		int64(fv(jr["rb"])) != 100*MiB || int64(fv(jr["wb"])) != 50*MiB {
		t.Fatalf("job record telemetry mismatch: %+v", jr)
	}
}

func TestBedsideGPULockFallbackEnergySplit(t *testing.T) {
	t.Parallel()
	// When no per-PID GPU % is reported, GPU watts split evenly across leases holding the `gpu` lock.
	dir := t.TempDir()
	wall := 1_800_000_000.0
	mono := 1000.0
	bs := &fakeBedsideSource{
		hasSnap: true,
		snap: BedsideLiveSnapshot{
			SampleTS:  time.Unix(int64(wall), 0),
			Connected: true,
			CPUPct:    10.0,
			HasCPU:    true,
			Cores:     8,
			GPUW:      180.0,
			HasGPUW:   true,
		},
		// procs returns no GPU % -> fallback to gpu lock holder split
	}
	jt := true
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:          func() float64 { return wall },
		Mono:         func() float64 { return mono },
		Capacity:     func() (float64, int64) { return 8, 32 * GiB },
		Measure:      func() Sample { return Sample{Busy: 1, Available: 24 * GiB} },
		Footprint:    func(int) int64 { return 512 * MiB },
		CPUSeconds:   func(int) (float64, bool) { return 1.0, true },
		TreePIDs:     func(pid int) []int { return []int{pid} },
		ScopeMemory:  func(int) (int64, *int64, bool) { return 0, nil, false },
		GPUSample:    func() (float64, bool) { return 0, false },
		GPUStats:     func() (float64, int64, bool) { return 0, 0, false },
		LeaseCgroups: func(int, bool) map[string]bool { return map[string]bool{} },
		CgroupStats:  func(string) map[string]int64 { return nil },
		DiskFree:     func(string) int64 { return 100 * GiB },
		JobTelemetry: &jt,
		Bedside:      bs,
	})
	t.Cleanup(func() {
		c.signalWG.Wait()
		c.Flush()
	})
	c.alive = func(int) bool { return true }
	c.processStart = func(int) string { return "s1" }

	r := c.Handle(map[string]any{
		"op": "acquire", "agent": "wt1", "pid": 6001.0,
		"cores": 2.0, "mem": float64(2 * GiB), "label": "infer", "locks": []any{"gpu"},
	})
	id := str(r["id"])

	c.Tick() // baseline
	wall += 20
	mono += 20
	bs.mu.Lock()
	bs.snap.SampleTS = time.Unix(int64(wall), 0)
	bs.mu.Unlock()
	c.Tick()

	// 180W * 20s = 3600 J = 1.0 Wh!
	if math.Abs(c.tel[id].EnergyWh-1.0) > 1e-6 || math.Abs(c.tel[id].WattsNow-180.0) > 1e-6 {
		t.Fatalf("gpu lock fallback mismatch: wh=%.4f w=%.2f", c.tel[id].EnergyWh, c.tel[id].WattsNow)
	}
}
