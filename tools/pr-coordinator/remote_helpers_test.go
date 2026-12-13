package main

// Shared helpers for the certification ("cert" group) tests: the Python
// ProjectCLI helpers git, create_git, fake_draft, prepare_worktree,
// implementer_checkout, routed_checkout, setup_routed_cert and
// install_flaky_fetch_git.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// certGit is ProjectCLI.git: git ARGS in cwd (default: the checkout).
func certGit(c *Fixture, cwd string, args ...string) string {
	c.T.Helper()
	if cwd == "" {
		cwd = c.Checkout
	}
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = cwd, c.Env
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		c.T.Fatalf("git %v: %v\n%s", args, err, stderr)
	}
	return strings.TrimSpace(string(out))
}

// certCreateGit is ProjectCLI.create_git.
func certCreateGit(c *Fixture, name, branch string) (string, string) {
	c.T.Helper()
	if name == "" {
		name = "generated.txt"
	}
	if branch == "" {
		branch = "feature"
	}
	// Fixed commit dates keep commit IDs identical across runs, so parity
	// transcripts of the two implementations compare equal.
	c.SetEnv("GIT_AUTHOR_DATE", "2026-01-01T00:00:00Z")
	c.SetEnv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	remote := filepath.Join(c.Root, "remote.git")
	certGit(c, c.Root, "init", "--bare", "--initial-branch=trunk", remote)
	certGit(c, c.Root, "clone", remote, c.Checkout)
	certGit(c, "", "config", "user.email", "test@example.invalid")
	certGit(c, "", "config", "user.name", "Test")
	c.WriteFile(filepath.Join(c.Checkout, name), "initial")
	certGit(c, "", "add", ".")
	certGit(c, "", "commit", "-m", "base")
	certGit(c, "", "push", "origin", "trunk")
	certGit(c, "", "switch", "-c", branch)
	c.WriteFile(filepath.Join(c.Checkout, name), "changed on branch")
	certGit(c, "", "commit", "-am", "changes in generated file")
	certGit(c, "", "push", "origin", branch)
	head := certGit(c, "", "rev-parse", "HEAD")
	certGit(c, "", "switch", "trunk")
	certGit(c, "", "rm", name)
	certGit(c, "", "commit", "-m", "remove stale generated output")
	certGit(c, "", "push", "origin", "trunk")
	certGit(c, "", "switch", branch)
	return remote, head
}

// certPrependPath puts the fixture root first on PATH.
func certPrependPath(c *Fixture) {
	if !strings.HasPrefix(c.Getenv("PATH"), c.Root+string(os.PathListSeparator)) {
		c.SetEnv("PATH", c.Root+string(os.PathListSeparator)+c.Getenv("PATH"))
	}
}

// certDraftOpts are fake_draft's keyword arguments.
type certDraftOpts struct {
	Statuses    []any
	ReviewHead  string
	Pending     bool
	Unresolved  bool
	Base        string // default "base"
	ReviewAfter *int
	Previous    *Map
	PRFields    *Map
}

// certPyJSON embeds a value in a Python script as json.loads("...").
func certPyJSON(v any) string { return "json.loads(" + jsonQuote(JSONCompact(v)) + ")" }

