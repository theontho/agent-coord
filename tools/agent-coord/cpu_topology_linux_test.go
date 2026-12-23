package main

import (
	"fmt"
	"path/filepath"
	"testing"
)

func fakeCPUSet(t *testing.T, online, allowed, delegated string) (*efix, string) {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "online"), online)
	f := newEfix(t)
	f.c.topology = cpuTopology{}
	setConst(t, &readCPUTopology, func(prev cpuTopology, ids []int) cpuTopology {
		return linuxCPUTopology(root, parseCPUSet(allowed), ids, prev)
	})

	f.cores = float64(len(parseCPUSet(online)))
	f.c.delegation = func() DelegationInfo {
		return DelegationInfo{HasCPUSet: true, CPUs: parseCPUSet(delegated), CPUsSpec: delegated}
	}
	return f, root
}

func TestTimingCoreClasses(t *testing.T) {
	for _, tc := range []struct {
		name, delegated string
		first, second   int
		want1, want2    string
		fast, total     int
		mixed           bool
	}{
		{"fast first", "0-17", 6, 0, "6-11", "", 6, 6, false},
		{"all fast already pinned", "0-17", 12, 4, "6-17", "0-3", 0, 4, false},
		{"one slower class beats a mix", "0-17", 10, 4, "6-15", "0-3", 0, 4, false},
		{"mix required", "0-17", 13, 0, "0,6-17", "", 12, 13, true},
		{"delegated subset", "1-3,8,11-13", 3, 0, "8,11-12", "", 3, 3, false},
		{"slow only", "1-4", 2, 0, "1-2", "", 0, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, root := fakeCPUSet(t, "0-17", "0-17", tc.delegated)
			for i := range 18 {
				value := "1024"
				if i < 6 {
					value = "553"
				}
				writeFile(t, filepath.Join(root, fmt.Sprintf("cpu%d/cpu_capacity", i)), value)
			}
			f.c.refreshDelegation()
			timing := func(n int, want string) reply {
				preview := f.c.Handle(m("op", "check", "cores", float64(n), "headroom", 1.0))
				r := f.ask(float64(n), 0, "bench", m("scoped", true, "headroom", 1.0))
				for _, key := range []string{"fast_cores", "total_cores", "mixed_core_classes"} {
					assertEq(t, preview[key], r[key], key)
				}
				if r["allowed_cpus"] != want {
					t.Fatalf("want pin %s, got %v", want, r)
				}
				return r
			}
			r := timing(tc.first, tc.want1)
			if tc.second > 0 {
				old := r
				r = timing(tc.second, tc.want2)
				f.release(old)
				f.c.assignCPUPins()
				assertEq(t, f.lease(r).AllowedCPUs, tc.want2)
			}
			status := f.c.Handle(m("op", "status"))
			for _, row := range []reply{r, status["leases"].([]reply)[0]} {
				assertEq(t, row["fast_cores"], any(tc.fast))
				assertEq(t, row["total_cores"], any(tc.total))
				assertEq(t, truthy(row["mixed_core_classes"]), tc.mixed)
				assertEq(t, truthy(row["slow_cores_only"]), tc.fast == 0)
			}
		})
	}
}

func TestTimingHybridSMT(t *testing.T) {
	f, root := fakeCPUSet(t, "0-7", "0-7", "0-7")
	for i := range 8 {
		freq := "3200000"
		writeFile(t, filepath.Join(root, fmt.Sprintf("cpu%d/cpu_capacity", i)), "1024")
		if i < 4 {
			freq = "4900000"
			writeFile(t, filepath.Join(root, fmt.Sprintf("cpu%d/topology/thread_siblings_list", i)), fmt.Sprintf("%d-%d", i/2*2, i/2*2+1))
		}
		writeFile(t, filepath.Join(root, fmt.Sprintf("cpu%d/cpufreq/cpuinfo_max_freq", i)), freq)
	}
	f.c.refreshDelegation()
	cap := f.c.Handle(m("op", "status"))["capacity"].(reply)
	assertEq(t, cap["fast_cores"], any(2))
	assertEq(t, cap["total_cores"], any(6))
	first := f.ask(1, 0, "bench", m("scoped", true, "headroom", 1.0))
	second := f.ask(1, 0, "other", m("scoped", true, "headroom", 1.0))
	assertEq(t, first["allowed_cpus"], any("0"))
	assertEq(t, second["allowed_cpus"], any("2"))
	probe := f.c.Handle(m("op", "check", "cores", 2.0, "headroom", 1.0))
	assertEq(t, probe["fast_cores"], any(0))
	assertEq(t, probe["total_cores"], any(2))
}

