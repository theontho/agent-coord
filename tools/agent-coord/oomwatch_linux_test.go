package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A fake scope directory: watchOOM sets memory.oom.group before systemd 253,
// follows memory.events through inotify, and keeps the last count once the
// scope is gone.
func TestWatchOOMFollowsMemoryEvents(t *testing.T) {
	for _, version := range []int{252, 262} {
		dir := t.TempDir()
		events := filepath.Join(dir, "memory.events")
		write := func(name, text string) {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write("memory.events", "low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n")
		write("memory.oom.group", "0\n")
		write("memory.peak", "1000\n")
		setConst(t, &systemdVersionFn, func() int { return version })
		setConst(t, &oomScopePath, func(pid int, scope string, stop <-chan struct{}) string {
			if pid != 42 || scope != "agent-coord-L1-42.scope" {
				t.Errorf("waited for %d %s", pid, scope)
			}
			return dir
		})
		stop := make(chan struct{})
		w := watchOOM(42, "agent-coord-L1-42.scope", stop)
		deadline := time.Now().Add(5 * time.Second)
		for {
			data, _ := os.ReadFile(filepath.Join(dir, "memory.oom.group"))
			want := map[bool]string{true: "1\n", false: "0\n"}[version < 253]
			if string(data) == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("v%d: memory.oom.group %q, want %q", version, data, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond) // the watch is set
		write("memory.peak", "5000\n")
		write("memory.events", "low 0\nhigh 3\nmax 9\noom 1\noom_kill 2\n")
		time.Sleep(100 * time.Millisecond)
		_ = os.Remove(events) // the scope goes away with the job
		close(stop)
		kills, peak := w.result()
		if kills != 2 || peak != 5000 {
			t.Errorf("v%d: kills %d peak %d", version, kills, peak)
		}
	}
	// No scope (it never appeared): nothing seen.
	setConst(t, &oomScopePath, func(int, string, <-chan struct{}) string { return "" })
	stop := make(chan struct{})
	close(stop)
	if kills, _ := watchOOM(1, "x.scope", stop).result(); kills != 0 {
		t.Error(kills)
	}
}
