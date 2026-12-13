package main

// Shared helpers for the landing group's tests (drafts, train, stack
// landing): the ProjectCLI fake_draft/draft_config/create_git/fake_review/
// refresh helpers, and automatic skips for code paths that still reach a
// cross-group stub ("not ported: NAME").

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var landingStubRe = regexp.MustCompile(`not ported: (\w+)|pr-coord: ([\w-]+) is not available in this build`)

func landingIsGo() bool { return os.Getenv("PR_COORD_IMPL") != "python" }

// landingSkipIfStub skips a Go run whose output shows a cross-group stub.
func landingSkipIfStub(t *testing.T, text string) {
	t.Helper()
	if m := landingStubRe.FindStringSubmatch(text); m != nil && landingIsGo() {
		if m[1] == "" {
			t.Skipf("needs the %s command (another group's module)", m[2])
		}
		t.Skipf("needs %s (stubbed in stubs_landing.go until the cert group lands)", m[1])
	}
}

// landingStubGuard (deferred) turns a stub panic into a skip.
func landingStubGuard(t *testing.T) {
	if r := recover(); r != nil {
		if e, ok := r.(*PyErr); ok && strings.HasPrefix(e.Msg, "not ported: ") {
			t.Skipf("needs %s (stubbed in stubs_landing.go until the cert group lands)", strings.TrimPrefix(e.Msg, "not ported: "))
		}
		panic(r)
	}
}

// landingRaises returns the exception fn raised (skipping on a stub).
func landingRaises(t *testing.T, fn func()) *PyErr {
	t.Helper()
	e := Raises(fn)
	if e != nil && strings.HasPrefix(e.Msg, "not ported: ") {
		// In-process code is always the Go port, whichever CLI is under test.
		t.Skipf("needs %s (stubbed in stubs_landing.go until the cert group lands)", strings.TrimPrefix(e.Msg, "not ported: "))
	}
	return e
}

// landingAssertRaises checks class and a regex search of str(exc).
func landingAssertRaises(t *testing.T, class, pattern string, fn func()) *PyErr {
	t.Helper()
	e := landingRaises(t, fn)
	if e == nil {
		t.Fatalf("expected %s matching %q, nothing raised", class, pattern)
	}
	if !e.IsA(class) || !regexp.MustCompile(pattern).MatchString(e.Msg) {
		t.Fatalf("expected %s matching %q, got %s: %s", class, pattern, e.Type, e.Msg)
	}
	return e
}

// landingRun runs pr-coord like ProjectCLI.command, skipping Go runs that
// reach a stub.
func landingRun(c *Fixture, o Opts, args ...string) Result {
	c.T.Helper()
	check := o.Check
	o.Check = false
	r := c.Run(o, args...)
	landingSkipIfStub(c.T, r.Stdout+r.Stderr)
	if check && r.Code != 0 {
		c.T.Fatalf("%v exited %d\nstdout: %s\nstderr: %s", args, r.Code, r.Stdout, r.Stderr)
	}
	return r
}

func landingCmd(c *Fixture, args ...string) Result {
	c.T.Helper()
	return landingRun(c, Opts{Check: true}, args...)
}

func landingTry(c *Fixture, args ...string) Result {
	c.T.Helper()
	return landingRun(c, Opts{}, args...)
}

func landingTryTimeout(c *Fixture, seconds float64, args ...string) Result {
	c.T.Helper()
	return landingRun(c, Opts{Timeout: time.Duration(seconds * float64(time.Second))}, args...)
}

// landingGit is ProjectCLI.git: cwd defaults to the checkout.
func landingGit(c *Fixture, args ...string) string {
	c.T.Helper()
	return c.Git(c.Checkout, args...)
}

// landingCreateGit is create_git: a bare remote, a checkout on trunk and a
// branch that changes name, while trunk removes it. Returns remote and head.
func landingCreateGit(c *Fixture, name, branch string) (string, string) {
	c.T.Helper()
	if name == "" {
		name = "generated.txt"
	}
	if branch == "" {
		branch = "feature"
	}
	// Fixed dates keep commit IDs, and so transcripts, identical across runs.
	c.SetEnv("GIT_AUTHOR_DATE", "2026-01-01T00:00:00Z")
	c.SetEnv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	remote := filepath.Join(c.Root, "remote.git")
	c.Git(c.Root, "init", "--bare", "--initial-branch=trunk", remote)
	c.Git(c.Root, "clone", remote, c.Checkout)
	landingGit(c, "config", "user.email", "test@example.invalid")
	landingGit(c, "config", "user.name", "Test")
	c.WriteFile(filepath.Join(c.Checkout, name), "initial")
	landingGit(c, "add", ".")
	landingGit(c, "commit", "-m", "base")
	landingGit(c, "push", "origin", "trunk")
	landingGit(c, "switch", "-c", branch)
	c.WriteFile(filepath.Join(c.Checkout, name), "changed on branch")
	landingGit(c, "commit", "-am", "changes in generated file")
	landingGit(c, "push", "origin", branch)
	head := landingGit(c, "rev-parse", "HEAD")
	landingGit(c, "switch", "trunk")
	landingGit(c, "rm", name)
	landingGit(c, "commit", "-m", "remove stale generated output")
	landingGit(c, "push", "origin", "trunk")
	landingGit(c, "switch", branch)
	return remote, head
}

