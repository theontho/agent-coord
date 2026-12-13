package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func certNoLock(string, bool, string) func() { return func() {} }

func TestCertificationWaitsWhenTheControllerFindsTheHostBusy(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "locks"), 0o755); err != nil {
		t.Fatal(err)
	}
	WithProject(t, `
[certification]
busy_markers = ["No available certification host"]
test_failure_markers = ["failed tests"]
local_command = ["certify"]
[certification.slots]
generic = ["worker"]
[hosts.worker]
slots = 1
`, root)
	var calls [][]string
	var states []string
	alwaysBusy := false
	Patch(t, &remoteLocked, certNoLock)
	Patch(t, &remoteRun, func(argv []string, o RunOpts) *Proc {
		calls = append(calls, argv)
		busy := alwaysBusy || len(calls) == 1
		text := "ok\n"
		if busy {
			text = "No available certification host\n"
		}
		fmt.Fprint(o.Stdout, text)
		code := 0
		if busy {
			code = 1
		}
		return &Proc{Args: argv, Code: code}
	})
	Patch(t, &remoteRecord, func(args ...any) {
		if args[0] == "cert-state" {
			states = append(states, PyStr(args[2]))
		}
	})
	Patch(t, &remoteJSONGh, func(...string) any { return NewMap("headRefOid", strings.Repeat("a", 40)) })
	Patch(t, &remoteCertArgs, func(string, int, string, string, string, string) map[string]any { return map[string]any{} })
	Patch(t, &remoteAgentCoordStatus, func(func([]string, RunOpts) *Proc) *Map { return NewMap() })
	Patch(t, &remoteSleep, func(float64) {})
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)

	if code := remoteCertify(root, 7, "generic", a, b, RemoteCertifyOpts{}); code != 0 {
		t.Fatalf("code %d", code)
	}
	if len(calls) != 2 {
		t.Fatalf("calls %v", calls)
	}
	for _, s := range states {
		if s == "error" {
			t.Fatalf("states %v", states)
		}
	}
	if states[len(states)-1] != "pass" {
		t.Fatalf("states %v", states)
	}

	// #27: a controller that reports busy repeatedly must not provision a third time.
	alwaysBusy = true
	if code := remoteCertify(root, 7, "generic", a, b, RemoteCertifyOpts{}); code != 1 {
		t.Fatalf("code %d", code)
	}
	refused := Raises(func() { remoteCertify(root, 7, "generic", a, b, RemoteCertifyOpts{}) })
	if refused == nil || !refused.IsA("RuntimeError") || !strings.Contains(refused.Msg, "third identical attempt refused") {
		t.Fatalf("refused: %v", refused)
	}
	if len(calls) != 3 {
		t.Fatalf("calls %d", len(calls))
	}
	logs, _ := filepath.Glob(filepath.Join(root, "logs", "retry-cert-*.log"))
	sort.Strings(logs)
	if len(logs) != 2 {
		t.Fatalf("logs %v", logs)
	}
	for _, log := range logs {
		if !strings.Contains(refused.Msg, log) {
			t.Fatalf("%s not in %s", log, refused.Msg)
		}
		data, _ := os.ReadFile(log)
		if !strings.Contains(string(data), "busy:") {
			t.Fatalf("log %s", data)
		}
	}
}

func TestCertificationSkipsAtOnceWhenNoHostIsOnline(t *testing.T) {
	root := t.TempDir()
	WithProject(t, `
[certification]
must_run = ["generic"]
[certification.slots]
macos = ["laptop"]
[hosts.laptop]
slots = 1
ssh = "laptop"
`, root)
	var states []string
	var ran [][]string
	Patch(t, &remoteLocked, certNoLock)
	Patch(t, &remoteRecord, func(args ...any) {
		if args[0] == "cert-state" {
			states = append(states, PyStr(args[2]))
		}
	})
	Patch(t, &remoteRun, func(argv []string, o RunOpts) *Proc { ran = append(ran, argv); return &Proc{} })
	Patch(t, &remoteAgentCoordStatus, func(func([]string, RunOpts) *Proc) *Map { return NewMap() })
	Patch(t, &remoteReachable, func(string) bool { return false })
	Patch(t, &remoteSleep, func(float64) { t.Fatal("waited for an offline host") })
	if code := remoteCertify(root, 7, "macos", strings.Repeat("a", 40), strings.Repeat("b", 40), RemoteCertifyOpts{}); code != 0 {
		t.Fatalf("code %d", code)
	}
	if states[len(states)-1] != "skipped" {
		t.Fatalf("states %v", states)
	}
	if len(ran) != 0 {
		t.Fatalf("ran %v", ran)
	}
}

