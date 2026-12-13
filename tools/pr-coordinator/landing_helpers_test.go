package main

// Shared helpers for the landing group's tests (drafts, train, stack
// landing): draft and review fakes of gh as Go handlers, a capacity gate,
// a small model of the Git commands the draft/train flows run, and
// in-process access to the fixture's project.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var landingStubRe = regexp.MustCompile(`not ported: (\w+)|pr-coord: ([\w-]+) is not available in this build`)

// landingSkipIfStub skips a run whose output shows a cross-group stub.
func landingSkipIfStub(t *testing.T, text string) {
	t.Helper()
	if m := landingStubRe.FindStringSubmatch(text); m != nil {
		if m[1] == "" {
			t.Skipf("needs the %s command (another group's module)", m[2])
		}
		t.Skipf("needs %s (stubbed)", m[1])
	}
}

// landingStubGuard (deferred) turns a stub panic into a skip.
func landingStubGuard(t *testing.T) {
	if r := recover(); r != nil {
		if e, ok := r.(*PyErr); ok && strings.HasPrefix(e.Msg, "not ported: ") {
			t.Skipf("needs %s (stubbed)", strings.TrimPrefix(e.Msg, "not ported: "))
		}
		panic(r)
	}
}

// landingRaises returns the exception fn raised (skipping on a stub).
func landingRaises(t *testing.T, fn func()) *PyErr {
	t.Helper()
	e := Raises(fn)
	if e != nil && strings.HasPrefix(e.Msg, "not ported: ") {
		t.Skipf("needs %s (stubbed)", strings.TrimPrefix(e.Msg, "not ported: "))
	}
	return e
}

// landingAssertRaises checks class and a regex search of the message.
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

// landingRun runs pr-coord, skipping runs that reach a stub.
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

// landingDraftConfig adds the draft settings and a capacity gate
// ("capacity-gate {pr} --wait"): it passes while ROOT/spare-capacity
// exists and otherwise exits 3, or with --wait (which only the train may
// use) blocks until killed. Numbers are TOML literals. Returns the
// spare-capacity path.
func landingDraftConfig(c *Fixture, reviewStart, poll string, spare bool) string {
	if reviewStart == "" {
		reviewStart = "0.25"
	}
	if poll == "" {
		// Polls must advance the fake clock to reach any deadline.
		poll = "0.1"
	}
	capacity := filepath.Join(c.Root, "spare-capacity")
	if spare {
		c.WriteFile(capacity, "")
	}
	c.Handle("capacity-gate", func(inv *Invocation) int {
		if len(inv.Args) < 2 || inv.Args[1] != "7" {
			c.T.Errorf("capacity gate args %v", inv.Args)
			return 2
		}
		switch {
		case Exists(capacity):
			return 0
		case inv.Has("--wait"):
			return ExitTimeout
		}
		return 3
	})
	c.AppendConfig("\nci_capacity = [\"capacity-gate\", \"{pr}\", \"--wait\"]\n" +
		"[drafts]\nrequired_statuses = [\"local-ci/generic\", \"local-ci/macos\"]\n" +
		"idle_seconds = 0\npoll_seconds = " + poll + "\n" +
		"review_start_seconds = " + reviewStart + "\n" +
		"ready_workflow = \"pull_request.yml\"\n")
	return capacity
}

// landingDraftOpts configure landingFakeDraft.
type landingDraftOpts struct {
	Statuses    []any
	ReviewHead  string
	Pending     bool
	Unresolved  bool
	Base        string
	ReviewAfter int // 0: the review is visible at once
	Previous    *Map
	PRFields    *Map
}

