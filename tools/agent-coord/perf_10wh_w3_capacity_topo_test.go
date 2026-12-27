package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Benchmarks (10WH Wave 3 PR #5: capacity, topology, sampling, watchers, etc.)
// ---------------------------------------------------------------------------

func Benchmark10WHW3_MemTotal(b *testing.B) {
	b.ReportAllocs()
	var sink int64
	for b.Loop() {
		sink += memTotal()
	}
	if sink == 0 {
		b.Fatal("zero memTotal")
	}
}

func Benchmark10WHW3_Capacity(b *testing.B) {
	b.ReportAllocs()
	var sink int64
	for b.Loop() {
		_, m := capacity()
		sink += m
	}
	if sink == 0 {
		b.Fatal("zero capacity")
	}
}

func Benchmark10WHW3_RefreshDelegation(b *testing.B) {
	dir := b.TempDir()
	cgDir := filepath.Join(dir, "cg")
	if err := os.MkdirAll(cgDir, 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "cgroup.controllers"), []byte("cpu cpuset io memory pids\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "cpuset.cpus.effective"), []byte("0-15\n"), 0o644); err != nil {
		b.Fatal(err)
	}

	now := 1000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly: true,
		Capacity:   func() (float64, int64) { return 16, 64 * GiB },
		Measure:    func() Sample { return Sample{Available: 64 * GiB} },
		Delegation: func() DelegationInfo { return readDelegation(cgDir) },
		Now:        func() float64 { return now },
		Mono:       func() float64 { return now },
	})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c.refreshDelegation()
	}
	if !c.delegated.HasCPUSet {
		b.Fatal("expected cpuset delegation")
	}
}

func Benchmark10WHW3_Suggestions(b *testing.B) {
	dir := b.TempDir()
	now := 1000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly: true,
		Capacity:   func() (float64, int64) { return 128, 256 * GiB },
		Measure:    func() Sample { return Sample{Available: 256 * GiB} },
		Now:        func() float64 { return now },
		Mono:       func() float64 { return now },
	})
	c.State.Leases = []*Lease{
		{ID: "L1", Agent: "a", Label: "busy", Cores: 126, Mem: 8 * GiB, PID: 1001, Granted: ptr(now - 5), Reserve: true},
	}
	c.busy = 126
	req := &Lease{ID: "L2", Agent: "b", Label: "big", Cores: 128, Mem: 8 * GiB}
	rules := []Rule{{Rule: "cores", OK: false}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got := c.suggestions(req, rules, false)
		if len(got) == 0 || !strings.Contains(got[0], "--cores 2:128") {
			b.Fatalf("unexpected suggestion: %v", got)
		}
	}
}

func makeSamplePeaksBench(n int, nested bool) (*Coordinator, map[string]float64, map[int]leaseMemory, map[int]map[int]bool) {
	c := &Coordinator{
		State:     newState(),
		memUse:    map[string]int64{},
		memPeak:   map[string]int64{},
		memStep:   map[string]memStep{},
		scopePeak: map[string]int64{},
		coresPeak: map[string]float64{},
		peakOwn:   map[string]float64{},
		oomKills:  map[string]int64{},
		seedPeak:  map[string]bool{},
	}
	cpu := make(map[string]float64, n)
	memory := make(map[int]leaseMemory, n)
	trees := make(map[int]map[int]bool, n)
	for i := range n {
		pid := 10000 + i
		id := fmt.Sprintf("L%d", i+1)
		c.State.Leases = append(c.State.Leases, &Lease{ID: id, PID: pid, Mem: 4 * GiB})
		cpu[id] = float64(i)
		memory[pid] = leaseMemory{Use: int64((n - i) * int(MiB))}
	}
	if !nested {
		for i := range n {
			pid := 10000 + i
			trees[pid] = map[int]bool{pid: true, pid + 50000: true, pid + 60000: true}
		}
	} else {
		// Groups of 10-deep nested chains (30 chains * 10 = 300 leases).
		const depth = 10
		for base := 0; base < n; base += depth {
			end := min(base+depth, n)
			for i := base; i < end; i++ {
				pid := 10000 + i
				set := make(map[int]bool, end-i)
				for j := i; j < end; j++ {
					set[10000+j] = true
				}
				trees[pid] = set
			}
		}
	}
	return c, cpu, memory, trees
}

func Benchmark10WHW3_SamplePeaks_N300_Disjoint(b *testing.B) {
	c, cpu, memory, trees := makeSamplePeaksBench(300, false)
	b.ReportAllocs()
	b.ResetTimer()
	mono := 100.0
	for b.Loop() {
		mono += 2.0
		c.samplePeaks(1000.0+mono, mono, cpu, memory, trees)
	}
}

