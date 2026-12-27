package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newBenchCoordinator(tb testing.TB, cores float64, mem int64, now float64) *Coordinator {
	tb.Helper()
	dir := tb.TempDir()
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		HistoryFile:  "",
		Measure:      func() Sample { return Sample{VMs: []VM{}, Busy: 0, Available: mem} },
		Capacity:     func() (float64, int64) { return cores, mem },
		CPUSeconds:   func(int) (float64, bool) { return 0, false },
		Footprint:    func(int) int64 { return 0 },
		TreePIDs:     func(pid int) []int { return []int{pid} },
		ScopeMemory:  func(int) (int64, *int64, bool) { return 0, nil, false },
		GPUSample:    func() (float64, bool) { return 0, false },
		Alive:        func(int) bool { return true },
		ProcessStart: func(pid int) string { return "bench-" + strconv.Itoa(pid) },
		JobTelemetry: ptr(false),
		Resize:       func(string, float64) bool { return true },
		Now:          func() float64 { return now },
		Mono:         func() float64 { return now },
	})
	c.stderr = func(string, ...any) {}
	c.available = ptr(mem)
	return c
}

func setupBackfillStorm(tb testing.TB, numLeases, numQueue int, totalCores float64) *Coordinator {
	tb.Helper()
	now := 100000.0
	c := newBenchCoordinator(tb, totalCores, 512*GiB, now)
	projects := []string{"projA", "projB", "projC", "projD", "projE"}
	perLease := totalCores / float64(numLeases)
	if perLease < 2 {
		perLease = 2
	}
	for i := range numLeases {
		p := projects[i%len(projects)]
		id := fmt.Sprintf("L%d", i+1)
		pid := 20000 + i
		x := &Lease{
			ID:           id,
			Agent:        p,
			Label:        "work",
			Project:      p,
			Repo:         p,
			Client:       ClientVersion,
			PID:          pid,
			Cores:        perLease,
			MinCores:     1,
			MaxCores:     perLease * 2,
			Mem:          GiB,
			Elastic:      true,
			ScopeReady:   true,
			Granted:      ptr(now - 600),
			Asked:        now - 600,
			Expect:       3600,
			ExpectSource: "explicit",
		}
		x.Scope = scopeFor(x)
		c.State.Leases = append(c.State.Leases, x)
	}
	// Head waits for more cores than even shrinking every elastic lease to MinCores=1 can free.
	headNeed := totalCores - float64(numLeases) + 4
	head := &Lease{
		ID:           "Q0",
		Agent:        "headproj",
		Label:        "big-head",
		Project:      "headproj",
		Repo:         "headproj",
		Client:       ClientVersion,
		PID:          30000,
		Cores:        headNeed,
		Mem:          GiB,
		Asked:        now - 10,
		HeadSince:    ptr(now - 10),
		Expect:       3600,
		ExpectSource: "explicit",
	}
	c.State.Queue = append(c.State.Queue, head)
	for i := 1; i < numQueue; i++ {
		p := projects[i%len(projects)]
		id := fmt.Sprintf("Q%d", i)
		q := &Lease{
			ID:           id,
			Agent:        p,
			Label:        "q-job",
			Project:      p,
			Repo:         p,
			Client:       ClientVersion,
			PID:          30000 + i,
			Cores:        4,
			MaxCores:     8,
			MinCores:     4,
			Elastic:      true,
			Mem:          GiB,
			Asked:        now - 5,
			Expect:       7200, // longer than head's projected start -> would delay head
			ExpectSource: "explicit",
		}
		if i%4 == 0 {
			// Also include requests whose own MIN exceeds what shrinking all donors can free.
			q.Cores = totalCores - float64(numLeases) + 2
			q.MaxCores = 0
			q.MinCores = 0
			q.Elastic = false
		}
		c.State.Queue = append(c.State.Queue, q)
	}
	// Prime initial projection/reason once as on a steady tick.
	c.admit()
	return c
}

func Benchmark10WHW2_BackfillStorm_L25_Q25_C100(b *testing.B) {
	c := setupBackfillStorm(b, 25, 25, 100)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		c.admit()
	}
}

func Benchmark10WHW2_BackfillStorm_L50_Q100_C200(b *testing.B) {
	c := setupBackfillStorm(b, 50, 100, 200)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		c.admit()
	}
}

func setupGrantSizeBench(tb testing.TB, numLeases, numQueue int, totalCores float64) (*Coordinator, *Lease) {
	tb.Helper()
	now := 100000.0
	c := newBenchCoordinator(tb, totalCores, 512*GiB, now)
	c.cpuOvercommit = 2.0
	c.cpuPSI = ptr(0.0)
	c.busy = 150
	for i := range numLeases {
		p := fmt.Sprintf("p%d", i%5)
		id := fmt.Sprintf("L%d", i+1)
		x := &Lease{
			ID:      id,
			Agent:   p,
			Label:   "run",
			Project: p,
			Repo:    p,
			Client:  ClientVersion,
			PID:     20000 + i,
			Cores:   1,
			Mem:     GiB,
			Granted: ptr(now - 600),
			Asked:   now - 600,
		}
		c.State.Leases = append(c.State.Leases, x)
	}
	req := &Lease{
		ID:       "Q0",
		Agent:    "newproj",
		Label:    "elastic-big",
		Project:  "newproj",
		Repo:     "newproj",
		Client:   ClientVersion,
		PID:      30000,
		Cores:    1,
		MinCores: 1,
		MaxCores: totalCores,
		Elastic:  true,
		Shared:   true,
		Mem:      GiB,
		Asked:    now,
	}
	c.State.Queue = append(c.State.Queue, req)
	for i := 1; i < numQueue; i++ {
		// Queued items waiting for memory (not CPU), forcing grantSize's queue scan
		// to evaluate why(x) past locks/disk/pressure/usage for all 199 waiters.
		c.State.Queue = append(c.State.Queue, &Lease{
			ID:      fmt.Sprintf("Q%d", i),
			Agent:   "newproj",
			Label:   "waiter",
			Project: "newproj",
			Repo:    "newproj",
			Client:  ClientVersion,
			PID:     30000 + i,
			Cores:   2,
			Mem:     500 * GiB,
			Asked:   now,
		})
	}
	return c, req
}

func Benchmark10WHW2_GrantSize_L50_Q200_C256(b *testing.B) {
	c, req := setupGrantSizeBench(b, 50, 200, 256)
	b.ReportAllocs()
	b.ResetTimer()
	var sink float64
	for range b.N {
		sink = c.grantSize(req)
	}
	_ = sink
}