func TestCertificationFiltersReservationsBeforeRemoteProvisioning(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "state")
	sha := strings.Repeat("a", 40)
	manual := Must(`{"locks": {"mac-alias": {"reason": "whole-genome run"}}}`)
	short := Must(`{"locks": {"mac-alias": {"reason": "remote certification"}}}`)
	long := Must(`{"leases": [{"locks": ["mac-alias"], "label": "remote certification", "expect": 7200}]}`)
	worker := Must(`{"leases": [{"locks": ["worker-cert"], "label": "benchmark", "expect": 300}]}`)
	empty := Must(`{}`)
	cases := []struct {
		name       string
		controller []any
		worker     any
		required   bool
		prepared   string
	}{
		{"optional", []any{manual}, empty, false, ""},
		{"long", []any{long}, empty, false, ""},
		{"required", []any{manual, manual, empty}, empty, true, "mac"},
		{"alternative", []any{manual}, empty, false, "spare"},
		{"transient", []any{short, empty}, empty, false, "mac"},
		{"worker", []any{empty}, worker, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slots := []any{"mac"}
			if tc.prepared == "spare" {
				slots = []any{"mac", "spare"}
			}
			mustRun := []any{}
			if tc.required {
				mustRun = []any{"macos"}
			}
			WithProject(t, fmt.Sprintf(`
[certification]
must_run = %s
remote_prepare = ["prepare"]
remote_command = ["certify"]
[certification.slots]
macos = %s
[hosts.mac]
ssh = "mac-alias"
agent_coord = true
cert_worker_lock = "worker-cert"
[hosts.spare]
ssh = "spare"
`, JSONCompact(mustRun), JSONCompact(slots)), data)
			next := 0
			var states []string
			var events [][2]string
			Patch(t, &remoteReachable, func(string) bool { return true })
			Patch(t, &runHook, func(argv []string, o RunOpts) *Proc {
				if next >= len(tc.controller) {
					t.Fatalf("StopIteration: unexpected controller read %v", argv)
				}
				snapshot := tc.controller[next]
				next++
				return &Proc{Args: argv, Stdout: JSONCompact(snapshot)}
			})
			Patch(t, &remoteRemote, func(host string, argv []string, cwd string, o RunOpts) *Proc {
				if argv[0] == "agent-coord" {
					return &Proc{Args: argv, Stdout: JSONCompact(tc.worker)}
				}
				events = append(events, [2]string{host, argv[0]})
				return &Proc{Args: argv}
			})
			Patch(t, &remoteRun, func(argv []string, o RunOpts) *Proc {
				events = append(events, [2]string{"controller", argv[0]})
				return &Proc{Args: argv}
			})
			Patch(t, &remoteJSONGh, func(...string) any { return NewMap("headRefOid", sha) })
			Patch(t, &remoteRecord, func(args ...any) {
				if args[0] == "cert-state" {
					states = append(states, PyStr(args[2]))
				}
			})
			Patch(t, &remoteSleep, func(float64) { events = append(events, [2]string{"sleep", ""}) })
			if code := remoteCertify(root, 7, "macos", sha, strings.Repeat("b", 40), RemoteCertifyOpts{}); code != 0 {
				t.Fatalf("code %d", code)
			}
			var want [][2]string
			for i := 0; i < len(tc.controller)-1; i++ {
				want = append(want, [2]string{"sleep", ""})
			}
			if tc.prepared != "" {
				want = append(want, [2]string{tc.prepared, "prepare"}, [2]string{"controller", "certify"})
			}
			if fmt.Sprint(events) != fmt.Sprint(want) {
				t.Fatalf("events %v, want %v", events, want)
			}
			wantStates := []string{"queued", "skipped"}
			if tc.prepared != "" {
				wantStates = []string{"queued", "running", "pass"}
			}
			if fmt.Sprint(states) != fmt.Sprint(wantStates) {
				t.Fatalf("states %v, want %v", states, wantStates)
			}
		})
	}
}

func TestCertPrPreparesOnlyTheRequestedPublishedHead(t *testing.T) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "switch", "trunk")
	certFakeDraft(c, head, certDraftOpts{})
	certFakeAgentCoord(c)
	c.AppendConfig(`
[certification]
default_targets = ["generic"]
local_command = ["python3", "-c", "from pathlib import Path; assert Path('feature.txt').exists()"]
[certification.slots]
generic = ["local"]
[hosts.local]
`)
	stale := c.Try("cert-pr", "7", "--head", strings.Repeat("c", 40))
	if !strings.Contains(stale.Stderr, "head changed") {
		t.Fatal(stale.Stderr)
	}
	if Exists(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal("prepared a stale head")
	}
	result := c.Run(Opts{Timeout: 10 * time.Second}, "cert-pr", "7", "--head", head)
	if result.Code != 0 {
		t.Fatal(result.Stderr)
	}
	if !strings.Contains(result.Stdout, "prepared cert worktree") {
		t.Fatal(result.Stdout)
	}
	if !IsFile(filepath.Join(c.Root, "wt-cert7", "feature.txt")) {
		t.Fatal("feature.txt missing")
	}
	cert := Idx(c.ReadJSON(c.DataPath("state.json")), "certs", 0)
	if Idx(cert, "status") != "pass" {
		t.Fatal(JSONCompact(cert))
	}
}