// certFakeDraft is ProjectCLI.fake_draft: a fake gh serving one PR.
func certFakeDraft(c *Fixture, head string, o certDraftOpts) string {
	state := filepath.Join(c.Root, "ready")
	requests := filepath.Join(c.Root, "review-requests")
	queries := filepath.Join(c.Root, "review-queries")
	notes := filepath.Join(c.Root, "ready-notes")
	base := o.Base
	if base == "" {
		base = "base"
	}
	threads := []any{}
	if o.Unresolved {
		threads = []any{NewMap("isResolved", false)}
	}
	requested := []any{}
	if o.Pending {
		requested = []any{NewMap("requestedReviewer", NewMap("login", "copilot-pull-request-reviewer[bot]"))}
	}
	review := NewMap(
		"state", "OPEN",
		"baseRefName", "trunk",
		"headRefName", "feature",
		"headRefOid", head,
		"isCrossRepository", false,
		"author", NewMap("login", "owner"),
		"labels", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
		"reviewThreads", NewMap("nodes", threads, "pageInfo", NewMap("hasNextPage", false)),
		"reviewRequests", NewMap("nodes", requested, "pageInfo", NewMap("hasNextPage", false)),
		"reviewDecision", nil,
		"mergeQueueEntry", nil,
		"autoMergeRequest", nil,
		"mergeable", "MERGEABLE",
		"mergeStateStatus", "CLEAN",
	)
	if o.PRFields != nil {
		review.Update(o.PRFields)
	}
	previous := o.Previous
	if previous == nil {
		previous = NewMap()
	}
	reviewHead := o.ReviewHead
	if reviewHead == "" {
		reviewHead = head
	}
	var after any
	if o.ReviewAfter != nil {
		after = *o.ReviewAfter
	}
	statuses := o.Statuses
	if statuses == nil {
		statuses = []any{}
	}
	branch := review.Str("headRefName")
	script := `#!/usr/bin/env python3
import json, sys
from pathlib import Path
args = sys.argv[1:]
state = Path(` + jsonQuote(state) + `)
if args[:2] == ["api", "user"]:
    print(json.dumps({"login": "owner"}))
elif args[:2] == ["api", "graphql"]:
    row = ` + certPyJSON(review) + `
    row["isDraft"] = not state.exists()
    if "pullRequest(number:8)" in args[3]:
        row.update(` + certPyJSON(previous) + `)
    print(json.dumps({"data": {"repository": {"pullRequest": row}}}))
elif "stacks?pull_request=" in args[-1]:
    print("HTTP/2 200 OK\n\n[]")
elif args[:2] == ["pr", "view"]:
    print(json.dumps({"number": 7, "headRefName": ` + jsonQuote(branch) + `, "headRefOid": ` + jsonQuote(head) + `,
        "baseRefOid": ` + jsonQuote(base) + `, "isCrossRepository": False}))
elif args[:2] == ["pr", "ready"]:
    if "--undo" in args:
        state.unlink()
    else:
        state.touch()
elif args[:2] == ["pr", "checks"]:
    bucket = "pass" if state.with_name("required-checks-passed").exists() else "fail"
    print(json.dumps([{"name": "required", "bucket": bucket}]))
    raise SystemExit(0 if bucket == "pass" else 1)
elif args[:2] == ["pr", "merge"]:
    state.with_name("merged-head").write_text(args[args.index("--match-head-commit") + 1])
elif args[:2] == ["pr", "comment"]:
    Path(` + jsonQuote(notes) + `).write_text(args[args.index("--body") + 1])
elif args[:2] == ["pr", "edit"] and "@copilot" in args:
    with Path(` + jsonQuote(requests) + `).open("a") as log:
        log.write(` + jsonQuote(head) + ` + "\n")
elif args[1].endswith("/reviews"):
    count_file = Path(` + jsonQuote(queries) + `)
    count = int(count_file.read_text()) + 1 if count_file.exists() else 1
    count_file.write_text(str(count))
    after = ` + certPyJSON(after) + `
    print(json.dumps([[{"commit_id": ` + jsonQuote(reviewHead) + `,
        "state": "COMMENTED", "user": {"login": "copilot-pull-request-reviewer[bot]", "type": "Bot"}}]
        if after is None or count >= after else []]))
elif args[1].endswith("/statuses"):
    print(json.dumps([` + certPyJSON(statuses) + `]))
elif "/actions/workflows/" in args[1]:
    print(json.dumps({"workflow_runs": [{"head_sha": ` + jsonQuote(head) + `, "head_branch": ` + jsonQuote(branch) + `,
        "head_repository": {"full_name": "example/gadgets"}, "pull_requests": [],
        "display_title": "PR area / ready_for_review / ready"}]}))
else:
    raise SystemExit(f"unexpected fake gh invocation: {args}")
`
	path := filepath.Join(c.Root, "gh")
	c.WriteFile(path, script)
	if err := os.Chmod(path, 0o700); err != nil {
		c.T.Fatal(err)
	}
	c.SetEnv("PATH", c.Root+string(os.PathListSeparator)+os.Getenv("PATH"))
	return state
}

// certFakeAgentCoord installs an agent-coord reporting no reservations.
func certFakeAgentCoord(c *Fixture) {
	path := filepath.Join(c.Root, "agent-coord")
	c.WriteFile(path, "#!/bin/sh\nprintf '{}\\n'\n")
	if err := os.Chmod(path, 0o700); err != nil {
		c.T.Fatal(err)
	}
}

