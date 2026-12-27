package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// benchCoord10WH builds a realistic large-scale Coordinator for 10WH benchmarks:
// H running holders, Q queued requests, L learned labels (with run/mem/cpu samples).
func benchCoord10WH(tb testing.TB, holders, queued, learnedLabels int, unseenHolders, withDiskPool bool) *Coordinator {
	tb.Helper()
	dir := tb.TempDir()
	now := 1_700_000_000.0
	mono := 1_000_000.0
	tTrue := true
	f := &fixture{
		dir:       dir,
		state:     filepath.Join(dir, "state.json"),
		available: 512 * GiB,
		clock:     &clock{wall: &now, mono: &mono},
	}
	c := f.make(Options{
		MemoryOnly:  true,
		MeasuredMem: &tTrue,
		LearnedCPU:  &tTrue,
		Capacity:    func() (float64, int64) { return 128, 512 * GiB },
		Footprint:   func(int) int64 { return 512 * MiB },
		Alive:       func(int) bool { return true },
		ProcessStart: func(pid int) string {
			return fmt.Sprintf("start-%d", pid)
		},
	})
	c.available = ptr(int64(256 * GiB))
	c.exitWatched = map[int]string{}
	c.coalesce = true

	// Populate L learned labels (runs, mem peaks, cpu peaks).
	c.resetLearned()
	for i := 0; i < learnedLabels; i++ {
		lbl := fmt.Sprintf("learned-label-%04d", i)
		ak := anyKey(lbl)
		c.lastRun[ak] = now - float64(i%1000)
		runs := make([]float64, 10)
		mems := make([]sizeSample, 10)
		cpus := make([]sizeSample, 10)
		for j := 0; j < 10; j++ {
			runs[j] = float64(60 + (i*7+j*13)%600)
			mems[j] = sizeSample{V: float64(int64(1+(i+j)%4) * GiB), T: now - float64(j*10)}
			cpus[j] = sizeSample{V: float64(1 + (i+j)%4), T: now - float64(j*10)}
		}
		c.samples[ak] = runs
		c.peakSamples[ak] = mems
		c.coresSamples[ak] = cpus
	}

	if withDiskPool {
		poolDir := filepath.Join(dir, "pool")
		_ = os.MkdirAll(poolDir, 0o700)
		slots := make([]*DiskSlot, 0, 16)
		for i := 1; i <= 16; i++ {
			sp := filepath.Join(poolDir, fmt.Sprintf("slot%d", i))
			_ = os.MkdirAll(sp, 0o700)
			slots = append(slots, &DiskSlot{
				Name:  fmt.Sprintf("slot%d", i),
				Path:  sp,
				Size:  50 * GiB,
				State: "held",
				Lease: fmt.Sprintf("H%d", i),
				Agent: "h",
				Since: now - 300,
			})
		}
		c.State.DiskPool = &DiskPoolState{
			FS: "btrfs", Path: poolDir, Mount: poolDir, Slots: slots,
		}
		raw, _ := json.Marshal(c.State.DiskPool)
		_ = os.WriteFile(filepath.Join(poolDir, "pool.json"), raw, 0o600)
		ptrRaw, _ := json.Marshal(diskPoolPointer{Path: poolDir})
		_ = os.WriteFile(filepath.Join(dir, "disk-pool.json"), ptrRaw, 0o600)
		c.memoryOnly = false // allow reloadDiskPool to exercise disk-pool path in diskpool bench
		c.reloadDiskPool()
		c.memoryOnly = true
	}

	// Build H active holders directly for fast deterministic setup.
	c.State.Leases = make([]*Lease, 0, holders)
	for i := 0; i < holders; i++ {
		pid := 10000 + i
		id := fmt.Sprintf("L%d", i+1)
		lbl := fmt.Sprintf("learned-label-%04d", i%max(1, learnedLabels))
		expSrc := "explicit"
		exp := float64(600 + 30*i)
		if unseenHolders {
			lbl = fmt.Sprintf("unseen-holder-%04d", i)
			expSrc = "default"
			exp = DefaultExpect
		}
		g := now - 200
		x := &Lease{
			ID:           id,
			Agent:        fmt.Sprintf("holder-%02d", i),
			PID:          pid,
			PIDStart:     fmt.Sprintf("start-%d", pid),
			Cores:        2,
			Mem:          4 * GiB,
			Label:        lbl,
			Asked:        now - 210,
			Granted:      &g,
			Locks:        []string{},
			Disk:         map[string]int64{},
			Expect:       exp,
			ExpectSource: expSrc,
		}
		c.State.Leases = append(c.State.Leases, x)
		c.exitWatched[pid] = x.PIDStart
		c.ownCores[id] = 1.8
		c.rawCores[id] = 1.8
		c.measuredCores[id] = 1.8
		c.memUse[id] = 1 * GiB
		c.memPeak[id] = 2 * GiB
		c.memStep[id] = memStep{Peak: 2 * GiB, At: now - 150}
		c.trees[id] = map[int]bool{pid: true}
	}
	c.busy = float64(holders * 2)

	// Build Q queued requests behind a blocked head.
	c.State.Queue = make([]*Lease, 0, queued)
	for i := 0; i < queued; i++ {
		pid := 20000 + i
		id := fmt.Sprintf("L%d", holders+i+1)
		cores := float64(4 + (i%3)*4)
		mem := int64(8+(i%4)*4) * GiB
		if i == 0 {
			cores = 128
			mem = 400 * GiB
		}
		lbl := fmt.Sprintf("learned-label-%04d", i%max(1, learnedLabels))
		q := &Lease{
			ID:           id,
			Agent:        fmt.Sprintf("queued-%03d", i),
			PID:          pid,
			PIDStart:     fmt.Sprintf("start-%d", pid),
			Cores:        cores,
			Mem:          mem,
			Label:        lbl,
			Asked:        now - 60,
			Locks:        []string{},
			Disk:         map[string]int64{},
			Expect:       3600,
			ExpectSource: "explicit",
		}
		if withDiskPool && i > 0 && i%4 == 0 {
			q.DiskSlotSize = 40 * GiB
		}
		c.State.Queue = append(c.State.Queue, q)
		c.exitWatched[pid] = q.PIDStart
	}
	c.State.Next = holders + queued + 1

	// Prime one admit pass so initial HeadSince/ReasonKind/ProjectedStart are populated.
	c.mu.Lock()
	c.admit()
	c.mu.Unlock()
	return c
}