func Benchmark10WHW3_SamplePeaks_N300_Nested(b *testing.B) {
	c, cpu, memory, trees := makeSamplePeaksBench(300, true)
	b.ReportAllocs()
	b.ResetTimer()
	mono := 100.0
	for b.Loop() {
		mono += 2.0
		c.samplePeaks(1000.0+mono, mono, cpu, memory, trees)
	}
}

func Benchmark10WHW3_Tick_SliceCPU(b *testing.B) {
	dir := b.TempDir()
	now := 1000.0
	mono := 100.0
	var sliceCalls int64
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		HistoryFile:  filepath.Join(dir, "history.jsonl"),
		Capacity:     func() (float64, int64) { return 8, 16 * GiB },
		Measure:      func() Sample { return Sample{Available: 16 * GiB} },
		Footprint:    func(int) int64 { return 0 },
		CPUSeconds:   func(int) (float64, bool) { return 0, false },
		TreePIDs:     func(pid int) []int { return []int{pid} },
		ScopeMemory:  func(int) (int64, *int64, bool) { return 0, nil, false },
		GPUSample:    func() (float64, bool) { return 0, false },
		JobTelemetry: ptr(false),
		Now:          func() float64 { return now },
		Mono:         func() float64 { return mono },
	})
	c.sliceCPU = func() map[string]float64 {
		sliceCalls++
		return map[string]float64{AgentsSlice: mono}
	}
	c.findOutside = func() []outsideAgent { return nil }
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		now += Tick
		mono += Tick
		c.Tick()
	}
	b.ReportMetric(float64(sliceCalls)/float64(b.N), "sliceCPU/tick")
}

func Benchmark10WHW3_OpAgents_N100(b *testing.B) {
	c := &Coordinator{State: newState()}
	for i := range 100 {
		c.State.Agents[fmt.Sprintf("agent-%03d", i)] = &AgentSeen{
			LastSeen: 1000.0 + float64(i),
			Cwd:      fmt.Sprintf("/work/repo-%03d", i),
			PID:      2000 + i,
			CLI:      "claude",
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r := c.opAgents(nil, "")
		if len(r["agents"].([]map[string]any)) != 100 {
			b.Fatal("wrong agent count")
		}
	}
}

func Benchmark10WHW3_PruneWatchers_N100(b *testing.B) {
	dir := b.TempDir()
	now := 1000.0
	self := os.Getpid()
	selfStart := processStart(self)
	if selfStart == "" {
		b.Skip("cannot read processStart for self")
	}
	var procCalls int64
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly: true,
		Capacity:   func() (float64, int64) { return 8, 16 * GiB },
		Measure:    func() Sample { return Sample{Available: 16 * GiB} },
		Alive:      alive,
		ProcessStart: func(pid int) string {
			procCalls++
			return processStart(pid)
		},
		Now:  func() float64 { return now },
		Mono: func() float64 { return now },
	})
	c.exitWatched = map[int]string{self: selfStart}
	for i := range 100 {
		c.State.Watchers = append(c.State.Watchers, &Watcher{
			ID:         fmt.Sprintf("W%d", i+1),
			Agent:      "a",
			Label:      "watch:ci",
			PID:        self,
			Start:      selfStart,
			OwnerPID:   self,
			OwnerStart: selfStart,
			Expires:    now + 3600,
			Expect:     3600,
		})
	}
	// Prime aliveAt once.
	c.pruneWatchers(now)
	procCalls = 0
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c.pruneWatchers(now)
	}
	b.ReportMetric(float64(procCalls)/float64(b.N), "procStart/op")
	if len(c.State.Watchers) != 100 {
		b.Fatalf("expected 100 watchers, got %d", len(c.State.Watchers))
	}
}

func Benchmark10WHW3_ParseTOML_MultilineArray(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("pr_coord_dirs = [\n")
	for i := range 500 {
		fmt.Fprintf(&sb, "  \"/srv/projects/repo-%04d/worktree-[%d]\", # comment [not a bracket]\n", i, i)
	}
	sb.WriteString("]\n")
	text := sb.String()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		m, err := parseTOML(text)
		if err != nil {
			b.Fatal(err)
		}
		if len(m["pr_coord_dirs"].([]any)) != 500 {
			b.Fatal("wrong length")
		}
	}
}