// certWriteExec writes an executable script with mode 0700.
func certWriteExec(c *Fixture, path, text string) {
	c.WriteFile(path, text)
	if err := os.Chmod(path, 0o700); err != nil {
		c.T.Fatal(err)
	}
}

// certPrepareWorktree is ProjectCLI.prepare_worktree: worktrees.prepare
// in-process with the fixture's project and environment.
func certPrepareWorktree(t *testing.T, c *Fixture, head, kind string, pr int) (wt string, err *PyErr) {
	t.Helper()
	if kind == "" {
		kind = "cert"
	}
	project, perr := NewProject("gadgets", ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if perr != nil {
		t.Fatal(perr)
	}
	old := P
	P = project
	defer func() { P = old }()
	restore := certSetEnv(c)
	defer restore()
	info := NewMap("headRefOid", head, "headRefName", "feature")
	err = Try(func() { wt = worktreesPrepare(pr, info, kind) }, "Exception")
	return wt, err
}

// certSetEnv applies the fixture environment to this process
// (mock.patch.dict(os.environ, self.env)) and returns the restore func.
func certSetEnv(c *Fixture) func() {
	saved := os.Environ()
	for _, kv := range c.Env {
		k, v, _ := strings.Cut(kv, "=")
		os.Setenv(k, v)
	}
	return func() {
		os.Clearenv()
		for _, kv := range saved {
			k, v, _ := strings.Cut(kv, "=")
			os.Setenv(k, v)
		}
	}
}

// certMustPrepare fails the test when preparation raises.
func certMustPrepare(t *testing.T, c *Fixture, head, kind string, pr int) string {
	t.Helper()
	wt, err := certPrepareWorktree(t, c, head, kind, pr)
	if err != nil {
		t.Fatalf("prepare: %s: %s", err.Type, err.Msg)
	}
	return wt
}

// certPrepareFails asserts a ValueError matching text.
func certPrepareFails(t *testing.T, c *Fixture, head, text string) {
	t.Helper()
	_, err := certPrepareWorktree(t, c, head, "cert", 7)
	if err == nil || err.Type != "ValueError" || !strings.Contains(err.Msg, text) {
		t.Fatalf("expected ValueError %q, got %v", text, err)
	}
}

// certImplementerCheckout is ProjectCLI.implementer_checkout.
func certImplementerCheckout(c *Fixture) (string, string) {
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "switch", "trunk")
	implementer := filepath.Join(c.Root, "wt-implementer")
	certGit(c, "", "worktree", "add", implementer, "feature")
	return implementer, head
}

// certListNames lists a directory's entry names, sorted.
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