func TestCertWorktreeIsDedicatedEvenWhenImplementerHasTheBranch(t *testing.T) {
	c := NewFixture(t)
	implementer, head := certImplementerCheckout(c)
	c.WriteFile(filepath.Join(implementer, "notes.txt"), "implementer's untracked work")
	before := certListNames(t, implementer)
	cert := certMustPrepare(t, c, head, "cert", 7)
	if cert != Resolve(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal(cert)
	}
	if certGit(c, cert, "rev-parse", "HEAD") != head || certGit(c, cert, "branch", "--show-current") != "feature" ||
		certGit(c, cert, "status", "--porcelain") != "" {
		t.Fatal("cert worktree not clean at head on feature")
	}
	if fmt.Sprint(certListNames(t, implementer)) != fmt.Sprint(before) {
		t.Fatal("implementer files changed")
	}
	if certGit(c, implementer, "rev-parse", "HEAD") != head {
		t.Fatal("implementer moved")
	}
	if got := certGit(c, implementer, "status", "--porcelain"); got != "?? notes.txt" {
		t.Fatal(got)
	}
	// A second certification of the same head reuses the dedicated worktree.
	if got := certMustPrepare(t, c, head, "cert", 7); got != cert {
		t.Fatal(got)
	}
	// Training still prefers the implementer's checkout over the certification one.
	os.Remove(filepath.Join(implementer, "notes.txt"))
	if got := certMustPrepare(t, c, head, "train", 7); got != Resolve(implementer) {
		t.Fatal(got)
	}
}

func TestCertWorktreeFollowsAPushedBranchButNeverMovesIt(t *testing.T) {
	c := NewFixture(t)
	implementer, head := certImplementerCheckout(c)
	cert := certMustPrepare(t, c, head, "cert", 7)
	if cert != Resolve(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal(cert)
	}
	c.WriteFile(filepath.Join(implementer, "feature.txt"), "second change")
	certGit(c, implementer, "commit", "-qam", "unpushed")
	unpushed := certGit(c, implementer, "rev-parse", "HEAD")
	certPrepareFails(t, c, head, "not at the published head")
	if certGit(c, "", "rev-parse", "refs/heads/feature") != unpushed || certGit(c, implementer, "status", "--porcelain") != "" {
		t.Fatal("implementer branch changed")
	}

	certGit(c, implementer, "push", "-q", "origin", "feature")
	if got := certMustPrepare(t, c, unpushed, "cert", 7); got != cert {
		t.Fatal(got)
	}
	if certGit(c, cert, "status", "--porcelain") != "" || c.ReadFile(filepath.Join(cert, "feature.txt")) != "second change" {
		t.Fatal("cert worktree did not follow the pushed branch")
	}

	// Someone else pushed: the implementer's branch is behind and stays there.
	other := filepath.Join(c.Root, "other-clone")
	certGit(c, c.Root, "clone", "-q", "-b", "feature", filepath.Join(c.Root, "remote.git"), other)
	certGit(c, other, "-c", "user.email=bot@example.invalid", "-c", "user.name=Bot", "commit", "-q", "--allow-empty", "-m", "bot")
	certGit(c, other, "push", "-q", "origin", "feature")
	published := certGit(c, other, "rev-parse", "HEAD")
	certPrepareFails(t, c, published, "not at the published head")
	if certGit(c, "", "rev-parse", "refs/heads/feature") != unpushed || certGit(c, implementer, "status", "--porcelain") != "" {
		t.Fatal("implementer branch changed")
	}
}

func TestCertWorktreeKeepsUnexplainedChanges(t *testing.T) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "switch", "trunk")
	cert := certMustPrepare(t, c, head, "cert", 7)
	c.WriteFile(filepath.Join(cert, "feature.txt"), "hand edit")
	certPrepareFails(t, c, head, "dirty worktree")
	if c.ReadFile(filepath.Join(cert, "feature.txt")) != "hand edit" {
		t.Fatal("hand edit lost")
	}
}

func TestCertWorktreeKeepsAStagedRevertWhenTheBranchHasNotMoved(t *testing.T) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "switch", "trunk")
	cert := certMustPrepare(t, c, head, "cert", 7)
	// The branch reflog holds the base tree, but the branch never moved.
	certGit(c, cert, "checkout", "HEAD~1", "--", "feature.txt")
	staged := certGit(c, cert, "diff", "--cached", "--name-only")
	certPrepareFails(t, c, head, "dirty worktree")
	if certGit(c, cert, "diff", "--cached", "--name-only") != staged || c.ReadFile(filepath.Join(cert, "feature.txt")) != "initial" {
		t.Fatal("staged revert lost")
	}
}