// ---------------------------------------------------------------- Benchmarks

func Benchmark10WH_AdmitPass_UnseenLabels_H50_Q200_L2000(b *testing.B) {
	c := benchCoord10WH(b, 50, 200, 2000, true, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.mu.Lock()
		c.admit()
		c.mu.Unlock()
	}
}

func Benchmark10WH_AdmitPass_ExplicitLabels_H50_Q200(b *testing.B) {
	c := benchCoord10WH(b, 50, 200, 500, false, true)
	c.memoryOnly = false // exercise pickDiskSlot -> reloadDiskPool if present
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.mu.Lock()
		c.admit()
		c.mu.Unlock()
	}
}

func Benchmark10WH_PollStorm_100_H50_Q200_L2000(b *testing.B) {
	c := benchCoord10WH(b, 50, 200, 2000, true, false)
	reqs := make([]map[string]any, 100)
	for i := 0; i < 100; i++ {
		id := c.State.Queue[i%len(c.State.Queue)].ID
		reqs[i] = map[string]any{"op": "poll", "id": id, "agent": fmt.Sprintf("queued-%03d", i)}
	}
	// Warm once.
	c.Handle(reqs[0])
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < 100; j++ {
			r := c.Handle(reqs[j])
			if r["state"] != "waiting" {
				b.Fatalf("unexpected state: %v", r)
			}
		}
	}
}

func Benchmark10WH_Status_H50_Q200_L2000(b *testing.B) {
	c := benchCoord10WH(b, 50, 200, 2000, true, false)
	req := map[string]any{"op": "status"}
	// Warm once.
	c.Handle(req)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := c.Handle(req)
		if len(r["leases"].([]map[string]any)) != 50 {
			b.Fatalf("unexpected leases count")
		}
	}
}

func Benchmark10WH_Ping_H50_Q200(b *testing.B) {
	c := benchCoord10WH(b, 50, 200, 2000, true, false)
	req := map[string]any{"op": "ping"}
	c.Handle(req)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := c.Handle(req)
		if r["pid"] == nil {
			b.Fatalf("unexpected ping reply: %v", r)
		}
	}
}

