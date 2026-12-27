package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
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
			req, _ := marshal(m("op", "poll", "id", second["id"], "wait", 15.0, "cancel_on_close", true, "token", ep.Token))
			_, _ = conn.Write(append(req, '\n'))
		} else {
			conn, err = net.DialTimeout("unix", sock, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			req, _ := marshal(m("op", "poll", "id", second["id"], "wait", 15.0, "cancel_on_close", true))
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
		MemoryOnly:   true,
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
	t.Cleanup(func() {
		close(block)
		c.bedsideWG.Wait()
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
	deadline := time.Now().Add(2 * time.Second)
	for bs.queries.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bs.queries.Load() != 1 {
		t.Fatalf("expected 1 in-flight bedside query while hung, got %d", bs.queries.Load())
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

func Test10WH_PortsConcurrencyStress32Goroutines(t *testing.T) {
	old := portFreeFn
	// Mark every 7th block as externally busy, with tiny jitter on probes to maximize overlap windows.
	portFreeFn = func(p int) bool {
		blockIdx := (p - DefaultPortLow) / DefaultPortBlock
		if blockIdx >= 0 && blockIdx%7 == 2 {
			return false
		}
		if p%20 == 0 {
			time.Sleep(100 * time.Microsecond)
		}
		return true
	}
	t.Cleanup(func() { portFreeFn = old })

	f := newFixture(t)
	f.clock.freeze(1_700_000_000)
	f.c.capacity = func() (float64, int64) { return 64, 256 * GiB }
	f.c.alive = func(int) bool { return true }
	f.c.processStart = func(pid int) string { return fmt.Sprintf("s-%d", pid) }

	// First verify: resizing a sticky block when pool is exhausted does NOT drop the existing block.
	{
		fSmall := newFixture(t)
		fSmall.c.config.Ports = PortConfig{Low: 25000, High: 25009, Block: 5}
		rA := fSmall.c.Handle(m("op", "ports", "agent", "a", "count", 5.0))
		rB := fSmall.c.Handle(m("op", "ports", "agent", "b", "count", 5.0))
		assertEq(t, rA["base"], any(25000))
		assertEq(t, rB["base"], any(25005))
		// Asking for 10 ports fails because b holds 25005..25009; a's 25000..25004 must remain intact!
		failResize := fSmall.c.Handle(m("op", "ports", "agent", "a", "count", 10.0))
		if failResize["error"] == nil {
			t.Fatalf("expected error resizing sticky block beyond free pool, got %v", failResize)
		}
		still := fSmall.c.Handle(m("op", "ports", "agent", "a"))
		assertEq(t, still["base"], any(25000))
		assertEq(t, still["count"], any(5))
	}

	const workers = 32
	const iters = 30
	var leaseIDsMu sync.Mutex
	seenLeaseIDs := map[string]bool{}

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(1000 + id)))
			agent := fmt.Sprintf("w-%02d", id)
			var heldLease string
			for i := 0; i < iters; i++ {
				switch rng.Intn(6) {
				case 0: // acquire with --ports
					if heldLease != "" {
						f.c.Handle(m("op", "release", "id", heldLease, "agent", agent))
						heldLease = ""
					}
					r := f.c.Handle(m("op", "acquire", "agent", agent, "pid", float64(os.Getpid()),
						"cores", 1.0, "mem", gib(1), "label", "stress", "ports", float64(1+rng.Intn(4))))
					if r["error"] == nil {
						lid := str(r["id"])
						leaseIDsMu.Lock()
						if seenLeaseIDs[lid] {
							t.Errorf("duplicate lease ID allocated under concurrent ports: %s", lid)
						}
						seenLeaseIDs[lid] = true
						leaseIDsMu.Unlock()
						heldLease = lid
					}
				case 1: // sticky ports allocate or resize
					cnt := float64(2 + rng.Intn(6))
					r := f.c.Handle(m("op", "ports", "agent", agent, "count", cnt))
					if r["error"] != nil {
						t.Errorf("ports alloc %s: %v", agent, r)
					}
				case 2: // sticky ports release
					f.c.Handle(m("op", "ports", "agent", agent, "release", true))
				case 3: // status
					st := f.c.Handle(m("op", "status"))
					blocks := st["ports"].([]*PortBlock)
					// Check no two port blocks overlap!
					for a := 0; a < len(blocks); a++ {
						for b := a + 1; b < len(blocks); b++ {
							ba, bb := blocks[a], blocks[b]
							if ba.Base < bb.Base+bb.Count && bb.Base < ba.Base+ba.Count {
								t.Errorf("overlapping port blocks in status: %+v and %+v", ba, bb)
							}
						}
					}
				case 4: // poll
					if heldLease != "" {
						f.c.Handle(m("op", "poll", "id", heldLease, "agent", agent))
					}
				case 5: // release held lease
					if heldLease != "" {
						f.c.Handle(m("op", "release", "id", heldLease, "agent", agent))
						heldLease = ""
					}
				}
			}
			if heldLease != "" {
				f.c.Handle(m("op", "release", "id", heldLease, "agent", agent))
			}
		}(w)
	}
	wg.Wait()

	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	if len(f.c.probingPorts) != 0 {
		t.Fatalf("leaked probingPorts entries: %v", f.c.probingPorts)
	}
	for a := 0; a < len(f.c.State.Ports); a++ {
		for b := a + 1; b < len(f.c.State.Ports); b++ {
			ba, bb := f.c.State.Ports[a], f.c.State.Ports[b]
			if ba.Base < bb.Base+bb.Count && bb.Base < ba.Base+ba.Count {
				t.Fatalf("final overlapping port blocks: %+v and %+v", ba, bb)
			}
		}
	}
}

func Test10WH_DifferentialCachedVsUncached(t *testing.T) {
	t.Parallel()
	newPairCoord := func(coalesce bool, wall, mono *float64) *Coordinator {
		dir := t.TempDir()
		tTrue := true
		c := newCoordinator(filepath.Join(dir, "state.json"), Options{
			MemoryOnly:  true,
			MeasuredMem: &tTrue,
			LearnedCPU:  &tTrue,
			Now:         func() float64 { return *wall },
			Mono:        func() float64 { return *mono },
			Capacity:    func() (float64, int64) { return 16, 64 * GiB },
			Measure:     func() Sample { return Sample{Busy: 0, Available: 48 * GiB} },
			Footprint:   func(int) int64 { return 512 * MiB },
			CPUSeconds:  func(int) (float64, bool) { return 0, false },
			ScopeMemory: func(int) (int64, *int64, bool) { return 0, nil, false },
			Alive:       func(int) bool { return true },
			ProcessStart: func(pid int) string {
				return fmt.Sprintf("s-%d", pid)
			},
		})
		c.stderr = func(string, ...any) {}
		c.available = ptr(int64(48 * GiB))
		c.coalesce = coalesce
		return c
	}

	wall := 1_700_000_000.0
	mono := 1_000_000.0
	cFast := newPairCoord(true, &wall, &mono)
	cRef := newPairCoord(false, &wall, &mono)

	rng := rand.New(rand.NewSource(10101))
	labels := []string{"build", "test", "lint", "bench", "PR 123 cert", "PR 456 cert", "unseen-a", "unseen-b"}
	locks := []string{"gpu", "vm", "nas"}
	agents := []string{"a0", "a1", "a2", "a3", "a4", "a5"}
	var knownIDs []string

	// Helper: force uncached full prune+admit on cRef after every op to verify cFast matches 100%.
	syncRef := func() {
		cRef.mu.Lock()
		cRef.prune()
		cRef.admit()
		cRef.mu.Unlock()
	}

	// Helper: verify all internal caches on cFast against fresh uncached calculations.
	verifyCaches := func(step int) {
		cFast.mu.Lock()
		defer cFast.mu.Unlock()
		cache := newAdmitCache()
		for _, req := range cFast.State.Queue {
			wantKind, wantReason := cFast.why(req)
			gotKind, gotReason := cFast.whyKindCached(req, "", cache)
			if gotKind != wantKind || gotReason != wantReason {
				t.Fatalf("step %d: whyKindCached mismatch for %s: got (%q,%q) want (%q,%q)",
					step, req.ID, gotKind, gotReason, wantKind, wantReason)
			}
			if wantKind != "" {
				sk, _ := cFast.whyKindCached(req, wantKind, cache)
				if sk != wantKind {
					t.Fatalf("step %d: whyKindCached(prevKind) mismatch for %s: got %q want %q", step, req.ID, sk, wantKind)
				}
			}
			// memEstimate cached vs uncached
			gotMem, gotMemOK := cFast.memEstimate(req)
			wantMem, wantMemOK := estimateSize(cFast.memSamples(req), PeakSizingMargin)
			if gotMemOK != wantMemOK || gotMem != wantMem {
				t.Fatalf("step %d: memEstimate mismatch for %s: got (%+v,%v) want (%+v,%v)",
					step, req.ID, gotMem, gotMemOK, wantMem, wantMemOK)
			}
			// learnedClaim (cpuEstimate) cached vs uncached
			gotCPU, gotCPUOK := cFast.learnedClaim(req)
			cpuSamples, _ := cFast.coresHistory(req)
			wantCPU, wantCPUOK := cpuEstimate(cpuSamples, CPULearnRuns)
			if gotCPUOK != wantCPUOK || math.Abs(gotCPU-wantCPU) > 1e-9 {
				t.Fatalf("step %d: cpuEstimate mismatch for %s: got (%v,%v) want (%v,%v)",
					step, req.ID, gotCPU, gotCPUOK, wantCPU, wantCPUOK)
			}
		}

		// planLineCached vs fresh planLine
		cachedPlan := cFast.planLineCached()
		freshPlan := cFast.planLine(cFast.State.Queue)
		if len(cachedPlan) != len(freshPlan) {
			t.Fatalf("step %d: planLine len mismatch: cached=%d fresh=%d", step, len(cachedPlan), len(freshPlan))
		}
		for _, req := range cFast.State.Queue {
			if cachedPlan[req] != freshPlan[req] {
				t.Fatalf("step %d: planLine mismatch for %s: cached=%+v fresh=%+v", step, req.ID, cachedPlan[req], freshPlan[req])
			}
		}

		// holderPrediction all-labels median cached vs fresh
		var allRuns []float64
		for k, s := range cFast.samples {
			if k.Any {
				allRuns = append(allRuns, s...)
			}
		}
		sort.Float64s(allRuns)
		for _, x := range cFast.State.Leases {
			gotRun, gotSrc := cFast.holderPrediction(x)
			if gotSrc == "all-labels" {
				n := len(allRuns)
				wantMed := (allRuns[(n-1)/2] + allRuns[n/2]) / 2
				if math.Abs(gotRun-wantMed) > 1e-9 {
					t.Fatalf("step %d: all-labels median mismatch: got %v want %v", step, gotRun, wantMed)
				}
			}
			// leaseToMap vs toMap
			if !reflect.DeepEqual(leaseToMap(x), toMap(x)) {
				t.Fatalf("step %d: leaseToMap mismatch for lease %s", step, x.ID)
			}
		}
		for _, q := range cFast.State.Queue {
			if !reflect.DeepEqual(leaseToMap(q), toMap(q)) {
				t.Fatalf("step %d: leaseToMap mismatch for queued %s", step, q.ID)
			}
		}
	}

	// Helper: assert cFast and cRef have identical scheduling state.
	assertSameState := func(step int, opDesc string) {
		cFast.mu.Lock()
		cRef.mu.Lock()
		defer cFast.mu.Unlock()
		defer cRef.mu.Unlock()
		ids := func(list []*Lease) []string {
			out := make([]string, len(list))
			for i, x := range list {
				out[i] = x.ID
			}
			return out
		}
		if !reflect.DeepEqual(ids(cFast.State.Leases), ids(cRef.State.Leases)) {
			t.Fatalf("step %d (%s): Leases diverged: fast=%v ref=%v", step, opDesc, ids(cFast.State.Leases), ids(cRef.State.Leases))
		}
		if !reflect.DeepEqual(ids(cFast.State.Queue), ids(cRef.State.Queue)) {
			t.Fatalf("step %d (%s): Queue diverged: fast=%v ref=%v", step, opDesc, ids(cFast.State.Queue), ids(cRef.State.Queue))
		}
		if len(cFast.State.Locks) != len(cRef.State.Locks) || len(cFast.State.Cooling) != len(cRef.State.Cooling) {
			t.Fatalf("step %d (%s): Locks/Cooling diverged: fast=(%d,%d) ref=(%d,%d)",
				step, opDesc, len(cFast.State.Locks), len(cFast.State.Cooling), len(cRef.State.Locks), len(cRef.State.Cooling))
		}
	}

	const totalSteps = 550
	for step := 0; step < totalSteps; step++ {
		agent := agents[rng.Intn(len(agents))]
		opDesc := ""
		switch rng.Intn(13) {
		case 0, 1, 2: // acquire
			opDesc = "acquire"
			req := m("op", "acquire", "agent", agent, "pid", float64(5000+step),
				"cores", float64(1+rng.Intn(8)), "mem", gib(float64(1+rng.Intn(12))),
				"label", labels[rng.Intn(len(labels))])
			if rng.Intn(4) == 0 {
				req["locks"] = []any{locks[rng.Intn(len(locks))]}
			}
			if rng.Intn(5) == 0 {
				req["expect"] = float64(60 + rng.Intn(600))
			}
			if rng.Intn(6) == 0 {
				req["headroom"] = float64(1 + rng.Intn(2))
			}
			if rng.Intn(7) == 0 {
				req["priority"] = "ship"
			}
			r1 := cFast.Handle(req)
			r2 := cRef.Handle(req)
			syncRef()
			if r1["state"] != r2["state"] || r1["id"] != r2["id"] {
				t.Fatalf("step %d acquire mismatch: fast=%v ref=%v", step, r1, r2)
			}
			if id := str(r1["id"]); id != "" {
				knownIDs = append(knownIDs, id)
			}
		case 3, 4: // release
			opDesc = "release"
			if len(knownIDs) == 0 {
				continue
			}
			idx := rng.Intn(len(knownIDs))
			id := knownIDs[idx]
			req := m("op", "release", "id", id, "agent", agent, "force", true, "code", 0.0)
			r1 := cFast.Handle(req)
			r2 := cRef.Handle(req)
			syncRef()
			if (r1["error"] == nil) != (r2["error"] == nil) {
				t.Fatalf("step %d release mismatch: fast=%v ref=%v", step, r1, r2)
			}
		case 5: // poll
			opDesc = "poll"
			if len(knownIDs) == 0 {
				continue
			}
			id := knownIDs[rng.Intn(len(knownIDs))]
			req := m("op", "poll", "id", id, "agent", agent)
			r1 := cFast.Handle(req)
			r2 := cRef.Handle(req)
			syncRef()
			if r1["state"] != r2["state"] || r1["position"] != r2["position"] || r1["expected_start"] != r2["expected_start"] {
				t.Fatalf("step %d poll mismatch for %s: fast=%v ref=%v", step, id, r1, r2)
			}
		case 6: // status
			opDesc = "status"
			s1 := cFast.Handle(m("op", "status"))
			s2 := cRef.Handle(m("op", "status"))
			syncRef()
			l1, l2 := s1["leases"].([]map[string]any), s2["leases"].([]map[string]any)
			q1, q2 := s1["queue"].([]map[string]any), s2["queue"].([]map[string]any)
			if len(l1) != len(l2) || len(q1) != len(q2) {
				t.Fatalf("step %d status counts mismatch: fast=(%d,%d) ref=(%d,%d)", step, len(l1), len(q1), len(l2), len(q2))
			}
		case 7: // ping / agents
			opDesc = "ping"
			cFast.Handle(m("op", "ping", "agent", agent))
			cRef.Handle(m("op", "ping", "agent", agent))
			cFast.Handle(m("op", "agents"))
			cRef.Handle(m("op", "agents"))
			syncRef()
		case 8: // lock / unlock
			opDesc = "lock/unlock"
			lname := locks[rng.Intn(len(locks))]
			if rng.Intn(2) == 0 {
				req := m("op", "lock", "agent", agent, "name", lname, "reason", "work", "ttl", float64(20+rng.Intn(60)))
				r1 := cFast.Handle(req)
				r2 := cRef.Handle(req)
				syncRef()
				if (r1["error"] == nil) != (r2["error"] == nil) {
					t.Fatalf("step %d lock mismatch: fast=%v ref=%v", step, r1, r2)
				}
			} else {
				req := m("op", "unlock", "agent", agent, "name", lname, "force", rng.Intn(2) == 0)
				r1 := cFast.Handle(req)
				r2 := cRef.Handle(req)
				syncRef()
				if (r1["error"] == nil) != (r2["error"] == nil) {
					t.Fatalf("step %d unlock mismatch: fast=%v ref=%v", step, r1, r2)
				}
			}
		case 9: // send / inbox
			opDesc = "send/inbox"
			cFast.Handle(m("op", "send", "agent", agent, "to", "all", "text", fmt.Sprintf("msg-%d", step)))
			cRef.Handle(m("op", "send", "agent", agent, "to", "all", "text", fmt.Sprintf("msg-%d", step)))
			cFast.Handle(m("op", "inbox", "agent", agent))
			cRef.Handle(m("op", "inbox", "agent", agent))
			syncRef()
		case 10: // advance clock (whole seconds so coalesce 1s bucket aligns) + busy/avail shift + Tick
			opDesc = "clock+tick"
			delta := float64(1 + rng.Intn(30))
			wall += delta
			mono += delta
			newBusy := float64(rng.Intn(10))
			newAvail := int64(20+rng.Intn(40)) * GiB
			cFast.mu.Lock()
			cFast.busy = newBusy
			cFast.available = ptr(newAvail)
			cFast.mu.Unlock()
			cRef.mu.Lock()
			cRef.busy = newBusy
			cRef.available = ptr(newAvail)
			cRef.mu.Unlock()
			cFast.Tick()
			cRef.Tick()
		case 11: // remember learned event + forgetLearned
			opDesc = "remember+forget"
			ev := map[string]any{
				"event": "ended", "time": wall, "agent": agent, "label": labels[rng.Intn(len(labels))],
				"code": 0.0, "run": float64(30 + rng.Intn(300)),
				"mem_peak": float64(int64(1+rng.Intn(6)) * GiB),
				"cores":    4.0, "cores_peak": float64(1 + rng.Intn(4)),
			}
			cFast.mu.Lock()
			cFast.loadSamples()
			cFast.remember(ev)
			cFast.forgetLearned()
			cFast.mu.Unlock()
			cRef.mu.Lock()
			cRef.loadSamples()
			cRef.remember(ev)
			cRef.forgetLearned()
			cRef.mu.Unlock()
		case 12: // prune
			opDesc = "prune"
			cFast.mu.Lock()
			cFast.prune()
			cFast.mu.Unlock()
			syncRef()
		}

		assertSameState(step, opDesc)
		if step%5 == 0 {
			verifyCaches(step)
		}
	}
	verifyCaches(totalSteps)
}

func Test10WH_LockGenCompactionDowngradeSafety(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := 1_700_000_000.0
	f.clock.wall = &now
	f.c.config.LockDelay = 30.0
	f.c.config.Resources["active-counted"] = &ResourceConfig{Count: 2}
	f.c.config.Resources["cfg-res"] = &ResourceConfig{Count: 1}

	// Verify GenFloor is omitted in JSON before compaction.
	f.c.mu.Lock()
	rawBefore, err := f.c.encodeState()
	f.c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var mBefore map[string]any
	_ = json.Unmarshal(rawBefore, &mBefore)
	if _, has := mBefore["gen_floor"]; has {
		t.Fatalf("expected gen_floor omitempty when 0, got %s", rawBefore)
	}

	// 1. Active plain lock.
	rPlain := f.c.Handle(lockReq("a", "active-plain"))
	genPlain := rPlain["gen"].(int64)
	// 2. Active lease lock.
	rLease := f.ask(1, m("agent", "a", "locks", []any{"active-lease"}))
	genLease := f.lease(rLease).LockGens["active-lease"]
	// 3. Active counted resource lock.
	rCounted := f.c.Handle(lockReq("a", "active-counted"))
	genCounted := rCounted["gen"].(int64)
	// 4. Cooling lock (forced unlock so it enters State.Cooling).
	rCool := f.c.Handle(lockReq("a", "cooling-lock"))
	genCool := rCool["gen"].(int64)
	f.c.Handle(m("op", "unlock", "agent", "b", "name", "cooling-lock", "force", true))
	// 5. Configured resource touched once and unlocked.
	rCfg := f.c.Handle(lockReq("a", "cfg-res"))
	genCfg := rCfg["gen"].(int64)
	f.c.Handle(m("op", "unlock", "agent", "a", "name", "cfg-res"))

	// 6. Churn 500 ephemeral locks with advancing time (lock_delay=0 for ephemerals only via resource config?
	// Clean unlock never cools even with LockDelay=30).
	lastEph := map[string]int64{}
	for i := 0; i < 500; i++ {
		now += 0.01 // stays within cooling-lock's 30s delay (total +5s)
		name := fmt.Sprintf("eph-%04d", i)
		r := f.c.Handle(lockReq("a", name))
		lastEph[name] = r["gen"].(int64)
		f.c.Handle(m("op", "unlock", "agent", "a", "name", name))
	}
	f.c.Flush()

	// Verify active, cooling, configured, AND the 64 most recent ephemeral locks remain in LockGen.
	stateBytes, err := os.ReadFile(f.state)
	if err != nil {
		t.Fatal(err)
	}
	var saved State
	if err := json.Unmarshal(stateBytes, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.GenFloor <= 0 {
		t.Fatalf("expected positive GenFloor after compaction, got %d", saved.GenFloor)
	}
	for name, wantGen := range map[string]int64{
		"active-plain":   genPlain,
		"active-lease":   genLease,
		"active-counted": genCounted,
		"cooling-lock":   genCool,
		"cfg-res":        genCfg,
		"eph-0499":       lastEph["eph-0499"],
		"eph-0450":       lastEph["eph-0450"],
	} {
		if saved.LockGen[name] != wantGen {
			t.Fatalf("downgrade safety violated: LockGen[%q]=%d, want %d", name, saved.LockGen[name], wantGen)
		}
	}

	// Simulate an older binary that ignores/strips GenFloor on load:
	// active/cooling/configured/recent locks MUST STILL never collide!
	saved.GenFloor = 0
	downgradedBytes, _ := json.Marshal(&saved)
	downgradedState := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(downgradedState, downgradedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	cOld := newCoordinator(downgradedState, Options{
		Now:      func() float64 { return now },
		Mono:     func() float64 { return 1e6 },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
		Measure:  func() Sample { return Sample{Available: 16 * GiB} },
		Alive:    func(int) bool { return true },
		ProcessStart: func(pid int) string {
			return fmt.Sprintf("s-%d", pid)
		},
	})
	cOld.stderr = func(string, ...any) {}
	// Re-taking active-plain or cfg-res or cooling-lock (after cool ends) gets strictly greater gen!
	now += 60
	if g := cOld.Handle(lockReq("a", "active-plain"))["gen"].(int64); g <= genPlain {
		t.Fatalf("downgraded active-plain gen regressed: %d <= %d", g, genPlain)
	}
	if g := cOld.Handle(lockReq("a", "cooling-lock"))["gen"].(int64); g <= genCool {
		t.Fatalf("downgraded cooling-lock gen regressed: %d <= %d", g, genCool)
	}
	if g := cOld.Handle(lockReq("a", "cfg-res"))["gen"].(int64); g <= genCfg {
		t.Fatalf("downgraded cfg-res gen regressed: %d <= %d", g, genCfg)
	}
	if g := cOld.Handle(lockReq("a", "eph-0499"))["gen"].(int64); g <= lastEph["eph-0499"] {
		t.Fatalf("downgraded recent eph-0499 gen regressed: %d <= %d", g, lastEph["eph-0499"])
	}

	// And on a normal restart (with GenFloor intact), even oldest compacted eph-0000 is strictly monotonic!
	cNew := f.make(Options{})
	if g := cNew.Handle(lockReq("a", "eph-0000"))["gen"].(int64); g <= lastEph["eph-0000"] {
		t.Fatalf("restarted compacted eph-0000 gen regressed: %d <= %d", g, lastEph["eph-0000"])
	}
}

func Test10WH_AsyncShutdownFlushStorm(t *testing.T) {
	setConst(t, &HistoryMaxBytes, 1500)
	setConst(t, &HistoryKeep, 3)

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	served := make(chan error, 1)
	sock := filepath.Join(dir, "endpoint")
	if !windows {
		short, err := os.MkdirTemp("/tmp", "ac-storm-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(short) })
		sock = filepath.Join(short, "s")
	}

	hangBlock := make(chan struct{})
	defer close(hangBlock)
	bs := &hangingBedsideSource{
		snap: BedsideLiveSnapshot{
			SampleTS:  time.Now(),
			Connected: true,
			CPUPct:    20,
			HasCPU:    true,
			Cores:     8,
		},
		block: hangBlock,
	}
	jt := true
	baseG := runtime.NumGoroutine()
	go func() {
		served <- serveContext(ctx, sock, filepath.Join(dir, "state.json"), Options{
			Measure:      func() Sample { return Sample{Busy: 0, Available: 64 * GiB} },
			Capacity:     func() (float64, int64) { return 8, 64 * GiB },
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
		}, ready)
	}()
	<-ready
	stopped := false
	defer func() {
		if !stopped {
			cancel()
			<-served
		}
	}()

	// Hold a large lease so long-pollers actually enter awaitChange.
	holder, err := rawCall(m("op", "acquire", "agent", "holder", "pid", float64(os.Getpid()),
		"cores", 8.0, "mem", gib(1), "label", "hold"), sock)
	if err != nil || holder["state"] != "granted" {
		t.Fatalf("holder acquire: %v %v", holder, err)
	}
	waiter, err := rawCall(m("op", "acquire", "agent", "waiter", "pid", float64(os.Getpid()),
		"cores", 8.0, "mem", gib(1), "label", "wait"), sock)
	if err != nil || waiter["state"] != "waiting" {
		t.Fatalf("waiter acquire: %v %v", waiter, err)
	}

	// Launch 10 disconnecting long-poll clients + 8 concurrent RPC storm workers (send/acquire/release/status).
	const msgWorkers = 8
	const msgsPerWorker = 10
	var sentCount atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < msgWorkers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			agent := fmt.Sprintf("storm-%d", idx)
			for j := 0; j < msgsPerWorker; j++ {
				if _, err := rawCall(m("op", "send", "agent", agent, "to", "all",
					"text", fmt.Sprintf("m-%d-%d", idx, j)), sock); err == nil {
					sentCount.Add(1)
				}
				// Trigger acquire+release churn to cause history rotations.
				r, err := rawCall(m("op", "acquire", "agent", agent, "pid", float64(os.Getpid()),
					"cores", 1.0, "mem", gib(1), "label", fmt.Sprintf("j-%d-%d", idx, j)), sock)
				if err == nil && r["id"] != nil {
					_, _ = rawCall(m("op", "release", "id", r["id"], "agent", agent, "code", 0.0), sock)
				}
				_, _ = rawCall(m("op", "status"), sock)
			}
		}(i)
	}

	// Open 10 raw long-poll sockets and drop them mid-wait.
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if windows {
				var ep struct {
					Port  int    `json:"port"`
					Token string `json:"token"`
				}
				raw, err := os.ReadFile(sock)
				if err != nil {
					return
				}
				_ = json.Unmarshal(raw, &ep)
				conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", ep.Port), 2*time.Second)
				if err != nil {
					return
				}
				req, _ := marshal(m("op", "poll", "id", waiter["id"], "wait", 15.0, "cancel_on_close", true, "token", ep.Token))
				_, _ = conn.Write(append(req, '\n'))
				time.Sleep(30 * time.Millisecond)
				_ = conn.Close()
			} else {
				conn, err := net.DialTimeout("unix", sock, 2*time.Second)
				if err != nil {
					return
				}
				req, _ := marshal(m("op", "poll", "id", waiter["id"], "wait", 15.0, "cancel_on_close", true))
				_, _ = conn.Write(append(req, '\n'))
				time.Sleep(30 * time.Millisecond)
				_ = conn.Close()
			}
		}()
	}

	wg.Wait()

	// Shutdown cleanly while bedside may still be blocked; must finish promptly with zero data loss!
	stopBegan := time.Now()
	cancel()
	stopped = true
	if err := <-served; err != nil {
		t.Fatalf("serveContext returned error: %v", err)
	}
	if took := time.Since(stopBegan); took > 3*time.Second {
		t.Fatalf("clean shutdown stalled: %v", took)
	}

	// Verify zero lost messages on reload.
	cCheck := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Measure:  func() Sample { return Sample{Available: 64 * GiB} },
		Capacity: func() (float64, int64) { return 8, 64 * GiB },
	})
	cCheck.stderr = func(string, ...any) {}
	if int64(len(cCheck.State.Messages)) < sentCount.Load() {
		t.Fatalf("lost messages across async flush/shutdown: saved=%d sent=%d", len(cCheck.State.Messages), sentCount.Load())
	}

	// Verify history rotated cleanly and every readable event is valid JSON.
	histPath := filepath.Join(dir, "history.jsonl")
	events := readHistory(0, histPath)
	if len(events) == 0 {
		t.Fatal("expected history events after storm shutdown")
	}
	if !windows {
		if _, err := os.Stat(histPath + ".1.zst"); err != nil {
			t.Fatalf("expected compressed .1.zst after Flush: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "agents.json")); err != nil {
		t.Fatalf("expected agents.json after Flush: %v", err)
	}

	// Verify no leaked goroutines after shutdown.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseG+4 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("leaked goroutines after storm shutdown: base=%d now=%d", baseG, runtime.NumGoroutine())
}

type halfCloseConn interface {
	net.Conn
	CloseWrite() error
}

func Test10WH_HalfClosedLongPollStillWaits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	served := make(chan error, 1)
	sock := filepath.Join(dir, "endpoint")
	if !windows {
		short, err := os.MkdirTemp("/tmp", "ac-hc-*")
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
	first, err := rawCall(m("op", "acquire", "agent", "a", "pid", pid, "cores", 2.0, "mem", 1.0, "label", "x"), sock)
	if err != nil {
		t.Fatal(err)
	}
	second, err := rawCall(m("op", "acquire", "agent", "b", "pid", pid, "cores", 2.0, "mem", 1.0, "label", "y"), sock)
	if err != nil {
		t.Fatal(err)
	}

	var conn net.Conn
	var req []byte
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
		req, _ = marshal(m("op", "poll", "id", second["id"], "wait", 15.0, "token", ep.Token))
	} else {
		conn, err = net.DialTimeout("unix", sock, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		req, _ = marshal(m("op", "poll", "id", second["id"], "wait", 15.0))
	}
	defer conn.Close()
	if _, err := conn.Write(req); err != nil {
		t.Fatal(err)
	}
	hc, ok := conn.(halfCloseConn)
	if !ok {
		t.Fatalf("conn %T does not support CloseWrite", conn)
	}
	if err := hc.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	type res struct {
		data []byte
		err  error
	}
	gotCh := make(chan res, 1)
	go func() {
		b, err := io.ReadAll(conn)
		gotCh <- res{b, err}
	}()

	time.Sleep(50 * time.Millisecond)
	if _, err := rawCall(m("op", "release", "id", first["id"], "agent", "a"), sock); err != nil {
		t.Fatal(err)
	}
	r := <-gotCh
	if r.err != nil {
		t.Fatalf("read half-closed reply: %v", r.err)
	}
	var reply map[string]any
	if err := json.Unmarshal(r.data, &reply); err != nil {
		t.Fatalf("unmarshal reply %q: %v", r.data, err)
	}
	if reply["state"] != "granted" {
		t.Fatalf("half-closed poll returned %v, want state=granted", reply)
	}
}

func Test10WH_DiskPoolRefreshBeforeAdmitPass(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	poolDir := filepath.Join(dir, "pool")
	slotA := filepath.Join(poolDir, "slotA")
	slotB := filepath.Join(poolDir, "slotB")
	_ = os.MkdirAll(slotA, 0o700)
	_ = os.MkdirAll(slotB, 0o700)

	writeManifest := func(slotPath string, mtime time.Time) {
		st := DiskPoolState{
			FS: "btrfs", Path: poolDir, Mount: poolDir,
			Slots: []*DiskSlot{{Name: "slot1", Path: slotPath, Size: 50 * GiB, State: "free"}},
		}
		raw, _ := json.Marshal(st)
		manifest := filepath.Join(poolDir, "pool.json")
		if err := os.WriteFile(manifest, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(manifest, mtime, mtime)
	}
	t0 := time.Now().Add(-10 * time.Second)
	writeManifest(slotA, t0)
	ptrRaw, _ := json.Marshal(diskPoolPointer{Path: poolDir})
	_ = os.WriteFile(filepath.Join(dir, "disk-pool.json"), ptrRaw, 0o600)

	now := 1_700_000_000.0
	mono := 1_000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:          func() float64 { return now },
		Mono:         func() float64 { return mono },
		Capacity:     func() (float64, int64) { return 4, 32 * GiB },
		Measure:      func() Sample { return Sample{Available: 32 * GiB} },
		Alive:        func(int) bool { return true },
		ProcessStart: func(int) string { return "s" },
	})
	c.stderr = func(string, ...any) {}

	pid := float64(os.Getpid())
	blocker := c.Handle(m("op", "acquire", "agent", "a", "pid", pid, "cores", 4.0, "mem", gib(1), "label", "block"))
	assertEq(t, blocker["state"], any("granted"))
	waiter := c.Handle(m("op", "acquire", "agent", "b", "pid", pid, "cores", 2.0, "mem", gib(1), "label", "wait", "disk_slot_size", float64(10*GiB)))
	assertEq(t, waiter["state"], any("waiting"))

	// Publish a new manifest pointing slot1 to slotB before any Tick() runs.
	writeManifest(slotB, t0.Add(5*time.Second))
	c.Handle(m("op", "release", "id", blocker["id"], "agent", "a", "code", 0.0))

	got := c.Handle(m("op", "poll", "id", waiter["id"]))
	assertEq(t, got["state"], any("granted"))
	assertEq(t, got["disk_slot_path"], any(slotB))
}