func TestTrainingNeverUsesTheCertificationWorktree(t *testing.T) {
	c := NewFixture(t)
	implementer, head := certImplementerCheckout(c)
	cert := certMustPrepare(t, c, head, "cert", 7)
	c.WriteFile(filepath.Join(implementer, "feature.txt"), "second change")
	certGit(c, implementer, "commit", "-qam", "pushed")
	certGit(c, implementer, "push", "-q", "origin", "feature")
	pushed := certGit(c, implementer, "rev-parse", "HEAD")
	certGit(c, "", "worktree", "remove", implementer)
	train := certMustPrepare(t, c, pushed, "train", 7)
	if train != filepath.Join(c.Root, "wt-pr7") {
		t.Fatal(train)
	}
	if certGit(c, train, "rev-parse", "HEAD") != pushed || certGit(c, train, "status", "--porcelain") != "" {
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

func TestTrainingNeverUsesAnotherPrsCertificationWorktree(t *testing.T) {
	c := NewFixture(t)
	implementer, head := certImplementerCheckout(c)
	cert := certMustPrepare(t, c, head, "cert", 7)
	if cert != Resolve(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal(cert)
	}
	c.WriteFile(filepath.Join(implementer, "feature.txt"), "second change")
	certGit(c, implementer, "commit", "-qam", "pushed")
	certGit(c, implementer, "push", "-q", "origin", "feature")
	pushed := certGit(c, implementer, "rev-parse", "HEAD")
	certGit(c, "", "worktree", "remove", implementer)

	// PR 8 reuses the same branch while wt-cert7 is its only checkout.
	train := certMustPrepare(t, c, pushed, "train", 8)
	if train != filepath.Join(c.Root, "wt-pr8") {
		t.Fatal(train)
	}
	if certGit(c, train, "rev-parse", "HEAD") != pushed || certGit(c, train, "status", "--porcelain") != "" {
		t.Fatal("train worktree not at pushed head")
	}
	if c.ReadFile(filepath.Join(cert, "feature.txt")) != "changed on branch" {
		t.Fatal("cert worktree changed by training")
	}

	// is_cert_tree respects configured cert_pattern and worktree_root.
	custom := filepath.Join(c.Root, "custom.toml")
	c.WriteFile(custom, strings.Replace(c.ReadFile(c.Config), "[paths]\n", "[paths]\ncert_pattern = \"cert.pr-{pr}\"\n", 1))
	project, err := NewProject("gadgets", ProjectOpts{ConfigFile: custom, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	old := P
	P = project
	defer func() { P = old }()
	if !worktreesIsCertTree(filepath.Join(c.Root, "cert.pr-7")) ||
		worktreesIsCertTree(filepath.Join(c.Root, "certXpr-7")) ||
		worktreesIsCertTree(filepath.Join(c.Root, "wt-cert7")) ||
		worktreesIsCertTree(filepath.Join(filepath.Dir(c.Root), "cert.pr-7")) {
		t.Fatal("is_cert_tree ignored the configured pattern")
	}
}

func TestCertPrWaitsForAnOlderRunToReleaseTheCertWorktree(t *testing.T) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "switch", "trunk")
	certFakeDraft(c, head, certDraftOpts{})
	certFakeAgentCoord(c)
	c.AppendConfig(`
[certification]
default_targets = ["generic"]
local_command = ["python3", "-c", "pass"]
[certification.slots]
generic = ["local"]
[hosts.local]
`)
	release := certHoldLock(t, c, "cert-worktree-pr-7.lock")
	newer := c.Background("cert-pr", "7", "--head", head)
	time.Sleep(1500 * time.Millisecond)
	if newer.Exited() {
		t.Fatal("did not wait for the older run")
	}
	if Exists(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal("prepared while the older run held the worktree")
	}
	release()
	code, stdout, stderr, ok := newer.Wait(15 * time.Second)
	if !ok || code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "waiting for an older certification") || !strings.Contains(stdout, "prepared cert worktree") {
		t.Fatal(stdout)
	}
}

func Test1632PendingOrActionableReviewBlocksCertificationUntilForced(t *testing.T) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "switch", "trunk")
	certFakeAgentCoord(c)
	c.AppendConfig(`
[certification]
local_command = ["true"]
[certification.slots]
generic = ["local"]
[hosts.local]
`)
	for _, reason := range []certDraftOpts{
		{Pending: true},
		{Unresolved: true},
		{ReviewHead: strings.Repeat("b", 40)},
	} {
		certFakeDraft(c, head, reason)
		result := c.Try("cert-pr", "7", "generic")
		if result.Code != 1 || !strings.Contains(result.Stderr, "--force") {
			t.Fatalf("%+v: %d %s", reason, result.Code, result.Stderr)
		}
		if Exists(filepath.Join(c.Root, "wt-cert7")) {
			t.Fatal("prepared an unsettled head")
		}
	}
	result := c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "cert-pr", "7", "generic", "--force")
	if !strings.Contains(result.Stderr, "WARNING") || !IsDir(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal(result.Stderr)
	}
}

func Test1632PolicyRouterKeepsWorkflowSmokeHostedAndNeverProvisions(t *testing.T) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "push", "origin", "HEAD:refs/pull/7/head")
	certGit(c, "", "switch", "trunk")
	base := certGit(c, "", "rev-parse", "HEAD")
	certFakeDraft(c, head, certDraftOpts{Base: base})
	// Unlike the Python test, keep the host controller hermetic.
	certFakeAgentCoord(c)
	ran := filepath.Join(c.Root, "cert-command")
	router := `print('routed=true\ncli=false\nrequired_layers=["generic", "linux-x64"]\nmove_modules=[]')`
	c.AppendConfig(`
[certification]
ready_router_format = "actions"
ready_router = ` + JSONCompact([]any{"python3", "-c", router, "{base}", "{head}"}) + `
controller_prepare = ["must-not-provision"]
local_prepare = ["must-not-provision"]
local_cleanup = ["python3", "-c", "from pathlib import Path; Path('unexpected-cleanup').touch()"]
local_command = ["python3", "-c", "from pathlib import Path; import sys; Path(sys.argv[1]).write_text(sys.argv[2])", ` + jsonQuote(ran) + `, "{layer}"]
[certification.slots]
generic = ["local"]
linux = ["local"]
[certification.layers]
linux = "platform"
[hosts.local]
platform = "linux-x64"
slots = 2
`)
	c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "cert-pr", "7")
	if c.ReadFile(ran) != "generic" {
		t.Fatal(c.ReadFile(ran))
	}
	if Exists(filepath.Join(c.Root, "wt-cert7", "unexpected-cleanup")) {
		t.Fatal("cleanup ran")
	}
	rerun := c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "cert-pr", "7")
	if !strings.Contains(rerun.Stdout, "already settled") {
		t.Fatal(rerun.Stdout)
	}
	AssertEqualJSON(t, Idx(certPlan(c, head, base), "hosted"), []any{})
}