func Benchmark10WH_SizeSampleMarshal_L2000(b *testing.B) {
	disk := learnedOnDisk{
		Version: learnedVersion,
		Kinds:   true,
		Through: 1_700_000_000,
		Keys:    make([]learnedKey, 0, 2000),
	}
	for i := 0; i < 2000; i++ {
		mems := make([]sizeSample, 20)
		cpus := make([]sizeSample, 20)
		for j := 0; j < 20; j++ {
			mems[j] = sizeSample{V: float64(int64(1+(i+j)%8) * GiB), T: 1_700_000_000 - float64(j*60)}
			cpus[j] = sizeSample{V: float64(1+(i+j)%8) + 0.25, T: 1_700_000_000 - float64(j*60)}
		}
		mems[0].Bump = true
		cpus[0].Cap = true
		disk.Keys = append(disk.Keys, learnedKey{
			Any:   true,
			Label: fmt.Sprintf("label-%04d", i),
			Last:  1_700_000_000,
			Mem:   mems,
			CPU:   cpus,
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		data, err := json.Marshal(disk)
		if err != nil || len(data) == 0 {
			b.Fatalf("marshal: %v", err)
		}
	}
}

func Benchmark10WH_SaveLearnedLockHold_L2000(b *testing.B) {
	dir := b.TempDir()
	now := 1_700_000_000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:      func() float64 { return now },
		Mono:     func() float64 { return 1e6 },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
		Measure:  func() Sample { return Sample{Available: 16 * GiB} },
	})
	c.stderr = func(string, ...any) {}
	c.coalesce = true
	c.resetLearned()
	for i := 0; i < 2000; i++ {
		k := anyKey(fmt.Sprintf("label-%04d", i))
		c.lastRun[k] = now
		mems := make([]sizeSample, 20)
		cpus := make([]sizeSample, 20)
		for j := 0; j < 20; j++ {
			mems[j] = sizeSample{V: float64(int64(1+j%4) * GiB), T: now}
			cpus[j] = sizeSample{V: float64(1 + j%4), T: now}
		}
		c.peakSamples[k] = mems
		c.coresSamples[k] = cpus
		c.samples[k] = []float64{10, 20, 30, 40, 50}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.mu.Lock()
		c.learnedDirty = true
		c.learnedAt = time.Time{}
		c.saveLearned(false)
		c.mu.Unlock()
	}
	b.StopTimer()
	c.Flush()
}

func Benchmark10WH_FindPorts_50BusyBlocks(b *testing.B) {
	old := portFreeFn
	// First 50 blocks (20000..20999) have an externally bound port.
	portFreeFn = func(p int) bool {
		return p >= DefaultPortLow+50*DefaultPortBlock
	}
	b.Cleanup(func() { portFreeFn = old })

	now := 1_700_000_000.0
	mono := 1_000_000.0
	c := newCoordinator(filepath.Join(b.TempDir(), "state.json"), Options{
		MemoryOnly: true,
		Now:        func() float64 { return now },
		Mono:       func() float64 { return mono },
		Capacity:   func() (float64, int64) { return 8, 16 * GiB },
		Measure:    func() Sample { return Sample{Available: 16 * GiB} },
	})
	c.stderr = func(string, ...any) {}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		agent := fmt.Sprintf("agent-%d", i%32)
		r := c.Handle(map[string]any{"op": "ports", "agent": agent})
		if r["error"] != nil {
			b.Fatalf("ports: %v", r)
		}
		c.Handle(map[string]any{"op": "ports", "agent": agent, "release": true})
	}
}

func Benchmark10WH_LockGen_5000Ephemeral(b *testing.B) {
	now := 1_700_000_000.0
	c := newCoordinator(filepath.Join(b.TempDir(), "state.json"), Options{
		MemoryOnly: true,
		Now:        func() float64 { return now },
		Mono:       func() float64 { return 1e6 },
		Capacity:   func() (float64, int64) { return 8, 16 * GiB },
		Measure:    func() Sample { return Sample{Available: 16 * GiB} },
	})
	c.stderr = func(string, ...any) {}
	c.config.LockDelay = 0
	for i := 0; i < 5000; i++ {
		name := fmt.Sprintf("ephemeral-%05d", i)
		c.Handle(map[string]any{"op": "lock", "agent": "a", "name": name, "reason": "tmp"})
		c.Handle(map[string]any{"op": "unlock", "agent": "a", "name": name})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.mu.Lock()
		data, err := c.encodeState()
		c.mu.Unlock()
		if err != nil || len(data) == 0 {
			b.Fatalf("encodeState: %v", err)
		}
	}
}

