package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recoverFix is a fixture with one running lease that has a private temp
// directory holding a file.
func recoverFix(t *testing.T) (*fixture, reply, string) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	r := f.ask(2, m("private_tmp", true, "locks", []any{"gpu"}))
	assertEq(t, f.poll(r), "granted")
	kept := filepath.Join(f.lease(r).Tmp, "data")
	if err := os.WriteFile(kept, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f, r, kept
}

func TestABadStateFileDoesNotDeleteRunningJobsFiles(t *testing.T) {
	t.Parallel()
	for name, withPrev := range map[string]bool{"recovered from the previous copy": true, "no copy": false} {
		t.Run(name, func(t *testing.T) {
			f, r, kept := recoverFix(t)
			gen := f.lease(r).LockGens["gpu"]
			data, err := os.ReadFile(f.state)
			if err != nil {
				t.Fatal(err)
			}
			if withPrev {
				f.c.writePrev(data)
			} else {
				_ = os.Remove(f.c.prevPath())
			}
			if err := os.WriteFile(f.state, data[:len(data)/2], 0o600); err != nil {
				t.Fatal(err)
			}
			f.c = f.make(Options{})
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("a running job lost its temp directory: %v", err)
			}
			if got := len(f.c.State.Leases); (got == 1) != withPrev {
				t.Fatalf("%d leases after the restart", got)
			}
			aside, _ := filepath.Glob(f.state + ".corrupt-*")
			if len(aside) != 1 {
				t.Fatalf("the bad file was not kept: %v", aside)
			}
			f.c.Tick()
			if f.c.findAlert(alertStateLost, "host") < 0 {
				t.Fatal("no alert")
			}
			if next := f.c.nextGen("gpu"); next <= gen {
				t.Fatalf("lock generation %d reused (had %d)", next, gen)
			}
			if again := f.ask(1); again["id"] == r["id"] {
				t.Fatal("lease ID reused")
			}
			// Its lease seeming to end does not delete the directory, nor
			// does the next start; a start after a week does.
			f.c.endTmp(str(r["id"]), nil)
			f.c.FinishJobs()
			f.c.State.Leases = nil
			f.c.save()
			f.c = f.make(Options{})
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("a running job lost its temp directory later: %v", err)
			}
			f.clock.advance(RecoveredTmpKeep + 1)
			f.c = f.make(Options{})
			if _, err := os.Stat(kept); err == nil {
				t.Fatal("the temp directory is never deleted")
			}
		})
	}
}

func TestAMissingStateFileIsAFreshStart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if f.c.recovered != nil || f.c.State.Next != 1 {
		t.Fatalf("recovered %v, next %d", f.c.recovered, f.c.State.Next)
	}
}

func TestANewerStateFileIsCopiedBeforeItIsRewritten(t *testing.T) {
	t.Parallel()
	f, r, _ := recoverFix(t)
	data, _ := os.ReadFile(f.state)
	newer := strings.Replace(string(data), `"version":1`, `"version":99,"from_the_future":1`, 1)
	if newer == string(data) {
		t.Fatal("no version in the state")
	}
	if err := os.WriteFile(f.state, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	f.c = f.make(Options{})
	if f.lease(r) == nil || f.c.recovered != nil {
		t.Fatal("a readable newer state was not used")
	}
	if kept, _ := os.ReadFile(f.state + ".newer"); string(kept) != newer {
		t.Fatal("the newer file was not kept")
	}
}

func TestAStateThatCannotBeSavedRaisesAnAlert(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.stateErr.Store(ptr(errors.New("disk full").Error()))
	f.c.checkAlerts(nil)
	if f.c.findAlert(alertStateUnsaved, "host") < 0 {
		t.Fatal("no alert")
	}
	f.c.writeState([]byte(`{}`))
	f.c.checkAlerts(nil)
	if f.c.findAlert(alertStateUnsaved, "host") >= 0 {
		t.Fatal("the alert stayed after a good write")
	}
}

func TestRecoveryKeepsDiskSlots(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.State.DiskPool = &DiskPoolState{Path: f.dir, Slots: []*DiskSlot{
		{Name: "slot1", State: "free"}, {Name: "slot2", State: "held", Lease: "L9"}}}
	f.c.keepSlotsAfterRecovery()
	for _, s := range f.c.State.DiskPool.Slots {
		assertEq(t, s.State, "kept")
	}
}

func TestOneServicePerStateDirectory(t *testing.T) {
	t.Parallel()
	if windows {
		t.Skip("the endpoint lock does this on Windows")
	}
	state := filepath.Join(t.TempDir(), "state.json")
	release, ok := claimState(state, 0)
	if !ok {
		t.Fatal("could not claim a free state directory")
	}
	if _, ok := claimState(state, 0); ok {
		t.Fatal("claimed twice")
	}
	go func() { time.Sleep(50 * time.Millisecond); release() }()
	next, ok := claimState(state, 5*time.Second)
	if !ok {
		t.Fatal("a stopping service's lock was not waited for")
	}
	next()
}

func TestAStaleSummaryKeepsWhatRotatedHistoryTaught(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1e6)
	run := func(label string) {
		r := f.ask(1, m("label", label))
		f.clock.advance(100)
		f.release(r, m("code", 0.0))
	}
	f.c.runs("a", "x")
	run("old")
	f.c.saveLearned(true)
	// The old run's history is rotated away; a newer run never made it
	// into the summary before the service died.
	if err := os.Remove(f.c.historyFile); err != nil {
		t.Fatal(err)
	}
	run("new")
	f.c = f.make(Options{})
	if len(f.c.runs("a", "old")) != 1 || len(f.c.runs("a", "new")) != 1 {
		t.Fatalf("old %v, new %v, want one each", f.c.runs("a", "old"), f.c.runs("a", "new"))
	}
}