func TestIssue38RoutedLocalCertInstallsSelectedEnvironmentsAndLinksInputs(t *testing.T) {
	certRoutedCheckout(t, false, false, "", nil)
}

func TestIssue38RoutedRemoteCertPreparesExactHeadWithHostOverride(t *testing.T) {
	certRoutedCheckout(t, true, false, "", nil)
}

func TestIssue38RoutedRemoteCertCleansUpPartialPreparation(t *testing.T) {
	certRoutedCheckout(t, true, true, "", nil)
}

func TestIssue38BusyRemoteCertFallsBackWithoutRunningCertifier(t *testing.T) {
	zero := 0
	certRoutedCheckout(t, true, false, "initial", &zero)
}

func TestIssue38RemoteCertCleansUpIfHostBecomesBusy(t *testing.T) {
	certRoutedCheckout(t, true, false, "after-prepare", nil)
}

func TestRoutedCertWaitsForBusyHostLockBeforeFallingBack(t *testing.T) {
	c := NewFixture(t)
	head, base, ran := certSetupRoutedCert(c, nil, "cert_host_wait = 5\ncert_host_poll = 0.05\n", "", nil)
	release := certHoldLock(t, c, "cert-host-local-0.lock")
	proc := c.Background("cert-pr", "7", "--head", head)
	first := certReadLine(t, proc)
	if !strings.Contains(first, "waiting for local") {
		t.Fatal(first)
	}
	release()
	code, stdout, stderr, ok := proc.Wait(10 * time.Second)
	if !ok || code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if strings.Count(stdout, "waiting for local") != 1 || strings.Contains(stdout, "hosted fallback") {
		t.Fatal(stdout)
	}
	if c.ReadFile(ran) != "generic" {
		t.Fatal("certifier did not run")
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": []}`))
}

func TestRoutedCertWaitsForBusyCertCapacityThenRunsLocally(t *testing.T) {
	c := NewFixture(t)
	counter := filepath.Join(c.Root, "admission-count")
	check := "from pathlib import Path; p = Path('" + counter + "'); " +
		"n = int(p.read_text()) + 1 if p.exists() else 1; " +
		"p.write_text(str(n)); raise SystemExit(0 if n >= 3 else 1)"
	head, base, ran := certSetupRoutedCert(c, nil, "cert_host_wait = 5\ncert_host_poll = 0.05\n",
		"cert_admission = "+JSONCompact([]any{"python3", "-c", check})+"\n", nil)
	result := c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "cert-pr", "7", "--head", head)
	if strings.Count(result.Stdout, "waiting for local") != 1 || strings.Contains(result.Stdout, "hosted fallback") {
		t.Fatal(result.Stdout)
	}
	if c.ReadFile(ran) != "generic" {
		t.Fatal("certifier did not run")
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": []}`))
}

func TestRoutedCertFallsBackAfterBoundedHostWaitExpires(t *testing.T) {
	c := NewFixture(t)
	head, base, ran := certSetupRoutedCert(c, nil, "cert_host_wait = 0.25\ncert_host_poll = 0.05\n", "", nil)
	release := certHoldLock(t, c, "cert-host-local-0.lock")
	result := c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "cert-pr", "7", "--head", head)
	release()
	if strings.Count(result.Stdout, "waiting for local") != 1 || !strings.Contains(result.Stdout, "hosted fallback for generic") {
		t.Fatal(result.Stdout)
	}
	if Exists(ran) || Exists(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal("certified despite the busy host")
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": ["generic"]}`))
}

func TestRoutedCertStopsWaitingWhenHeadMoves(t *testing.T) {
	c := NewFixture(t)
	head, base, ran := certSetupRoutedCert(c, nil, "cert_host_wait = 5\ncert_host_poll = 0.05\n", "", nil)
	release := certHoldLock(t, c, "cert-host-local-0.lock")
	defer release()
	proc := c.Background("cert-pr", "7", "--head", head)
	first := certReadLine(t, proc)
	if !strings.Contains(first, "waiting for local") {
		t.Fatal(first)
	}
	movedAt := time.Now()
	certFakeDraft(c, strings.Repeat("b", 40), certDraftOpts{Base: base})
	code, _, stderr, ok := proc.Wait(10 * time.Second)
	if !ok || code != 1 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if time.Since(movedAt) >= 3*time.Second {
		t.Fatal("kept waiting after the head moved")
	}
	if !strings.Contains(stderr, "head changed") {
		t.Fatal(stderr)
	}
	if Exists(ran) || Exists(filepath.Join(c.Root, "wt-cert7")) || Exists(c.DataPath("cert-plans", "7-"+head+"-"+base+".json")) {
		t.Fatal("certified or saved a plan for a moved head")
	}
}

func TestRoutedCertDoesNotWaitWhenNoLocalHostMapsToLayer(t *testing.T) {
	c := NewFixture(t)
	head, base, ran := certSetupRoutedCert(c, []string{"generic", "macos-arm64"}, "cert_host_wait = 600\ncert_host_poll = 30\n", "", nil)
	started := time.Now()
	result := c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "cert-pr", "7", "--head", head)
	if time.Since(started) >= 5*time.Second {
		t.Fatal("waited for an unmapped layer")
	}
	if strings.Contains(result.Stdout, "waiting for") || !strings.Contains(result.Stdout, "hosted fallback for macos-arm64") {
		t.Fatal(result.Stdout)
	}
	if c.ReadFile(ran) != "generic" {
		t.Fatal("certifier did not run")
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": ["macos-arm64"]}`))
}

func TestRoutedCertRunsTwoLayersSequentiallyOnSingleSlotHost(t *testing.T) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "push", "origin", "HEAD:refs/pull/7/head")
	certGit(c, "", "switch", "trunk")
	base := certGit(c, "", "rev-parse", "HEAD")
	certFakeDraft(c, head, certDraftOpts{Base: base})
	certFakeAgentCoord(c)
	ran := filepath.Join(c.Root, "cert-layers")
	router := "import json, sys; print(json.dumps(" +
		"{'layers': ['generic', 'linux-x64'], 'base': sys.argv[1], 'head': sys.argv[2]}))"
	record := "from pathlib import Path; import sys; " +
		"p = Path(sys.argv[1]); " +
		"p.write_text((p.read_text() if p.exists() else '') + sys.argv[2] + '\\n')"
	c.AppendConfig(`
[certification]
cert_host_wait = 5
cert_host_poll = 0.05
ready_router = ` + JSONCompact([]any{"python3", "-c", router, "{base}", "{head}"}) + `
local_command = ["python3", "-c", ` + jsonQuote(record) + `, ` + jsonQuote(ran) + `, "{layer}"]
[certification.layers]
linux = "platform"
[certification.slots]
generic = ["local"]
linux = ["local"]
[hosts.local]
platform = "linux-x64"
slots = 1
`)
	result := c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "cert-pr", "7", "--head", head)
	if strings.Contains(result.Stdout, "hosted fallback") {
		t.Fatal(result.Stdout)
	}
	if got := splitLines(c.ReadFile(ran)); fmt.Sprint(got) != "[generic linux-x64]" {
		t.Fatal(got)
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": []}`))
}

