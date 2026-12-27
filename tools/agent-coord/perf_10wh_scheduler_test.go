package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// benchCoord10WH builds a realistic large-scale Coordinator for 10WH tests:
// H running holders, Q queued requests, L learned labels (with run/mem/cpu samples).
func benchCoord10WH(tb testing.TB, holders, queued, learnedLabels int, unseenHolders, withDiskPool bool) *Coordinator {
	tb.Helper()
	dir := tb.TempDir()
	now := 1_700_000_000.0
	mono := 1_000_000.0
	tTrue := true
	t, _ := tb.(*testing.T)
	f := &fixture{
		t:         t,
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
		c.signalWG.Wait()
		c.Flush()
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

	// Churn 500 ephemeral locks in memory, then save state once.
	f.c.memoryOnly = true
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
	f.c.memoryOnly = false
	f.c.mu.Lock()
	f.c.save()
	f.c.mu.Unlock()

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
	t.Cleanup(func() { c.signalWG.Wait(); c.Flush() })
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

	// 6. Churn 500 ephemeral locks in memory, then save state before inspecting.
	f.c.memoryOnly = true
	lastEph := map[string]int64{}
	for i := 0; i < 500; i++ {
		now += 0.01 // stays within cooling-lock's 30s delay (total +5s)
		name := fmt.Sprintf("eph-%04d", i)
		r := f.c.Handle(lockReq("a", name))
		lastEph[name] = r["gen"].(int64)
		f.c.Handle(m("op", "unlock", "agent", "a", "name", name))
	}
	f.c.memoryOnly = false
	f.c.mu.Lock()
	f.c.save()
	f.c.mu.Unlock()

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
	t.Cleanup(func() { cOld.signalWG.Wait(); cOld.Flush() })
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
	t.Cleanup(func() { cCheck.signalWG.Wait(); cCheck.Flush() })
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
	t.Cleanup(func() { c.signalWG.Wait(); c.Flush() })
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
	t.Cleanup(func() { c.signalWG.Wait(); c.Flush() })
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
	t.Cleanup(func() { c.signalWG.Wait(); c.Flush() })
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
	t.Cleanup(func() { c.signalWG.Wait(); c.Flush() })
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
	t.Cleanup(func() { c2.signalWG.Wait(); c2.Flush() })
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
	t.Cleanup(func() { c.signalWG.Wait(); c.Flush() })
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
	t.Cleanup(func() { c.signalWG.Wait(); c.Flush() })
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
	t.Cleanup(func() { c2.signalWG.Wait(); c2.Flush() })
	c2.stderr = func(string, ...any) {}
	if len(c2.State.Messages) != 2 {
		t.Fatalf("expected 2 recovered messages after transient disk error, got %d", len(c2.State.Messages))
	}
}