func Benchmark10WH_BlockInfoForMount(b *testing.B) {
	root := b.TempDir()
	sysBlock := filepath.Join(root, "sysblock")
	cgRoot := filepath.Join(root, "cgroup")
	mountInfo := filepath.Join(root, "mountinfo")
	_ = os.MkdirAll(filepath.Join(sysBlock, "nvme0n1", "queue"), 0o755)
	_ = os.WriteFile(filepath.Join(sysBlock, "nvme0n1", "queue", "scheduler"), []byte("none [kyber] bfq\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sysBlock, "nvme0n1", "dev"), []byte("259:0\n"), 0o644)
	_ = os.MkdirAll(cgRoot, 0o755)
	_ = os.WriteFile(mountInfo, []byte("46 1 0:38 / / rw - ext4 /dev/nvme0n1 rw\n"), 0o644)

	oldSys, oldCG, oldMI, oldEval := sysBlockRoot, CgroupRoot, mountInfoPath, evalSymlinksFn
	sysBlockRoot, CgroupRoot, mountInfoPath = sysBlock, cgRoot, mountInfo
	evalSymlinksFn = func(p string) (string, error) { return p, nil }
	b.Cleanup(func() {
		sysBlockRoot, CgroupRoot, mountInfoPath, evalSymlinksFn = oldSys, oldCG, oldMI, oldEval
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bi := blockInfoForMount("/")
		if bi == nil || bi.Device != "/dev/nvme0n1" {
			b.Fatalf("unexpected block info: %+v", bi)
		}
	}
}

func Benchmark10WH_BoundedMountOf_Cached(b *testing.B) {
	fn := boundedMountOf(func(p string) string { return "/" })
	_ = fn("/tmp/work")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if m := fn("/tmp/work"); m != "/" {
			b.Fatalf("got %q", m)
		}
	}
}

// ---------------------------------------------------------------- Bad-Condition & Equivalence Tests

type hangingBedsideSource struct {
	mu      sync.Mutex
	snap    BedsideLiveSnapshot
	queries atomic.Int64
	active  atomic.Int64
	maxConc atomic.Int64
	block   chan struct{}
}

func (h *hangingBedsideSource) LiveSnapshot() (BedsideLiveSnapshot, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snap, true
}

func (h *hangingBedsideSource) QueryProcs(ctx context.Context, _ []int) ([]BedsideProc, error) {
	h.queries.Add(1)
	cur := h.active.Add(1)
	for {
		old := h.maxConc.Load()
		if cur <= old || h.maxConc.CompareAndSwap(old, cur) {
			break
		}
	}
	defer h.active.Add(-1)
	select {
	case <-h.block:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *hangingBedsideSource) QueryHistory(_ context.Context, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
	return nil, nil
}

func (h *hangingBedsideSource) Close() error { return nil }

func Test10WH_DroppedLongPollCancelsImmediately(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	served := make(chan error, 1)
	sock := filepath.Join(dir, "endpoint")
	if !windows {
		short, err := os.MkdirTemp("/tmp", "ac-10wh-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(short) })
		sock = filepath.Join(short, "s")
	}
	go func() {
		served <- serveContext(ctx, sock, filepath.Join(dir, "state.json"), Options{
			Measure:    func() Sample { return Sample{Available: 64 * GiB} },
			Capacity:   func() (float64, int64) { return 2, 16 * GiB },
			CPUSeconds: func(int) (float64, bool) { return 0, false },
		}, ready)
	}()
	<-ready
	defer func() {
		cancel()
		<-served
	}()

	pid := float64(os.Getpid())
	if _, err := rawCall(m("op", "acquire", "agent", "a", "pid", pid, "cores", 2.0, "mem", 1.0, "label", "x"), sock); err != nil {
		t.Fatal(err)
	}
	second, err := rawCall(m("op", "acquire", "agent", "b", "pid", pid, "cores", 2.0, "mem", 1.0, "label", "y"), sock)
	if err != nil {
		t.Fatal(err)
	}
	assertEq(t, second["state"], any("waiting"))

	// Open 10 raw long-poll connections (wait=15s) and drop them after 40ms.
	baseG := runtime.NumGoroutine()
	conns := make([]net.Conn, 0, 10)
	for i := 0; i < 10; i++ {
		var conn net.Conn
		if windows {
			var ep struct {
				Port  int    `json:"port"`
				Token string `json:"token"`
			}
			raw, err := os.ReadFile(sock)
			if err != nil {
				t.Fatal(err)
			}
			_ = json.Unmarshal(raw, &ep)
			conn, err = net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", ep.Port), 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			req, _ := marshal(m("op", "poll", "id", second["id"], "wait", 15.0, "token", ep.Token))
			_, _ = conn.Write(append(req, '\n'))
		} else {
			conn, err = net.DialTimeout("unix", sock, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			req, _ := marshal(m("op", "poll", "id", second["id"], "wait", 15.0))
			_, _ = conn.Write(append(req, '\n'))
		}
		conns = append(conns, conn)
	}
	time.Sleep(50 * time.Millisecond)
	for _, conn := range conns {
		_ = conn.Close()
	}

	// All 10 server handler goroutines must exit promptly (well under 15s!).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseG+4 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("leaked long-poll goroutines after client disconnect: base=%d now=%d", baseG, runtime.NumGoroutine())
}

func Test10WH_HangingBedsidePeerDoesNotStallTick(t *testing.T) {
	t.Parallel()
	wall := 1_800_000_000.0
	mono := 1000.0
	block := make(chan struct{})
	defer close(block)
	bs := &hangingBedsideSource{
		snap: BedsideLiveSnapshot{
			SampleTS:  time.Unix(int64(wall), 0),
			Connected: true,
			CPUPct:    25,
			HasCPU:    true,
			Cores:     8,
		},
		block: block,
	}
	jt := true
	c := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		Now:          func() float64 { return wall },
		Mono:         func() float64 { return mono },
		Capacity:     func() (float64, int64) { return 8, 32 * GiB },
		Measure:      func() Sample { return Sample{Busy: 2, Available: 24 * GiB} },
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
		ResizeAsync:  true,
	})
	c.coalesce = true
	c.alive = func(int) bool { return true }
	c.processStart = func(int) string { return "s1" }

	r := c.Handle(m("op", "acquire", "agent", "a", "pid", 5001.0, "cores", 2.0, "mem", gib(1), "label", "train"))
	assertEq(t, r["state"], any("granted"))

	began := time.Now()
	c.Tick()
	if took := time.Since(began); took > 300*time.Millisecond {
		t.Fatalf("Tick stalled on hanging bedside peer: %v", took)
	}
	// Advance past BedsideProcSample and tick again while first query is still blocked:
	// single-flight must prevent spawning a second concurrent QueryProcs.
	mono += BedsideProcSample + 5
	wall += BedsideProcSample + 5
	bs.mu.Lock()
	bs.snap.SampleTS = time.Unix(int64(wall), 0)
	bs.mu.Unlock()
	began = time.Now()
	c.Tick()
	if took := time.Since(began); took > 300*time.Millisecond {
		t.Fatalf("second Tick stalled on hanging bedside peer: %v", took)
	}
	time.Sleep(30 * time.Millisecond)
	if bs.maxConc.Load() > 1 {
		t.Fatalf("single-flight violated: max concurrent QueryProcs = %d", bs.maxConc.Load())
	}
	if bs.queries.Load() != 1 {
		t.Fatalf("expected 1 in-flight bedside query while hung, got %d", bs.queries.Load())
	}
}

func Test10WH_HungMountSingleflightBoundedMountOf(t *testing.T) {
	setConst(t, &MountTimeout, 50*time.Millisecond)
	release := make(chan struct{})
	var calls atomic.Int64
	fn := boundedMountOf(func(path string) string {
		calls.Add(1)
		if path == "/hung/data" {
			<-release
			return "/hung"
		}
		return "/"
	})

	// First call on hung mount times out at MountTimeout.
	assertEq(t, fn("/hung/data"), "")
	// Next 20 calls return "" immediately without spawning more goroutines!
	began := time.Now()
	for i := 0; i < 20; i++ {
		assertEq(t, fn("/hung/data"), "")
	}
	if took := time.Since(began); took > MountTimeout {
		t.Fatalf("subsequent calls on hung mount waited %v", took)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("hung mount spawned %d probes, want 1 (single-flight)", got)
	}

	// Healthy mount is cached too.
	assertEq(t, fn("/ok/a"), "/")
	assertEq(t, fn("/ok/a"), "/")
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected cached healthy mount (2 total calls), got %d", got)
	}

	// Recovery after mount unblocks.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn("/hung/data") == "/hung" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("boundedMountOf never recovered after hung mount unblocked")
}

func Test10WH_ConcurrentFindPortsDoesNotBlockStatusOrPoll(t *testing.T) {
	old := portFreeFn
	probing := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	portFreeFn = func(p int) bool {
		if p == DefaultPortLow {
			select {
			case probing <- struct{}{}:
			default:
			}
			<-release
		}
		return true
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		portFreeFn = old
	})

	f := newFixture(t)
	f.clock.freeze(100000)
	f.ask(8, m("agent", "h"))
	q := f.ask(4, m("agent", "q"))

	donePorts := make(chan reply, 1)
	go func() {
		donePorts <- f.c.Handle(m("op", "ports", "agent", "p1"))
	}()
	<-probing

	// While findPorts is blocked inside portFreeFn, status and poll must complete immediately!
	began := time.Now()
	st := f.c.Handle(m("op", "status"))
	pl := f.c.Handle(m("op", "poll", "id", q["id"]))
	if took := time.Since(began); took > 200*time.Millisecond {
		t.Fatalf("status/poll blocked by findPorts: %v", took)
	}
	assertEq(t, len(st["leases"].([]map[string]any)), 1)
	assertEq(t, pl["state"], any("waiting"))

	// Unblock portFreeFn and verify concurrent ports allocations do not overlap.
	releaseOnce.Do(func() { close(release) })
	r1 := <-donePorts
	if r1["error"] != nil {
		t.Fatalf("ports p1 failed: %v", r1)
	}
	var wg sync.WaitGroup
	bases := make([]int, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := f.c.Handle(m("op", "ports", "agent", fmt.Sprintf("c-%d", idx)))
			if r["error"] != nil {
				t.Errorf("ports c-%d: %v", idx, r)
				return
			}
			bases[idx] = r["base"].(int)
		}(i)
	}
	wg.Wait()
	seen := map[int]bool{r1["base"].(int): true}
	for i, base := range bases {
		if seen[base] {
			t.Fatalf("overlapping port base %d for c-%d", base, i)
		}
		seen[base] = true
	}
}