// landingDraftConfig is draft_config; numbers are TOML literals.
func landingDraftConfig(c *Fixture, reviewStart, poll string, spare bool) string {
	if reviewStart == "" {
		reviewStart = "0.25"
	}
	if poll == "" {
		poll = "0"
	}
	gate := filepath.Join(c.Root, "gate.py")
	capacity := filepath.Join(c.Root, "spare-capacity")
	if spare {
		c.WriteFile(capacity, "")
	}
	c.WriteFile(gate, "from pathlib import Path\n"+
		"import sys, time\n"+
		"assert sys.argv[1] == '7'\n"+
		"if '--wait' in sys.argv:\n"+
		"    time.sleep(8)\n"+
		"raise SystemExit(0 if Path(__file__).with_name('spare-capacity').exists() else 3)\n")
	c.AppendConfig("\nci_capacity = [\"python3\", " + jsonQuote(gate) + ", \"{pr}\", \"--wait\"]\n" +
		"[drafts]\nrequired_statuses = [\"local-ci/generic\", \"local-ci/macos\"]\n" +
		"idle_seconds = 0\npoll_seconds = " + poll + "\n" +
		"review_start_seconds = " + reviewStart + "\n" +
		"ready_workflow = \"pull_request.yml\"\n")
	return capacity
}

// landingDraftOpts are fake_draft's keyword arguments.
type landingDraftOpts struct {
	Statuses    []any
	ReviewHead  string
	Pending     bool
	Unresolved  bool
	Base        string
	ReviewAfter int // 0 means None
	Previous    *Map
	PRFields    *Map
}

const landingFakeDraftScript = `#!/usr/bin/env python3
import json, sys
from pathlib import Path
cfg = json.loads(Path(__file__).with_name("fake-draft.json").read_text())
args = sys.argv[1:]
state = Path(cfg["state"])
review = cfg["review"]
head = cfg["head"]
if args[:2] == ["api", "user"]:
    print(json.dumps({"login": "owner"}))
elif args[:2] == ["api", "graphql"]:
    row = dict(review)
    row["isDraft"] = not state.exists()
    if "pullRequest(number:8)" in args[3]:
        row.update(cfg["previous"] or {})
    print(json.dumps({"data": {"repository": {"pullRequest": row}}}))
elif "stacks?pull_request=" in args[-1]:
    print("HTTP/2 200 OK\n\n[]")
elif args[:2] == ["pr", "view"]:
    print(json.dumps({"number": 7, "headRefName": review["headRefName"], "headRefOid": head,
        "baseRefOid": cfg["base"], "isCrossRepository": False}))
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
    Path(cfg["notes"]).write_text(args[args.index("--body") + 1])
elif args[:2] == ["pr", "edit"] and "@copilot" in args:
    with Path(cfg["requests"]).open("a") as log:
        log.write(head + "\n")
elif args[1].endswith("/reviews"):
    count_file = Path(cfg["queries"])
    count = int(count_file.read_text()) + 1 if count_file.exists() else 1
    count_file.write_text(str(count))
    after = cfg["review_after"]
    print(json.dumps([[{"commit_id": cfg["review_head"] or head,
        "state": "COMMENTED", "user": {"login": "copilot-pull-request-reviewer[bot]", "type": "Bot"}}]
        if after is None or count >= after else []]))
elif args[1].endswith("/statuses"):
    print(json.dumps([cfg["statuses"]]))
elif "/actions/workflows/" in args[1]:
    print(json.dumps({"workflow_runs": [{"head_sha": head, "head_branch": review["headRefName"],
        "head_repository": {"full_name": "example/gadgets"}, "pull_requests": [],
        "display_title": "PR area / ready_for_review / ready"}]}))
else:
    raise SystemExit(f"unexpected fake gh invocation: {args}")
`

