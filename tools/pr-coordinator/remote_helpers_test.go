package prcoord

// Shared helpers for the certification tests: Go fakes for gh (one draft
// PR), ssh, agent-coord and the routed-certification hooks, and a scripted
// git that models the checkout's worktrees for in-process unit tests.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// ---- gh ----

// certDraftOpts are fake_draft's keyword arguments.
type certDraftOpts struct {
	Base       string // default "base"
	ReviewHead string // the head Copilot reviewed (default: the PR head)
	Pending    bool   // a Copilot review request is pending
	Unresolved bool   // a review thread is unresolved
}

// certDraft is a fake gh serving one PR (#7) on branch "feature". Its
// draft state lives in ROOT/ready and other side effects in files next to
// it.
type certDraft struct {
	mu                              sync.Mutex
	state, notes, requests, queries string
	head, base, reviewHead          string
	// threads and requested are the GraphQL reviewThreads and
	// reviewRequests nodes.
	threads, requested string
}

// certDraftBranch is the fake PR's head branch.
const certDraftBranch = "feature"

// certFakeDraft installs a fake gh serving one PR and returns its
// ready-state path.
func certFakeDraft(c *Fixture, head string, o certDraftOpts) string {
	d := certNewDraft(c, head, o)
	c.Handle("gh", d.handle)
	return d.state
}

func certNewDraft(c *Fixture, head string, o certDraftOpts) *certDraft {
	base := o.Base
	if base == "" {
		base = "base"
	}
	reviewHead := o.ReviewHead
	if reviewHead == "" {
		reviewHead = head
	}
	threads, requested := `[]`, `[]`
	if o.Unresolved {
		threads = `[{"isResolved": false}]`
	}
	if o.Pending {
		requested = `[{"requestedReviewer": {"login": "copilot-pull-request-reviewer[bot]"}}]`
	}
	return &certDraft{
		state: filepath.Join(c.Root, "ready"), notes: filepath.Join(c.Root, "ready-notes"),
		requests: filepath.Join(c.Root, "review-requests"), queries: filepath.Join(c.Root, "review-queries"),
		head: head, base: base, reviewHead: reviewHead, threads: threads, requested: requested,
	}
}

// SetHead moves the PR to a new published head.
func (d *certDraft) SetHead(head string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.head, d.reviewHead = head, head
}

// certDraftReview is the GraphQL pull request row: an open, mergeable PR
// from trunk's "feature" branch without labels (arguments: head, review
// thread nodes, review request nodes, draft).
const certDraftReview = `{"data": {"repository": {"pullRequest": {
	"state": "OPEN", "baseRefName": "trunk", "headRefName": "feature", "headRefOid": %q,
	"isCrossRepository": false, "author": {"login": "owner"},
	"labels": {"nodes": [], "pageInfo": {"hasNextPage": false}},
	"reviewThreads": {"nodes": %s, "pageInfo": {"hasNextPage": false}},
	"reviewRequests": {"nodes": %s, "pageInfo": {"hasNextPage": false}},
	"reviewDecision": null, "mergeQueueEntry": null, "autoMergeRequest": null,
	"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "isDraft": %t}}}}`