func setupEvenOutBench(tb testing.TB, numLeases int, totalCores float64) (*Coordinator, []*Lease, []float64, []float64, float64) {
	tb.Helper()
	now := 100000.0
	c := newBenchCoordinator(tb, totalCores, 512*GiB, now)
	c.memoryOnly = true
	elastic := make([]*Lease, 0, numLeases)
	initCores := make([]float64, numLeases)
	initResized := make([]float64, numLeases)
	// 5 projects, equal weight -> fair share = totalCores/5 = 80 each.
	// Project 0 holds 60 leases (30 settled at 5 cores = 150, 30 unsettled at 5 cores = 150 -> total 300, far over share 80).
	// Projects 1..4 hold 10 leases each at 2.5 cores -> 25 each, under share 80, busy & settled.
	for i := range numLeases {
		var p string
		var cores, maxCores, resizedAt float64
		if i < 60 {
			p = "over0"
			cores = 5
			maxCores = 8
			if i < 30 {
				resizedAt = now - 300 // settled donor
			} else {
				resizedAt = now - 5 // unsettled, cannot donate
			}
		} else {
			p = fmt.Sprintf("under%d", (i-60)/10+1)
			cores = 2
			maxCores = 16
			resizedAt = now - 300 // settled taker
		}
		id := fmt.Sprintf("L%d", i+1)
		x := &Lease{
			ID:         id,
			Agent:      p,
			Label:      "work",
			Project:    p,
			Repo:       p,
			Client:     ClientVersion,
			PID:        20000 + i,
			Cores:      cores,
			MinCores:   1,
			MaxCores:   maxCores,
			Mem:        GiB,
			Elastic:    true,
			ScopeReady: true,
			Granted:    ptr(now - 600),
			ResizedAt:  ptr(resizedAt),
			Asked:      now - 600,
		}
		x.Scope = scopeFor(x)
		c.State.Leases = append(c.State.Leases, x)
		c.rawCores[x.ID] = cores // 100% busy
		elastic = append(elastic, x)
		initCores[i] = cores
		initResized[i] = resizedAt
	}
	return c, elastic, initCores, initResized, now
}

func Benchmark10WHW2_EvenOut_L100_C400(b *testing.B) {
	c, elastic, initCores, initResized, now := setupEvenOutBench(b, 100, 400)
	warming := map[*Lease]bool{}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for i, x := range elastic {
			x.Cores = initCores[i]
			x.ResizedAt = ptr(initResized[i])
			x.ResizeFailures = 0
			x.ResizeRetryAt = 0
		}
		c.evenOut(elastic, warming, now)
	}
}

func Benchmark10WHW2_RunResizer_25Fast_1Stalled(b *testing.B) {
	for range b.N {
		b.StopTimer()
		now := 100000.0
		c := newBenchCoordinator(b, 200, 512*GiB, now)
		c.resizeAsync = true
		var stalledScope string
		c.resize = func(scope string, cores float64) bool {
			if scope == stalledScope {
				time.Sleep(300 * time.Millisecond)
			} else {
				time.Sleep(20 * time.Millisecond)
			}
			return true
		}
		for i := range 26 {
			id := fmt.Sprintf("L%d", i+1)
			x := &Lease{
				ID:         id,
				Agent:      "a",
				Label:      "work",
				Project:    "a",
				Repo:       "a",
				Client:     ClientVersion,
				PID:        20000 + i,
				Cores:      6,
				MinCores:   1,
				MaxCores:   8,
				Mem:        GiB,
				Elastic:    true,
				ScopeReady: true,
				Granted:    ptr(now - 600),
			}
			x.Scope = scopeFor(x)
			if i == 0 {
				stalledScope = x.Scope
			}
			c.State.Leases = append(c.State.Leases, x)
		}
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.runResizer(done)
		}()

		b.StartTimer()
		c.mu.Lock()
		for _, x := range c.State.Leases {
			c.resizeLease(x, 2, "preempted", "bench")
		}
		c.mu.Unlock()
		for {
			c.mu.Lock()
			rem := len(c.resizes) + len(c.resizeJobs)
			c.mu.Unlock()
			if rem == 0 {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		b.StopTimer()
		close(done)
		wg.Wait()
	}
}

func setupAdoptTreeBench(tb testing.TB, totalProcs, inGroup int) (procInfo, string) {
	tb.Helper()
	dir := tb.TempDir()
	procDir := filepath.Join(dir, "proc")
	cgDir := filepath.Join(dir, "cgroup")
	group := "/user.slice/user-1000.slice/user@1000.service/app.slice/tmux-spawn-1.scope"
	otherGroup := "/user.slice/user-1000.slice/user@1000.service/app.slice/other.scope"

	add := func(pid, ppid int, comm, g string) {
		pdir := filepath.Join(procDir, strconv.Itoa(pid))
		_ = os.MkdirAll(pdir, 0o755)
		stat := fmt.Sprintf("%d (%s) S %d %d %d 0 0 0\n", pid, comm, ppid, ppid, ppid)
		_ = os.WriteFile(filepath.Join(pdir, "stat"), []byte(stat), 0o644)
		_ = os.WriteFile(filepath.Join(pdir, "cgroup"), []byte("0::"+g+"\n"), 0o644)
	}

	var groupPIDs []byte
	add(1, 0, "systemd", "/init.scope")
	rootPID := 300
	for i := range inGroup {
		pid := rootPID + i
		ppid := rootPID
		if i == 0 {
			ppid = 1
		}
		add(pid, ppid, "worker", group)
		groupPIDs = append(groupPIDs, strconv.Itoa(pid)...)
		groupPIDs = append(groupPIDs, '\n')
	}
	for pid := 1000; pid < 1000+totalProcs-inGroup; pid++ {
		add(pid, 1, "other", otherGroup)
	}

	gpath := filepath.Join(cgDir, filepath.FromSlash(group[1:]))
	_ = os.MkdirAll(gpath, 0o755)
	_ = os.WriteFile(filepath.Join(gpath, "cgroup.procs"), groupPIDs, 0o644)

	oldProc, oldCg := agentProcRoot, CgroupRoot
	agentProcRoot, CgroupRoot = procDir, cgDir
	tb.Cleanup(func() {
		agentProcRoot, CgroupRoot = oldProc, oldCg
	})
	return procInfo{pid: rootPID, ppid: 1, sid: 1, comm: "worker"}, group
}

func Benchmark10WHW2_AdoptTree_2000Procs_5InGroup(b *testing.B) {
	root, group := setupAdoptTreeBench(b, 2000, 5)
	b.ReportAllocs()
	b.ResetTimer()
	var sink []int
	for range b.N {
		sink = adoptTree(root, group)
	}
	if len(sink) != 5 {
		b.Fatalf("adoptTree returned %d pids, want 5", len(sink))
	}
}

func Benchmark10WHW2_CheckSignal_Batch500(b *testing.B) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	start := processIdentity(pid)
	if start == "" {
		b.Fatal("empty processIdentity for child")
	}
	if err := checkSignal(pid, start); err != nil {
		b.Fatalf("warmup checkSignal: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for range 500 {
			if err := checkSignal(pid, start); err != nil {
				b.Fatalf("checkSignal failed: %v", err)
			}
		}
	}
}