// certRoutedCheckout is ProjectCLI.routed_checkout.
func certRoutedCheckout(t *testing.T, remote, prepareFails bool, busy string, certHostWait *int) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "push", "origin", "HEAD:refs/pull/7/head")
	certGit(c, "", "switch", "trunk")
	base := certGit(c, "", "rev-parse", "HEAD")
	certFakeDraft(c, head, certDraftOpts{Base: base})
	certFakeAgentCoord(c)
	certWriteExec(c, filepath.Join(c.Root, "ssh"), "#!/usr/bin/env python3\n"+
		"import os, shlex, sys\n"+
		"argv = shlex.split(sys.argv[-1])\n"+
		"if argv != ['exit', '0']:\n"+
		"    os.execvp(argv[0], argv)\n")
	shared := filepath.Join(c.Root, "shared-inputs")
	c.WriteFile(filepath.Join(shared, "wheel"), "cached wheel")
	evidence := filepath.Join(c.Root, "evidence")
	script := filepath.Join(c.Root, "checkout-hooks.py")
	c.WriteFile(script, "from pathlib import Path\n"+
		"import sys\n"+
		"step, path = sys.argv[1:3]\n"+
		"links = Path(path) / 'out/certify'\n"+
		"inputs = links / 'inputs'\n"+
		"if step == 'prepare':\n"+
		"    links.mkdir(parents=True)\n"+
		"    inputs.symlink_to(sys.argv[3], target_is_directory=True)\n"+
		"    if sys.argv[4] == 'fail':\n"+
		"        raise SystemExit(2)\n"+
		"    for env in sys.argv[5].split():\n"+
		"        (Path(path) / '.pixi/envs' / env).mkdir(parents=True)\n"+
		"elif step == 'cleanup':\n"+
		"    inputs.unlink()\n"+
		"else:\n"+
		"    assert all((Path(path) / '.pixi/envs' / env).is_dir() for env in ('default', 'dev'))\n"+
		"    Path(sys.argv[3]).write_text((inputs / 'wheel').read_text())\n")
	executable := []any{"python3", script}
	worktree := "{worktree}"
	if remote {
		worktree = "{remote_worktree}"
	}
	outcome := "pass"
	if prepareFails {
		outcome = "fail"
	}
	prepare := append(append([]any{}, executable...), "prepare", worktree, shared, outcome, "{envs}")
	checkout := filepath.Join(c.Root, "wt-cert7")
	kind := "local"
	if remote {
		checkout = filepath.Join(c.Root, "worker", "scratch", "certify-"+head)
		kind = "remote"
	}
	router := "import json, sys; print(json.dumps({'layers': ['generic']} | dict(base=sys.argv[1], head=sys.argv[2])))"
	selector := "import sys; assert sys.argv[1:] == ['" + base + "', '" + head + "', 'generic']; print('default dev')"
	waitLine := ""
	if certHostWait != nil {
		waitLine = "cert_host_wait = " + PyStr(*certHostWait) + "\n"
	}
	checkoutPrepare := any(prepare)
	if remote {
		checkoutPrepare = []any{"use-host-hook"}
	}
	config := "\n[certification]\n" + waitLine +
		"ready_router = " + JSONCompact([]any{"python3", "-c", router, "{base}", "{head}"}) + "\n" +
		"environments = " + JSONCompact([]any{"python3", "-c", selector, "{base}", "{sha}", "{layer}"}) + "\n" +
		"controller_prepare = [\"must-not-install\"]\n" +
		kind + "_prepare = [\"must-not-install\"]\n" +
		kind + "_checkout_prepare = " + JSONCompact(checkoutPrepare) + "\n" +
		kind + "_cleanup = " + JSONCompact(append(append([]any{}, executable...), "cleanup", worktree)) + "\n" +
		kind + "_command = " + JSONCompact(append(append([]any{}, executable...), "certify", worktree, evidence)) + "\n" +
		"[certification.slots]\ngeneric = [\"native\"]\n[hosts.native]\n"
	if remote {
		config += "\nssh = \"fixture-worker\"\n" +
			"checkout = " + jsonQuote(filepath.Join(c.Root, "worker")) + "\n" +
			"cert_prepare = [\"must-not-install\"]\n" +
			"cert_checkout_prepare = " + JSONCompact(prepare) + "\n"
		if busy != "" {
			check := "raise SystemExit(1)"
			if busy != "initial" {
				check = "from pathlib import Path; raise SystemExit(Path('" + checkout + "').exists())"
			}
			config += "cert_admission = " + JSONCompact([]any{"python3", "-c", check}) + "\n"
		}
	}
	c.AppendConfig(config)
	result := c.Run(Opts{Check: true, Timeout: 15 * time.Second}, "cert-pr", "7", "--head", head)
	if busy != "" {
		if !strings.Contains(result.Stdout, "hosted fallback for generic") {
			t.Fatalf("no hosted fallback: %s", result.Stdout)
		}
		if Exists(evidence) {
			t.Fatal("certifier ran")
		}
		if busy == "initial" {
			if Exists(filepath.Join(c.Root, "wt-cert7")) || Exists(checkout) {
				t.Fatal("worktree prepared for a busy host")
			}
			return
		}
	}
	certs := IdxList(c.ReadJSON(c.DataPath("state.json")), "certs")
	if len(certs) != 1 {
		t.Fatalf("certs: %s", JSONCompact(certs))
	}
	status := IdxStr(certs[0], "status")
	switch {
	case busy != "":
		if status != "skipped" {
			t.Fatalf("status %s", status)
		}
	case prepareFails:
		if status != "error" {
			t.Fatalf("status %s", status)
		}
		if !strings.Contains(result.Stdout, "hosted fallback for generic") || Exists(evidence) {
			t.Fatalf("expected hosted fallback without evidence: %s", result.Stdout)
		}
	default:
		if status != "pass" {
			t.Fatalf("status %s\n%s", status, result.Stderr)
		}
		if got := c.ReadFile(evidence); got != "cached wheel" {
			t.Fatalf("evidence %q", got)
		}
	}
	if !IsDir(filepath.Join(checkout, "out/certify")) {
		t.Fatal("out/certify missing")
	}
	if IsSymlink(filepath.Join(checkout, "out/certify/inputs")) {
		t.Fatal("inputs link was not cleaned up")
	}
}