func Test10WH_LockGenCompactionPreservesMonotonicityAndBoundsState(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1_700_000_000)
	f.c.config.LockDelay = 0

	// Hold one active lock throughout.
	activeRes := f.c.Handle(lockReq("a", "active-lock"))
	activeGen := activeRes["gen"].(int64)
	assertEq(t, activeGen, int64(1))

	// Create and unlock 500 ephemeral locks.
	lastGen := map[string]int64{}
	for i := 0; i < 500; i++ {
		name := fmt.Sprintf("eph-%04d", i)
		r := f.c.Handle(lockReq("a", name))
		g := r["gen"].(int64)
		if g <= lastGen[name] {
			t.Fatalf("non-monotonic gen for %s: %d <= %d", name, g, lastGen[name])
		}
		lastGen[name] = g
		f.c.Handle(m("op", "unlock", "agent", "a", "name", name))
	}

	if n := len(f.c.State.LockGen); n > 128 {
		t.Fatalf("State.LockGen grew unbounded: %d entries", n)
	}
	if f.c.State.GenFloor <= 0 {
		t.Fatalf("expected GenFloor > 0 after compaction, got %d", f.c.State.GenFloor)
	}

	// Re-locking an earlier compacted lock must still get strictly greater gen!
	r0 := f.c.Handle(lockReq("a", "eph-0000"))
	g0 := r0["gen"].(int64)
	if g0 <= lastGen["eph-0000"] {
		t.Fatalf("compacted lock gen regressed: got %d, prev %d", g0, lastGen["eph-0000"])
	}
	// Stale generation unlock must still be rejected.
	stale := f.c.Handle(m("op", "unlock", "agent", "a", "name", "eph-0000", "gen", float64(lastGen["eph-0000"])))
	if stale["error"] == nil {
		t.Fatalf("expected stale gen error, got %v", stale)
	}
	f.c.Handle(m("op", "unlock", "agent", "a", "name", "eph-0000", "gen", float64(g0)))

	// Survives restart via state.json.
	f.c.Flush()
	c2 := f.make(Options{})
	r0b := c2.Handle(lockReq("a", "eph-0000"))
	if r0b["gen"].(int64) <= g0 {
		t.Fatalf("gen regressed across restart: got %d, prev %d", r0b["gen"].(int64), g0)
	}
}