func Benchmark10WHW3_LastLeaseNumber_LargeLog(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	var buf bytes.Buffer
	for i := 1; i <= 15000; i++ {
		fmt.Fprintf(&buf, `{"time":1700000000.%d,"event":"ended","id":"L%d","agent":"worker-%d","label":"cargo test --workspace","cores":4,"mem":4294967296,"wait":0.1,"run":12.3}`+"\n", i%10, i, i%8)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if got := lastLeaseNumber(path); got != 15000 {
			b.Fatalf("got %d, want 15000", got)
		}
	}
}

func Benchmark10WHW3_TreePIDs_Darwin(b *testing.B) {
	if !darwin {
		b.Skip("darwin only")
	}
	pid := os.Getpid()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		pids := treePIDs(pid)
		if len(pids) == 0 || pids[0] != pid {
			b.Fatalf("unexpected treePIDs: %v", pids)
		}
	}
}

func shortSocketDir(tb testing.TB) string {
	tb.Helper()
	if windows {
		return tb.TempDir()
	}
	dir, err := os.MkdirTemp("/tmp", "ac-w3-*")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func Test10WHW3_ServerShutdownLatency(t *testing.T) {
	dir := shortSocketDir(t)
	sock := filepath.Join(dir, "c.sock")
	state := filepath.Join(dir, "state.json")
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveContext(ctx, sock, state, Options{
			MemoryOnly: true,
			Capacity:   func() (float64, int64) { return 8, 16 * GiB },
			Out:        &bytes.Buffer{},
		}, ready)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serveContext exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("serveContext did not become ready in 5s")
	}
	// Let the ticker goroutine enter measure(1.0).
	time.Sleep(25 * time.Millisecond)
	start := time.Now()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	t.Logf("serveContext shutdown latency: %v", elapsed)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("serveContext shutdown stalled for %v (want < 200ms)", elapsed)
	}
}

func Test10WHW3_ServerShutdownFlushesState(t *testing.T) {
	dir := shortSocketDir(t)
	sock := filepath.Join(dir, "c.sock")
	state := filepath.Join(dir, "state.json")
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveContext(ctx, sock, state, Options{
			ResizeAsync: true,
			Capacity:    func() (float64, int64) { return 8, 16 * GiB },
			Out:         &bytes.Buffer{},
		}, ready)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serveContext exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("serveContext did not become ready in 5s")
	}
	// Mutate state over IPC (lock + send) then immediately cancel during measureCtx.
	if _, err := rawCall(map[string]any{
		"op": "send", "agent": "shut-tester", "to": "all", "text": "persist-me",
	}, sock); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	start := time.Now()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("serveContext shutdown stalled for %v (want < 250ms)", elapsed)
	}
	// Verify state + sidefiles were flushed cleanly to disk before exit.
	c2 := newCoordinator(state, Options{
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
		Measure:  func() Sample { return Sample{Available: 16 * GiB} },
	})
	if len(c2.State.Messages) != 1 || c2.State.Messages[0].Text != "persist-me" {
		t.Fatalf("expected flushed message after shutdown, got %+v", c2.State.Messages)
	}
	if _, ok := c2.State.Agents["shut-tester"]; !ok {
		t.Fatalf("expected flushed agent shut-tester in state, got %+v", c2.State.Agents)
	}
}

func Test10WHW3_MeasureCtxCancelLatency(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	start := time.Now()
	_ = measureCtx(ctx, 5.0)
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("measureCtx took %v after cancel (want < 200ms)", elapsed)
	}
}

func Test10WHW3_CapacityTracksReserveMem(t *testing.T) {
	orig := ReserveMem
	defer func() { ReserveMem = orig }()
	_, mem1 := capacity()
	ReserveMem = orig + 256*MiB
	_, mem2 := capacity()
	if mem1-mem2 != 256*MiB {
		t.Fatalf("capacity did not reflect dynamic ReserveMem: mem1=%d mem2=%d diff=%d", mem1, mem2, mem1-mem2)
	}
}

