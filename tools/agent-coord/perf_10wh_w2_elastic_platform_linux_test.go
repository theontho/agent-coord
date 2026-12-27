//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"testing"
)

func Test10WHW2_LinuxHybridTableWalk(t *testing.T) {
	saved := procRoot
	procRoot = t.TempDir()
	defer func() { procRoot = saved }()

	add := func(pid, ppid int, threads int, children ...int) {
		pdir := filepath.Join(procRoot, strconv.Itoa(pid))
		_ = os.MkdirAll(pdir, 0o755)
		stat := fmt.Sprintf("%d (worker (t)) S %d %d %d 0 0 0\n", pid, ppid, pid, pid)
		_ = os.WriteFile(filepath.Join(pdir, "stat"), []byte(stat), 0o644)
		for tid := range threads {
			tdir := filepath.Join(pdir, "task", strconv.Itoa(pid*1000+tid))
			_ = os.MkdirAll(tdir, 0o755)
			body := ""
			if tid == 0 && len(children) > 0 {
				for i, c := range children {
					if i > 0 {
						body += " "
					}
					body += strconv.Itoa(c)
				}
				body += "\n"
			}
			_ = os.WriteFile(filepath.Join(tdir, "children"), []byte(body), 0o644)
		}
	}

	// Build two trees: root 100 with 80 threads (exceeds 64 threshold!) and nested children 101 -> 102,
	// plus root 200 with 5 threads and child 201, plus unrelated processes.
	add(1, 0, 1, 100, 200, 300)
	add(100, 1, 80, 101)
	add(101, 100, 4, 102)
	add(102, 101, 2)
	add(200, 1, 5, 201)
	add(201, 200, 1)
	add(300, 1, 1)

	walk := tableWalk()
	got100 := walk(100)
	if len(got100) == 0 || got100[0] != 100 {
		t.Fatalf("walk(100) root not first: %v", got100)
	}
	want100 := treePIDs(100)
	sort.Ints(got100[1:])
	sort.Ints(want100[1:])
	if !reflect.DeepEqual(got100, want100) {
		t.Fatalf("walk(100) = %v, want %v", got100, want100)
	}

	// Second walk in the same WalkReuse window reuses the /proc/*/stat table.
	got200 := walk(200)
	if len(got200) == 0 || got200[0] != 200 {
		t.Fatalf("walk(200) root not first: %v", got200)
	}
	want200 := treePIDs(200)
	sort.Ints(got200[1:])
	sort.Ints(want200[1:])
	if !reflect.DeepEqual(got200, want200) {
		t.Fatalf("walk(200) = %v, want %v", got200, want200)
	}
}