// ---------------------------------------------------------------- differential & bad-condition tests

func Test10WHW2_WhyKindOnlyMatchesWhy(t *testing.T) {
	t.Parallel()
	now := 100000.0
	c := newBenchCoordinator(t, 16, 32*GiB, now)
	c.available = ptr(24 * GiB)
	c.cpuOvercommit = 1.5
	c.cpuPSI = ptr(2.0)

	// Populate diverse running leases: elastic, warming, headroom, idle exclusive-lock.
	c.State.Leases = []*Lease{
		{ID: "L1", Agent: "a", Project: "a", Repo: "a", Client: ClientVersion, PID: 101, Cores: 4, MinCores: 1, MaxCores: 8, Elastic: true, Mem: 4 * GiB, Granted: ptr(now - 600)},
		{ID: "L2", Agent: "b", Project: "b", Repo: "b", Client: ClientVersion, PID: 102, Cores: 4, Mem: 4 * GiB, Granted: ptr(now - 5)}, // warming
		{ID: "L3", Agent: "c", Project: "c", Repo: "c", Client: ClientVersion, PID: 103, Cores: 2, Headroom: 2, Mem: 2 * GiB, Granted: ptr(now - 600)},
		{ID: "L4", Agent: "d", Project: "d", Repo: "d", Client: ClientVersion, PID: 104, Cores: 2, ExclusiveLocks: []string{"gpu"}, Mem: 2 * GiB, Granted: ptr(now - 600),
			ExclusiveUsage: map[string]*Usage{"gpu": {Since: now - 3600, SampleAt: ptr(now), IdleSince: ptr(now - ExclusiveIdleAfter - 10)}}},
	}
	c.State.Locks["gpu"] = &Lock{Agent: "d", Since: now - 600}
	c.busy = 10

	probes := []*Lease{
		{ID: "P1", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 1, Mem: 512 * MiB},                              // small fit
		{ID: "P2", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 20, Mem: GiB},                                   // too-big cores
		{ID: "P3", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 1, Mem: 64 * GiB},                               // too-big mem
		{ID: "P4", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 1, Mem: GiB, Exclusive: true},                   // exclusive
		{ID: "P5", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 1, Mem: GiB, Locks: []string{"gpu"}},            // lock
		{ID: "P6", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 10, Mem: GiB},                                   // cores
		{ID: "P7", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 1, Mem: 25 * GiB},                               // mem
		{ID: "P8", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 1, Mem: 19 * GiB},                               // available
		{ID: "P9", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 3, Mem: GiB, Headroom: 2},                       // headroom
		{ID: "P10", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 2, Mem: GiB, Shared: true, Asked: now},         // shared
		{ID: "P11", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 8, Mem: GiB, IO: true},                         // IO
		{ID: "P12", Agent: "x", Project: "x", Repo: "x", Client: ClientVersion, Cores: 2, Mem: GiB, Disk: map[string]int64{"/z": 10}}, // disk
	}

	// Test under normal state, memory pressure, IO pressure, and idle exclusive holder.
	scenarios := []struct {
		name  string
		setup func()
	}{
		{"normal", func() { c.pressure = nil }},
		{"mem_pressure", func() { c.pressure = &HostPressure{Memory: &PSI{Some10: 15}} }},
		{"io_pressure", func() { c.pressure = &HostPressure{IO: &PSI{Full10: 25}} }},
		{"idle_exclusive", func() {
			c.pressure = nil
			c.State.Leases = append(c.State.Leases, &Lease{
				ID: "LEX", Agent: "e", Project: "e", Repo: "e", Client: ClientVersion, PID: 105,
				Cores: 2, Mem: GiB, Exclusive: true, Granted: ptr(now - 3600),
				ExclusiveUsage: map[string]*Usage{"machine": {Since: now - 3600, SampleAt: ptr(now), IdleSince: ptr(now - ExclusiveIdleAfter - 10)}},
			})
		}},
	}
	for _, sc := range scenarios {
		sc.setup()
		ws := c.newWhySnap()
		for _, p := range probes {
			want, _ := c.why(p)
			gotSingle := c.whyKindOnly(p)
			gotSnap := c.whyKindOnlySnap(p, ws)
			if gotSingle != want || gotSnap != want {
				t.Fatalf("scenario=%s probe=%s: why=%q whyKindOnly=%q whyKindOnlySnap=%q",
					sc.name, p.ID, want, gotSingle, gotSnap)
			}
		}
	}
}

func Test10WHW2_GrantSizeBinarySearchMatchesLinear(t *testing.T) {
	t.Parallel()
	linearRef := func(c *Coordinator, req *Lease) float64 {
		low, high := req.Cores, req.MaxCores
		if high <= low || !req.Elastic {
			return low
		}
		waiting, waitingNeed := 0.0, 0.0
		for _, x := range c.State.Queue {
			if x == req {
				continue
			}
			if kind, _ := c.why(x); kind == "" || isCPUWait(kind) {
				waiting += c.cpuClaim(x)
				waitingNeed += c.cpuNeed(x)
			}
		}
		room := c.grantedRoom() - waiting
		spare := room
		if cores, _ := c.capacity(); c.cpuLimit(req) > cores {
			used, _ := c.usage(nil)
			free := cores + c.eps() - used - waitingNeed
			room = math.Max(room, free+c.cpuLimit(req)-cores)
			spare = math.Max(spare, free)
		}
		target := c.target(req)
		if !req.atMin && !c.otherProjectWaits(req) {
			target = math.Max(target, math.Min(high, math.Floor(spare-c.config.GrowMargin+StepSlack)))
		}
		limit := math.Min(target, room)
		for size := math.Floor(limit + StepSlack); size > math.Floor(low); size-- {
			if size > low && c.fitsAtSize(req, size) {
				return size
			}
		}
		return low
	}

	for _, low := range []float64{1, 1.5, 2, 4, 15.5} {
		for _, busy := range []float64{0, 12, 24, 30} {
			for _, shared := range []bool{false, true} {
				for _, over := range []float64{1.0, 2.0} {
					now := 100000.0
					c := newBenchCoordinator(t, 32, 64*GiB, now)
					c.busy = busy
					c.cpuOvercommit = over
					if over > 1 {
						c.cpuPSI = ptr(0.0)
					}
					c.State.Leases = []*Lease{
						{ID: "L1", Agent: "a", Project: "a", Repo: "a", Client: ClientVersion, PID: 101, Cores: 4, Mem: GiB, Granted: ptr(now - 600)},
					}
					req := &Lease{
						ID: "Q0", Agent: "b", Project: "b", Repo: "b", Client: ClientVersion,
						PID: 201, Cores: low, MinCores: low, MaxCores: 32, Elastic: true, Shared: shared,
						Mem: GiB, Asked: now,
					}
					c.State.Queue = []*Lease{req}
					got := c.grantSize(req)
					want := linearRef(c, req)
					if got != want {
						t.Fatalf("low=%g busy=%g shared=%v over=%g: grantSize=%g want=%g",
							low, busy, shared, over, got, want)
					}
				}
			}
		}
	}
}

