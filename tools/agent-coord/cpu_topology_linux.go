package main

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

func platformCPUTopology(prev cpuTopology, delegated []int) cpuTopology {
	var allowed []int
	status, _ := os.ReadFile("/proc/self/status")
	for line := range strings.Lines(string(status)) {
		if spec, ok := strings.CutPrefix(line, "Cpus_allowed_list:"); ok {
			allowed = parseCPUSet(spec)
			break
		}
	}
	return linuxCPUTopology("/sys/devices/system/cpu", allowed, delegated, prev)
}

func linuxCPUTopology(root string, allowed, delegated []int, prev cpuTopology) cpuTopology {
	read := func(path string) string {
		data, _ := os.ReadFile(filepath.Join(root, path))
		return strings.TrimSpace(string(data))
	}
	online := parseCPUSet(read("online"))
	if len(online) == 0 {
		online = allowed
	}
	if len(online) == 0 {
		online = delegated
	}
	if len(online) == 0 {
		return uniformTopology()
	}
	var cpus []int
	for _, cpu := range online {
		_, a := slices.BinarySearch(allowed, cpu)
		_, d := slices.BinarySearch(delegated, cpu)
		if (len(allowed) == 0 || a) && (len(delegated) == 0 || d) {
			cpus = append(cpus, cpu)
		}
	}
	// A newly online CPU can appear before its frequency files.
	if !prev.incomplete && slices.Equal(prev.cpus, cpus) && slices.Equal(prev.online, online) {
		return prev
	}
	t := cpuTopology{online: online, cpus: cpus, cores: map[int]cpuCore{}}
	path := func(cpu int, name string) string { return "cpu" + strconv.Itoa(cpu) + "/" + name }
	// Compare like units only. Include online CPUs outside the mask where
	// visible, so a slow-only delegation reports zero fast cores.
	var classes map[int]int
	for _, name := range []string{"cpu_capacity", "cpufreq/cpuinfo_max_freq"} {
		scores := map[int]int{}
		for _, cpu := range online {
			if v, err := strconv.Atoi(read(path(cpu, name))); err == nil && v > 0 {
				scores[cpu] = v
			}
		}
		if slices.ContainsFunc(cpus, func(cpu int) bool { return scores[cpu] == 0 }) {
			// Missing capacity or cpufreq altogether is normal on VMs/containers;
			// only retry when some CPUs have scores and others are not ready yet.
			if len(scores) > 0 {
				t.incomplete = true
			}
			continue
		}
		// Some x86 kernels report 1024 for every CPU, including E-cores.
		classes = cpuClasses(scores)
		if classes != nil {
			t.hybrid = true
			break
		}
	}
	for _, cpu := range cpus {
		id := cpu
		if siblings := parseCPUSet(read(path(cpu, "topology/thread_siblings_list"))); len(siblings) > 0 {
			id = siblings[0]
		}
		t.cores[cpu] = cpuCore{id, classes[cpu]}
	}
	t.counts, _ = t.count(cpus)
	return t
}

// Look for gaps between adjacent clock bins, not distance from the
// favoured core's boost. Keep distinct tiers (e.g. P, E and low-power E)
// when more than one gap is substantial. Nil means one uniform class.
func cpuClasses(scores map[int]int) map[int]int {
	values := make([]int, 0, len(scores))
	for _, v := range scores {
		values = append(values, v)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(values)))
	largest := 0
	for i := 1; i < len(values); i++ {
		largest = max(largest, values[i-1]-values[i])
	}
	byScore := map[int]int{}
	class := 0
	for i := 1; i < len(values); i++ {
		higher, v := values[i-1], values[i]
		gap := higher - v
		if 3*gap >= largest && float64(gap) >= 0.10*float64(higher) {
			class++
		}
		byScore[v] = class
	}
	if class == 0 {
		return nil
	}
	for cpu, v := range scores {
		scores[cpu] = byScore[v]
	}
	return scores
}