func Test10WH_NudgedAtBounded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := 1_700_000_000.0
	f.clock.wall = &now
	for i := 0; i < 200; i++ {
		f.c.nudgedAt[fmt.Sprintf("old-agent-%03d", i)] = now - NudgeEvery - 10
	}
	f.c.nudgedAt["recent-agent"] = now - 5
	f.c.forgetStale(now)
	if len(f.c.nudgedAt) != 1 || f.c.nudgedAt["recent-agent"] == 0 {
		t.Fatalf("expected only recent-agent in nudgedAt, got %d entries", len(f.c.nudgedAt))
	}
}

func Test10WH_WhyKindCachedMatchesWhy(t *testing.T) {
	t.Parallel()
	c := benchCoord10WH(t, 20, 40, 200, false, false)
	c.mu.Lock()
	defer c.mu.Unlock()
	cache := newAdmitCache()
	for _, req := range c.State.Queue {
		wantKind, wantReason := c.why(req)
		gotKind, gotReason := c.whyKindCached(req, "", cache)
		if gotKind != wantKind || gotReason != wantReason {
			t.Fatalf("whyKindCached mismatch for %s: got (%q, %q) want (%q, %q)", req.ID, gotKind, gotReason, wantKind, wantReason)
		}
		if wantKind != "" {
			sameKind, sameReason := c.whyKindCached(req, wantKind, cache)
			if sameKind != wantKind {
				t.Fatalf("whyKindCached prevKind mismatch for %s: got (%q, %q) want kind %q", req.ID, sameKind, sameReason, wantKind)
			}
		}
	}
}