func Test10WHW3_RefreshDelegationTTLCache(t *testing.T) {
	dir := t.TempDir()
	now := 1000.0
	var calls int
	controllers := []string{"cpu", "memory", "pids"}
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly: true,
		Capacity:   func() (float64, int64) { return 8, 16 * GiB },
		Measure:    func() Sample { return Sample{Available: 16 * GiB} },
		Delegation: func() DelegationInfo {
			calls++
			return DelegationInfo{Controllers: append([]string(nil), controllers...)}
		},
		Now:  func() float64 { return now },
		Mono: func() float64 { return now },
	})
	assertEq(t, calls, 1)

	// Within 5s TTL: cached.
	now += DelegationTTL - 0.1
	c.refreshDelegation()
	c.refreshDelegation()
	assertEq(t, calls, 1)

	// Past 5s TTL: refreshes.
	now += 0.2
	controllers = []string{"cpu", "cpuset", "io", "memory", "pids"}
	c.refreshDelegation()
	assertEq(t, calls, 2)
	assertEq(t, len(c.delegated.Controllers), 5)

	// Incomplete topology bypasses TTL so CPU hotplug finishes promptly.
	c.topology.incomplete = true
	c.refreshDelegation()
	assertEq(t, calls, 3)

	// Swapping c.delegation hook bypasses TTL immediately.
	c.topology.incomplete = false
	var swappedCalls int
	c.delegation = func() DelegationInfo {
		swappedCalls++
		return DelegationInfo{Controllers: []string{"memory"}}
	}
	c.refreshDelegation()
	assertEq(t, swappedCalls, 1)

	// validateExclusiveMemory on Linux reuses cached delegation.
	useGOOS(t, "linux")
	if msg := c.validateExclusiveMemory(map[string]any{
		"exclusive_memory": true, "exclusive": true, "mem": float64(GiB), "scoped": true,
	}); msg != "" {
		t.Fatalf("unexpected validation error: %s", msg)
	}
	assertEq(t, swappedCalls, 1)
}

func Test10WHW3_HostSampleDueSkipsSliceCPU(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := 1000.0
	mono := 100.0
	var calls int
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		HistoryFile:  filepath.Join(dir, "history.jsonl"),
		Capacity:     func() (float64, int64) { return 8, 16 * GiB },
		Measure:      func() Sample { return Sample{Available: 16 * GiB} },
		Footprint:    func(int) int64 { return 0 },
		CPUSeconds:   func(int) (float64, bool) { return 0, false },
		TreePIDs:     func(pid int) []int { return []int{pid} },
		ScopeMemory:  func(int) (int64, *int64, bool) { return 0, nil, false },
		GPUSample:    func() (float64, bool) { return 0, false },
		JobTelemetry: ptr(false),
		Now:          func() float64 { return now },
		Mono:         func() float64 { return mono },
	})
	c.sliceCPU = func() map[string]float64 {
		calls++
		return map[string]float64{AgentsSlice: mono}
	}
	c.findOutside = func() []outsideAgent { return nil }

	// Run 60 ticks (120 seconds): sliceCPU should run only at t=0, t=60, t=120 (3 times, not 61).
	c.Tick()
	for range 60 {
		now += Tick
		mono += Tick
		c.Tick()
	}
	assertEq(t, calls, 3)

	// memoryOnly coordinator never calls sliceCPU at all.
	var memOnlyCalls int
	c2 := newCoordinator(filepath.Join(dir, "state2.json"), Options{
		MemoryOnly:   true,
		Capacity:     func() (float64, int64) { return 8, 16 * GiB },
		Measure:      func() Sample { return Sample{Available: 16 * GiB} },
		JobTelemetry: ptr(false),
		Now:          func() float64 { return now },
		Mono:         func() float64 { return mono },
	})
	c2.sliceCPU = func() map[string]float64 {
		memOnlyCalls++
		return nil
	}
	c2.findOutside = func() []outsideAgent { return nil }
	c2.Tick()
	assertEq(t, memOnlyCalls, 0)
}

type fakeExitWatcher struct {
	watched map[int]bool
}

func (w *fakeExitWatcher) watch(pid int) error { w.watched[pid] = true; return nil }
func (w *fakeExitWatcher) unwatch(pid int)     { delete(w.watched, pid) }
func (w *fakeExitWatcher) close()              {}

func Test10WHW3_WatchersExitWatchedAndPruned(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := 1000.0
	aliveSet := map[int]string{5001: "s5001", 5002: "s5002"}
	var procCalls int
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly: true,
		Capacity:   func() (float64, int64) { return 8, 16 * GiB },
		Measure:    func() Sample { return Sample{Available: 16 * GiB} },
		Alive:      func(pid int) bool { return aliveSet[pid] != "" },
		ProcessStart: func(pid int) string {
			procCalls++
			return aliveSet[pid]
		},
		Now:  func() float64 { return now },
		Mono: func() float64 { return now },
	})
	c.watchers = true
	fw := &fakeExitWatcher{watched: map[int]bool{}}
	c.exits = fw
	c.exitWatched = map[int]string{}

	r := c.Handle(map[string]any{
		"op": "watch", "agent": "a", "label": "watch:ci",
		"pid": 5001.0, "owner_pid": 5002.0, "expect": 600.0,
	})
	if r["error"] != nil {
		t.Fatalf("watch failed: %v", r)
	}
	if !fw.watched[5001] || !fw.watched[5002] {
		t.Fatalf("expected watcher and owner PIDs to be exit-watched, got %v", fw.watched)
	}

	// Second status within LivenessReuse uses holderAlive cache (0 extra processStart calls).
	procCalls = 0
	st := c.Handle(map[string]any{"op": "status"})
	assertEq(t, len(st["watchers"].([]*Watcher)), 1)
	assertEq(t, procCalls, 0)

	// Simulate watcher process exit + exitGen bump: status immediately prunes it.
	delete(aliveSet, 5001)
	c.exitGen.Add(1)
	st = c.Handle(map[string]any{"op": "status"})
	assertEq(t, len(st["watchers"].([]*Watcher)), 0)
	if fw.watched[5001] {
		t.Fatalf("expected dead watcher PID to be unwatched, got %v", fw.watched)
	}
}

