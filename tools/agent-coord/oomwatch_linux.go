package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// oomScopePath is the cgroup directory of the scope pid runs in once it is
// named scope, or "" when it is not there within ScopeReadyAfter (or stop
// closes first). Replaceable in tests.
var oomScopePath = func(pid int, scope string, stop <-chan struct{}) string {
	deadline := time.Now().Add(time.Duration(ScopeReadyAfter * float64(time.Second)))
	for time.Now().Before(deadline) {
		if group := cgroupOf(pid); filepath.Base(group) == scope {
			return cgroupPath(group)
		}
		select {
		case <-stop:
			return ""
		case <-time.After(100 * time.Millisecond):
		}
	}
	return ""
}

// watchOOM follows the memory.events of lease scope scope (pid's) until
// stop closes: OOM kills in it and its memory.peak then. Before systemd 253
// scopes take no OOMPolicy, so it sets memory.oom.group itself: an OOM kill
// takes the whole job, not one process of a make -j.
func watchOOM(pid int, scope string, stop <-chan struct{}) *oomWatch {
	w := &oomWatch{done: make(chan struct{})}
	go func() {
		defer close(w.done)
		dir := oomScopePath(pid, scope, stop)
		if dir == "" {
			return
		}
		if systemdVersionFn() < 253 {
			_ = os.WriteFile(filepath.Join(dir, "memory.oom.group"), []byte("1\n"), 0)
		}
		events := filepath.Join(dir, "memory.events")
		fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
		if err != nil {
			<-stop
			w.update(dir)
			return
		}
		notify := os.NewFile(uintptr(fd), "inotify")
		defer notify.Close()
		// The kernel signals every change of memory.events (cgroup v2).
		if _, err := unix.InotifyAddWatch(fd, events, unix.IN_MODIFY); err != nil {
			<-stop
			w.update(dir)
			return
		}
		w.update(dir)
		changed := make(chan struct{}, 1)
		var reading sync.WaitGroup
		reading.Add(1)
		go func() {
			defer reading.Done()
			buf := make([]byte, 4096)
			for {
				if _, err := notify.Read(buf); err != nil {
					return
				}
				select {
				case changed <- struct{}{}:
				default:
				}
			}
		}()
		for {
			select {
			case <-changed:
				w.update(dir)
			case <-stop:
				w.update(dir) // the scope may be gone already: then the last count stands
				notify.Close()
				reading.Wait()
				return
			}
		}
	}()
	return w
}

func (w *oomWatch) update(dir string) {
	data, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		return
	}
	var kills int64
	for _, line := range strings.Split(string(data), "\n") {
		if key, value, _ := strings.Cut(line, " "); key == "oom_kill" {
			kills, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		}
	}
	peak, _ := cgroupInt(filepath.Join(dir, "memory.peak"))
	w.mu.Lock()
	defer w.mu.Unlock()
	if kills > w.kills {
		w.kills = kills
	}
	if peak > w.peak {
		w.peak = peak
	}
}
