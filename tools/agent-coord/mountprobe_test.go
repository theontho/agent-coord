package main

import (
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAHungMountDoesNotBlock(t *testing.T) {
	setConst(t, &MountTimeout, 100*time.Millisecond)
	release := make(chan struct{})
	p := newMountProbe(func(mount string) int64 {
		if mount == "/hung" {
			<-release
		}
		return 7
	})
	assertEq(t, p.free("/ok"), int64(7))
	began := time.Now()
	for range 5 {
		assertEq(t, p.free("/hung"), int64(0))
	}
	if took := time.Since(began); took > 3*MountTimeout {
		t.Fatalf("waited %v", took)
	}
	close(release)
	for deadline := time.Now().Add(5 * time.Second); p.free("/hung") != 7; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never recovered")
		}
	}
	hang := make(chan struct{})
	defer close(hang)
	assertEq(t, boundedMountOf(func(string) string { <-hang; return "/" })("/x"), "")
}

func TestExpiredMountOfWaitsForRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mount := "/old"
		lookup := boundedMountOf(func(string) string {
			time.Sleep(time.Millisecond) // fake time: finish only if the caller waits
			return mount
		})
		assertEq(t, lookup("/data"), "/old")
		mount = "/new"
		time.Sleep(MountOfReuse)
		assertEq(t, lookup("/data"), "/new")
	})
}

func TestExpiredMountFreeWaitsForRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		free := int64(100)
		p := newMountProbe(func(string) int64 {
			time.Sleep(time.Millisecond)
			return free
		})
		assertEq(t, p.free("/"), int64(100))
		free = 7
		time.Sleep(MountStale)
		assertEq(t, p.free("/"), int64(7))
	})
}

func TestExpiredMountRefreshTimesOutOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		release := make(chan struct{})
		p := newMountProbe(func(string) int64 {
			calls++
			if calls > 1 {
				<-release
			}
			return int64(calls)
		})
		assertEq(t, p.free("/"), int64(1))
		time.Sleep(MountStale)
		start := time.Now()
		for range 3 {
			assertEq(t, p.free("/"), int64(0))
		}
		close(release)
		synctest.Wait()
		assertEq(t, time.Since(start), MountTimeout)
		assertEq(t, p.free("/"), int64(2))
	})
}

func TestExpiredMountOfRefreshTimesOutOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		release := make(chan struct{})
		p := newMountOfProbe(func(string) string {
			calls++
			if calls > 1 {
				<-release
			}
			return "/mnt"
		})
		assertEq(t, p.lookup("/data"), "/mnt")
		assertEq(t, p.timedOut("/data"), false)
		time.Sleep(MountOfReuse)
		start := time.Now()
		for range 3 {
			assertEq(t, p.lookup("/data"), "")
			assertEq(t, p.timedOut("/data"), true)
		}
		close(release)
		synctest.Wait()
		assertEq(t, time.Since(start), MountTimeout)
		assertEq(t, p.lookup("/data"), "/mnt")
		assertEq(t, p.timedOut("/data"), false)
	})
}

func TestWarmMountRefreshHungPastStaleFailsFast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		release := make(chan struct{})
		p := newMountProbe(func(string) int64 {
			calls++
			if calls > 1 {
				<-release
			}
			return int64(calls * 100)
		})
		assertEq(t, p.free("/"), int64(100))
		time.Sleep(MountReuse)
		// Starts a background refresh while the entry is still warm (< MountStale).
		assertEq(t, p.free("/"), int64(100))
		// Advance past MountStale; the in-flight probe already exceeded its deadline.
		time.Sleep(MountStale - MountReuse)
		start := time.Now()
		assertEq(t, p.free("/"), int64(0))
		assertEq(t, p.timedOut("/"), true)
		assertEq(t, time.Since(start), time.Duration(0))
		close(release)
		synctest.Wait()
		assertEq(t, p.free("/"), int64(200))
		assertEq(t, p.timedOut("/"), false)
	})
}

