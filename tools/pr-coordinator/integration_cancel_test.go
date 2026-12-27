//go:build integration && !windows

package prcoord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// quietJob is a command whose child would outlive it: it writes the
// child's process ID to path, the child ignores SIGTERM and neither of them
// writes any output.
func quietJob(path string) []string {
	return []string{"sh", "-c", `(trap "" TERM; exec sleep 600) & echo $! > "$0.new"; mv "$0.new" "$0"; wait`, path}
}

func jobPid(t *testing.T, c *Fixture, path string) int {
	t.Helper()
	c.WaitUntil(func() bool { return Exists(path) })
	pid, err := strconv.Atoi(strings.TrimSpace(c.ReadFile(path)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// ended waits for pid to be gone. A killed process whose parent has died
// still counts as alive until init reaps it, which a busy host does late.
func ended(t *testing.T, pid int) bool {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); alive(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			out, _ := exec.Command("ps", "-o", "pid,ppid,pgid,stat,command", "-p", fmt.Sprint(pid)).CombinedOutput()
			t.Logf("%s", out)
			return false
		}
	}
	return true
}

// An interrupted `rt` ends the remote command, with its children, before it
// releases the host's lock. The fake ssh behaves like sshd without a
// terminal: the remote shell leads its own session and survives the client.
func TestInterruptedRtStopsTheRemoteCommand(t *testing.T) {
	t.Parallel()
	for _, shell := range []string{"sh", "bash", "zsh", "dash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		t.Run(shell, func(t *testing.T) {
			t.Parallel()
			c := NewIntegrationFixture(t)
			c.SetEnv("PR_COORD_STOP_GRACE", "150ms")
			if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
				t.Fatal(err)
			}
			c.Handle("git", Reply(strings.Repeat("a", 40)+"\n", 0))
			c.Handle("gh", Reply("", 0))
			c.Handle("rsync", Reply("", 0))
			c.Handle("ssh", func(inv *Invocation) int {
				cmd := exec.Command(path, "-c", inv.Args[len(inv.Args)-1])
				cmd.Env = append(os.Environ(), "HOME="+c.Root, "TMPDIR="+c.Root)
				cmd.Dir = c.Root
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				cmd.Stdout, cmd.Stderr = inv.Stdout, inv.Stderr
				cmd.Run()
				return exitCode(cmd.ProcessState)
			})
			c.AppendConfig(`
[hosts.worker]
ssh = "worker"
rt = true
checkout = "~/src"
[remote_tests]
prepare = ["mkdir", "-p", "{remote_worktree}", "src/scratch/rt-checkout"]
`)
			mark := c.Root + "/job"
			rt := c.Background(append([]string{"rt", "worker", c.Checkout, "--"}, quietJob(mark)...)...)
			pid := jobPid(t, c, mark)
			rt.Cmd.Process.Signal(syscall.SIGINT)
			code, _, errOut, ok := rt.Wait(20 * time.Second)
			if !ok || code != 130 {
				t.Fatalf("exit %d (%v): %s", code, ok, errOut)
			}
			if !ended(t, pid) {
				t.Fatal("the remote command is still running")
			}
		})
	}
}

// Long local commands end with their children, on a timeout and when
// cancelled, even though the child ignores SIGTERM.
func TestLongLocalCommandsEndWithTheirChildren(t *testing.T) {
	Patch(t, &groupGrace, 150*time.Millisecond)
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint("cancelled ", cancelled), func(t *testing.T) {
			c := NewIntegrationFixture(t)
			c.AppendConfig("\n[hosts.local]\n")
			landingInProcess(c)
			mark := c.Root + "/job"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := time.Minute
			if !cancelled {
				timeout = time.Second
			}
			done := make(chan error, 1)
			go func() {
				done <- onHostChecked(ctx, "local", quietJob(mark), c.Root, CmdOpts{Timeout: timeout}, io.Discard, io.Discard)
			}()
			pid := jobPid(t, c, mark)
			if cancelled {
				cancel()
			}
			err := <-done
			if want := map[bool]error{false: context.DeadlineExceeded, true: context.Canceled}[cancelled]; !errors.Is(err, want) {
				t.Fatal(err)
			}
			if !ended(t, pid) {
				t.Fatal("the child is still running")
			}
		})
	}
}