func Test10WH_MountOfProbeCapsInFlight(t *testing.T) {
	oldTimeout := MountTimeout
	MountTimeout = 10 * time.Millisecond
	t.Cleanup(func() { MountTimeout = oldTimeout })

	release := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	lookup := boundedMountOf(func(path string) string {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		<-release
		active.Add(-1)
		return "/hung"
	})

	const total = maxMountOfInFlight + 25
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			got := lookup(fmt.Sprintf("/hung/cwd-%d", idx))
			if got != "" {
				t.Errorf("expected empty mount on hung/capped path, got %q", got)
			}
		}(i)
	}
	wg.Wait()
	if got := int(maxActive.Load()); got > maxMountOfInFlight {
		close(release)
		t.Fatalf("in-flight hung mount lookups exceeded cap: got %d > %d", got, maxMountOfInFlight)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if active.Load() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("hung probe goroutines did not drain: active=%d", active.Load())
}

type trackingExitWatcher struct {
	mu        sync.Mutex
	watched   map[int]int
	unwatched map[int]int
}

func (w *trackingExitWatcher) watch(pid int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.watched == nil {
		w.watched = map[int]int{}
	}
	w.watched[pid]++
	return nil
}

func (w *trackingExitWatcher) unwatch(pid int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.unwatched == nil {
		w.unwatched = map[int]int{}
	}
	w.unwatched[pid]++
}