func Test10WHW2_PlanPreservesHeadStartEarlierEdgeCase(t *testing.T) {
	t.Parallel()
	// Subtle edge case: req fits at its MIN once L2 shrinks slightly, yet
	// leavesRoom(req, head, lockWait) is still false because head+req need
	// more cores than remain. Shrinking L2 further (within req's fair share!)
	// makes leavesRoom true! plan's max-shrink check must NOT bail out falsely.
	f := newEfix(t)
	f.cores = 12
	// 4 projects -> fair share = 12/4 = 3 cores each.
	// L1 holds lock "db" with 2 cores; L2 is elastic 2:8 holding 8 cores (surplus 6).
	l1 := f.ask(2, 0, "p1", m("locks", []any{"db"}, "expect", 600.0))
	l2 := f.ask(2, 8, "p2", m("expect", 3600.0))
	assertEq(t, f.lease(l2).Cores, 8.0)
	f.later(10)
	// Head waits ONLY for lock "db", needs 7 cores.
	// req asks for 3 cores (within p4's fair share of 3):
	//   - At L2=8: L1(2)+L2(8)+req(3)=13 > 12 -> req waits for CPU.
	//   - After shrinking L2 to 7: req(3) fits (2+7+3=12), yet leavesRoom is FALSE (L2(7)+head(7)+req(3)=17 > 12).
	//   - Shrinking L2 down to its MIN=2: L2(2)+head(7)+req(3)=12 <= 12 -> leavesRoom TRUE!
	head := f.ask(7, 0, "p3", m("locks", []any{"db"}))
	assertState(t, head, "waiting")
	req := f.ask(3, 0, "p4")
	assertEq(t, f.stateOf(req), "granted")
	assertEq(t, f.lease(l2).Cores, 2.0)
	_ = l1
}

func Test10WHW2_BackfillPassWindowLockOrderAndUnfairWarning(t *testing.T) {
	t.Parallel()
	f := newEfix(t)
	f.cores = 12
	// Fixed 11-core hog in project "a" + small elastic lease in project "e" so elasticInvolved=true.
	f.ask(11, 0, "a", m("agent", "hog", "running", true))
	f.busy, f.c.busy = 11, 11
	head := f.ask(4, 0, "h")
	assertState(t, head, "waiting")
	// Advance past BackfillPassWindow so non-tiny requests are blocked by expired pass window.
	f.now += BackfillPassWindow + 10
	// Queued non-tiny MIN:MAX request in project "b": blocked by expired pass window
	// (mayPassBlockedWithoutCPU == true), yet must still emit the unfair warning once!
	late := f.ask(4, 6, "b")
	assertState(t, late, "waiting")
	if len(eventsOf(f.history(), "unfair")) == 0 {
		t.Fatal("expected unfair event even when skipped by mayPassBlockedWithoutCPU")
	}
}

func Test10WHW2_EvenOutDifferentialEquivalence(t *testing.T) {
	t.Parallel()
	// Reference naive evenOut matching the original algorithm.
	naiveEvenOut := func(c *Coordinator, elastic []*Lease, warming map[*Lease]bool, now float64) bool {
		projects := c.projects()
		if len(projects) < 2 {
			return false
		}
		shares := c.shares(projects)
		held := map[string]float64{}
		for p, e := range projects {
			held[p] = e.held
		}
		factor := c.fairFactors(projects)
		order := append([]*Lease{}, elastic...)
		sort.SliceStable(order, func(i, j int) bool {
			pi, pj := c.project(order[i]), c.project(order[j])
			if held[pi]/c.weight(pi) != held[pj]/c.weight(pj) {
				return held[pi]/c.weight(pi) < held[pj]/c.weight(pj)
			}
			return factor[pi] > factor[pj]
		})
		changed := false
		for _, x := range order {
			mine := c.project(x)
			own, measured := c.rawCores[x.ID]
			if !c.resizable(x) || warming[x] || !measured || own < c.config.GrowDemand*x.Cores ||
				x.Cores >= x.MaxCores || !c.settled(x, now) {
				continue
			}
			want := math.Floor(math.Min(x.MaxCores-x.Cores, shares[mine]-held[mine]) + 1e-9)
			taken := map[*Lease]float64{}
			total := 0.0
			for total < want {
				var y *Lease
				spare := func(d *Lease) float64 { return d.Cores - taken[d] - d.MinCores }
				over := func(d *Lease) float64 { p := c.project(d); return held[p] - shares[p] }
				for _, d := range elastic {
					if c.project(d) == mine || !c.resizable(d) || spare(d) < 1-1e-9 || over(d) < 1-1e-9 || !c.settled(d, now) {
						continue
					}
					if y == nil || over(d) > over(y) || (over(d) == over(y) && (factor[c.project(d)] < factor[c.project(y)] ||
						(factor[c.project(d)] == factor[c.project(y)] && spare(d) > spare(y)))) {
						y = d
					}
				}
				if y == nil {
					break
				}
				taken[y]++
				total++
				held[c.project(y)]--
			}
			gain := 0.0
			for _, y := range elastic {
				n, ok := taken[y]
				if !ok {
					continue
				}
				switch c.resizeLease(y, y.Cores-n, "preempted", fmt.Sprintf("rebalanced: fair share for project %s (lease %s)", mine, x.ID)) {
				case resizeDone:
					gain += n
				case resizeFailed:
					held[c.project(y)] += n
				}
				changed = true
			}
			if gain > 0 {
				if c.resizeLease(x, x.Cores+gain, "grew", "grew: fair share for project "+mine) == resizeDone {
					held[mine] += gain
				}
				changed = true
			}
		}
		return changed
	}

	c1, e1, _, _, now := setupEvenOutBench(t, 100, 400)
	c2, e2, _, _, _ := setupEvenOutBench(t, 100, 400)
	// Inject a failing donor scope and unequal weights to test failure rollback + tie breaking.
	c1.config.Projects["under1"] = 2
	c2.config.Projects["under1"] = 2
	failScope := e1[3].Scope
	var log1, log2 []string
	c1.resize = func(scope string, cores float64) bool {
		log1 = append(log1, fmt.Sprintf("%s=%.0f", scope, cores))
		return scope != failScope
	}
	c2.resize = func(scope string, cores float64) bool {
		log2 = append(log2, fmt.Sprintf("%s=%.0f", scope, cores))
		return scope != failScope
	}

	got1 := c1.evenOut(e1, map[*Lease]bool{}, now)
	got2 := naiveEvenOut(c2, e2, map[*Lease]bool{}, now)
	if got1 != got2 {
		t.Fatalf("changed mismatch: got %v want %v", got1, got2)
	}
	if !reflect.DeepEqual(log1, log2) {
		t.Fatalf("resize sequence mismatch:\ngot:  %v\nwant: %v", log1, log2)
	}
	for i := range e1 {
		if e1[i].Cores != e2[i].Cores {
			t.Fatalf("lease %s cores=%g want=%g", e1[i].ID, e1[i].Cores, e2[i].Cores)
		}
	}
}