func Test10WH_LeaseToMapMatchesToMap(t *testing.T) {
	t.Parallel()
	full := &Lease{
		ID: "L42", Agent: "wt1", PID: 12345, Cores: 4.5, Mem: 8 * GiB, Label: "build",
		Exclusive: true, Asked: 1_700_000_000.5, Cwd: "/work/repo", Locks: []string{"gpu", "vm"},
		Expect: 900.25, ExpectSource: "explicit", Disk: map[string]int64{"/": 10 * GiB},
		DiskSlotSize: 50 * GiB, DiskSlotReq: "slot1", DiskSlotKeep: true, DiskSlot: "slot1", DiskSlotPath: "/srv/slot1",
		ExclusiveMemory: true, ExclusiveLocks: []string{"gpu"}, IO: true, Reserve: true, FromReservation: "L1",
		Peak: 4 * GiB, Repo: "agent-coord", PrivateTmp: true, Priority: "high", Headroom: 2.0,
		Pidfile: "/tmp/p", Unit: "u.service", RunUnit: "r.service",
		Granted: ptr(1_700_000_010.0), Running: true, MissingSince: ptr(1_700_000_020.0), Tmp: "/tmp/L42",
		PhaseLocks: map[string]bool{"gpu": true},
		ExclusiveUsage: map[string]*Usage{
			"gpu": {Since: 100, Observed: 50, Active: 40, SampleAt: ptr(150.0), IdleSince: ptr(140.0), Busy: ptr(true)},
		},
		ExclusiveWarnings: map[string]string{"overrun": "too long"}, ExclusiveOverrunTold: true,
		OverrunTold: "L9", OverrunReason: "over", BackfillReason: "bf", BackfillHead: "L2",
		ShortPass: true, Shared: true, Reason: "cores", ReasonKind: "cores",
		HeadSince: ptr(1_700_000_001.0), ProjectedStart: ptr(1_700_000_500.0), ProjectedEnding: []string{"L1"},
		Corrections: 3, Nudged: true, StuckTold: true, SizeTold: true, Attempt: 2, BlockTold: true,
		Demoted: "idle", IOHint: true, WaitKinds: map[string]float64{"cores": 12.5},
		WaitKindAt: &WaitKindAt{Kind: "cores", At: 1_700_000_005.0},
		Project:    "proj", Client: 3, MinCores: 2, MaxCores: 8, Elastic: true,
		Scope: "s.scope", ScopeReady: true, Slice: "leases.slice", CPUWeight: "100",
		AllowedCPUs: "0-3", SharedCPUs: true, ResizedAt: ptr(1_700_000_030.0),
		ResizeKind: "grow", ResizeNote: "ok", ResizeFailures: 1, ResizeRetryAt: 1_700_000_060.0,
		ShrinkTold: "shrunk", UnfairTold: true, PIDStart: "start-12345",
		LockGens: map[string]int64{"gpu": 7, "vm": 2}, JobPID: 12346, JobStart: "start-12346",
		Orphaned: ptr(1_700_000_040.0), Frozen: ptr(1_700_000_050.0), FrozenFor: "mem", FrozenHow: "unit",
		FrozenPIDs: map[int]string{12346: "start-12346"},
	}
	minimal := &Lease{ID: "L1", Agent: "a", Locks: []string{}, Disk: map[string]int64{}}
	nilFields := &Lease{ID: "L2", Agent: "b"}

	for name, tc := range map[string]*Lease{"full": full, "minimal": minimal, "nilFields": nilFields} {
		got := leaseToMap(tc)
		want := toMap(tc)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s leaseToMap mismatch:\ngot:  %#v\nwant: %#v", name, got, want)
		}
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("%s JSON mismatch:\ngot:  %s\nwant: %s", name, gotJSON, wantJSON)
		}
	}

	ag := &AgentSeen{LastSeen: 1_700_000_000, Cwd: "/w", PID: 42, CLI: "claude"}
	gotA := agentSeenToMap("wt", ag)
	wantA := toMap(ag)
	wantA["name"] = "wt"
	if !reflect.DeepEqual(gotA, wantA) {
		t.Fatalf("agentSeenToMap mismatch:\ngot:  %#v\nwant: %#v", gotA, wantA)
	}
}

func Test10WH_ExitWatcherTargetedInvalidation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freezeMono(1_000_000)
	var checks atomic.Int64
	dead := map[int]bool{}
	f.c.alive = func(pid int) bool {
		checks.Add(1)
		return !dead[pid]
	}
	f.c.processStart = func(pid int) string { return fmt.Sprintf("s-%d", pid) }
	f.c.exitWatched = make(map[int]string, 50)
	for i := 1; i <= 50; i++ {
		pid := 3000 + i
		f.c.exitWatched[pid] = fmt.Sprintf("s-%d", pid)
		if !f.c.holderAlive(pid, fmt.Sprintf("s-%d", pid)) {
			t.Fatalf("pid %d should be alive", pid)
		}
	}
	assertEq(t, checks.Load(), int64(50))

	// Only PID 3017 exits: notePIDExited must invalidate ONLY 3017, leaving the other 49 cached!
	dead[3017] = true
	f.c.notePIDExited(3017)
	before := checks.Load()
	for i := 1; i <= 50; i++ {
		pid := 3000 + i
		alive := f.c.holderAlive(pid, fmt.Sprintf("s-%d", pid))
		if pid == 3017 && alive {
			t.Fatal("pid 3017 should be dead")
		}
		if pid != 3017 && !alive {
			t.Fatalf("pid %d should still be alive", pid)
		}
	}
	if got := checks.Load() - before; got != 1 {
		t.Fatalf("expected exactly 1 liveness recheck after targeted exit, got %d", got)
	}
}