func (w *trackingExitWatcher) close() {}

func Test10WH_LockPostPruneAndTickUnwatch(t *testing.T) {
	t.Parallel()
	now := 1_700_000_000.0
	mono := 1_000.0
	deadPID := 999999
	livePID := os.Getpid()

	dir := t.TempDir()
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly: true,
		Now:        func() float64 { return now },
		Mono:       func() float64 { return mono },
		Capacity:   func() (float64, int64) { return 4, 32 * GiB },
		Measure:    func() Sample { return Sample{Available: 32 * GiB} },
		Alive:      func(pid int) bool { return pid == livePID },
		ProcessStart: func(pid int) string {
			if pid == livePID {
				return "live-start"
			}
			return "dead-start"
		},
	})
	c.stderr = func(string, ...any) {}
	tw := &trackingExitWatcher{}
	c.mu.Lock()
	c.exits = tw
	c.exitWatched = map[int]string{}
	c.mu.Unlock()

	// Post-prune must immediately reject/clear already-expired TTL and already-dead PID locks.
	c.Handle(m("op", "lock", "agent", "a", "name", "expired-lock", "ttl", -1.0))
	c.Handle(m("op", "lock", "agent", "a", "name", "dead-lock", "pid", float64(deadPID)))
	c.mu.Lock()
	if len(c.State.Locks) != 0 {
		c.mu.Unlock()
		t.Fatalf("expected expired/dead locks to be post-pruned, got %v", c.State.Locks)
	}
	c.mu.Unlock()

	// Live PID-backed lock with TTL registers an exit watch, and Tick() pruning it must unwatch immediately.
	r := c.Handle(m("op", "lock", "agent", "a", "name", "ttl-lock", "pid", float64(livePID), "ttl", 5.0))
	if r["error"] != nil {
		t.Fatalf("lock failed: %v", r)
	}
	c.mu.Lock()
	if c.exitWatched[livePID] != "live-start" {
		c.mu.Unlock()
		t.Fatalf("expected exit watch registered for PID %d", livePID)
	}
	c.mu.Unlock()

	// Advance clock past TTL and run Tick(); do NOT issue any RPC afterwards.
	now += 10.0
	mono += 10.0
	c.Tick()

	c.mu.Lock()
	_, stillWatched := c.exitWatched[livePID]
	c.mu.Unlock()
	tw.mu.Lock()
	unwatchCount := tw.unwatched[livePID]
	tw.mu.Unlock()
	if stillWatched || unwatchCount == 0 {
		t.Fatalf("Tick failed to unwatch pruned PID-backed lock: stillWatched=%v unwatchCount=%d", stillWatched, unwatchCount)
	}
}