func Test10WHW2_RunResizerParallelStalledIsolationAndShutdown(t *testing.T) {
	t.Parallel()
	now := 100000.0
	c := newBenchCoordinator(t, 200, 512*GiB, now)
	c.resizeAsync = true
	c.memoryOnly = true

	var active atomic.Int32
	var maxActive atomic.Int32
	var fastDone atomic.Int32
	allFastDone := make(chan struct{})
	var stalledScope string

	c.resize = func(scope string, cores float64) bool {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)
		if scope == stalledScope {
			time.Sleep(300 * time.Millisecond)
			return true
		}
		time.Sleep(20 * time.Millisecond)
		if fastDone.Add(1) == 25 {
			close(allFastDone)
		}
		return true
	}

	for i := range 26 {
		x := &Lease{
			ID:         fmt.Sprintf("L%d", i+1),
			Agent:      "a",
			Label:      "work",
			Project:    "a",
			Repo:       "a",
			Client:     ClientVersion,
			PID:        20000 + i,
			Cores:      6,
			MinCores:   1,
			MaxCores:   8,
			Elastic:    true,
			ScopeReady: true,
			Granted:    ptr(now - 600),
		}
		x.Scope = scopeFor(x)
		if i == 0 {
			stalledScope = x.Scope
		}
		c.State.Leases = append(c.State.Leases, x)
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.runResizer(done)
	}()

	start := time.Now()
	c.mu.Lock()
	for _, x := range c.State.Leases {
		c.resizeLease(x, 2, "preempted", "parallel-test")
	}
	c.mu.Unlock()

	select {
	case <-allFastDone:
		elapsedFast := time.Since(start)
		// Stalled scope is 300ms; 25 fast scopes @20ms must finish well before it on 8 workers.
		if elapsedFast >= 250*time.Millisecond {
			t.Fatalf("25 fast scopes took %v (blocked by 300ms stalled scope?)", elapsedFast)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for 25 fast scopes")
	}

	// Wait for stalled scope too.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		rem := len(c.resizes) + len(c.resizeJobs)
		c.mu.Unlock()
		if rem == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if peak := maxActive.Load(); peak > resizeWorkers {
		t.Fatalf("exceeded bounded worker pool: peak=%d > %d", peak, resizeWorkers)
	}
	close(done)
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.State.Leases {
		if x.Cores != 2 {
			t.Fatalf("lease %s cores=%g, want 2", x.ID, x.Cores)
		}
	}
}