// landingFakeDraft is fake_draft: a gh that serves one PR (draft unless
// ROOT/ready exists). Returns the ready-state path.
func landingFakeDraft(c *Fixture, head string, o landingDraftOpts) string {
	state := filepath.Join(c.Root, "ready")
	if o.Base == "" {
		o.Base = "base"
	}
	threads := []any{}
	if o.Unresolved {
		threads = []any{NewMap("isResolved", false)}
	}
	requests := []any{}
	if o.Pending {
		requests = []any{NewMap("requestedReviewer", NewMap("login", "copilot-pull-request-reviewer[bot]"))}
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
		"reviewRequests", NewMap("nodes", requests, "pageInfo", NewMap("hasNextPage", false)),
		"reviewDecision", nil,
		"mergeQueueEntry", nil,
		"autoMergeRequest", nil,
		"mergeable", "MERGEABLE",
		"mergeStateStatus", "CLEAN",
	)
	review.Update(o.PRFields)
	var after any
	if o.ReviewAfter != 0 {
		after = o.ReviewAfter
	}
	var reviewHead any
	if o.ReviewHead != "" {
		reviewHead = o.ReviewHead
	}
	statuses := o.Statuses
	if statuses == nil {
		statuses = []any{}
	}
	var previous any
	if o.Previous != nil {
		previous = o.Previous
	}
	c.WriteJSON(filepath.Join(c.Root, "fake-draft.json"), NewMap(
		"state", state,
		"notes", filepath.Join(c.Root, "ready-notes"),
		"requests", filepath.Join(c.Root, "review-requests"),
		"queries", filepath.Join(c.Root, "review-queries"),
		"review", review,
		"head", head,
		"base", o.Base,
		"previous", previous,
		"review_after", after,
		"review_head", reviewHead,
		"statuses", statuses,
	))
	c.FakeGh("") // puts ROOT first on PATH
	c.WriteExecutable(filepath.Join(c.Root, "gh"), landingFakeDraftScript)
	return state
}

// landingStatuses builds status rows from context/state pairs.
func landingStatuses(pairs ...string) []any {
	out := []any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, NewMap("context", pairs[i], "state", pairs[i+1]))
	}
	return out
}

// landingBothCerts is the two successful required statuses.
func landingBothCerts() []any {
	return landingStatuses("local-ci/generic", "success", "local-ci/macos", "success")
}

// landingFakeReview is fake_review: gh answering only the review query.
func landingFakeReview(c *Fixture, head string, queued bool) {
	var entry any
	if queued {
		entry = NewMap("position", 1)
	}
	review := NewMap(
		"state", "OPEN",
		"isDraft", false,
		"baseRefName", "trunk",
		"headRefOid", head,
		"isCrossRepository", false,
		"author", NewMap("login", "owner"),
		"labels", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
		"mergeQueueEntry", entry,
	)
	data := JSONCompact(NewMap("data", NewMap("repository", NewMap("pullRequest", review))))
	c.FakeGh("")
	c.WriteExecutable(filepath.Join(c.Root, "gh"), "#!/usr/bin/env python3\nimport sys\n"+
		"assert sys.argv[1:3] == ['api', 'graphql'], sys.argv\n"+
		"assert 'owner:\"example\",name:\"gadgets\"' in sys.argv[-1], sys.argv\n"+
		"print("+jsonQuote(data)+")\n")
}

// landingInProcess makes in-process code see the fixture: its environment
// (PATH with the fake gh, isolated Git config), P from the fixture config
// and data directory, and CLI re-invocations routed to the implementation
// under test instead of the test binary.
func landingInProcess(c *Fixture) *Project {
	t := c.T
	for _, kv := range c.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			t.Setenv(k, v)
		}
	}
	p, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	p.Prepare()
	old := P
	P = p
	t.Cleanup(func() { P = old })
	self, _ := os.Executable()
	impl := implArgv(t)
	Patch(t, &trainSh, func(cmd []string, cwd string, timeout float64) (int, string) {
		if len(cmd) > 0 && cmd[0] == self {
			cmd = append(append([]string{}, impl...), cmd[1:]...)
		}
		return trainShImpl(cmd, cwd, timeout)
	})
	return p
}

// landingRefresh is ProjectCLI.refresh: train.refresh(7, checkout, "feature").
func landingRefresh(c *Fixture) string {
	c.T.Helper()
	landingInProcess(c)
	defer landingStubGuard(c.T)
	return PyStr(trainRefresh(7, c.Checkout, "feature", nil, nil))
}

// landingQuestions reads the agent question queue.
func landingQuestions(c *Fixture) []any {
	return asList(c.ReadJSON(c.DataPath("agent_questions.json")))
}

// landingExists is Path.exists().
func landingExists(path string) bool { return Exists(path) }