func Test10WH_AsyncResizeInvalidatesPlanAndSnapshot(t *testing.T) {
	t.Parallel()
	now := 1_700_000_000.0
	mono := 1_000.0
	dir := t.TempDir()
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly:   true,
		Now:          func() float64 { return now },
		Mono:         func() float64 { return mono },
		Capacity:     func() (float64, int64) { return 8, 32 * GiB },
		Measure:      func() Sample { return Sample{Available: 32 * GiB} },
		Alive:        func(int) bool { return true },
		ProcessStart: func(int) string { return "s" },
		Resize:       func(string, float64) bool { return true },
	})
	c.stderr = func(string, ...any) {}
	c.coalesce = true
	c.resizeAsync = true

	c.Handle(m("op", "acquire", "agent", "a", "pid", float64(os.Getpid()),
		"cores", 2.0, "max_cores", 6.0, "resizable", true, "mem", gib(1), "label", "elastic-job", "expect", 600.0))
	c.mu.Lock()
	l1 := c.State.Leases[0]
	l1.Cores = 6
	l1.Scope = scopeFor(l1)
	l1.ScopeReady = true
	c.mu.Unlock()

	waiter := c.Handle(m("op", "acquire", "agent", "b", "pid", float64(os.Getpid()),
		"cores", 4.0, "mem", gib(1), "label", "waiter", "expect", 120.0))
	assertEq(t, waiter["state"], any("waiting"))

	// Warm roSnapshot and planLineCached within the current second.
	p1 := c.Handle(m("op", "poll", "id", waiter["id"]))
	assertEq(t, p1["state"], any("waiting"))

	c.mu.Lock()
	c.resizeJobs = nil
	delete(c.resizes, l1.ID)
	genBefore := c.stateGen
	res := c.resizeLease(l1, 4, "preempted", "shrink")
	if res != resizePending || len(c.resizeJobs) != 1 {
		c.mu.Unlock()
		t.Fatalf("expected pending resize job, got res=%v jobs=%d", res, len(c.resizeJobs))
	}
	job := c.resizeJobs[0]
	c.resizeJobs = nil
	c.mu.Unlock()

	// Complete async resizeJob within the SAME second (now unchanged).
	c.resizeJob(job)

	c.mu.Lock()
	genAfter := c.stateGen
	snap := c.roSnapshot()
	c.mu.Unlock()
	if genAfter <= genBefore {
		t.Fatalf("expected stateGen to advance after resizeJob: before=%d after=%d", genBefore, genAfter)
	}
	if len(snap.leases) != 2 {
		p2 := c.Handle(m("op", "poll", "id", waiter["id"]))
		assertEq(t, p2["state"], any("granted"))
	}
}