// certSetupRoutedCert is ProjectCLI.setup_routed_cert.
func certSetupRoutedCert(c *Fixture, layers []string, extraCert, extraHosts string, slotsBlock *string) (string, string, string) {
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "push", "origin", "HEAD:refs/pull/7/head")
	certGit(c, "", "switch", "trunk")
	base := certGit(c, "", "rev-parse", "HEAD")
	certFakeDraft(c, head, certDraftOpts{Base: base})
	certFakeAgentCoord(c)
	ran := filepath.Join(c.Root, "cert-command")
	if layers == nil {
		layers = []string{"generic"}
	}
	quoted := make([]string, len(layers))
	for i, l := range layers {
		quoted[i] = "'" + l + "'"
	}
	router := "import json, sys; print(json.dumps({'layers': [" + strings.Join(quoted, ", ") + "]} " +
		"| dict(base=sys.argv[1], head=sys.argv[2])))"
	slots := "generic = [\"local\"]\n"
	if slotsBlock != nil {
		slots = *slotsBlock
	}
	c.AppendConfig("\n[certification]\n" +
		"ready_router = " + JSONCompact([]any{"python3", "-c", router, "{base}", "{head}"}) + "\n" +
		"local_command = [\"python3\", \"-c\", \"from pathlib import Path; import sys; Path(sys.argv[1]).write_text(sys.argv[2])\", " + jsonQuote(ran) + ", \"{layer}\"]\n" +
		extraCert + "[certification.slots]\n" + slots + "[hosts.local]\n" +
		"platform = \"linux-x64\"\nslots = 1\n" + extraHosts)
	return head, base, ran
}

// certInstallFlakyFetchGit is ProjectCLI.install_flaky_fetch_git.
func certInstallFlakyFetchGit(c *Fixture, failCount int) string {
	realGit, err := exec.LookPath("git")
	if err != nil {
		c.T.Fatal(err)
	}
	attempts := filepath.Join(c.Root, "git-fetch-attempts")
	certWriteExec(c, filepath.Join(c.Root, "git"), "#!/usr/bin/env python3\n"+
		"import os, sys\n"+
		"from pathlib import Path\n"+
		"real_git = "+jsonQuote(realGit)+"\n"+
		"attempts = Path("+jsonQuote(attempts)+")\n"+
		"if len(sys.argv) > 1 and sys.argv[1] == 'fetch':\n"+
		"    n = int(attempts.read_text()) + 1 if attempts.exists() else 1\n"+
		"    attempts.write_text(str(n))\n"+
		"    if n <= "+PyStr(failCount)+":\n"+
		"        print(\"error: cannot lock ref 'refs/remotes/origin/trunk': "+
		"is at 1111111111111111111111111111111111111111 but expected "+
		"2222222222222222222222222222222222222222\", file=sys.stderr)\n"+
		"        raise SystemExit(1)\n"+
		"os.execv(real_git, [real_git, *sys.argv[1:]])\n")
	return attempts
}

// certPlan reads the saved certification plan.
func certPlan(c *Fixture, head, base string) any {
	return c.ReadJSON(c.DataPath("cert-plans", "7-"+head+"-"+base+".json"))
}

// certHoldLock takes a pr-coord lock file from the test (fcntl.flock).
func certHoldLock(t *testing.T, c *Fixture, name string) func() {
	locks := c.DataPath("locks")
	if err := os.MkdirAll(locks, 0o755); err != nil {
		t.Fatal(err)
	}
	return LockPath(filepath.Join(locks, name), false)
}

// certReadLine waits for the first full stdout line of a background process.
func certReadLine(t *testing.T, p *Proc2) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out, _ := p.Output()
		if i := strings.Index(out, "\n"); i >= 0 {
			return out[:i+1]
		}
		if p.Exited() {
			out, errOut := p.Output()
			t.Fatalf("exited before a line: %q %q", out, errOut)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no output line")
	return ""
}