// landingFakeDraft installs a gh serving one PR #7: a draft unless
// ROOT/ready exists. `pr ready` creates or removes ROOT/ready, comments go
// to ROOT/ready-notes, Copilot review requests append the head to
// ROOT/review-requests, `pr merge` writes ROOT/merged-head and `pr checks`
// passes once ROOT/required-checks-passed exists. Returns ROOT/ready.
func landingFakeDraft(c *Fixture, head string, o landingDraftOpts) string {
	t := c.T
	state := filepath.Join(c.Root, "ready")
	notes := filepath.Join(c.Root, "ready-notes")
	requests := filepath.Join(c.Root, "review-requests")
	queries := filepath.Join(c.Root, "review-queries")
	if o.Base == "" {
		o.Base = "base"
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
	review.Update(o.PRFields)
	branch := review.Str("headRefName")
	reviewHead := o.ReviewHead
	if reviewHead == "" {
		reviewHead = head
	}
	statuses := o.Statuses
	if statuses == nil {
		statuses = []any{}
	}
	c.Handle("gh", func(inv *Invocation) int {
		args := inv.Args[1:]
		last := args[len(args)-1]
		switch {
		case inv.Prefix("api", "user"):
			inv.Printf("%s\n", `{"login": "owner"}`)
		case inv.Prefix("api", "graphql"):
			row := review.Copy()
			row.Set("isDraft", !Exists(state))
			if strings.Contains(args[3], "pullRequest(number:8)") && o.Previous != nil {
				row.Update(o.Previous)
			}
			inv.Printf("%s\n", JSONCompact(NewMap("data", NewMap("repository", NewMap("pullRequest", row)))))
		case strings.Contains(last, "stacks?pull_request="):
			inv.Printf("HTTP/2 200 OK\n\n[]\n")
		case inv.Prefix("pr", "view"):
			inv.Printf("%s\n", JSONCompact(NewMap("number", 7, "headRefName", branch, "headRefOid", head,
				"baseRefOid", o.Base, "isCrossRepository", false)))
		case inv.Prefix("pr", "ready"):
			if inv.Has("--undo") {
				os.Remove(state)
			} else {
				os.WriteFile(state, nil, 0o644)
			}
		case inv.Prefix("pr", "checks"):
			bucket := "fail"
			if Exists(filepath.Join(c.Root, "required-checks-passed")) {
				bucket = "pass"
			}
			inv.Printf(`[{"name": "required", "bucket": %q}]`+"\n", bucket)
			if bucket != "pass" {
				return 1
			}
		case inv.Prefix("pr", "merge"):
			os.WriteFile(filepath.Join(c.Root, "merged-head"), []byte(inv.After("--match-head-commit")), 0o644)
		case inv.Prefix("pr", "comment"):
			os.WriteFile(notes, []byte(inv.After("--body")), 0o644)
		case inv.Prefix("pr", "edit") && inv.Has("@copilot"):
			f, _ := os.OpenFile(requests, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
			f.WriteString(head + "\n")
			f.Close()
		case len(args) > 1 && strings.HasSuffix(args[1], "/reviews"):
			count := 1
			if b, err := os.ReadFile(queries); err == nil {
				fmt.Sscan(string(b), &count)
				count++
			}
			os.WriteFile(queries, []byte(fmt.Sprint(count)), 0o644)
			page := []any{}
			if o.ReviewAfter == 0 || count >= o.ReviewAfter {
				page = []any{NewMap("commit_id", reviewHead, "state", "COMMENTED",
					"user", NewMap("login", "copilot-pull-request-reviewer[bot]", "type", "Bot"))}
			}
			inv.Printf("%s\n", JSONCompact([]any{page}))
		case len(args) > 1 && strings.HasSuffix(args[1], "/statuses"):
			inv.Printf("%s\n", JSONCompact([]any{statuses}))
		case len(args) > 1 && strings.Contains(args[1], "/actions/workflows/"):
			inv.Printf("%s\n", JSONCompact(NewMap("workflow_runs", []any{NewMap(
				"head_sha", head, "head_branch", branch,
				"head_repository", NewMap("full_name", "example/gadgets"), "pull_requests", []any{},
				"display_title", "PR area / ready_for_review / ready")})))
		default:
			t.Errorf("unexpected fake gh invocation: %v", args)
			return 1
		}
		return 0
	})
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

// landingFakeReview is a gh answering only the review query.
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
	c.Handle("gh", func(inv *Invocation) int {
		if !inv.Prefix("api", "graphql") || !strings.Contains(inv.Args[len(inv.Args)-1], `owner:"example",name:"gadgets"`) {
			c.T.Errorf("unexpected gh %v", inv.Args)
			return 1
		}
		inv.Printf("%s\n", data)
		return 0
	})
}

// landingInProcess makes in-process code see the fixture: its project,
// runner, clock and environment.
func landingInProcess(c *Fixture) *Project {
	t := c.T
	p, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	Patch(t, &app, &App{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{},
		Environ: c.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord"})
	p.Prepare()
	Patch(t, &P, p)
	return p
}

// landingQuestions reads the agent question queue.
func landingQuestions(c *Fixture) []any {
	return asList(c.ReadJSON(c.DataPath("agent_questions.json")))
}

// ---- a model of the Git commands the draft and train flows run ----

// landingGitTree is one registered worktree.
type landingGitTree struct {
	path, branch, head string // branch is a ref ("" when detached)
}

// landingFakeGit models a checkout with a remote: published branches,
// local refs and worktrees. Every unknown command fails the test.
type landingFakeGit struct {
	t        *testing.T
	checkout string
	remote   map[string]string // origin branch -> sha
	refs     map[string]string // local refs (refs/heads/..., refs/remotes/origin/...)
	trees    []*landingGitTree
	commands [][]string
}

// landingInstallGit installs the Git model as "git": the checkout is on
// trunk; origin publishes trunk at base and feature at head (and
// refs/pull/7/head). Returns the model.
func landingInstallGit(c *Fixture, head string) *landingFakeGit {
	base := strings.Repeat("e", 40)
	g := &landingFakeGit{
		t:        c.T,
		checkout: c.Checkout,
		remote:   map[string]string{"trunk": base, "feature": head},
		refs:     map[string]string{"refs/heads/trunk": base, "refs/remotes/origin/trunk": base},
	}
	g.trees = []*landingGitTree{{path: c.Checkout, branch: "refs/heads/trunk", head: base}}
	if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
		c.T.Fatal(err)
	}
	c.Handle("git", g.run)
	return g
}

// publish moves a published branch (as a push by someone else would).
func (g *landingFakeGit) publish(branch, sha string) { g.remote[branch] = sha }

// commit moves worktree wt (and its branch) to sha and pushes it.
func (g *landingFakeGit) commit(wt, sha string) {
	tr := g.tree(wt)
	tr.head = sha
	g.refs[tr.branch] = sha
	g.remote[strings.TrimPrefix(tr.branch, "refs/heads/")] = sha
}

// base is the published trunk.
func (g *landingFakeGit) base() string { return g.remote["trunk"] }

func (g *landingFakeGit) tree(dir string) *landingGitTree {
	dir = Resolve(dir)
	for _, tr := range g.trees {
		if tr.path == dir {
			return tr
		}
	}
	return nil
}

func (g *landingFakeGit) resolve(dir, rev string) (string, bool) {
	if strings.HasSuffix(rev, "^{tree}") {
		sha, ok := g.resolve(dir, strings.TrimSuffix(rev, "^{tree}"))
		return "tree-" + sha, ok
	}
	if rev == "HEAD" {
		if tr := g.tree(dir); tr != nil {
			return tr.head, true
		}
		return "", false
	}
	for _, name := range []string{rev, "refs/heads/" + rev, "refs/remotes/" + rev} {
		if sha, ok := g.refs[name]; ok {
			return sha, true
		}
	}
	if regexp.MustCompile(`\A[0-9a-f]{40}\z`).MatchString(rev) {
		return rev, true
	}
	return "", false
}

func (g *landingFakeGit) run(inv *Invocation) int {
	args := inv.Args[1:]
	dir := inv.Dir
	for len(args) >= 2 && (args[0] == "-C" || args[0] == "-c") {
		if args[0] == "-C" {
			dir = args[1]
		}
		args = args[2:]
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	g.commands = append(g.commands, args)
	has := func(a string) bool {
		for _, x := range args {
			if x == a {
				return true
			}
		}
		return false
	}
	switch args[0] {
	case "fetch":
		for _, spec := range args[1:] {
			src, dst, ok := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
			if ok && strings.HasPrefix(src, "refs/heads/") {
				if sha, ok := g.remote[strings.TrimPrefix(src, "refs/heads/")]; ok {
					g.refs[dst] = sha
				}
			}
		}
		return 0
	case "rev-parse":
		sha, ok := g.resolve(dir, args[len(args)-1])
		if !ok {
			inv.Errorf("fatal: unknown revision %s\n", args[len(args)-1])
			return 128
		}
		inv.Printf("%s\n", sha)
		return 0
	case "worktree":
		switch args[1] {
		case "list":
			var b strings.Builder
			for _, tr := range g.trees {
				fmt.Fprintf(&b, "worktree %s\x00HEAD %s\x00", tr.path, tr.head)
				if tr.branch != "" {
					fmt.Fprintf(&b, "branch %s\x00", tr.branch)
				} else {
					b.WriteString("detached\x00")
				}
				b.WriteString("\x00")
			}
			inv.Printf("%s", b.String())
			return 0
		case "add":
			rest := []string{}
			newBranch := ""
			for i := 2; i < len(args); i++ {
				switch args[i] {
				case "-q", "--force", "--track":
				case "-b":
					newBranch = args[i+1]
					i++
				default:
					rest = append(rest, args[i])
				}
			}
			wt := rest[0]
			branch := newBranch
			if newBranch != "" {
				sha, ok := g.resolve(dir, rest[1])
				if !ok {
					return 128
				}
				g.refs["refs/heads/"+newBranch] = sha
			} else {
				branch = rest[1]
			}
			if err := os.MkdirAll(wt, 0o755); err != nil {
				g.t.Error(err)
			}
			g.trees = append(g.trees, &landingGitTree{path: Resolve(wt), branch: "refs/heads/" + branch, head: g.refs["refs/heads/"+branch]})
			return 0
		}
	case "branch":
		if args[1] == "--list" {
			if _, ok := g.refs["refs/heads/"+args[2]]; ok {
				inv.Printf("  %s\n", args[2])
			}
			return 0
		}
	case "status", "ls-files":
		return 0
	case "diff":
		if has("--quiet") {
			return 0
		}
	case "write-tree":
		if tr := g.tree(dir); tr != nil {
			inv.Printf("tree-%s\n", tr.head)
			return 0
		}
	case "reset":
		return 0
	case "merge":
		if has("--ff-only") {
			tr := g.tree(dir)
			sha, _ := g.resolve(dir, args[len(args)-1])
			tr.head = sha
			if tr.branch != "" {
				g.refs[tr.branch] = sha
			}
			return 0
		}
	case "merge-base":
		if has("--is-ancestor") {
			a, _ := g.resolve(dir, args[len(args)-2])
			b, _ := g.resolve(dir, args[len(args)-1])
			if a == b {
				return 0
			}
			return 1
		}
	}
	g.t.Errorf("unexpected git %v in %s", args, dir)
	return 1
}