func Test10WH_SizeSampleMarshalJSONEquivalence(t *testing.T) {
	t.Parallel()
	cases := []sizeSample{
		{V: 0},
		{V: 1.5},
		{V: float64(4 * GiB)},
		{V: 1e-8},
		{V: 1e22},
		{V: float64(2 * GiB), T: 1_700_000_000, Bump: true},
		{V: 4.0, T: 1_700_000_000.5, Cap: true},
		{V: 8.25, T: 0, Bump: true, Cap: true},
	}
	for i, s := range cases {
		got, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("case %d: marshal error: %v", i, err)
		}
		var want []byte
		if !s.Bump && !s.Cap {
			want, _ = json.Marshal(s.V)
		} else {
			want, _ = json.Marshal(sampleJSON(s))
		}
		if string(got) != string(want) {
			t.Fatalf("case %d mismatch: got %s want %s", i, got, want)
		}
		var rt sizeSample
		if err := json.Unmarshal(got, &rt); err != nil {
			t.Fatalf("case %d unmarshal: %v", i, err)
		}
		if rt.V != s.V || rt.Bump != s.Bump || rt.Cap != s.Cap {
			t.Fatalf("case %d round-trip: got %+v want %+v", i, rt, s)
		}
	}
}

func Test10WH_StatusJSONCompatibility(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1_700_000_000)
	r1 := f.ask(4, m("agent", "a", "label", "build", "locks", []any{"gpu"}, "headroom", 1.0, "expect", 600.0))
	assertEq(t, r1["state"], any("granted"))
	r2 := f.ask(6, m("agent", "b", "label", "test", "priority", "ship"))
	assertEq(t, r2["state"], any("waiting"))
	st := f.c.Handle(m("op", "status"))
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	leases := decoded["leases"].([]any)
	queue := decoded["queue"].([]any)
	if len(leases) != 1 || len(queue) != 1 {
		t.Fatalf("unexpected leases=%d queue=%d", len(leases), len(queue))
	}
	l0 := leases[0].(map[string]any)
	if l0["id"] != "L1" || l0["agent"] != "a" || l0["label"] != "build" || l0["predicted_run"] != 600.0 {
		t.Fatalf("unexpected lease entry: %+v", l0)
	}
	q0 := queue[0].(map[string]any)
	if q0["id"] != "L2" || q0["agent"] != "b" || q0["priority"] != "ship" {
		t.Fatalf("unexpected queue entry: %+v", q0)
	}
}

func Test10WH_AsyncHistoryRotationAndSidefiles(t *testing.T) {
	dir := t.TempDir()
	setConst(t, &HistoryMaxBytes, 1500)
	setConst(t, &HistoryKeep, 3)
	now := 1_700_000_000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:          func() float64 { return now },
		Mono:         func() float64 { return 1e6 },
		Capacity:     func() (float64, int64) { return 8, 16 * GiB },
		Measure:      func() Sample { return Sample{Available: 16 * GiB} },
		Alive:        func(int) bool { return true },
		ProcessStart: func(int) string { return "s" },
	})
	c.stderr = func(string, ...any) {}
	c.coalesce = true

	for i := 0; i < 30; i++ {
		now += 1
		r := c.Handle(m("op", "acquire", "agent", fmt.Sprintf("a%d", i%5), "pid", float64(os.Getpid()),
			"cores", 1.0, "mem", gib(1), "label", fmt.Sprintf("job-%d", i)))
		c.Handle(m("op", "release", "id", r["id"], "agent", fmt.Sprintf("a%d", i%5), "code", 0.0))
	}
	c.Handle(m("op", "send", "agent", "a0", "to", "a1", "text", "hello sidefile"))
	c.Flush()

	// Verify history rotated cleanly and all readable events are valid JSONL.
	histPath := filepath.Join(dir, "history.jsonl")
	events := readHistory(0, histPath)
	if len(events) == 0 {
		t.Fatal("expected history events after async rotation")
	}
	if _, err := os.Stat(histPath + ".1.zst"); err != nil {
		t.Fatalf("expected compressed .1.zst after Flush: %v", err)
	}

	// Verify agents.json and messages.jsonl persisted properly.
	if _, err := os.Stat(filepath.Join(dir, "agents.json")); err != nil {
		t.Fatalf("expected agents.json: %v", err)
	}
	msgData, err := os.ReadFile(filepath.Join(dir, "messages.jsonl"))
	if err != nil || len(msgData) == 0 {
		t.Fatalf("expected messages.jsonl: %v", err)
	}
}