func TestTimingUniformAndOffline(t *testing.T) {
	f, root := fakeCPUSet(t, "0,2-7", "1-6", "0-5")
	for i := range 8 {
		freq := "4900000"
		if i == 5 {
			freq = "5100000"
		}
		writeFile(t, filepath.Join(root, fmt.Sprintf("cpu%d/cpufreq/cpuinfo_max_freq", i)), freq)
	}
	writeFile(t, filepath.Join(root, "cpu2/cpu_capacity"), "1024") // incomplete: fall back as a set
	for _, i := range []int{2, 3} {
		writeFile(t, filepath.Join(root, fmt.Sprintf("cpu%d/topology/thread_siblings_list", i)), "2-3")
	}
	f.c.refreshDelegation()
	plain := f.ask(1, 0, "plain", m("scoped", true))
	assertEq(t, f.lease(plain).AllowedCPUs, "")
	assertEq(t, plain["fast_cores"], any(3))
	r := f.ask(2, 0, "bench", m("scoped", true, "headroom", 1.0))
	assertEq(t, r["allowed_cpus"], any("2-3"))
	assertEq(t, r["total_cores"], any(1))
	assertEq(t, f.lease(plain).AllowedCPUs, "4-5")
	writeFile(t, filepath.Join(root, "online"), "0,3-7")
	f.c.refreshDelegation()
	f.c.assignCPUPins()
	assertEq(t, f.lease(r).AllowedCPUs, "2-3")
}

func TestTimingContainerWithoutSysfs(t *testing.T) {
	// No sysfs or cpuset delegation: the affinity mask need not start at 0.
	topo := linuxCPUTopology(t.TempDir(), parseCPUSet("4,8,17"), nil, cpuTopology{})
	assertEq(t, topo.counts, coreCounts{3, 3})
	assertEq(t, formatCPUSet(topo.cpus), "4,8,17")
}

func TestTimingHybridClockBins(t *testing.T) {
	// Physical layouts and nominal peak clocks (MHz). Number slower cores
	// first so falling back to CPU ID order cannot accidentally pass.
	type bin struct{ cores, threads, mhz int }
	for _, tc := range []struct {
		name string
		fast int
		bins []bin
	}{
		{"i7-12700", 8, []bin{{4, 1, 3600}, {6, 2, 4800}, {2, 2, 4900}}},
		{"i9-13900K", 8, []bin{{16, 1, 4300}, {6, 2, 5500}, {2, 2, 5800}}},
		{"Core Ultra 7 155H", 6, []bin{{2, 1, 2500}, {8, 1, 3800}, {6, 2, 4800}}},
		{"Core Ultra 9 285H", 6, []bin{{2, 1, 2500}, {8, 1, 4500}, {6, 1, 5400}}},
		{"Core Ultra 9 285K", 8, []bin{{16, 1, 4600}, {6, 1, 5500}, {2, 1, 5700}}},
		{"Ryzen 5 8500G", 2, []bin{{4, 2, 3700}, {2, 2, 5000}}},
		{"Ryzen AI 9 HX 370", 4, []bin{{8, 2, 3300}, {4, 2, 5100}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cpu, total := 0, 0
			var leaders []int
			for _, b := range tc.bins {
				for range b.cores {
					leaders = append(leaders, cpu)
					total++
					siblings := fmt.Sprintf("%d-%d", cpu, cpu+b.threads-1)
					for range b.threads {
						dir := filepath.Join(root, fmt.Sprintf("cpu%d", cpu))
						writeFile(t, filepath.Join(dir, "cpu_capacity"), "1024")
						writeFile(t, filepath.Join(dir, "cpufreq/cpuinfo_max_freq"), fmt.Sprint(b.mhz*1000))
						writeFile(t, filepath.Join(dir, "topology/thread_siblings_list"), siblings)
						cpu++
					}
				}
			}
			writeFile(t, filepath.Join(root, "online"), fmt.Sprintf("0-%d", cpu-1))
			topo := linuxCPUTopology(root, nil, nil, cpuTopology{})
			assertEq(t, topo.counts, coreCounts{tc.fast, total})
			got := topo.timingCPUs(nil, float64(tc.fast))
			assertEq(t, formatCPUSet(got), formatCPUSet(leaders[total-tc.fast:]))
			if tc.name == "i7-12700" {
				_, mixed := topo.count(topo.timingCPUs(nil, 17))
				assertEq(t, mixed, true)
			}
		})
	}
}