// ---------------------------------------------------------------------------
// Equivalence & Bad-Condition Tests
// ---------------------------------------------------------------------------

func Test10WHW3_SamplePeaksEquivalence(t *testing.T) {
	t.Parallel()
	// Reference O(N^3) implementation from original sampling.go.
	refOwn := func(pids map[int]bool, raw map[int]int64, trees map[int]map[int]bool) map[int]int64 {
		own := map[int]int64{}
		for pid := range pids {
			inner := []int{}
			for q := range pids {
				if q != pid && trees[pid][q] {
					inner = append(inner, q)
				}
			}
			var sub int64
			for _, q := range inner {
				top := true
				for _, r := range inner {
					if r != q && trees[r][q] {
						top = false
						break
					}
				}
				if top {
					sub += raw[q]
				}
			}
			own[pid] = max(0, raw[pid]-sub)
		}
		return own
	}

	cases := []struct {
		name   string
		leases []*Lease
		raw    map[int]int64
		trees  map[int]map[int]bool
	}{
		{
			name:   "single lease empty trees",
			leases: []*Lease{{ID: "L1", PID: 100, Mem: GiB}},
			raw:    map[int]int64{100: 500 * MiB},
			trees:  map[int]map[int]bool{},
		},
		{
			name: "disjoint trees",
			leases: []*Lease{
				{ID: "L1", PID: 10, Mem: GiB},
				{ID: "L2", PID: 20, Mem: GiB},
				{ID: "L3", PID: 30, Mem: GiB},
			},
			raw: map[int]int64{10: 100, 20: 200, 30: 300},
			trees: map[int]map[int]bool{
				10: {10: true, 11: true},
				20: {20: true, 21: true, 22: true},
				30: {30: true},
			},
		},
		{
			name: "deeply nested chain with unleased intermediates",
			leases: []*Lease{
				{ID: "L1", PID: 1, Mem: 10 * GiB},
				{ID: "L2", PID: 3, Mem: 5 * GiB},
				{ID: "L3", PID: 5, Mem: 2 * GiB},
			},
			raw: map[int]int64{1: 1000, 3: 600, 5: 250},
			trees: map[int]map[int]bool{
				1: {1: true, 2: true, 3: true, 4: true, 5: true, 6: true},
				3: {3: true, 4: true, 5: true, 6: true},
				5: {5: true, 6: true},
			},
		},
		{
			name: "branching forest plus shared PID and underflow clamp",
			leases: []*Lease{
				{ID: "L1", PID: 1, Mem: 10 * GiB},
				{ID: "L2", PID: 2, Mem: 5 * GiB},
				{ID: "L3", PID: 3, Mem: 5 * GiB},
				{ID: "L4", PID: 4, Mem: 2 * GiB},
				{ID: "L5", PID: 5, Mem: 2 * GiB},
				{ID: "L6", PID: 2, Mem: 5 * GiB}, // shares PID 2 with L2
				{ID: "L7", PID: 99, Mem: GiB},    // disjoint
			},
			raw: map[int]int64{1: 500, 2: 400, 3: 300, 4: 150, 5: 200, 99: 77},
			trees: map[int]map[int]bool{
				1:  {1: true, 2: true, 3: true, 4: true, 5: true, 50: true},
				2:  {2: true, 4: true},
				3:  {3: true, 5: true, 50: true},
				4:  {4: true},
				5:  {5: true},
				99: {99: true},
			},
		},
		{
			name: "inconsistent cached tree walk parent smaller than child",
			leases: []*Lease{
				{ID: "L1", PID: 10, Mem: 10 * GiB},
				{ID: "L2", PID: 20, Mem: 5 * GiB},
			},
			raw: map[int]int64{10: 1000, 20: 600},
			trees: map[int]map[int]bool{
				10: {10: true, 20: true},
				20: {20: true, 21: true, 22: true},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Coordinator{
				State:     newState(),
				memUse:    map[string]int64{},
				memPeak:   map[string]int64{},
				memStep:   map[string]memStep{},
				scopePeak: map[string]int64{},
				coresPeak: map[string]float64{},
				peakOwn:   map[string]float64{},
				oomKills:  map[string]int64{},
				seedPeak:  map[string]bool{},
			}
			c.State.Leases = tc.leases
			pids := map[int]bool{}
			memory := map[int]leaseMemory{}
			for _, x := range tc.leases {
				pids[x.PID] = true
				memory[x.PID] = leaseMemory{Use: tc.raw[x.PID]}
			}
			c.samplePeaks(1000, 100, map[string]float64{}, memory, tc.trees)

			wantOwn := refOwn(pids, tc.raw, tc.trees)
			// Verify per-PID sum of memUse equals wantOwn[pid].
			gotByPID := map[int]int64{}
			for _, x := range tc.leases {
				gotByPID[x.PID] += c.memUse[x.ID]
			}
			for pid, want := range wantOwn {
				if gotByPID[pid] != want {
					t.Errorf("pid %d: got memUse %d, want %d", pid, gotByPID[pid], want)
				}
			}
		})
	}
}

