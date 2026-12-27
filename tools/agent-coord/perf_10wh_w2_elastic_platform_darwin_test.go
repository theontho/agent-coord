//go:build darwin

package main

import (
	"os"
	"reflect"
	"testing"
)

func buildDarwinTreeTable(n, depth int) (int, map[int]kinfo) {
	root := 10000
	table := make(map[int]kinfo, n+10)
	table[1] = kinfo{ppid: 0, start: 1}
	table[root] = kinfo{ppid: 1, start: 1000}
	if depth >= n {
		// Linear chain of length n.
		for i := 1; i < n; i++ {
			pid := root + i
			table[pid] = kinfo{ppid: pid - 1, start: int64(1000 + i)}
		}
		return root, table
	}
	// Spine of length depth, with branches hanging off each level up to n total nodes.
	for i := 1; i < depth; i++ {
		pid := root + i
		table[pid] = kinfo{ppid: pid - 1, start: int64(1000 + i)}
	}
	for i := depth; i < n; i++ {
		pid := root + i
		parent := root + (i % depth)
		table[pid] = kinfo{ppid: parent, start: int64(1000 + i)}
	}
	return root, table
}

func setupDarwinCapsBench(tb testing.TB, n, depth int) *darwinCaps {
	tb.Helper()
	root, table := buildDarwinTreeTable(n, depth)
	oldTable, oldRusage := darwinProcessTable, darwinRusage
	darwinProcessTable = func() map[int]kinfo { return table }
	darwinRusage = func(pid int) (*rusageInfoV0, bool) {
		return &rusageInfoV0{UserTime: 1000, SystemTime: 500, PhysFootprint: 4096}, true
	}
	tb.Cleanup(func() {
		darwinProcessTable, darwinRusage = oldTable, oldRusage
	})
	c := &darwinCaps{
		root:  root,
		procs: make(map[procKey]bool, n),
	}
	// Prime c.procs as in steady-state ticks (all n processes already tracked).
	c.collect()
	if len(c.procs) != n {
		tb.Fatalf("primed procs = %d, want %d", len(c.procs), n)
	}
	return c
}

func Benchmark10WHW2_DarwinCapsCollect_Tree_P1000_D20(b *testing.B) {
	c := setupDarwinCapsBench(b, 1000, 20)
	b.ReportAllocs()
	b.ResetTimer()
	var sink map[any]ProcSample
	for range b.N {
		sink = c.collect()
	}
	if len(sink) != 1000 {
		b.Fatalf("collected %d, want 1000", len(sink))
	}
}

func Benchmark10WHW2_DarwinCapsCollect_Chain_P1000(b *testing.B) {
	c := setupDarwinCapsBench(b, 1000, 1000)
	b.ReportAllocs()
	b.ResetTimer()
	var sink map[any]ProcSample
	for range b.N {
		sink = c.collect()
	}
	if len(sink) != 1000 {
		b.Fatalf("collected %d, want 1000", len(sink))
	}
}

// referenceDarwinCollectFound reproduces the original roots + descendantsOf O(P^2)
// discovery set for differential equivalence testing.
func referenceDarwinCollectFound(root int, prev map[procKey]bool, table map[int]kinfo) map[procKey]bool {
	children := childrenMap(table)
	var roots []procKey
	if k, ok := table[root]; ok && root > 1 {
		roots = append(roots, procKey{root, k.start})
	}
	for key := range prev {
		if k, ok := table[key.pid]; ok && k.start == key.start {
			roots = append(roots, key)
		}
	}
	found := map[procKey]bool{}
	for _, top := range roots {
		found[top] = true
		for _, pid := range descendantsOf(top.pid, children) {
			found[procKey{pid, table[pid].start}] = true
		}
	}
	return found
}

func Test10WHW2_DarwinCapsCollectDifferentialEquivalence(t *testing.T) {
	self := os.Getpid()
	cases := []struct {
		name  string
		root  int
		prev  map[procKey]bool
		table map[int]kinfo
	}{
		{
			name: "deep_chain_with_reparented_orphan_and_reused_pid",
			root: 100,
			prev: map[procKey]bool{
				{100, 10}: true,
				{101, 11}: true,
				{200, 20}: true, // reparented daemon child (ppid=1) still tracked
				{300, 30}: true, // exited & reused PID (different start time in table)
				{400, 40}: true, // exited completely
			},
			table: map[int]kinfo{
				1:    {ppid: 0, start: 1},
				self: {ppid: 1, start: 999},
				100:  {ppid: 1, start: 10},
				101:  {ppid: 100, start: 11},
				102:  {ppid: 101, start: 12},
				103:  {ppid: 102, start: 13, zombie: true},
				104:  {ppid: 103, start: 14}, // child of zombie still reachable
				200:  {ppid: 1, start: 20},
				201:  {ppid: 200, start: 21},
				300:  {ppid: 1, start: 9999}, // reused PID! must NOT be tracked
				301:  {ppid: 300, start: 9998},
			},
		},
		{
			name: "exited_root_with_surviving_tracked_children",
			root: 500,
			prev: map[procKey]bool{
				{501, 51}: true,
			},
			table: map[int]kinfo{
				1:   {ppid: 0, start: 1},
				501: {ppid: 1, start: 51},
				502: {ppid: 501, start: 52},
			},
		},
		{
			name: "synthetic_cycle_in_table",
			root: 600,
			prev: map[procKey]bool{{601, 61}: true},
			table: map[int]kinfo{
				600: {ppid: 601, start: 60},
				601: {ppid: 600, start: 61},
				602: {ppid: 601, start: 62},
			},
		},
		{
			name:  "empty_table_all_exited",
			root:  700,
			prev:  map[procKey]bool{{700, 70}: true},
			table: map[int]kinfo{1: {ppid: 0, start: 1}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldTable, oldRusage := darwinProcessTable, darwinRusage
			darwinProcessTable = func() map[int]kinfo { return tc.table }
			darwinRusage = func(pid int) (*rusageInfoV0, bool) {
				return &rusageInfoV0{UserTime: uint64(pid * 10), PhysFootprint: uint64(pid * 1024)}, true
			}
			defer func() { darwinProcessTable, darwinRusage = oldTable, oldRusage }()

			wantFound := referenceDarwinCollectFound(tc.root, tc.prev, tc.table)
			wantProcs := map[procKey]bool{}
			for k := range wantFound {
				if k.pid <= 1 || k.pid == self || tc.table[k.pid].zombie {
					continue
				}
				wantProcs[k] = true
			}

			c := &darwinCaps{root: tc.root, procs: make(map[procKey]bool, len(tc.prev))}
			for k, v := range tc.prev {
				c.procs[k] = v
			}
			gotSample := c.collect()
			if !reflect.DeepEqual(c.procs, wantProcs) {
				t.Fatalf("procs mismatch:\ngot:  %v\nwant: %v", c.procs, wantProcs)
			}
			if len(gotSample) != len(wantProcs) {
				t.Fatalf("sample count = %d, want %d", len(gotSample), len(wantProcs))
			}
		})
	}
}