func Test10WHW2_AdoptTreeFastPathFallbacksAndCrossCgroup(t *testing.T) {
	root, group := setupAdoptTreeBench(t, 200, 5)
	// Add a cross-cgroup chain: root(300, group) -> mid(350, other) -> leaf(351, group).
	otherGroup := "/user.slice/user-1000.slice/user@1000.service/leases.slice/agent-coord-L1-350.scope"
	addProc := func(pid, ppid int, g string) {
		pdir := filepath.Join(agentProcRoot, strconv.Itoa(pid))
		_ = os.MkdirAll(pdir, 0o755)
		_ = os.WriteFile(filepath.Join(pdir, "stat"), []byte(fmt.Sprintf("%d (x) S %d %d %d 0 0 0\n", pid, ppid, ppid, ppid)), 0o644)
		_ = os.WriteFile(filepath.Join(pdir, "cgroup"), []byte("0::"+g+"\n"), 0o644)
	}
	addProc(350, root.pid, otherGroup)
	addProc(351, 350, group)
	cgProcs := filepath.Join(CgroupRoot, filepath.FromSlash(group[1:]), "cgroup.procs")
	oldData, err := os.ReadFile(cgProcs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cgProcs, append(oldData, []byte("351\n")...), 0o644); err != nil {
		t.Fatal(err)
	}

	gotFast := adoptTree(root, group)
	want := []int{300, 301, 302, 303, 304, 351}
	if !reflect.DeepEqual(gotFast, want) {
		t.Fatalf("adoptTree fast path = %v, want %v", gotFast, want)
	}

	// Corrupt/stale cgroup.procs missing root.pid -> must fall back cleanly to full scan.
	if err := os.WriteFile(cgProcs, []byte("99999\nbogus\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotCorrupt := adoptTree(root, group)
	if !reflect.DeepEqual(gotCorrupt, want) {
		t.Fatalf("adoptTree corrupt fallback = %v, want %v", gotCorrupt, want)
	}

	// Missing cgroup.procs -> must fall back cleanly to full scan.
	_ = os.Remove(cgProcs)
	gotMissing := adoptTree(root, group)
	if !reflect.DeepEqual(gotMissing, want) {
		t.Fatalf("adoptTree missing fallback = %v, want %v", gotMissing, want)
	}
}

func Test10WHW2_CheckSignalAncestorSafetyAndFreshTarget(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	start := processIdentity(pid)
	if start == "" {
		t.Fatal("empty identity for live child")
	}
	// Warm the self-ancestor cache with a batch of 500 checks.
	for range 500 {
		if err := checkSignal(pid, start); err != nil {
			t.Fatalf("checkSignal live child: %v", err)
		}
	}
	// Even with hot cache, init, self, parent, and grandparent MUST be refused!
	for _, bad := range []struct {
		pid  int
		want string
	}{
		{0, "init/launchd"},
		{1, "init/launchd"},
		{os.Getpid(), "this process"},
		{os.Getppid(), "ancestor"},
	} {
		err := checkSignal(bad.pid, "")
		if !errors.Is(err, errSignalRefused) || !strings.Contains(err.Error(), bad.want) {
			t.Fatalf("checkSignal(%d) = %v, want refusal containing %q", bad.pid, err, bad.want)
		}
	}
	if gp, ok := procParent(os.Getppid()); ok && gp > 1 {
		err := checkSignal(gp, "")
		if !errors.Is(err, errSignalRefused) || !strings.Contains(err.Error(), "ancestor") {
			t.Fatalf("checkSignal(grandparent %d) = %v, want ancestor refusal", gp, err)
		}
	}
	// Target identity must ALWAYS be checked fresh: wrong start refused immediately.
	if err := checkSignal(pid, start+"999"); !errors.Is(err, errSignalRefused) {
		t.Fatalf("reused PID not refused: %v", err)
	}
	// After child exits and is reaped, checkSignal must immediately report gone (never stale cached).
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err := checkSignal(pid, start); !errors.Is(err, errProcessGone) && !errors.Is(err, errSignalRefused) {
		t.Fatalf("exited child returned %v, want errProcessGone/refused", err)
	}
}

func Test10WHW2_PressureSignalFreezeThawOffLock(t *testing.T) {
	if sigStop == nil {
		t.Skip("no stop signal on this platform")
	}
	t.Parallel()
	f := newPfix(t)
	f.c.resizeAsync = true

	var sigMu sync.Mutex
	var events []string
	walkStarted := make(chan struct{})
	allowWalkFinish := make(chan struct{})
	stopStarted := make(chan struct{})
	allowStopFinish := make(chan struct{})
	stopDone := make(chan struct{})
	contDone := make(chan struct{})

	f.c.treePIDs = func(pid int) []int {
		select {
		case <-walkStarted:
		default:
			close(walkStarted)
			<-allowWalkFinish
		}
		return []int{pid, 7101, 7102}
	}
	f.c.processStart = func(pid int) string {
		if pid == 7101 || pid == 7102 {
			return "st"
		}
		return "root"
	}
	f.c.signalProcess = func(pid int, start string, sig os.Signal, scope string) {
		sigMu.Lock()
		if sig == sigStop {
			events = append(events, "STOP "+strconv.Itoa(pid))
			first := len(events) == 1
			sigMu.Unlock()
			if first {
				close(stopStarted)
				<-allowStopFinish
			}
			sigMu.Lock()
			if len(events) == 2 {
				close(stopDone)
			}
			sigMu.Unlock()
			return
		}
		events = append(events, "CONT "+strconv.Itoa(pid))
		conts := 0
		for _, e := range events {
			if strings.HasPrefix(e, "CONT ") {
				conts++
			}
		}
		sigMu.Unlock()
		if conts == 2 {
			select {
			case <-contDone:
			default:
				close(contDone)
			}
		}
	}

	run := f.ask(2, m("agent", "r"))
	f.mem.Full10 = 40
	f.tick(2)
	f.tick(30)

	// While treePIDs is blocked, acquiring c.mu via status MUST succeed without
	// deadlocking — proving treePIDs runs completely off c.mu.Lock()!
	select {
	case <-walkStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("off-lock treePIDs never started")
	}
	_ = f.status()
	close(allowWalkFinish)

	// While SIGSTOP is blocked, releasing the lease (acquires c.mu.Lock()) MUST
	// succeed without deadlocking — proving signalProcess runs off c.mu.Lock(),
	// and once SIGSTOP finishes the completion callback must auto-SIGCONT them!
	select {
	case <-stopStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("off-lock SIGSTOP never started")
	}
	f.release(run)
	close(allowStopFinish)

	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGSTOP did not complete")
	}
	select {
	case <-contDone:
	case <-time.After(5 * time.Second):
		t.Fatal("raced release did not auto-SIGCONT stopped processes")
	}
}

func Test10WHW2_LinuxParsersEdgeCases(t *testing.T) {
	t.Parallel()
	// parseStatPPID: comm with spaces & nested parens, zombie, dead, malformed.
	statCases := []struct {
		in    string
		ppid  int
		state byte
		ok    bool
	}{
		{"1234 (node (worker) 1) S 567 1234 1234 0\n", 567, 'S', true},
		{"42 (kworker/0:1) I 2 0 0\n", 2, 'I', true},
		{"99 (defunct) Z 1 99 99\n", 1, 'Z', true},
		{"100 (dead) X 0\n", 0, 'X', true},
		{"1 (systemd) S 0", 0, 'S', true},
		{"", 0, 0, false},
		{"1234 (broken", 0, 0, false},
		{"1234 (x) S\n", 0, 0, false},
		{"1234 (x) S abc\n", 0, 0, false},
		{"1234 (x) S 12x\n", 0, 0, false},
	}
	for _, tc := range statCases {
		ppid, st, ok := parseStatPPID([]byte(tc.in))
		if ok != tc.ok || (ok && (ppid != tc.ppid || st != tc.state)) {
			t.Errorf("parseStatPPID(%q) = (%d, %q, %v), want (%d, %q, %v)",
				tc.in, ppid, st, ok, tc.ppid, tc.state, tc.ok)
		}
	}

	// parseCPUStatUsageUsec: normal, CRLF, missing, malformed, empty.
	cpuCases := []struct {
		in   string
		usec int64
		ok   bool
	}{
		{"usage_usec 300\nuser_usec 200\nsystem_usec 100\n", 300, true},
		{"nr_periods 5\nusage_usec 987654321\r\n", 987654321, true},
		{"user_usec 200\nsystem_usec 100\n", 0, false},
		{"usage_usec bad\n", 0, false},
		{"usage_usec \n", 0, false},
		{"", 0, false},
	}
	for _, tc := range cpuCases {
		usec, ok := parseCPUStatUsageUsec([]byte(tc.in))
		if ok != tc.ok || (ok && usec != tc.usec) {
			t.Errorf("parseCPUStatUsageUsec(%q) = (%d, %v), want (%d, %v)",
				tc.in, usec, ok, tc.usec, tc.ok)
		}
	}
}

func Test10WHW2_RunResizerCancellationReconcilesInFlightAndServeFlushes(t *testing.T) {
	t.Parallel()
	now := 100000.0
	c := newBenchCoordinator(t, 32, 64*GiB, now)
	c.resizeAsync = true
	c.memoryOnly = true

	l1 := &Lease{ID: "L1", Agent: "a", Label: "shrink", Project: "a", Repo: "a", Client: ClientVersion, PID: 30001, Cores: 6, MinCores: 1, MaxCores: 8, Elastic: true, ScopeReady: true, Granted: ptr(now - 600)}
	l2 := &Lease{ID: "L2", Agent: "b", Label: "grow-fail", Project: "b", Repo: "b", Client: ClientVersion, PID: 30002, Cores: 2, MinCores: 1, MaxCores: 8, Elastic: true, ScopeReady: true, Granted: ptr(now - 600)}
	l3 := &Lease{ID: "L3", Agent: "c", Label: "queued", Project: "c", Repo: "c", Client: ClientVersion, PID: 30003, Cores: 6, MinCores: 1, MaxCores: 8, Elastic: true, ScopeReady: true, Granted: ptr(now - 600)}
	for _, x := range []*Lease{l1, l2, l3} {
		x.Scope = scopeFor(x)
		c.State.Leases = append(c.State.Leases, x)
	}

	inFlightStarted := make(chan string, 2)
	releaseInFlight := make(chan struct{})
	var l3Called atomic.Bool
	c.resize = func(scope string, cores float64) bool {
		switch scope {
		case l1.Scope:
			inFlightStarted <- "L1"
			<-releaseInFlight
			return true
		case l2.Scope:
			inFlightStarted <- "L2"
			<-releaseInFlight
			return false
		case l3.Scope:
			l3Called.Store(true)
			return true
		default:
			return true
		}
	}

	done := make(chan struct{})
	resizerDone := make(chan struct{})
	go func() {
		defer close(resizerDone)
		c.runResizer(done)
	}()

	c.mu.Lock()
	c.resizeLease(l1, 2, "preempted", "shrink-in-flight")
	c.resizeLease(l2, 6, "grew", "grow-in-flight")
	c.mu.Unlock()

	for range 2 {
		select {
		case <-inFlightStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for in-flight resize workers to start")
		}
	}

	// Cancel while L1 (shrink) and L2 (eager growth) are in flight, and queue L3
	// before/as cancellation arrives: L3 must not be dispatched after done closes,
	// while L1 and L2 MUST both be reconciled.
	close(done)
	c.mu.Lock()
	c.resizeLease(l3, 2, "preempted", "queued-after-cancel")
	c.mu.Unlock()

	close(releaseInFlight)
	select {
	case <-resizerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("runResizer did not exit after cancellation")
	}

	c.mu.Lock()
	if l3Called.Load() {
		c.mu.Unlock()
		t.Fatal("dispatched new resize job after cancellation")
	}
	if l1.Cores != 2 {
		c.mu.Unlock()
		t.Fatalf("in-flight shrink L1 cores=%g, want 2", l1.Cores)
	}
	if l2.Cores != 2 {
		c.mu.Unlock()
		t.Fatalf("failed in-flight growth L2 cores=%g, want 2 (undone)", l2.Cores)
	}
	if c.resizes["L1"] != nil || c.resizes["L2"] != nil {
		c.mu.Unlock()
		t.Fatalf("pending resize entries remained after reconciliation: %+v", c.resizes)
	}
	c.mu.Unlock()

	// Verify serveContext awaits runResizer before its final state flush.
	dir, err := os.MkdirTemp("", "ac-res-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "sock")
	stateFile := filepath.Join(dir, "state.json")
	started := make(chan struct{})
	release := make(chan struct{})
	srvCtx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	served := make(chan error, 1)
	var targetScope string
	go func() {
		served <- serveContext(srvCtx, sock, stateFile, Options{
			Measure:     func() Sample { return Sample{Available: 64 * GiB} },
			Capacity:    func() (float64, int64) { return 16, 64 * GiB },
			CPUSeconds:  func(int) (float64, bool) { return 0, false },
			ScopeMemory: func(int) (int64, *int64, bool) { return 0, nil, false },
			Footprint:   func(int) int64 { return GiB },
			Alive:       func(int) bool { return true },
			ResizeAsync: true,
			Resize: func(scope string, cores float64) bool {
				if scope == targetScope {
					close(started)
					<-release
					return false
				}
				return true
			},
			Out: io.Discard,
		}, ready)
	}()
	select {
	case <-ready:
	case err := <-served:
		t.Fatalf("serveContext exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("serveContext did not become ready")
	}

	pid := float64(os.Getpid())
	raw := func(req map[string]any) map[string]any {
		r, err := rawCall(req, sock)
		if err != nil {
			t.Fatalf("rawCall %v: %v", req["op"], err)
		}
		return r
	}
	r := raw(map[string]any{
		"op": "acquire", "agent": "a", "pid": pid, "cores": 2.0, "max_cores": 8.0,
		"mem": float64(GiB), "label": "srv-grow", "exclusive": false, "locks": []any{}, "cwd": dir,
		"resizable": true,
	})
	if r["state"] != "granted" {
		cancel()
		<-served
		t.Fatalf("acquire state=%v, want granted", r["state"])
	}
	id := str(r["id"])
	targetScope = fmt.Sprintf("%s%s-%d.scope", ScopePrefix, id, os.Getpid())
	raw(map[string]any{"op": "poll", "id": id, "pid": pid, "scope_ready": true})
	raw(map[string]any{
		"op": "acquire", "agent": "b", "pid": pid, "cores": 12.0,
		"mem": float64(GiB), "label": "preemptor", "exclusive": false, "locks": []any{}, "cwd": dir,
	})

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		<-served
		t.Fatal("server resize never started")
	}
	cancel()
	time.Sleep(30 * time.Millisecond)
	close(release)
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serveContext returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveContext did not exit")
	}
	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read flushed state.json: %v", err)
	}
	var saved State
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	for _, x := range saved.Leases {
		if x.ID == id && x.ResizeFailures == 0 {
			t.Fatalf("expected flushed ResizeFailures > 0 from reconciled failed in-flight resize, got %+v", x)
		}
	}
}