func Test10WH_PortProbeCollisionAndStickyRace(t *testing.T) {
	// Uses global portFreeFn: must not call t.Parallel().
	oldFn := portFreeFn
	t.Cleanup(func() { portFreeFn = oldFn })

	// Part A: 2-port request probes 20000 (free) then 20001 (busy).
	// A concurrent 1-port request arriving while 20000 is being probed must wait
	// and acquire 20000 instead of falsely failing with exhaustion.
	in20000 := make(chan struct{})
	proceed20000 := make(chan struct{})
	var blockOnce sync.Once
	portFreeFn = func(p int) bool {
		if p == 20000 {
			blockOnce.Do(func() {
				close(in20000)
				<-proceed20000
			})
			return true
		}
		return p != 20001
	}

	dir := t.TempDir()
	now := 1_700_000_000.0
	mono := 1_000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly:   true,
		Now:          func() float64 { return now },
		Mono:         func() float64 { return mono },
		Capacity:     func() (float64, int64) { return 4, 16 * GiB },
		Measure:      func() Sample { return Sample{Available: 16 * GiB} },
		Alive:        func(int) bool { return true },
		ProcessStart: func(int) string { return "s" },
	})
	c.stderr = func(string, ...any) {}
	c.config = &ElasticConfig{Ports: PortConfig{Low: 20000, High: 20001, Block: 1}}

	resA := make(chan reply, 1)
	go func() {
		resA <- c.Handle(m("op", "acquire", "agent", "a", "pid", float64(os.Getpid()),
			"cores", 1.0, "mem", gib(1), "label", "two-ports", "ports", 2.0))
	}()
	<-in20000

	resB := make(chan reply, 1)
	go func() {
		resB <- c.Handle(m("op", "acquire", "agent", "b", "pid", float64(os.Getpid()),
			"cores", 1.0, "mem", gib(1), "label", "one-port", "ports", 1.0))
	}()
	time.Sleep(30 * time.Millisecond)
	close(proceed20000)

	ra := <-resA
	rb := <-resB
	if ra["error"] == nil {
		t.Fatalf("expected 2-port request to fail with 20001 busy, got %v", ra)
	}
	if rb["error"] != nil || rb["port_base"] != 20000 {
		t.Fatalf("concurrent 1-port request should succeed on 20000, got %v", rb)
	}

	// Part B: two concurrent sticky opPorts requests for the same agent in a 1-block pool.
	inSticky := make(chan struct{})
	proceedSticky := make(chan struct{})
	var stickyOnce sync.Once
	portFreeFn = func(p int) bool {
		if p == 20000 {
			stickyOnce.Do(func() {
				close(inSticky)
				<-proceedSticky
			})
		}
		return true
	}
	c2 := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		MemoryOnly: true,
		Now:        func() float64 { return now },
		Mono:       func() float64 { return mono },
	})
	c2.stderr = func(string, ...any) {}
	c2.config = &ElasticConfig{Ports: PortConfig{Low: 20000, High: 20019, Block: 20}}

	s1 := make(chan reply, 1)
	s2 := make(chan reply, 1)
	go func() { s1 <- c2.Handle(m("op", "ports", "agent", "race", "count", 10.0)) }()
	<-inSticky
	go func() { s2 <- c2.Handle(m("op", "ports", "agent", "race")) }()
	time.Sleep(30 * time.Millisecond)
	close(proceedSticky)

	r1, r2 := <-s1, <-s2
	if r1["error"] != nil || r2["error"] != nil {
		t.Fatalf("sticky race should succeed for both callers: r1=%v r2=%v", r1, r2)
	}
	if r1["base"] != r2["base"] {
		t.Fatalf("sticky race returned different bases: r1=%v r2=%v", r1, r2)
	}
}

