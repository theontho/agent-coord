//go:build integration && !windows

package prcoord

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLandingLeaseExcludesASecondCoordinator(t *testing.T) {
	c := NewIntegrationFixture(t)
	c.CreateGit("", "")
	landingInProcess(c)
	ctx := t.Context()
	held := func(err error) bool { var h *leaderHeldError; return errors.As(err, &h) }
	a, b := &leader{holder: "a"}, &leader{holder: "b"}
	if err := a.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.acquire(ctx); !held(err) {
		t.Fatalf("a second coordinator: %v", err)
	}
	// Renewed, and taken again after a restart.
	c.Clock.Sleep(10 * time.Minute)
	if err := a.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	c.Clock.Sleep(10 * time.Minute)
	if err := b.keep(ctx); !held(err) {
		t.Fatalf("during a renewed lease: %v", err)
	}
	if err := (&leader{holder: "a"}).acquire(ctx); err != nil {
		t.Fatal(err)
	}
	// Once it expires another may take it, and the first finds out.
	c.Clock.Sleep(leaderLease + time.Second)
	if err := b.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.keep(ctx); !held(err) {
		t.Fatalf("after losing the lease: %v", err)
	}
	// A late release does not remove the new holder's lease.
	a.release()
	if err := a.acquire(ctx); !held(err) {
		t.Fatalf("after a late release: %v", err)
	}
	b.release()
	if err := a.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	// A push from an outdated read loses.
	if err := leaderPush(ctx, b.oid, b.oid); err == nil {
		t.Fatal("pushed over a newer lease")
	}
}

func TestLandingGoesOnWithoutAReachableLease(t *testing.T) {
	c := NewIntegrationFixture(t)
	remote, _ := c.CreateGit("", "")
	landingInProcess(c)
	c.WriteExecutable(filepath.Join(remote, "hooks", "pre-receive"), "#!/bin/sh\nexit 1\n")
	if err := (&leader{holder: "a"}).keep(t.Context()); err != nil {
		t.Fatalf("refused ref: %v", err)
	}
	c.Git(c.Checkout, "remote", "set-url", "origin", filepath.Join(c.Root, "gone.git"))
	if err := (&leader{holder: "a"}).keep(t.Context()); err != nil {
		t.Fatalf("no remote: %v", err)
	}
}

func TestRunLandingHoldsTheRepositoryLease(t *testing.T) {
	c := NewIntegrationFixture(t)
	remote, _ := c.CreateGit("", "")
	c.Handle("gh", Reply(`{"login": "owner"}`, 0))
	lease := func() string { return c.Git(remote, "for-each-ref", "--format=%(contents)", "refs/coord/leader/trunk") }
	service := c.Background("run", "--landing", "--port", "0")
	t.Cleanup(func() {
		for _, p := range stackProcesses(c) {
			syscall.Kill(p.pid, syscall.SIGKILL)
		}
	})
	c.WaitUntil(func() bool { return readLockHeld(c, "train-daemon.lock") })
	if !strings.Contains(lease(), `"holder"`) {
		t.Fatalf("lease %q", lease())
	}
	service.Cmd.Process.Signal(syscall.SIGTERM)
	if _, _, _, ok := service.Wait(20 * time.Second); !ok {
		t.Fatal("run did not stop")
	}
	if got := lease(); got != "" {
		t.Fatalf("lease kept after a clean stop: %q", got)
	}

	// Another machine's live lease refuses --landing.
	landingInProcess(c)
	if err := (&leader{holder: "elsewhere"}).acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	service = c.Background("run", "--landing", "--port", "0")
	code, _, stderr, ok := service.Wait(20 * time.Second)
	if !ok || code == 0 || !strings.Contains(stderr, "another coordinator (elsewhere)") {
		t.Fatalf("exit %d (ended %v): %s", code, ok, stderr)
	}
}