func Test10WHW3_SuggestionsEquivalence(t *testing.T) {
	t.Parallel()
	// Reference O(N) core-stepping loop from original explain.go.
	refSuggest := func(c *Coordinator, req *Lease) string {
		probe := *req
		for n := math.Ceil(req.Cores) - 1; n >= 1; n-- {
			probe.Cores = n
			if c.coresRule(&probe).OK {
				return fmt.Sprintf("--cores %s:%s would start with %s cores now and may grow (elastic; Linux with systemd)",
					g(n), g(req.Cores), g(n))
			}
		}
		return ""
	}

	dir := t.TempDir()
	now := 1000.0
	for _, tc := range []struct {
		name     string
		capCores float64
		leases   []*Lease
		req      *Lease
	}{
		{
			name:     "fractional cores above SmallCores",
			capCores: 8,
			leases:   []*Lease{{ID: "L1", Agent: "a", Label: "w", Cores: 4.3, Mem: GiB, Granted: ptr(now - 60)}},
			req:      &Lease{ID: "L2", Agent: "b", Label: "r", Cores: 5.5, Mem: GiB},
		},
		{
			name:     "exact integer boundary",
			capCores: 16,
			leases:   []*Lease{{ID: "L1", Agent: "a", Label: "w", Cores: 13.0, Mem: GiB, Granted: ptr(now - 60)}},
			req:      &Lease{ID: "L2", Agent: "b", Label: "r", Cores: 8.0, Mem: GiB},
		},
		{
			name:     "no cores free at all",
			capCores: 8,
			leases:   []*Lease{{ID: "L1", Agent: "a", Label: "w", Cores: 7.5, Mem: GiB, Granted: ptr(now - 60)}},
			req:      &Lease{ID: "L2", Agent: "b", Label: "r", Cores: 4.0, Mem: GiB},
		},
		{
			name:     "req.Cores <= 1 yields no suggestion",
			capCores: 8,
			leases:   []*Lease{{ID: "L1", Agent: "a", Label: "w", Cores: 8.0, Mem: GiB, Granted: ptr(now - 60)}},
			req:      &Lease{ID: "L2", Agent: "b", Label: "r", Cores: 1.0, Mem: GiB},
		},
		{
			name:     "SmallCores borrowable idle exclusive-lock lease",
			capCores: 8,
			leases: []*Lease{{
				ID: "L1", Agent: "a", Label: "gpu-job", Cores: 7, Mem: GiB,
				ExclusiveLocks: []string{"gpu"},
				ExclusiveUsage: map[string]*Usage{"gpu": {Since: now - 300, IdleSince: ptr(now - 200), Busy: ptr(false)}},
				Granted:        ptr(now - 300),
			}},
			req: &Lease{ID: "L2", Agent: "b", Label: "small-candidate", Cores: 4, Mem: SmallMem},
		},
		{
			name:     "non-borrowable because req.Mem > SmallMem",
			capCores: 8,
			leases: []*Lease{{
				ID: "L1", Agent: "a", Label: "gpu-job", Cores: 7, Mem: GiB,
				ExclusiveLocks: []string{"gpu"},
				ExclusiveUsage: map[string]*Usage{"gpu": {Since: now - 300, IdleSince: ptr(now - 200), Busy: ptr(false)}},
				Granted:        ptr(now - 300),
			}},
			req: &Lease{ID: "L2", Agent: "b", Label: "too-big-mem", Cores: 4, Mem: SmallMem + GiB},
		},
		{
			name:     "fractional req 2.5 drops into SmallCores",
			capCores: 8,
			leases:   []*Lease{{ID: "L1", Agent: "a", Label: "w", Cores: 6.0, Mem: GiB, Granted: ptr(now - 60)}},
			req:      &Lease{ID: "L2", Agent: "b", Label: "r", Cores: 2.5, Mem: SmallMem},
		},
		{
			name:     "fractional req 1.5 with 1 core free",
			capCores: 8,
			leases:   []*Lease{{ID: "L1", Agent: "a", Label: "w", Cores: 7.0, Mem: GiB, Granted: ptr(now - 60)}},
			req:      &Lease{ID: "L2", Agent: "b", Label: "r", Cores: 1.5, Mem: SmallMem},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCoordinator(filepath.Join(dir, tc.name+".json"), Options{
				MemoryOnly: true,
				Capacity:   func() (float64, int64) { return tc.capCores, 64 * GiB },
				Measure:    func() Sample { return Sample{Available: 64 * GiB} },
				Now:        func() float64 { return now },
				Mono:       func() float64 { return now },
			})
			c.State.Leases = tc.leases
			rules := []Rule{{Rule: "cores", OK: false}}
			got := c.suggestions(tc.req, rules, false)
			wantCore := refSuggest(c, tc.req)
			var gotCore string
			for _, s := range got {
				if strings.HasPrefix(s, "--cores ") {
					gotCore = s
				}
			}
			if gotCore != wantCore {
				t.Fatalf("got %q, want %q", gotCore, wantCore)
			}
		})
	}
}