func Test10WH_PartialPreemptInvalidatesCache(t *testing.T) {
	t.Parallel()
	now := 1_700_000_000.0
	mono := 1_000.0
	c := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		MemoryOnly:   true,
		Now:          func() float64 { return now },
		Mono:         func() float64 { return mono },
		Capacity:     func() (float64, int64) { return 8, 32 * GiB },
		Measure:      func() Sample { return Sample{Available: 32 * GiB} },
		Alive:        func(int) bool { return true },
		ProcessStart: func(int) string { return "s" },
		Resize:       func(scope string, _ float64) bool { return scope != "" },
	})
	c.stderr = func(string, ...any) {}

	// Two elastic donors: donor1 (resizable 4->2) and donor2 (bad scope, becomes fixed on preempt).
	c.Handle(m("op", "acquire", "agent", "a", "project", "pa", "pid", float64(os.Getpid()),
		"cores", 2.0, "max_cores", 4.0, "resizable", true, "mem", gib(1), "label", "donor1", "expect", 600.0))
	c.Handle(m("op", "acquire", "agent", "b", "project", "pb", "pid", float64(os.Getpid()),
		"cores", 2.0, "max_cores", 4.0, "resizable", true, "mem", gib(1), "label", "donor2", "expect", 600.0))
	c.mu.Lock()
	d1, d2 := c.State.Leases[0], c.State.Leases[1]
	d1.Cores, d2.Cores = 4, 4
	d1.Scope, d1.ScopeReady = scopeFor(d1), true
	d2.Scope, d2.ScopeReady = "bad-scope", true
	c.mu.Unlock()

	// Head wants 4 cores (requires shrinking both donors). Preempt shrinks d1 (4->2),
	// tries d2 -> d2 becomes fixed -> preempt returns false!
	// Backfill candidate wants 2 cores (fits only because d1 was shrunk to 2!).
	head := c.Handle(m("op", "acquire", "agent", "c", "project", "pa", "pid", float64(os.Getpid()),
		"cores", 4.0, "mem", gib(1), "label", "head", "expect", 600.0))
	back := c.Handle(m("op", "acquire", "agent", "d", "project", "pa", "pid", float64(os.Getpid()),
		"cores", 2.0, "mem", gib(1), "label", "back", "expect", 60.0))

	assertEq(t, head["state"], any("waiting"))
	assertEq(t, back["state"], any("granted"))
}

