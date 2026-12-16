package main

import (
	"os"
	"testing"
)

func TestAKilledRunClientDoesNotFreeItsRunningJob(t *testing.T) {
	f := newFixture(t)
	resumed := 0
	setConst(t, &resumeOrphanFn, func(int, string) error { resumed++; return nil })
	client, job := sleeper(t), sleeper(t)
	r := f.ask(2, m("pid", float64(client.Process.Pid), "locks", []any{"gpu"}, "private_tmp", true))
	assertEq(t, f.poll(r), "granted")
	tmp := f.lease(r).Tmp
	report := func(pid int) {
		f.c.Handle(m("op", "poll", "id", r["id"], "pid", float64(pid), "job_pid", float64(job.Process.Pid)))
	}
	report(1234567) // not the lease's client: ignored
	assertEq(t, f.lease(r).JobPID, 0)
	report(client.Process.Pid)
	assertEq(t, f.lease(r).JobPID, job.Process.Pid)

	end := func(p *os.Process) {
		_ = p.Kill()
		_, _ = p.Wait()
	}
	end(client.Process)
	assertEq(t, f.poll(r), "granted")
	assertEq(t, f.lease(r).PID, job.Process.Pid)
	if f.lease(r).Orphaned == nil {
		t.Fatal("not marked orphaned")
	}
	assertError(t, f.c.Handle(m("op", "lock", "agent", "b", "name", "gpu", "reason", "r")))
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("the running job lost its temp directory: %v", err)
	}
	if darwin {
		assertEq(t, resumed, 1)
	}
	end(job.Process)
	assertEq(t, f.poll(r), "gone")
}