func (d *certDraft) handle(inv *Invocation) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	args := inv.Args[1:]
	second := ""
	if len(args) > 1 {
		second = args[1]
	}
	switch {
	case inv.Prefix("api", "user"):
		inv.Printf("{\"login\": \"owner\"}\n")
	case inv.Prefix("api", "graphql"):
		inv.Printf(certDraftReview+"\n", d.head, d.threads, d.requested, !Exists(d.state))
	case strings.Contains(args[len(args)-1], "stacks?pull_request="):
		inv.Printf("HTTP/2 200 OK\n\n[]\n")
	case inv.Prefix("pr", "view"):
		inv.Printf(`{"number": 7, "headRefName": %q, "headRefOid": %q, "baseRefOid": %q, "isCrossRepository": false}`+"\n",
			certDraftBranch, d.head, d.base)
	case inv.Prefix("pr", "ready"):
		if inv.Has("--undo") {
			os.Remove(d.state)
		} else {
			os.WriteFile(d.state, nil, 0o644)
		}
	case inv.Prefix("pr", "checks"):
		bucket := "fail"
		if Exists(filepath.Join(filepath.Dir(d.state), "required-checks-passed")) {
			bucket = "pass"
		}
		inv.Printf(`[{"name": "required", "bucket": %q}]`+"\n", bucket)
		if bucket != "pass" {
			return 1
		}
	case inv.Prefix("pr", "merge"):
		os.WriteFile(filepath.Join(filepath.Dir(d.state), "merged-head"), []byte(inv.After("--match-head-commit")), 0o644)
	case inv.Prefix("pr", "comment"):
		os.WriteFile(d.notes, []byte(inv.After("--body")), 0o644)
	case inv.Prefix("pr", "edit") && inv.Has("@copilot"):
		f, _ := os.OpenFile(d.requests, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		fmt.Fprintln(f, d.head)
		f.Close()
	case strings.HasSuffix(second, "/reviews") || strings.Contains(second, "/reviews?"):
		count := 1
		if data, err := os.ReadFile(d.queries); err == nil {
			n, _ := strconv.Atoi(string(data))
			count = n + 1
		}
		os.WriteFile(d.queries, []byte(strconv.Itoa(count)), 0o644)
		inv.Printf(`[[{"commit_id": %q, "state": "COMMENTED", "user": {"login": "copilot-pull-request-reviewer[bot]", "type": "Bot"}}]]`+"\n", d.reviewHead)
	case strings.HasSuffix(second, "/status") || strings.Contains(second, "/status?"):
		inv.Printf(`[{"statuses": []}]` + "\n")
	case strings.HasSuffix(second, "/statuses") || strings.Contains(second, "/statuses?"):
		inv.Printf("[[]]\n")
	case strings.Contains(second, "/actions/workflows/"):
		inv.Printf(`{"workflow_runs": [{"head_sha": %q, "head_branch": %q, "head_repository": {"full_name": "example/gadgets"}, "pull_requests": [], "display_title": "PR area / ready_for_review / ready"}]}`+"\n",
			d.head, certDraftBranch)
	default:
		inv.Errorf("unexpected fake gh invocation: %v\n", args)
		return 1
	}
	return 0
}

// ---- other programs ----

// certFakeAgentCoord installs an agent-coord reporting no reservations.
func certFakeAgentCoord(c *Fixture) { c.Handle("agent-coord", Reply("{}\n", 0)) }

// certFakeSSH installs an ssh that runs the remote command (its last
// argument, a POSIX shell line) locally: `exit N` and `cd DIR && ...` are
// understood, everything else runs through the fixture's programs.
func certFakeSSH(c *Fixture) {
	c.Handle("ssh", func(inv *Invocation) int {
		argv := shellWords(inv)
		if len(argv) == 0 {
			return 0
		}
		if argv[0] == "exit" {
			code := 0
			if len(argv) > 1 {
				code, _ = strconv.Atoi(argv[1])
			}
			return code
		}
		sub := *inv
		if len(argv) > 3 && argv[0] == "cd" && argv[2] == "&&" {
			sub.Dir, argv = argv[1], argv[3:]
		}
		return sub.Run(argv...)
	})
}

// certAppend appends text to path from a fake.
func certAppend(path, text string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(text)
}

// certInProcess points in-process calls at the fixture: its project, its
// fake programs, clock and environment.
func certInProcess(t *testing.T, c *Fixture) {
	t.Helper()
	project, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	project.Prepare()
	Patch(t, &P, project)
	a := *app
	a.Runner, a.Clock, a.Environ, a.Executable = c.Runner, c.Clock, c.Env, "pr-coord"
	Patch(t, &app, &a)
}

// certPrepareWorktree is ProjectCLI.prepare_worktree: worktrees.prepare
// in-process against the fixture.
func certPrepareWorktree(t *testing.T, c *Fixture, head, kind string, pr int) (string, error) {
	t.Helper()
	if kind == "" {
		kind = "cert"
	}
	certInProcess(t, c)
	return prepareWorktree(context.Background(), pr, head, "feature", kind)
}