func TestTimingRetryIncompleteScores(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "online"), "0-1")
	writeFile(t, filepath.Join(root, "cpu0/cpufreq/cpuinfo_max_freq"), "3200000")
	before := linuxCPUTopology(root, nil, nil, cpuTopology{})
	assertEq(t, before.hybrid, false)
	writeFile(t, filepath.Join(root, "cpu1/cpufreq/cpuinfo_max_freq"), "4800000")
	after := linuxCPUTopology(root, nil, nil, before)
	assertEq(t, after.hybrid, true)
}

func TestTimingPhasesDontKeepSharedMask(t *testing.T) {
	f, _ := fakeCPUSet(t, "0-7", "0-7", "0-7")
	first := f.ask(4, 0, "first", m("scoped", true, "headroom", 1.0))
	a := f.ask(1, 0, "a", m("scoped", true))
	b := f.ask(1, 0, "b", m("scoped", true))
	assertEq(t, f.lease(a).AllowedCPUs, "4-7")
	assertEq(t, f.lease(b).AllowedCPUs, "4-7")
	for _, r := range []reply{a, b} {
		x := f.lease(r)
		phase := f.c.Handle(m("op", "phase", "id", r["id"], "agent", x.Agent, "name", x.Agent))
		assertEq(t, phase["locked"], any(x.Agent))
	}
	f.c.assignCPUPins()
	assertEq(t, f.lease(a).AllowedCPUs, "4")
	assertEq(t, f.lease(b).AllowedCPUs, "5")
	// Older services could persist the whole shared set on both phases.
	f.lease(a).AllowedCPUs = "4-7"
	f.lease(b).AllowedCPUs = "4-7"
	f.c.assignCPUPins()
	assertEq(t, f.lease(a).AllowedCPUs, "4")
	assertEq(t, f.lease(b).AllowedCPUs, "5")
	// A restored, conflicting old pin must also be repaired.
	f.lease(b).AllowedCPUs = "4"
	f.release(first)
	f.c.assignCPUPins()
	assertEq(t, f.lease(a).AllowedCPUs, "4")
	assertEq(t, f.lease(b).AllowedCPUs, "0")
}

func TestTimingLastCPUIsNotADedicatedPin(t *testing.T) {
	f, _ := fakeCPUSet(t, "0-7", "0-7", "0-4")
	first := f.ask(4, 0, "first", m("scoped", true, "headroom", 1.0))
	other := f.ask(1, 0, "other", m("scoped", true, "headroom", 1.0))
	assertEq(t, f.lease(other).AllowedCPUs, "4")
	assertEq(t, f.lease(other).SharedCPUs, true)
	f.release(first)
	f.c.assignCPUPins()
	assertEq(t, f.lease(other).AllowedCPUs, "0")
	assertEq(t, f.lease(other).SharedCPUs, false)
}