func Test10WHW2_ThawAllAwaitsInFlightSignalFreezeAndCleanup(t *testing.T) {
	if sigStop == nil {
		t.Skip("no stop signal on this platform")
	}
	t.Parallel()
	f := newPfix(t)
	f.c.resizeAsync = true

	stopStarted := make(chan struct{})
	allowStop := make(chan struct{})
	var sigMu sync.Mutex
	var events []string
	f.c.treePIDs = func(pid int) []int { return []int{pid, 8101, 8102} }
	f.c.processStart = func(pid int) string { return "st" }
	f.c.signalProcess = func(pid int, start string, sig os.Signal, scope string) {
		if sig == sigStop {
			sigMu.Lock()
			events = append(events, "STOP "+strconv.Itoa(pid))
			first := len(events) == 1
			sigMu.Unlock()
			if first {
				close(stopStarted)
				<-allowStop
			}
			return
		}
		sigMu.Lock()
		events = append(events, "CONT "+strconv.Itoa(pid))
		sigMu.Unlock()
	}

	run := f.ask(2, m("agent", "r"))
	f.mem.Full10 = 40
	f.tick(2)
	f.tick(30)

	select {
	case <-stopStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight signal freeze never started")
	}

	thawDone := make(chan struct{})
	go func() {
		defer close(thawDone)
		f.c.thawAll()
	}()

	// thawAll must wait for the in-flight freeze and its compensating SIGCONT,
	// without holding c.mu (so release/status or freeze completion does not deadlock).
	select {
	case <-thawDone:
		t.Fatal("thawAll returned before in-flight SIGSTOP finished")
	case <-time.After(40 * time.Millisecond):
	}

	close(allowStop)
	select {
	case <-thawDone:
	case <-time.After(5 * time.Second):
		t.Fatal("thawAll did not finish after SIGSTOP unblocked")
	}

	sigMu.Lock()
	gotEvents := append([]string(nil), events...)
	sigMu.Unlock()
	wantConts := map[string]bool{"CONT 8101": false, "CONT 8102": false}
	for _, ev := range gotEvents {
		if _, ok := wantConts[ev]; ok {
			wantConts[ev] = true
		}
	}
	for ev, seen := range wantConts {
		if !seen {
			t.Fatalf("missing compensating %s after thawAll; events=%v", ev, gotEvents)
		}
	}
	l := f.lease(run)
	if l.Frozen != nil || len(l.FrozenPIDs) != 0 {
		t.Fatalf("lease still marked frozen after thawAll: %+v", l)
	}
}