func TestMountTimeoutDiagnosticsAndNeverAdmitsUnreadable(t *testing.T) {
	setConst(t, &MountTimeout, 30*time.Millisecond)
	f := newFixture(t)
	releaseMount := make(chan struct{})
	releaseFree := make(chan struct{})
	var blockMount, blockFree atomic.Bool
	var freeBytes atomic.Int64
	freeBytes.Store(50 * GiB)

	dp := newMountProbe(func(mount string) int64 {
		if blockFree.Load() {
			<-releaseFree
		}
		return freeBytes.Load()
	})
	mp := newMountOfProbe(func(path string) string {
		if blockMount.Load() {
			<-releaseMount
		}
		return "/data"
	})
	f.c.diskFree, f.c.diskProbeTimedOut = dp.free, dp.timedOut
	f.c.mountOf, f.c.mountOfTimedOut = mp.lookup, mp.timedOut

	// Hold a valid 10 GiB reservation first so reservedDisk("/data") > 0.
	first := f.ask(1, m("label", "holder", "disk", m("/data", gib(10))))
	assertEq(t, first["state"], any("granted"))

	// Now expire and block diskFree: check/why/explain/planLine must refuse and report timeout.
	blockFree.Store(true)
	dp.mu.Lock()
	dp.last["/data"].at = time.Now().Add(-MountStale)
	dp.mu.Unlock()

	chk := f.c.Handle(m("op", "check", "agent", "b", "cores", 1.0, "mem", gib(1),
		"disk", m("/data", gib(12)), "explain", true))
	assertEq(t, chk["ok"], any(false))
	assertContains(t, chk["reason"], "probe timed out after")

	wait := f.ask(1, m("agent", "b", "label", "waiter", "disk", m("/data", gib(12))))
	assertEq(t, wait["state"], any("waiting"))
	assertContains(t, wait["reason"], "probe timed out after")
	// Even if holder would finish, unreadable disk must never project as fitting.
	assertEq(t, wait["expected_start"], nil)

	// Block mountOf on a cold path: acquire returns a timeout error.
	blockMount.Store(true)
	bad := f.ask(1, m("agent", "c", "label", "bad", "disk", m("/other/dir", gib(1))))
	assertContains(t, bad["error"], "probe timed out after")

	// Unblock probes with 31 GiB free: 10 GiB already reserved + 20 GiB margin leaves 1 GiB,
	// so 12 GiB wait reason reports free space instead of hung mount.
	blockMount.Store(false)
	blockFree.Store(false)
	freeBytes.Store(31 * GiB)
	close(releaseMount)
	close(releaseFree)
	for deadline := time.Now().Add(2 * time.Second); dp.timedOut("/data") || dp.free("/data") != 31*GiB; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("diskFree probe did not recover")
		}
	}
	chk2 := f.c.Handle(m("op", "check", "agent", "b", "cores", 1.0, "mem", gib(1),
		"disk", m("/data", gib(12))))
	assertEq(t, chk2["ok"], any(false))
	assertContains(t, chk2["reason"], "of disk free on /data")

	// Cleanup waiter cleanly.
	f.c.Handle(m("op", "release", "id", wait["id"], "agent", "b"))
	f.c.Handle(m("op", "release", "id", first["id"], "agent", "a"))
	_ = os.Getpid()
}

func TestNormalizeWindowsMount(t *testing.T) {
	assertEq(t, normalizeWindowsMount("d:"), `D:\`)
	assertEq(t, normalizeWindowsMount(`d:\`), `D:\`)
	assertEq(t, normalizeWindowsMount(`D:\`), `D:\`)
	assertEq(t, normalizeWindowsMount(`d:\sub\`), `D:\sub\`)
	assertEq(t, normalizeWindowsMount(`\\server\share\`), `\\server\share\`)
	assertEq(t, normalizeWindowsMount(`/home`), `/home`)
}
