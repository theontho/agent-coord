//go:build integration

package prcoord

// Certification against real Git worktrees and the real binary: worktree
// preparation, the shared-branch rules, a remote certification through a
// fake ssh, and two cert-pr processes contending for the worktree lock.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// certImplementerCheckout is ProjectCLI.implementer_checkout: the PR branch
// checked out in an implementer's worktree.
func certImplementerCheckout(c *Fixture) (string, string) {
	_, head := c.CreateGit("feature.txt", "")
	c.Git(c.Checkout, "switch", "trunk")
	implementer := filepath.Join(c.Root, "wt-implementer")
	c.Git(c.Checkout, "worktree", "add", implementer, "feature")
	return implementer, head
}

func certListNames(t *testing.T, dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestIntegrationCertPrPreparesOnlyTheRequestedPublishedHead(t *testing.T) {
	t.Parallel()
	c := NewIntegrationFixture(t)
	_, head := c.CreateGit("feature.txt", "")
	c.Git(c.Checkout, "switch", "trunk")
	certFakeDraft(c, head, certDraftOpts{})
	certFakeAgentCoord(c)
	c.Handle("certify", func(inv *Invocation) int {
		if !Exists(filepath.Join(inv.Dir, "feature.txt")) {
			inv.Errorf("feature.txt missing in %s\n", inv.Dir)
			return 1
		}
		return 0
	})
	c.AppendConfig(certDefaultConfig)
	stale := c.Invoke("cert-pr", "--head", strings.Repeat("c", 40), "7")
	if !strings.Contains(stale.Stderr, "head changed") {
		t.Fatal(stale.Stderr)
	}
	if Exists(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal("prepared a stale head")
	}
	result := c.Run(Opts{Timeout: 30 * time.Second}, "cert-pr", "--head", head, "7")
	if result.Code != 0 {
		t.Fatal(result.Stderr)
	}
	if !strings.Contains(result.Stdout, "prepared cert worktree") {
		t.Fatal(result.Stdout)
	}
	if !IsFile(filepath.Join(c.Root, "wt-cert7", "feature.txt")) {
		t.Fatal("feature.txt missing")
	}
	if certs := readJSONFile[state.State](t, c.DataPath("state.json")).Certs; len(certs) == 0 || certs[0].Status != "pass" {
		t.Fatal(mustJSON(t, certs))
	}
}

func TestIntegrationCertWorktreeIsDedicatedEvenWhenImplementerHasTheBranch(t *testing.T) {
	c := NewIntegrationFixture(t)
	implementer, head := certImplementerCheckout(c)
	c.WriteFile(filepath.Join(implementer, "notes.txt"), "implementer's untracked work")
	before := certListNames(t, implementer)
	cert := certMustPrepare(t, c, head, "cert", 7)
	if cert != Resolve(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal(cert)
	}
	if c.Git(cert, "rev-parse", "HEAD") != head || c.Git(cert, "branch", "--show-current") != "feature" ||
		c.Git(cert, "status", "--porcelain") != "" {
		t.Fatal("cert worktree not clean at head on feature")
	}
	if fmt.Sprint(certListNames(t, implementer)) != fmt.Sprint(before) {
		t.Fatal("implementer files changed")
	}
	if c.Git(implementer, "rev-parse", "HEAD") != head {
		t.Fatal("implementer moved")
	}
	if got := c.Git(implementer, "status", "--porcelain"); got != "?? notes.txt" {
		t.Fatal(got)
	}
	if got := certMustPrepare(t, c, head, "cert", 7); got != cert {
		t.Fatal(got)
	}
	os.Remove(filepath.Join(implementer, "notes.txt"))
	if got := certMustPrepare(t, c, head, "train", 7); got != Resolve(implementer) {
		t.Fatal(got)
	}
}

func TestIntegrationCertWorktreeFollowsAPushedBranchButNeverMovesIt(t *testing.T) {
	c := NewIntegrationFixture(t)
	implementer, head := certImplementerCheckout(c)
	cert := certMustPrepare(t, c, head, "cert", 7)
	c.WriteFile(filepath.Join(implementer, "feature.txt"), "second change")
	c.Git(implementer, "commit", "-qam", "unpushed")
	unpushed := c.Git(implementer, "rev-parse", "HEAD")
	certPrepareFails(t, c, head, "not at the published head")
	if c.Git(c.Checkout, "rev-parse", "refs/heads/feature") != unpushed || c.Git(implementer, "status", "--porcelain") != "" {
		t.Fatal("implementer branch changed")
	}

	c.Git(implementer, "push", "-q", "origin", "feature")
	if got := certMustPrepare(t, c, unpushed, "cert", 7); got != cert {
		t.Fatal(got)
	}
	if c.Git(cert, "status", "--porcelain") != "" || c.ReadFile(filepath.Join(cert, "feature.txt")) != "second change" {
		t.Fatal("cert worktree did not follow the pushed branch")
	}

	// Someone else pushed: the implementer's branch is behind and stays there.
	other := filepath.Join(c.Root, "other-clone")
	c.Git(c.Root, "clone", "-q", "-b", "feature", filepath.Join(c.Root, "remote.git"), other)
	c.Git(other, "-c", "user.email=bot@example.invalid", "-c", "user.name=Bot", "commit", "-q", "--allow-empty", "-m", "bot")
	c.Git(other, "push", "-q", "origin", "feature")
	published := c.Git(other, "rev-parse", "HEAD")
	certPrepareFails(t, c, published, "not at the published head")
	if c.Git(c.Checkout, "rev-parse", "refs/heads/feature") != unpushed || c.Git(implementer, "status", "--porcelain") != "" {
		t.Fatal("implementer branch changed")
	}
}

func TestIntegrationTrainingNeverUsesTheCertificationWorktree(t *testing.T) {
	c := NewIntegrationFixture(t)
	implementer, head := certImplementerCheckout(c)
	cert := certMustPrepare(t, c, head, "cert", 7)
	// A hand edit in the certification worktree survives (dirty refusal).
	c.WriteFile(filepath.Join(cert, "feature.txt"), "hand edit")
	certPrepareFails(t, c, head, "dirty worktree")
	if c.ReadFile(filepath.Join(cert, "feature.txt")) != "hand edit" {
		t.Fatal("hand edit lost")
	}
	c.Git(cert, "checkout", "--", "feature.txt")

	c.WriteFile(filepath.Join(implementer, "feature.txt"), "second change")
	c.Git(implementer, "commit", "-qam", "pushed")
	c.Git(implementer, "push", "-q", "origin", "feature")
	pushed := c.Git(implementer, "rev-parse", "HEAD")
	c.Git(c.Checkout, "worktree", "remove", implementer)
	train := certMustPrepare(t, c, pushed, "train", 7)
	if train != filepath.Join(c.Root, "wt-pr7") {
		t.Fatal(train)
	}
	if c.Git(train, "rev-parse", "HEAD") != pushed || c.Git(train, "status", "--porcelain") != "" {
		t.Fatal("train worktree not at pushed head")
	}
	if c.ReadFile(filepath.Join(cert, "feature.txt")) != "changed on branch" {
		t.Fatal("cert worktree changed by training")
	}
	// Certification then catches up with the branch it shares with training.
	if got := certMustPrepare(t, c, pushed, "cert", 7); got != cert {
		t.Fatal(got)
	}
	if c.ReadFile(filepath.Join(cert, "feature.txt")) != "second change" {
		t.Fatal("cert worktree did not catch up")
	}
}

func TestIntegrationCertPrWaitsForAnOlderRunToReleaseTheCertWorktree(t *testing.T) {
	t.Parallel()
	c := NewIntegrationFixture(t)
	_, head := c.CreateGit("feature.txt", "")
	c.Git(c.Checkout, "switch", "trunk")
	certFakeDraft(c, head, certDraftOpts{})
	certFakeAgentCoord(c)
	c.Handle("certify", Reply("", 0))
	c.AppendConfig(certDefaultConfig)
	release := certHoldLock(t, c, "cert-worktree-pr-7.lock")
	newer := c.Background("cert-pr", "--head", head, "7")
	time.Sleep(1500 * time.Millisecond)
	if newer.Exited() {
		_, out, errOut, _ := newer.Wait(0)
		t.Fatalf("did not wait for the older run: %s%s", out, errOut)
	}
	if Exists(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal("prepared while the older run held the worktree")
	}
	release()
	code, stdout, stderr, ok := newer.Wait(30 * time.Second)
	if !ok || code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "waiting for an older certification") || !strings.Contains(stdout, "prepared cert worktree") {
		t.Fatal(stdout)
	}
}

func TestIntegrationIssue38RoutedRemoteCertPreparesExactHeadWithHostOverride(t *testing.T) {
	t.Parallel()
	c := NewIntegrationFixture(t)
	_, head := c.CreateGit("feature.txt", "")
	c.Git(c.Checkout, "push", "origin", "HEAD:refs/pull/7/head")
	c.Git(c.Checkout, "switch", "trunk")
	base := c.Git(c.Checkout, "rev-parse", "HEAD")
	certFakeDraft(c, head, certDraftOpts{Base: base})
	certFakeAgentCoord(c)
	certFakeSSH(c)
	checkout := certRoutedConfig(c, head, base, true, false, "", nil)
	certRoutedVerify(t, c, head, checkout, false, "")
	if c.Git(filepath.Join(c.Root, "wt-cert7"), "rev-parse", "HEAD") != head {
		t.Fatal("controller worktree is not at the exact head")
	}
}