func Test10WHW3_OpAgentsJSONParity(t *testing.T) {
	t.Parallel()
	c := &Coordinator{State: newState()}
	c.State.Agents["alpha"] = &AgentSeen{LastSeen: 100.5, Cwd: "/work/a", PID: 1234, CLI: "claude"}
	c.State.Agents["beta"] = &AgentSeen{LastSeen: 200.0}
	c.State.Agents["gamma"] = &AgentSeen{LastSeen: 100.5, Cwd: "/work/g"}
	c.State.Agents["zero"] = &AgentSeen{LastSeen: 0, PID: 0, CLI: ""}

	// Build expected using toMap (the original implementation).
	names := sortedKeys(c.State.Agents)
	slices.SortStableFunc(names, func(a, b string) int {
		la, lb := c.State.Agents[a].LastSeen, c.State.Agents[b].LastSeen
		if la > lb {
			return -1
		}
		if la < lb {
			return 1
		}
		return 0
	})
	wantList := []map[string]any{}
	for _, name := range names {
		entry := toMap(c.State.Agents[name])
		entry["name"] = name
		wantList = append(wantList, entry)
	}
	wantJSON, err := json.Marshal(reply{"agents": wantList})
	if err != nil {
		t.Fatal(err)
	}
	got := c.opAgents(nil, "")
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("JSON mismatch:\n got: %s\nwant: %s", gotJSON, wantJSON)
	}
}