func TestAdmitCertHostDoesNotRetryAfterDeadlineExpires(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	targets := []remoteLayerTarget{{"generic", []string{"local"}}}
	ten, thirty, four := 10.0, 30.0, 4.0
	var now float64
	var sleeps []float64
	checks, tries := 0, 0
	Patch(t, &remoteMonotonic, func() float64 { return now })
	Patch(t, &remoteSleep, func(s float64) { sleeps = append(sleeps, s); now += s })
	reset := func(start float64) { now, sleeps, checks, tries = start, nil, 0, 0 }

	// Case 1: sleeping the remaining wait budget reaches the deadline;
	// neither check_cert_plan nor _try_admit_cert_host is called after expiry.
	reset(100)
	Patch(t, &remoteCheckCertPlan, func(int, string, string, bool) { checks++ })
	Patch(t, &remoteTryAdmitCertHost, func(int, string, string, string, []string, *remoteExitStack) (string, []string) {
		tries++
		return "local", nil
	})
	if _, _, ok := remoteAdmitCertHost(7, "generic", targets, a, b, false, &remoteExitStack{},
		RemoteAdmitOpts{WaitSeconds: &ten, PollSeconds: &thirty, InitialBusy: []string{"local"}}); ok {
		t.Fatal("admitted")
	}
	if fmt.Sprint(sleeps) != "[10]" || checks != 0 || tries != 0 {
		t.Fatalf("case 1: sleeps %v checks %d tries %d", sleeps, checks, tries)
	}

	// Case 2: first probe is busy when initial_busy is None, then sleeping
	// the remaining budget expires the deadline before any retry.
	reset(200)
	Patch(t, &remoteTryAdmitCertHost, func(int, string, string, string, []string, *remoteExitStack) (string, []string) {
		tries++
		if tries == 1 {
			return "", []string{"local"}
		}
		return "local", nil
	})
	if _, _, ok := remoteAdmitCertHost(7, "generic", targets, a, b, false, &remoteExitStack{},
		RemoteAdmitOpts{WaitSeconds: &ten, PollSeconds: &thirty}); ok {
		t.Fatal("admitted")
	}
	if fmt.Sprint(sleeps) != "[10]" || checks != 0 || tries != 1 {
		t.Fatalf("case 2: sleeps %v checks %d tries %d", sleeps, checks, tries)
	}

	// Case 3: deadline is not expired before check_cert_plan, but expires
	// during check_cert_plan; admission is not retried afterward.
	reset(300)
	Patch(t, &remoteCheckCertPlan, func(int, string, string, bool) { checks++; now += 6 })
	Patch(t, &remoteTryAdmitCertHost, func(int, string, string, string, []string, *remoteExitStack) (string, []string) {
		tries++
		return "local", nil
	})
	if _, _, ok := remoteAdmitCertHost(7, "generic", targets, a, b, false, &remoteExitStack{},
		RemoteAdmitOpts{WaitSeconds: &ten, PollSeconds: &four, InitialBusy: []string{"local"}}); ok {
		t.Fatal("admitted")
	}
	if fmt.Sprint(sleeps) != "[4]" || checks != 1 || tries != 0 {
		t.Fatalf("case 3: sleeps %v checks %d tries %d", sleeps, checks, tries)
	}
}