func Test10WHW2_PressureSignalFreezeThawSerializedPerLease(t *testing.T) {
	if sigStop == nil {
		t.Skip("no stop signal on this platform")
	}
	t.Parallel()
	f := newPfix(t)
	f.c.resizeAsync = true

	var sigMu sync.Mutex
	var events []string
	var freezeRound atomic.Int32
	firstStopStarted := make(chan struct{})
	allowFirstStop := make(chan struct{})
	secondFreezeDone := make(chan struct{})

	f.c.treePIDs = func(pid int) []int {
		if freezeRound.Load() == 1 {
			return []int{pid, 9101}
		}
		return []int{pid, 9201}
	}
	f.c.processStart = func(pid int) string { return "st" }
	f.c.signalProcess = func(pid int, start string, sig os.Signal, scope string) {
		kind := "CONT"
		if sig == sigStop {
			kind = "STOP"
		}
		sigMu.Lock()
		events = append(events, fmt.Sprintf("%s %d", kind, pid))
		sigMu.Unlock()
		if sig == sigStop && pid == 9101 {
			close(firstStopStarted)
			<-allowFirstStop
		}
		if sig == sigStop && pid == 9201 {
			close(secondFreezeDone)
		}
	}

	run := f.ask(2, m("agent", "r"))
	id := str(run["id"])

	// Freeze #1 starts off-lock and blocks in SIGSTOP for 9101.
	freezeRound.Store(1)
	f.c.mu.Lock()
	x := f.c.heldLease(id)
	f.c.freezeLease(x, "mem", "round 1")
	f.c.mu.Unlock()

	select {
	case <-firstStopStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("freeze #1 did not start")
	}

	// While freeze #1 is still in SIGSTOP, thaw #1 and start freeze #2!
	freezeRound.Store(2)
	f.c.mu.Lock()
	f.c.thaw(x, "calm")
	f.c.freezeLease(x, "mem", "round 2")
	f.c.mu.Unlock()

	close(allowFirstStop)
	select {
	case <-secondFreezeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("freeze #2 did not run")
	}
	// Wait for the signal queue to finish round 2's onLock bookkeeping.
	f.c.signalWG.Wait()

	sigMu.Lock()
	gotEvents := append([]string(nil), events...)
	sigMu.Unlock()
	// Compensating CONT 9101 MUST precede STOP 9201!
	idxCont9101, idxStop9201 := -1, -1
	for i, ev := range gotEvents {
		if ev == "CONT 9101" && idxCont9101 < 0 {
			idxCont9101 = i
		}
		if ev == "STOP 9201" && idxStop9201 < 0 {
			idxStop9201 = i
		}
	}
	if idxCont9101 < 0 || idxStop9201 < 0 || idxCont9101 > idxStop9201 {
		t.Fatalf("signal ops not serialized per lease: events=%v", gotEvents)
	}
	l := f.lease(run)
	if l.Frozen == nil || !reflect.DeepEqual(l.FrozenPIDs, map[int]string{9201: "st"}) {
		t.Fatalf("FrozenPIDs = %v, want {9201: st}", l.FrozenPIDs)
	}
}

func Test10WHW2_BackfillShortPassPreemptsBetweenWindows(t *testing.T) {
	t.Parallel()
	f := newEfix(t)
	f.cores = 12
	f.c.configLoaded = true
	f.c.config.ShortPass = 1
	f.c.loadSamples()
	for range ShortPassRuns {
		f.c.remember(m("event", "ended", "code", 0, "run", 30.0, "agent", "a", "label", "quick", "time", f.now))
	}

	// Fixed 6-core reserved lease + elastic 1:5 short-pass lease holding 5 cores (11 total).
	f.ask(6, 0, "p0", m("agent", "fixed", "reserve", true, "expect", 3600.0))
	sp := f.ask(1, 5, "p1", m("agent", "sp", "expect", 3600.0))
	f.lease(sp).ShortPass = true
	assertEq(t, f.lease(sp).Cores, 5.0)
	f.later(10)

	// Head needs 8 cores (waits even if sp shrinks to 1). Advance past
	// BackfillPassWindow while staying before TinyPassWindows*BackfillPassWindow.
	head := f.ask(8, 0, "p3", m("agent", "head"))
	assertState(t, head, "waiting")
	f.later(BackfillPassWindow + 10)

	// Predicted-short non-tiny request (2 cores > BackfillCores):
	// Before shrinking sp(5), sp(5)+req(2)=7 > ShortPassCores*12 (6), so
	// shortPass(req) is false; shrinking sp(5)->4 makes both CPU and shortPass fit!
	req := f.ask(2, 0, "p2", m("agent", "a", "label", "quick"))
	assertEq(t, f.stateOf(req), "granted")
	assertEq(t, f.lease(req).ShortPass, true)
	assertEq(t, f.lease(sp).Cores, 4.0)
}