func Test10WHW3_ParseTOMLMultilineEdgeCases(t *testing.T) {
	t.Parallel()
	good := `
# multiline array with quoted brackets, escaped quotes, single quotes, and comments
pr_coord_dirs = [
  "/path/with/[brackets]/a", # trailing [ comment
  '/literal/path/[with]/]brackets', # comment with ]
  "escaped \"[quote]\" inside",
  # pure comment line with ]]]
  "/last/item",
]
`
	m, err := parseTOML(good)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []any{
		"/path/with/[brackets]/a",
		"/literal/path/[with]/]brackets",
		`escaped "[quote]" inside`,
		"/last/item",
	}
	if !reflect.DeepEqual(m["pr_coord_dirs"], want) {
		t.Fatalf("got %#v, want %#v", m["pr_coord_dirs"], want)
	}

	// Bad cases: unterminated array, unterminated string in continuation, control char.
	for _, tc := range []struct {
		name, input, wantErr string
	}{
		{"unterminated array", "a = [\n  \"x\",\n", "unterminated array"},
		{"unterminated string on first line", "a = [\"x\n  \"y\"]\n", "unterminated string"},
		{"unterminated string on cont line", "a = [\n  \"x\n]\n", "unterminated string"},
		{"control char on cont line", "a = [\n  \"x\x01\"\n]\n", "control character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseTOML(tc.input); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func Test10WHW3_LastLeaseNumberEdgeCases(t *testing.T) {
	t.Parallel()
	t.Run("empty file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 0)
	})
	t.Run("missing file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "missing.jsonl")
		assertEq(t, lastLeaseNumber(p), 0)
	})
	t.Run("out of order ended events in tail", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		var buf bytes.Buffer
		for i := 1; i <= 2000; i++ {
			fmt.Fprintf(&buf, `{"event":"started","id":"L%d","agent":"a"}`+"\n", i)
		}
		// Earlier lease finishes last.
		buf.WriteString(`{"event":"ended","id":"L1999","agent":"a"}` + "\n")
		buf.WriteString(`{"event":"ended","id":"L12","agent":"a"}` + "\n")
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 2000)
	})
	t.Run("more than 64KiB trailing non-lease and corrupt lines", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		var buf bytes.Buffer
		buf.WriteString(`{"event":"started","id":"L4321","agent":"a"}` + "\n")
		// Write >80 KiB of trailing non-lease, comment, and corrupt lines.
		for i := range 1000 {
			fmt.Fprintf(&buf, `{"event":"watch_ended","id":"W%d","detail":"%s"}`+"\n", i, strings.Repeat("x", 60))
		}
		buf.WriteString("{corrupt json line\n")
		buf.WriteString("# not json\n")
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 4321)
	})
	t.Run("single giant trailing corrupt line over 64KiB", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		var buf bytes.Buffer
		buf.WriteString(`{"event":"started","id":"L789","agent":"a"}` + "\n")
		buf.WriteString(strings.Repeat("z", 100*1024))
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 789)
	})
	t.Run("high ID before final 64KiB with trailing older ended lease", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		var buf bytes.Buffer
		buf.WriteString(`{"event":"started","id":"L5000","agent":"a"}` + "\n")
		for i := range 1000 {
			fmt.Fprintf(&buf, `{"event":"watch_ended","id":"W%d","detail":"%s"}`+"\n", i, strings.Repeat("x", 60))
		}
		buf.WriteString(`{"event":"ended","id":"L12","agent":"a"}` + "\n")
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 5000)
	})
}

func Test10WHW3_DarwinTreePIDsParity(t *testing.T) {
	if !darwin {
		t.Skip("darwin only")
	}
	spawnTree := func(t *testing.T, nChildren int) (int, []int) {
		t.Helper()
		var script strings.Builder
		for range nChildren {
			script.WriteString("sleep 30 & echo $!; ")
		}
		script.WriteString("wait")
		cmd := exec.Command("sh", "-c", script.String())
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var childPIDs []int
		buf := make([]byte, 4096)
		var acc strings.Builder
		deadline := time.Now().Add(3 * time.Second)
		for len(childPIDs) < nChildren && time.Now().Before(deadline) {
			n, err := stdout.Read(buf)
			if n > 0 {
				acc.Write(buf[:n])
				lines := strings.Split(strings.TrimSpace(acc.String()), "\n")
				if len(lines) >= nChildren {
					childPIDs = nil
					for _, ln := range lines[:nChildren] {
						var p int
						if _, err := fmt.Sscanf(strings.TrimSpace(ln), "%d", &p); err == nil && p > 1 {
							childPIDs = append(childPIDs, p)
						}
					}
				}
			}
			if err != nil {
				break
			}
		}
		t.Cleanup(func() {
			for _, p := range childPIDs {
				if proc, err := os.FindProcess(p); err == nil {
					_ = proc.Kill()
				}
			}
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		if len(childPIDs) != nChildren {
			t.Fatalf("spawned %d children, want %d", len(childPIDs), nChildren)
		}
		want := append([]int{cmd.Process.Pid}, childPIDs...)
		slices.Sort(want)
		return cmd.Process.Pid, want
	}

	t.Run("small tree fast path (3 PIDs)", func(t *testing.T) {
		root, want := spawnTree(t, 2)
		got := treePIDs(root)
		if len(got) == 0 || got[0] != root {
			t.Fatalf("root pid must be first: %v", got)
		}
		gotSorted := slices.Clone(got)
		slices.Sort(gotSorted)
		if !slices.Equal(gotSorted, want) {
			t.Fatalf("treePIDs(%d) = %v, want %v", root, gotSorted, want)
		}
	})

	t.Run("large tree fallback (>12 PIDs)", func(t *testing.T) {
		root, want := spawnTree(t, 14)
		got := treePIDs(root)
		if len(got) == 0 || got[0] != root {
			t.Fatalf("root pid must be first: %v", got)
		}
		gotSorted := slices.Clone(got)
		slices.Sort(gotSorted)
		if !slices.Equal(gotSorted, want) {
			t.Fatalf("treePIDs(%d) = %v, want %v", root, gotSorted, want)
		}
	})
}