func TestRoutedCertCancelsBusyHostWaitersWhenWorktreeLockIsBlocked(t *testing.T) {
	c := NewFixture(t)
	slots := "generic = [\"local\"]\nlinux = [\"busy-linux\"]\n"
	head, base, ran := certSetupRoutedCert(c, []string{"generic", "linux-x64"},
		"cert_host_wait = 600\ncert_host_poll = 30\n[certification.layers]\nlinux = \"platform\"\n",
		"[hosts.busy-linux]\nplatform = \"linux-x64\"\nslots = 1\n", &slots)
	releaseHost := certHoldLock(t, c, "cert-host-busy-linux-0.lock")
	releaseWt := certHoldLock(t, c, "worktree-pr-7.lock")
	started := time.Now()
	result := c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "cert-pr", "7", "--head", head)
	releaseWt()
	releaseHost()
	if time.Since(started) >= 5*time.Second {
		t.Fatal("kept waiting")
	}
	if !strings.Contains(result.Stdout, "hosted fallback for generic, linux-x64") {
		t.Fatal(result.Stdout)
	}
	if Exists(ran) || Exists(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal("certified without the worktree lock")
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": ["generic", "linux-x64"]}`))
}

func TestRouterLayersRetriesTransientGitFetchLockFailure(t *testing.T) {
	c := NewFixture(t)
	head, base, ran := certSetupRoutedCert(c, nil, "", "", nil)
	attempts := certInstallFlakyFetchGit(c, 2)
	result := c.Run(Opts{Check: true, Timeout: 15 * time.Second}, "cert-pr", "7", "--head", head)
	if c.ReadFile(attempts) != "3" {
		t.Fatal(c.ReadFile(attempts))
	}
	if strings.Contains(result.Stdout, "hosted fallback") || c.ReadFile(ran) != "generic" {
		t.Fatal(result.Stdout)
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": []}`))
}

func TestRouterUnavailableExitsNonzeroWithoutSavingCompletePlan(t *testing.T) {
	c := NewFixture(t)
	head, base, ran := certSetupRoutedCert(c, nil, "", "", nil)
	planPath := c.DataPath("cert-plans", "7-"+head+"-"+base+".json")
	attempts := certInstallFlakyFetchGit(c, 10)
	failed := c.Run(Opts{Timeout: 15 * time.Second}, "cert-pr", "7", "--head", head)
	if failed.Code != 1 || c.ReadFile(attempts) != "4" {
		t.Fatalf("exit %d attempts %s", failed.Code, c.ReadFile(attempts))
	}
	if !strings.Contains(failed.Stderr, "ready router unavailable") || !strings.Contains(failed.Stderr, "cannot lock ref") {
		t.Fatal(failed.Stderr)
	}
	if Exists(planPath) || Exists(ran) {
		t.Fatal("saved a plan or certified")
	}
	// Once the fetch/router recovers, a later run certifies locally instead of seeing a settled fallback plan.
	os.Remove(filepath.Join(c.Root, "git"))
	recovered := c.Run(Opts{Check: true, Timeout: 15 * time.Second}, "cert-pr", "7", "--head", head)
	if strings.Contains(recovered.Stdout, "hosted fallback") || c.ReadFile(ran) != "generic" {
		t.Fatal(recovered.Stdout)
	}
	AssertEqualJSON(t, c.ReadJSON(planPath), Must(`{"outcome": "complete", "hosted": []}`))
}

func TestRouterCommandFailureExitsNonzeroWithoutSavingCompletePlan(t *testing.T) {
	c := NewFixture(t)
	_, head := certCreateGit(c, "feature.txt", "")
	certGit(c, "", "push", "origin", "HEAD:refs/pull/7/head")
	certGit(c, "", "switch", "trunk")
	base := certGit(c, "", "rev-parse", "HEAD")
	certFakeDraft(c, head, certDraftOpts{Base: base})
	c.AppendConfig(`
[certification]
ready_router = ["python3", "-c", "import sys; print('router boom', file=sys.stderr); raise SystemExit(2)"]
[certification.slots]
generic = ["local"]
[hosts.local]
`)
	failed := c.Run(Opts{Timeout: 10 * time.Second}, "cert-pr", "7", "--head", head)
	if failed.Code != 1 || !strings.Contains(failed.Stderr, "ready router unavailable") || !strings.Contains(failed.Stderr, "router boom") {
		t.Fatalf("exit %d: %s", failed.Code, failed.Stderr)
	}
	if Exists(c.DataPath("cert-plans", "7-"+head+"-"+base+".json")) {
		t.Fatal("saved a plan")
	}
}

func TestRtRefusesThirdIdenticalFailureBeforePreparingTheWorker(t *testing.T) {
	c := NewFixture(t)
	certCreateGit(c, "", "")
	c.FakeGh("")
	calls := filepath.Join(c.Root, "remote-calls")
	c.AppendConfig(`
[hosts.worker]
ssh = "worker"
rt = true
checkout = "~/src/gadgets"
[remote_tests]
prepare = ["prepare-worker"]
`)
	certWriteExec(c, filepath.Join(c.Root, "rsync"), "#!/bin/sh\nexit 0\n")
	certWriteExec(c, filepath.Join(c.Root, "ssh"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+calls+"'\n"+
		"case \"$*\" in *failing-command) exit 42 ;; *) exit 0 ;; esac\n")
	args := []string{"rt", "worker", c.Checkout, "--"}
	for range 2 {
		result := c.Try(append(args, "failing-command")...)
		if result.Code != 42 {
			t.Fatalf("exit %d: %s", result.Code, result.Stderr)
		}
	}
	before := c.ReadFile(calls)
	if strings.Count(before, "prepare-worker") != 2 {
		t.Fatal(before)
	}
	result := c.Try(append(args, "failing-command")...)
	if result.Code == 0 || !strings.Contains(result.Stderr, "third identical attempt refused") {
		t.Fatalf("exit %d: %s", result.Code, result.Stderr)
	}
	if c.ReadFile(calls) != before {
		t.Fatal("prepared the worker again")
	}
	logs, _ := filepath.Glob(c.DataPath("logs", "retry-rt-*.log"))
	if len(logs) != 2 {
		t.Fatal(logs)
	}
	for _, log := range logs {
		if !strings.Contains(result.Stderr, log) {
			t.Fatalf("%s not in %s", log, result.Stderr)
		}
	}
	c.Command(append(args, "different-command")...)
	if !strings.Contains(c.ReadFile(calls), "different-command") {
		t.Fatal("different command did not run")
	}
}

func TestRemoteTestStatusUsesACommandTheCliAccepts(t *testing.T) {
	var calls [][]string
	Patch(t, &remoteRun, func(argv []string, o RunOpts) *Proc { calls = append(calls, argv); return &Proc{} })
	remoteRecord("run-state", "rt-1", "done")
	found := false
	for _, a := range calls[0] {
		if a == "run-state" {
			found = true
		}
	}
	if !found {
		t.Fatal(calls[0])
	}
	c := NewFixture(t)
	result := c.Try("run-state", "rt-1", "running", "--machine", "worker")
	if result.Code != 0 {
		t.Fatal(result.Stderr)
	}
	if strings.Contains(c.ReadFile(filepath.Join(toolDir(), "remote.go")), `remoteRecord("run",`) {
		t.Fatal("remote.go records an unknown state command")
	}
}

func Test1632ReconcileLeavesLiveRoutedCertificationRunning(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	c.FakeGh("exit 91\n")
	certWriteExec(c, filepath.Join(c.Root, "ps"), "#!/bin/sh\nprintf '%s\\n' 'python3 pr-coord --project gadgets cert-pr 7'\n")
	existing := Must(`{"certs": [{"pr": 7, "target": "generic", "status": "running", "pid": 42, "sha": "` + strings.Repeat("a", 40) + `"}]}`)
	c.WriteJSON(c.DataPath("state.json"), existing)
	c.Command("reconcile")
	AssertEqualJSON(t, c.ReadJSON(c.DataPath("state.json")), existing)
}

// Mirrors test_remote_agents.test_remote_ps_quoting_doubles_unicode_single_quotes
// for remote.remote's Windows form (owned here; the agents group ports the original).
func TestCertRemotePowerShellQuoting(t *testing.T) {
	WithProject(t, "[hosts.w]\nssh = \"w\"\nwindows = true\n", "")
	var seen []string
	Patch(t, &remoteRun, func(argv []string, o RunOpts) *Proc {
		raw, err := base64.StdEncoding.DecodeString(argv[len(argv)-1])
		if err != nil {
			t.Fatal(err)
		}
		units := make([]uint16, len(raw)/2)
		for i := range units {
			units[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
		}
		seen = append(seen, string(utf16.Decode(units)))
		return &Proc{Args: argv}
	})
	remoteRemote("w", []string{"tool", "x’; Stop-Computer; #", "a‘b'c"}, "", RunOpts{Check: true})
	if !strings.Contains(seen[0], "'x’’; Stop-Computer; #'") || !strings.Contains(seen[0], "'a‘‘b''c'") {
		t.Fatal(seen[0])
	}
	seen = nil
	remoteRemote("w", []string{"powershell-script", "param($a) $a", "it's"}, "~/src", RunOpts{})
	want := "$ErrorActionPreference='Stop'; Set-Location -LiteralPath (Join-Path $HOME 'src'); & {\nparam($a) $a\n} 'it''s'; exit $LASTEXITCODE"
	if seen[0] != want {
		t.Fatalf("%q", seen[0])
	}
}
