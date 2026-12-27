//go:build integration && !windows

package prcoord

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stackProcesses lists the running processes of the fixture's project.
func stackProcesses(c *Fixture) []osProc {
	c.T.Helper()
	out, err := exec.Command("ps", "-A", "-ww", "-o", "pid=,ppid=,args=").Output()
	if err != nil {
		c.T.Fatal(err)
	}
	var rows []osProc
	for _, p := range parsePSProcessTable(string(out)) {
		if strings.Contains(p.args, "--data-dir "+c.Data) {
			rows = append(rows, p)
		}
	}
	return rows
}

// However `run` ends, no landing child outlives it: the children are in
// their own sessions, so the terminal's signals reach only `run`.
func TestRunLeavesNoChildBehind(t *testing.T) {
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			c := NewIntegrationFixture(t)
			c.Handle("gh", Reply(`{"login": "owner"}`, 0))
			c.SetEnv("GIT_CEILING_DIRECTORIES", c.Root)
			service := c.Background("run", "--landing", "--port", "0")
			t.Cleanup(func() { // a failed test must not leak the children
				for _, p := range stackProcesses(c) {
					syscall.Kill(p.pid, syscall.SIGKILL)
				}
			})
			c.WaitUntil(func() bool {
				for _, lock := range []string{"collect.lock", "supervise.lock", "train-daemon.lock", "event-collect.lock"} {
					if !readLockHeld(c, lock) {
						return false
					}
				}
				return true
			})
			service.Cmd.Process.Signal(sig)
			if _, _, _, ok := service.Wait(15 * time.Second); !ok {
				t.Fatalf("run, or a child holding its output, did not stop: %+v", stackProcesses(c))
			}
			left := stackProcesses(c)
			for deadline := time.Now().Add(12 * time.Second); len(left) > 0 && time.Now().Before(deadline); left = stackProcesses(c) {
				time.Sleep(50 * time.Millisecond)
			}
			if len(left) > 0 {
				t.Fatalf("still running after %s: %+v", sig, left)
			}
		})
	}
}
