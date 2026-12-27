package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func Test10WHW3_RefreshDelegationTTLCache(t *testing.T) {
	dir := t.TempDir()
	now := 1000.0
	var calls int
	controllers := []string{"cpu", "memory", "pids"}
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly: true,
		Capacity:   func() (float64, int64) { return 8, 16 * GiB },
		Measure:    func() Sample { return Sample{Available: 16 * GiB} },
		Delegation: func() DelegationInfo {
			calls++
			return DelegationInfo{Controllers: append([]string(nil), controllers...)}
		},
		Now:  func() float64 { return now },
		Mono: func() float64 { return now },
	})
	t.Cleanup(func() { c.signalWG.Wait(); c.Flush() })
	assertEq(t, calls, 1)

	// Within 5s TTL: cached.
	now += DelegationTTL - 0.1
	c.refreshDelegation()
	c.refreshDelegation()
	assertEq(t, calls, 1)

	// Past 5s TTL: refreshes.
	now += 0.2
	controllers = []string{"cpu", "cpuset", "io", "memory", "pids"}
	c.refreshDelegation()
	assertEq(t, calls, 2)
	assertEq(t, len(c.delegated.Controllers), 5)

	// Incomplete topology bypasses TTL so CPU hotplug finishes promptly.
	c.topology.incomplete = true
	c.refreshDelegation()
	assertEq(t, calls, 3)

	// Swapping c.delegation hook bypasses TTL immediately.
	c.topology.incomplete = false
	var swappedCalls int
	c.delegation = func() DelegationInfo {
		swappedCalls++
		return DelegationInfo{Controllers: []string{"memory"}}
	}
	c.refreshDelegation()
	assertEq(t, swappedCalls, 1)

	// validateExclusiveMemory on Linux reuses cached delegation.
	useGOOS(t, "linux")
	if msg := c.validateExclusiveMemory(map[string]any{
		"exclusive_memory": true, "exclusive": true, "mem": float64(GiB), "scoped": true,
	}); msg != "" {
		t.Fatalf("unexpected validation error: %s", msg)
	}
	assertEq(t, swappedCalls, 1)
}

func Test10WHW3_LastLeaseNumberEdgeCases(t *testing.T) {
	t.Parallel()
	t.Run("empty file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 0)
	})
	t.Run("missing file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "missing.jsonl")
		assertEq(t, lastLeaseNumber(p), 0)
	})
	t.Run("out of order ended events in tail", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		var buf bytes.Buffer
		for i := 1; i <= 2000; i++ {
			fmt.Fprintf(&buf, `{"event":"started","id":"L%d","agent":"a"}`+"\n", i)
		}
		// Earlier lease finishes last.
		buf.WriteString(`{"event":"ended","id":"L1999","agent":"a"}` + "\n")
		buf.WriteString(`{"event":"ended","id":"L12","agent":"a"}` + "\n")
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 2000)
	})
	t.Run("more than 64KiB trailing non-lease and corrupt lines", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		var buf bytes.Buffer
		buf.WriteString(`{"event":"started","id":"L4321","agent":"a"}` + "\n")
		// Write >80 KiB of trailing non-lease, comment, and corrupt lines.
		for i := range 1000 {
			fmt.Fprintf(&buf, `{"event":"watch_ended","id":"W%d","detail":"%s"}`+"\n", i, strings.Repeat("x", 60))
		}
		buf.WriteString("{corrupt json line\n")
		buf.WriteString("# not json\n")
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 4321)
	})
	t.Run("single giant trailing corrupt line over 64KiB", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		var buf bytes.Buffer
		buf.WriteString(`{"event":"started","id":"L789","agent":"a"}` + "\n")
		buf.WriteString(strings.Repeat("z", 100*1024))
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 789)
	})
	t.Run("high ID before final 64KiB with trailing older ended lease", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "history.jsonl")
		var buf bytes.Buffer
		buf.WriteString(`{"event":"started","id":"L5000","agent":"a"}` + "\n")
		for i := range 1000 {
			fmt.Fprintf(&buf, `{"event":"watch_ended","id":"W%d","detail":"%s"}`+"\n", i, strings.Repeat("x", 60))
		}
		buf.WriteString(`{"event":"ended","id":"L12","agent":"a"}` + "\n")
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		assertEq(t, lastLeaseNumber(p), 5000)
	})
}

func Test10WHW3_DarwinTreePIDsParity(t *testing.T) {
	if !darwin {
		t.Skip("darwin only")
	}
	spawnTree := func(t *testing.T, nChildren int) (int, []int) {
		t.Helper()
		var script strings.Builder
		for range nChildren {
			script.WriteString("sleep 30 & echo $!; ")
		}
		script.WriteString("wait")
		cmd := exec.Command("sh", "-c", script.String())
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var childPIDs []int
		buf := make([]byte, 4096)
		var acc strings.Builder
		deadline := time.Now().Add(3 * time.Second)
		for len(childPIDs) < nChildren && time.Now().Before(deadline) {
			n, err := stdout.Read(buf)
			if n > 0 {
				acc.Write(buf[:n])
				lines := strings.Split(strings.TrimSpace(acc.String()), "\n")
				if len(lines) >= nChildren {
					childPIDs = nil
					for _, ln := range lines[:nChildren] {
						var p int
						if _, err := fmt.Sscanf(strings.TrimSpace(ln), "%d", &p); err == nil && p > 1 {
							childPIDs = append(childPIDs, p)
						}
					}
				}
			}
			if err != nil {
				break
			}
		}
		t.Cleanup(func() {
			for _, p := range childPIDs {
				if proc, err := os.FindProcess(p); err == nil {
					_ = proc.Kill()
				}
			}
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		if len(childPIDs) != nChildren {
			t.Fatalf("spawned %d children, want %d", len(childPIDs), nChildren)
		}
		want := append([]int{cmd.Process.Pid}, childPIDs...)
		slices.Sort(want)
		return cmd.Process.Pid, want
	}

	t.Run("small tree fast path (3 PIDs)", func(t *testing.T) {
		root, want := spawnTree(t, 2)
		got := treePIDs(root)
		if len(got) == 0 || got[0] != root {
			t.Fatalf("root pid must be first: %v", got)
		}
		gotSorted := slices.Clone(got)
		slices.Sort(gotSorted)
		if !slices.Equal(gotSorted, want) {
			t.Fatalf("treePIDs(%d) = %v, want %v", root, gotSorted, want)
		}
	})

	t.Run("large tree fallback (>12 PIDs)", func(t *testing.T) {
		root, want := spawnTree(t, 14)
		got := treePIDs(root)
		if len(got) == 0 || got[0] != root {
			t.Fatalf("root pid must be first: %v", got)
		}
		gotSorted := slices.Clone(got)
		slices.Sort(gotSorted)
		if !slices.Equal(gotSorted, want) {
			t.Fatalf("treePIDs(%d) = %v, want %v", root, gotSorted, want)
		}
	})
}