// certMustPrepare fails the test when preparation raises.
func certMustPrepare(t *testing.T, c *Fixture, head, kind string, pr int) string {
	t.Helper()
	wt, err := certPrepareWorktree(t, c, head, kind, pr)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	return wt
}

// certPrepareFails asserts a refusal (failure class ValueError) matching
// text.
func certPrepareFails(t *testing.T, c *Fixture, head, text string) {
	t.Helper()
	_, err := certPrepareWorktree(t, c, head, "cert", 7)
	if err == nil || failureClass(asValueError(err)) != "ValueError" || !strings.Contains(err.Error(), text) {
		t.Fatalf("expected ValueError %q, got %v", text, err)
	}
}

// certPlan reads the saved certification plan as written (decoded
// free-form, so assertions see exactly the keys the file holds).
func certPlan(c *Fixture, head, base string) map[string]any {
	return readJSONFile[map[string]any](c.T, c.DataPath("cert-plans", "7-"+head+"-"+base+".json"))
}

// certHoldLock takes a pr-coord lock file from the test (an flock on its
// own open file, so it excludes the code under test even in-process).
func certHoldLock(t *testing.T, c *Fixture, name string) func() {
	locks := c.DataPath("locks")
	if err := os.MkdirAll(locks, 0o755); err != nil {
		t.Fatal(err)
	}
	return holdLock(t, filepath.Join(locks, name), false)
}

// certLockFree reports whether a pr-coord lock is free right now.
func certLockFree(c *Fixture, name string) bool {
	return !lockHeld(c.T, c.DataPath("locks", name))
}

// ---- scripted git ----

// certTree is one worktree registered in the model.
type certTree struct {
	path, branch string
	// files is the commit whose tree the index and files hold; HEAD is the
	// branch, which another worktree on the same branch may move.
	files string
	dirty string // uncommitted changes (`git status --porcelain`)
}

// certGit models the git commands pr-coord runs while preparing and
// routing certification: a checkout on trunk, published branches on
// origin, local branches and registered worktrees. Calls it does not
// model fail the test.
type certGit struct {
	t        *testing.T
	mu       sync.Mutex
	checkout string
	// published maps origin branches to their heads; local maps local
	// branches to theirs.
	published, local map[string]string
	trees            []*certTree
	// fetchFailures is how many router fetches fail with a ref lock
	// error; routerFetches counts the attempts.
	fetchFailures, routerFetches int
	calls                        [][]string
}

const certBase = "1111111111111111111111111111111111111111"

// certNewGit installs a scripted git: trunk at certBase and branch
// "feature" published at head (but not checked out locally).
func certNewGit(c *Fixture, head string) *certGit {
	g := &certGit{t: c.T, checkout: c.Checkout,
		published: map[string]string{"trunk": certBase, "feature": head},
		local:     map[string]string{"trunk": certBase}}
	if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
		c.T.Fatal(err)
	}
	c.Handle("git", g.handle)
	return g
}

// AddTree registers an existing worktree (an implementer's checkout).
func (g *certGit) AddTree(path, branch string) *certTree {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := os.MkdirAll(path, 0o755); err != nil {
		g.t.Fatal(err)
	}
	if _, ok := g.local[branch]; !ok {
		g.local[branch] = g.published[branch]
	}
	tree := &certTree{path: Resolve(path), branch: branch, files: g.local[branch]}
	g.trees = append(g.trees, tree)
	return tree
}

// Push publishes branch at sha from the worktree at path (an implementer
// committing and pushing).
func (g *certGit) Push(path, branch, sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.local[branch], g.published[branch] = sha, sha
	if t := g.tree(Resolve(path)); t != nil {
		t.files = sha
	}
}

// RemoveTree unregisters the worktree at path.
func (g *certGit) RemoveTree(path string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	path = Resolve(path)
	for i, t := range g.trees {
		if t.path == path {
			g.trees = append(g.trees[:i], g.trees[i+1:]...)
			return
		}
	}
}

// Tree returns the registered worktree at path (nil if none).
func (g *certGit) Tree(path string) *certTree {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tree(Resolve(path))
}

func (g *certGit) tree(path string) *certTree {
	for _, tree := range g.trees {
		if tree.path == path {
			return tree
		}
	}
	return nil
}