func Test10WH_SidefileEmptyRewriteTruncatesAndDiskErrorRetries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := 1_700_000_000.0
	mono := 1_000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:  func() float64 { return now },
		Mono: func() float64 { return mono },
	})
	c.stderr = func(string, ...any) {}
	c.coalesce = true

	// Part A: post messages, flush, then trim all messages and verify messages.jsonl truncates to 0 bytes.
	c.Handle(m("op", "send", "agent", "a", "to", "b", "text", "hello"))
	c.flushState()
	msgPath := filepath.Join(dir, "messages.jsonl")
	st, err := os.Stat(msgPath)
	if err != nil || st.Size() == 0 {
		t.Fatalf("expected non-empty messages.jsonl, err=%v st=%v", err, st)
	}

	c.mu.Lock()
	c.State.Messages = nil
	c.side.msgRewrite = true
	c.dirty = true
	c.mu.Unlock()
	c.flushState()

	data, err := os.ReadFile(msgPath)
	if err != nil || len(data) != 0 {
		t.Fatalf("expected empty truncated messages.jsonl after rewrite, got len=%d err=%v", len(data), err)
	}

	// Part B: simulate temporary disk error by replacing messages.jsonl with a directory.
	_ = os.Remove(msgPath)
	if err := os.Mkdir(msgPath, 0o700); err != nil {
		t.Fatal(err)
	}
	c.Handle(m("op", "send", "agent", "a", "to", "b", "text", "msg-during-err"))
	c.flushState()

	c.mu.Lock()
	needRewrite := c.side.msgRewrite
	dirty := c.dirty
	c.mu.Unlock()
	if !needRewrite || !dirty {
		t.Fatalf("expected msgRewrite=true and dirty=true after failed sidefile write, got rewrite=%v dirty=%v", needRewrite, dirty)
	}

	// Clear the obstacle, send one more message, flush, and reload from disk.
	_ = os.Remove(msgPath)
	c.Handle(m("op", "send", "agent", "a", "to", "b", "text", "msg-after-recover"))
	c.flushState()

	c2 := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:  func() float64 { return now },
		Mono: func() float64 { return mono },
	})
	c2.stderr = func(string, ...any) {}
	if len(c2.State.Messages) != 2 {
		t.Fatalf("expected 2 recovered messages after transient disk error, got %d", len(c2.State.Messages))
	}
}
