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
			}
		})
	}
}

func TestTimingHybridSMT(t *testing.T) {
	f, root := fakeCPUSet(t, "0-7", "0-7", "0-7")
	for i := range 8 {
		freq := "3200000"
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