// Calls returns the git calls with "-C DIR" removed and the directory
// prepended ("DIR: args...").
func (g *certGit) Calls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, c := range g.calls {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

// Ran reports whether any call contains the given subcommand words.
func (g *certGit) Ran(words string) bool {
	for _, c := range g.Calls() {
		if strings.Contains(c, " "+words) {
			return true
		}
	}
	return false
}

func (g *certGit) handle(inv *Invocation) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	args := inv.Args[1:]
	dir := inv.Dir
	if len(args) > 1 && args[0] == "-C" {
		dir, args = args[1], args[2:]
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	dir = Resolve(dir)
	g.calls = append(g.calls, append([]string{dir + ":"}, args...))
	out := func(s string) int {
		if s != "" {
			inv.Printf("%s\n", s)
		}
		return 0
	}
	fail := func() int {
		inv.Errorf("fatal: unmodelled git %v in %s\n", args, dir)
		g.t.Errorf("unmodelled git %v in %s", args, dir)
		return 128
	}
	tree := g.tree(dir)
	if dir == Resolve(g.checkout) {
		tree = &certTree{path: dir, branch: "trunk", files: g.local["trunk"]}
	}
	if len(args) == 0 {
		return fail()
	}
	switch args[0] {
	case "fetch":
		if strings.Join(args, " ") == "fetch -q --no-tags origin trunk pull/7/head" {
			g.routerFetches++
			if g.routerFetches <= g.fetchFailures {
				inv.Errorf("error: cannot lock ref 'refs/remotes/origin/trunk': is at %s but expected %s\n",
					strings.Repeat("1", 40), strings.Repeat("2", 40))
				return 1
			}
		}
		return 0
	case "rev-parse":
		if len(args) != 2 {
			return fail()
		}
		ref := args[1]
		switch {
		case ref == "HEAD" && tree != nil:
			return out(g.local[tree.branch])
		case strings.HasPrefix(ref, "refs/remotes/origin/"):
			return out(g.published[strings.TrimPrefix(ref, "refs/remotes/origin/")])
		case strings.HasPrefix(ref, "refs/heads/"):
			return out(g.local[strings.TrimPrefix(ref, "refs/heads/")])
		case strings.HasSuffix(ref, "^{tree}"):
			return out("tree-" + strings.TrimSuffix(ref, "^{tree}"))
		}
	case "worktree":
		switch {
		case len(args) > 1 && args[1] == "list":
			var b strings.Builder
			fmt.Fprintf(&b, "worktree %s\x00HEAD %s\x00branch refs/heads/trunk\x00\x00", g.checkout, g.local["trunk"])
			for _, t := range g.trees {
				fmt.Fprintf(&b, "worktree %s\x00HEAD %s\x00branch refs/heads/%s\x00\x00", t.path, g.local[t.branch], t.branch)
			}
			inv.Printf("%s", b.String())
			return 0
		case len(args) > 1 && args[1] == "add":
			rest := args[2:]
			force, track := false, ""
			var pos []string
			for i := 0; i < len(rest); i++ {
				switch rest[i] {
				case "-q":
				case "--force":
					force = true
				case "--track":
				case "-b":
					i++
					track = rest[i]
				default:
					pos = append(pos, rest[i])
				}
			}
			wt, branch := pos[0], ""
			if track != "" {
				branch = track
				g.local[branch] = g.published[branch]
			} else {
				branch = pos[1]
				for _, t := range g.trees {
					if t.branch == branch && !force {
						inv.Errorf("fatal: '%s' is already used by worktree at '%s'\n", branch, t.path)
						return 128
					}
				}
			}
			if err := os.MkdirAll(wt, 0o755); err != nil {
				return fail()
			}
			g.trees = append(g.trees, &certTree{path: Resolve(wt), branch: branch, files: g.local[branch]})
			return 0
		}
	case "branch":
		if len(args) == 3 && args[1] == "--list" {
			if _, ok := g.local[args[2]]; ok {
				return out("  " + args[2])
			}
			return 0
		}
	case "status":
		if tree != nil {
			if tree.dirty == "" && tree.files != g.local[tree.branch] {
				return out("M  feature.txt") // the branch moved under this worktree
			}
			return out(tree.dirty)
		}
	case "merge":
		if len(args) == 3 && args[1] == "--ff-only" && tree != nil {
			g.local[tree.branch], tree.files = args[2], args[2]
			return 0
		}
	case "ls-files":
		return 0
	case "diff":
		if tree != nil && tree.dirty != "" {
			return 1
		}
		return 0
	case "write-tree":
		if tree != nil {
			return out("tree-" + tree.files)
		}
	case "reset":
		if tree != nil && strings.Join(args, " ") == "reset -q --hard" {
			tree.files, tree.dirty = g.local[tree.branch], ""
			return 0
		}
	case "symbolic-ref":
		if tree != nil {
			return out(tree.branch)
		}
	}
	return fail()
}

// ---- routed certification ----

// certRouterReply is the ready router's output.
type certRouterReply struct {
	Layers []string `json:"layers"`
	Base   string   `json:"base"`
	Head   string   `json:"head"`
}

// certRoutedConfig is the routed-checkout scenario's configuration and
// fakes (ProjectCLI.routed_checkout): a router requiring the generic
// layer, an environment selector, checkout hooks that link shared inputs
// and a certifier that copies one input to the evidence file. It returns
// the checkout the hooks prepare.
func certRoutedConfig(c *Fixture, head, base string, remote, prepareFails bool, busy string, certHostWait *int) string {
	shared := filepath.Join(c.Root, "shared-inputs")
	c.WriteFile(filepath.Join(shared, "wheel"), "cached wheel")
	evidence := filepath.Join(c.Root, "evidence")
	c.Handle("router", func(inv *Invocation) int {
		inv.Printf("%s\n", mustJSON(c.T, certRouterReply{[]string{"generic"}, inv.Args[1], inv.Args[2]}))
		return 0
	})
	c.Handle("selector", func(inv *Invocation) int {
		if strings.Join(inv.Args[1:], " ") != base+" "+head+" generic" {
			inv.Errorf("selector args %v\n", inv.Args[1:])
			return 1
		}
		inv.Printf("default dev\n")
		return 0
	})
	c.Handle("checkout-hooks", func(inv *Invocation) int {
		step, path := inv.Args[1], inv.Args[2]
		links := filepath.Join(path, "out/certify")
		inputs := filepath.Join(links, "inputs")
		switch step {
		case "prepare":
			if err := os.MkdirAll(links, 0o755); err != nil {
				inv.Errorf("%v\n", err)
				return 1
			}
			if err := os.Symlink(inv.Args[3], inputs); err != nil {
				inv.Errorf("%v\n", err)
				return 1
			}
			if inv.Args[4] == "fail" {
				return 2
			}
			for _, env := range strings.Fields(inv.Args[5]) {
				os.MkdirAll(filepath.Join(path, ".pixi/envs", env), 0o755)
			}
		case "cleanup":
			os.Remove(inputs)
		default:
			for _, env := range []string{"default", "dev"} {
				if !IsDir(filepath.Join(path, ".pixi/envs", env)) {
					inv.Errorf("environment %s missing\n", env)
					return 1
				}
			}
			data, err := os.ReadFile(filepath.Join(inputs, "wheel"))
			if err != nil {
				inv.Errorf("%v\n", err)
				return 1
			}
			os.WriteFile(inv.Args[3], data, 0o644)
		}
		return 0
	})
	worktree := "{worktree}"
	if remote {
		worktree = "{remote_worktree}"
	}
	outcome := "pass"
	if prepareFails {
		outcome = "fail"
	}
	prepare := []string{"checkout-hooks", "prepare", worktree, shared, outcome, "{envs}"}
	checkout := filepath.Join(c.Root, "wt-cert7")
	kind := "local"
	if remote {
		checkout = filepath.Join(c.Root, "worker", "scratch", "certify-"+head)
		kind = "remote"
	}
	waitLine := ""
	if certHostWait != nil {
		waitLine = "cert_host_wait = " + strconv.Itoa(*certHostWait) + "\n"
	}
	checkoutPrepare := prepare
	if remote {
		checkoutPrepare = []string{"use-host-hook"}
	}
	config := "\n[certification]\n" + waitLine +
		"ready_router = [\"router\", \"{base}\", \"{head}\"]\n" +
		"environments = [\"selector\", \"{base}\", \"{sha}\", \"{layer}\"]\n" +
		"controller_prepare = [\"must-not-install\"]\n" +
		kind + "_prepare = [\"must-not-install\"]\n" +
		kind + "_checkout_prepare = " + mustJSON(c.T, checkoutPrepare) + "\n" +
		kind + "_cleanup = " + mustJSON(c.T, []string{"checkout-hooks", "cleanup", worktree}) + "\n" +
		kind + "_command = " + mustJSON(c.T, []string{"checkout-hooks", "certify", worktree, evidence}) + "\n" +
		"[certification.slots]\ngeneric = [\"native\"]\n[hosts.native]\n"
	if remote {
		config += "\nssh = \"fixture-worker\"\n" +
			"checkout = " + jsonQuote(filepath.Join(c.Root, "worker")) + "\n" +
			"cert_prepare = [\"must-not-install\"]\n" +
			"cert_checkout_prepare = " + mustJSON(c.T, prepare) + "\n"
		if busy != "" {
			config += "cert_admission = [\"admission\"]\n"
			c.Handle("admission", func(inv *Invocation) int {
				if busy == "initial" || Exists(checkout) {
					return 1
				}
				return 0
			})
		}
	}
	c.AppendConfig(config)
	return checkout
}

// certRoutedVerify runs cert-pr and checks the routed-checkout outcome.
func certRoutedVerify(t *testing.T, c *Fixture, head, checkout string, prepareFails bool, busy string) {
	t.Helper()
	evidence := filepath.Join(c.Root, "evidence")
	result := c.Run(Opts{Check: true}, "cert-pr", "--head", head, "7")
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
	certs := readJSONFile[state.State](t, c.DataPath("state.json")).Certs
	if len(certs) != 1 {
		t.Fatalf("certs: %s", mustJSON(t, certs))
	}
	status := certs[0].Status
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

// certRoutedCheckout is ProjectCLI.routed_checkout with scripted git.
func certRoutedCheckout(t *testing.T, remote, prepareFails bool, busy string, certHostWait *int) {
	c := NewFixture(t)
	head := strings.Repeat("a", 40)
	certNewGit(c, head)
	certFakeDraft(c, head, certDraftOpts{Base: certBase})
	certFakeAgentCoord(c)
	certFakeSSH(c)
	checkout := certRoutedConfig(c, head, certBase, remote, prepareFails, busy, certHostWait)
	certRoutedVerify(t, c, head, checkout, prepareFails, busy)
}

// certSetupRoutedCert is ProjectCLI.setup_routed_cert with scripted git:
// a router returning layers and a local certifier that records its layer.
func certSetupRoutedCert(c *Fixture, layers []string, extraCert, extraHosts string, slotsBlock *string) (string, string, string, *certGit) {
	head := strings.Repeat("a", 40)
	g := certNewGit(c, head)
	certFakeDraft(c, head, certDraftOpts{Base: certBase})
	certFakeAgentCoord(c)
	certFakeSSH(c)
	ran := filepath.Join(c.Root, "cert-command")
	if layers == nil {
		layers = []string{"generic"}
	}
	c.Handle("router", func(inv *Invocation) int {
		inv.Printf("%s\n", mustJSON(c.T, certRouterReply{layers, inv.Args[1], inv.Args[2]}))
		return 0
	})
	c.Handle("certify", func(inv *Invocation) int {
		os.WriteFile(inv.Args[1], []byte(inv.Args[2]), 0o644)
		return 0
	})
	slots := "generic = [\"local\"]\n"
	if slotsBlock != nil {
		slots = *slotsBlock
	}
	c.AppendConfig("\n[certification]\n" +
		"ready_router = [\"router\", \"{base}\", \"{head}\"]\n" +
		"local_command = [\"certify\", " + jsonQuote(ran) + ", \"{layer}\"]\n" +
		extraCert + "[certification.slots]\n" + slots + "[hosts.local]\n" +
		"platform = \"linux-x64\"\nslots = 1\n" + extraHosts)
	return head, certBase, ran, g
}
