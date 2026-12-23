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
	// Re-read per-CPU files only on hotplug or a change of effective mask.
	if slices.Equal(prev.cpus, cpus) && slices.Equal(prev.online, online) {
		return prev
	}
	t := cpuTopology{online: online, cpus: cpus, cores: map[int]cpuCore{}}
	path := func(cpu int, name string) string { return "cpu" + strconv.Itoa(cpu) + "/" + name }
	// Compare like units only. Include online CPUs outside the mask where
	// visible, so a slow-only delegation reports zero fast cores.
	scores := map[int]int{}
	for _, name := range []string{"cpu_capacity", "cpufreq/cpuinfo_max_freq"} {
		clear(scores)
		for _, cpu := range online {
			if v, err := strconv.Atoi(read(path(cpu, name))); err == nil && v > 0 {
				scores[cpu] = v
			}
		}
		if slices.ContainsFunc(cpus, func(cpu int) bool { return scores[cpu] == 0 }) {
			clear(scores)
			continue
		}
		break
	}
	var values []int
	for _, v := range scores {
		values = append(values, v)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(values)))
	classes := map[int]int{}
	peak, class := 0, -1
	for _, v := range values {
		// Compare with the class peak, not the previous CPU: a chain of
		// favoured-core clock bins must not bridge two distinct clusters.
		if peak == 0 || float64(v) < 0.95*float64(peak) {
			peak = v
			class++
		}
		classes[v] = class
	}
	t.hybrid = class > 0
	for _, cpu := range cpus {
		id := cpu
		if siblings := parseCPUSet(read(path(cpu, "topology/thread_siblings_list"))); len(siblings) > 0 {
			id = siblings[0]
		}
		t.cores[cpu] = cpuCore{id, classes[scores[cpu]]}
	}
	t.counts, _ = t.count(cpus)
	return t
}
