package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
)

func certNoLock(string, bool, string) func() { return func() {} }

func TestCertificationWaitsWhenTheControllerFindsTheHostBusy(t *testing.T) {
	root := realTempDir(t)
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
			states = append(states, Str(args[len(args)-1])) // cert-state [flags] PR STATE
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
	root := realTempDir(t)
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
			states = append(states, Str(args[len(args)-1])) // cert-state [flags] PR STATE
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
	root := realTempDir(t)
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
					states = append(states, Str(args[len(args)-1])) // cert-state [flags] PR STATE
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

// certDefaultConfig is a non-routed local certification of "generic".
const certDefaultConfig = `
[certification]
default_targets = ["generic"]
local_command = ["certify"]
[certification.slots]
generic = ["local"]
[hosts.local]
`

func TestCertPrPreparesOnlyTheRequestedPublishedHead(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("a", 40)
	g := certNewGit(c, head)
	certFakeDraft(c, head, certDraftOpts{})
	certFakeAgentCoord(c)
	certifiedIn := ""
	c.Handle("certify", func(inv *Invocation) int { certifiedIn = inv.Dir; return 0 })
	c.AppendConfig(certDefaultConfig)
	stale := c.Try("cert-pr", "--head", strings.Repeat("c", 40), "7")
	if !strings.Contains(stale.Stderr, "head changed") {
		t.Fatal(stale.Stderr)
	}
	if Exists(filepath.Join(c.Root, "wt-cert7")) || g.Ran("worktree add") {
		t.Fatal("prepared a stale head")
	}
	result := c.Try("cert-pr", "--head", head, "7")
	if result.Code != 0 {
		t.Fatal(result.Stderr)
	}
	if !strings.Contains(result.Stdout, "prepared cert worktree") {
		t.Fatal(result.Stdout)
	}
	wt := Resolve(filepath.Join(c.Root, "wt-cert7"))
	if certifiedIn != wt || g.Tree(wt) == nil || g.Tree(wt).files != head {
		t.Fatalf("certified in %q", certifiedIn)
	}
	cert := Idx(c.ReadJSON(c.DataPath("state.json")), "certs", 0)
	if Idx(cert, "status") != "pass" {
		t.Fatal(JSONCompact(cert))
	}
}

// certReadOnlyIn fails if git changed anything in dir.
func certReadOnlyIn(t *testing.T, g *certGit, dir string) {
	t.Helper()
	for _, call := range g.Calls() {
		if strings.HasPrefix(call, Resolve(dir)+": ") {
			words := strings.Fields(call)
			switch words[1] {
			case "status", "rev-parse", "ls-files", "diff", "write-tree", "symbolic-ref":
			default:
				t.Fatalf("changed %s: %s", dir, call)
			}
		}
	}
}

func TestCertWorktreeIsDedicatedEvenWhenImplementerHasTheBranch(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("a", 40)
	g := certNewGit(c, head)
	implementer := filepath.Join(c.Root, "wt-implementer")
	g.AddTree(implementer, "feature")
	cert := certMustPrepare(t, c, head, "cert", 7)
	if cert != Resolve(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal(cert)
	}
	// The certification worktree shares the implementer's branch.
	if !g.Ran("worktree add -q --force "+cert+" feature") || g.Tree(cert).files != head {
		t.Fatal(g.Calls())
	}
	certReadOnlyIn(t, g, implementer)
	// A second certification of the same head reuses the dedicated worktree.
	if got := certMustPrepare(t, c, head, "cert", 7); got != cert {
		t.Fatal(got)
	}
	adds := 0
	for _, call := range g.Calls() {
		if strings.Contains(call, "worktree add") {
			adds++
		}
	}
	if adds != 1 {
		t.Fatal(g.Calls())
	}
	// Training still prefers the implementer's checkout over the certification one.
	if got := certMustPrepare(t, c, head, "train", 7); got != Resolve(implementer) {
		t.Fatal(got)
	}
	certReadOnlyIn(t, g, implementer)
}

func TestCertWorktreeRefusesAnImplementerBranchAheadOfThePublishedHead(t *testing.T) {
	c := NewFixture(t)
	head, unpushed := strings.Repeat("a", 40), strings.Repeat("d", 40)
	g := certNewGit(c, head)
	implementer := filepath.Join(c.Root, "wt-implementer")
	g.AddTree(implementer, "feature")
	cert := certMustPrepare(t, c, head, "cert", 7)
	// The implementer commits without pushing: the published head is stale.
	g.mu.Lock()
	g.local["feature"] = unpushed
	g.tree(Resolve(implementer)).files = unpushed
	g.mu.Unlock()
	certPrepareFails(t, c, head, "not at the published head")
	certReadOnlyIn(t, g, implementer)
	// Once pushed, the certification worktree follows the shared branch.
	g.Push(implementer, "feature", unpushed)
	if got := certMustPrepare(t, c, unpushed, "cert", 7); got != cert {
		t.Fatal(got)
	}
	if g.Tree(cert).files != unpushed || !g.Ran("reset -q --hard") {
		t.Fatal("cert worktree did not follow the pushed branch")
	}
	certReadOnlyIn(t, g, implementer)
}

func TestCertWorktreeKeepsUnexplainedChanges(t *testing.T) {
	for _, change := range []string{" M feature.txt", "M  feature.txt"} { // edit; staged revert
		t.Run(strings.TrimSpace(change[:2]), func(t *testing.T) {
			c := NewFixture(t)
			head := strings.Repeat("a", 40)
			g := certNewGit(c, head)
			cert := certMustPrepare(t, c, head, "cert", 7)
			g.Tree(cert).dirty = change
			certPrepareFails(t, c, head, "dirty worktree")
			if g.Tree(cert).dirty != change {
				t.Fatal("change lost")
			}
			certReadOnlyIn(t, g, cert)
		})
	}
}

func TestTrainingNeverUsesTheCertificationWorktree(t *testing.T) {
	for _, pr := range []int{7, 8} { // the PR's own and another PR's certification worktree
		t.Run(strconv.Itoa(pr), func(t *testing.T) {
			c := NewFixture(t)
			head, pushed := strings.Repeat("a", 40), strings.Repeat("e", 40)
			g := certNewGit(c, head)
			implementer := filepath.Join(c.Root, "wt-implementer")
			g.AddTree(implementer, "feature")
			cert := certMustPrepare(t, c, head, "cert", 7)
			g.Push(implementer, "feature", pushed)
			g.RemoveTree(implementer)
			train := certMustPrepare(t, c, pushed, "train", pr)
			if train != filepath.Join(c.Root, fmt.Sprintf("wt-pr%d", pr)) {
				t.Fatal(train)
			}
			if g.Tree(train).files != pushed || !g.Ran("worktree add -q --force "+train+" feature") {
				t.Fatal(g.Calls())
			}
			certReadOnlyIn(t, g, cert)
			if pr != 7 {
				return
			}
			// Certification then catches up with the branch it shares with training.
			if got := certMustPrepare(t, c, pushed, "cert", 7); got != cert {
				t.Fatal(got)
			}
			if g.Tree(cert).files != pushed {
				t.Fatal("cert worktree did not catch up")
			}
		})
	}
}

func TestIsCertTreeRespectsTheConfiguredPattern(t *testing.T) {
	c := NewFixture(t)
	c.WriteConfig(strings.Replace(c.ReadFile(c.Config), "[paths]\n", "[paths]\ncert_pattern = \"cert.pr-{pr}\"\n", 1))
	certInProcess(t, c)
	if !worktreesIsCertTree(filepath.Join(c.Root, "cert.pr-7")) ||
		worktreesIsCertTree(filepath.Join(c.Root, "certXpr-7")) ||
		worktreesIsCertTree(filepath.Join(c.Root, "wt-cert7")) ||
		worktreesIsCertTree(filepath.Join(filepath.Dir(c.Root), "cert.pr-7")) {
		t.Fatal("is_cert_tree ignored the configured pattern")
	}
}

func Test1632PendingOrActionableReviewBlocksCertificationUntilForced(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("a", 40)
	certNewGit(c, head)
	certFakeAgentCoord(c)
	c.Handle("certify", Reply("", 0))
	c.AppendConfig(`
[certification]
local_command = ["certify"]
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
	result := c.Run(Opts{Check: true}, "cert-pr", "--force", "7", "generic")
	if !strings.Contains(result.Stderr, "WARNING") || !IsDir(filepath.Join(c.Root, "wt-cert7")) {
		t.Fatal(result.Stderr)
	}
}

func Test1632PolicyRouterKeepsWorkflowSmokeHostedAndNeverProvisions(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("a", 40)
	certNewGit(c, head)
	base := certBase
	certFakeDraft(c, head, certDraftOpts{Base: base})
	certFakeAgentCoord(c)
	ran := filepath.Join(c.Root, "cert-command")
	c.Handle("router", Reply("routed=true\ncli=false\nrequired_layers=[\"generic\", \"linux-x64\"]\nmove_modules=[]\n", 0))
	c.Handle("cleanup", func(inv *Invocation) int {
		os.WriteFile(filepath.Join(inv.Dir, "unexpected-cleanup"), nil, 0o644)
		return 0
	})
	c.Handle("certify", func(inv *Invocation) int {
		os.WriteFile(inv.Args[1], []byte(inv.Args[2]), 0o644)
		return 0
	})
	c.AppendConfig(`
[certification]
ready_router_format = "actions"
ready_router = ["router", "{base}", "{head}"]
controller_prepare = ["must-not-provision"]
local_prepare = ["must-not-provision"]
local_cleanup = ["cleanup"]
local_command = ["certify", ` + jsonQuote(ran) + `, "{layer}"]
[certification.slots]
generic = ["local"]
linux = ["local"]
[certification.layers]
linux = "platform"
[hosts.local]
platform = "linux-x64"
slots = 2
`)
	c.Command("cert-pr", "7")
	if c.ReadFile(ran) != "generic" {
		t.Fatal(c.ReadFile(ran))
	}
	if Exists(filepath.Join(c.Root, "wt-cert7", "unexpected-cleanup")) {
		t.Fatal("cleanup ran")
	}
	if len(c.Runner.CallsTo("must-not-provision")) != 0 {
		t.Fatal("provisioned")
	}
	rerun := c.Command("cert-pr", "7")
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

// certAgentCoordCalls installs an agent-coord reporting no reservations
// that calls each(n) on its n-th call (from 1).
func certAgentCoordCalls(c *Fixture, each func(n int)) {
	var mu sync.Mutex
	calls := 0
	c.Handle("agent-coord", func(inv *Invocation) int {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		each(n)
		inv.Printf("{}\n")
		return 0
	})
}

func TestRoutedCertWaitsForBusyHostLockBeforeFallingBack(t *testing.T) {
	c := NewFixture(t)
	head, base, ran, _ := certSetupRoutedCert(c, nil, "cert_host_wait = 5\ncert_host_poll = 0.05\n", "", nil)
	release := certHoldLock(t, c, "cert-host-local-0.lock")
	// The first probe finds the host busy; the slot frees before the retry.
	certAgentCoordCalls(c, func(n int) {
		if n == 2 {
			release()
		}
	})
	result := c.Command("cert-pr", "--head", head, "7")
	if strings.Count(result.Stdout, "waiting for local") != 1 || strings.Contains(result.Stdout, "hosted fallback") {
		t.Fatal(result.Stdout)
	}
	if c.ReadFile(ran) != "generic" {
		t.Fatal("certifier did not run")
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": []}`))
}

func TestRoutedCertWaitsForBusyCertCapacityThenRunsLocally(t *testing.T) {
	c := NewFixture(t)
	admissions := 0
	c.Handle("admission", func(inv *Invocation) int {
		admissions++
		if admissions >= 3 {
			return 0
		}
		return 1
	})
	head, base, ran, _ := certSetupRoutedCert(c, nil, "cert_host_wait = 5\ncert_host_poll = 0.05\n",
		"cert_admission = [\"admission\"]\n", nil)
	result := c.Command("cert-pr", "--head", head, "7")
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
	head, base, ran, _ := certSetupRoutedCert(c, nil, "cert_host_wait = 0.25\ncert_host_poll = 0.05\n", "", nil)
	release := certHoldLock(t, c, "cert-host-local-0.lock")
	result := c.Command("cert-pr", "--head", head, "7")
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
	head, base, ran, _ := certSetupRoutedCert(c, nil, "cert_host_wait = 5\ncert_host_poll = 0.05\n", "", nil)
	draft := certNewDraft(c, head, certDraftOpts{Base: base})
	c.Handle("gh", draft.handle)
	release := certHoldLock(t, c, "cert-host-local-0.lock")
	defer release()
	// The head moves once the first probe found the host busy.
	certAgentCoordCalls(c, func(n int) {
		if n == 1 {
			draft.SetHead(strings.Repeat("b", 40))
		}
	})
	started := c.Clock.Now()
	result := c.Try("cert-pr", "--head", head, "7")
	if result.Code != 1 || !strings.Contains(result.Stdout, "waiting for local") || !strings.Contains(result.Stderr, "head changed") {
		t.Fatalf("exit %d: %s%s", result.Code, result.Stdout, result.Stderr)
	}
	if c.Clock.Now().Sub(started) >= 3*time.Second {
		t.Fatal("kept waiting after the head moved")
	}
	if Exists(ran) || Exists(filepath.Join(c.Root, "wt-cert7")) || Exists(c.DataPath("cert-plans", "7-"+head+"-"+base+".json")) {
		t.Fatal("certified or saved a plan for a moved head")
	}
}

func TestRoutedCertDoesNotWaitWhenNoLocalHostMapsToLayer(t *testing.T) {
	c := NewFixture(t)
	head, base, ran, _ := certSetupRoutedCert(c, []string{"generic", "macos-arm64"}, "cert_host_wait = 600\ncert_host_poll = 30\n", "", nil)
	started := c.Clock.Now()
	result := c.Command("cert-pr", "--head", head, "7")
	if c.Clock.Now().Sub(started) >= 5*time.Second {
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
	head, base, _, _ := certSetupRoutedCert(c, []string{"generic", "linux-x64"},
		"cert_host_wait = 5\ncert_host_poll = 0.05\n[certification.layers]\nlinux = \"platform\"\n", "",
		func() *string { s := "generic = [\"local\"]\nlinux = [\"local\"]\n"; return &s }())
	ran := filepath.Join(c.Root, "cert-layers")
	var mu sync.Mutex
	c.Handle("certify", func(inv *Invocation) int {
		mu.Lock()
		defer mu.Unlock()
		certAppend(ran, inv.Args[2]+"\n")
		return 0
	})
	// The waiting layer's retries (after the two initial probes) find the
	// single slot only once the first layer released it.
	certAgentCoordCalls(c, func(n int) {
		for i := 0; n > 2 && i < 1000 && !certLockFree(c, "cert-host-local-0.lock"); i++ {
			time.Sleep(10 * time.Millisecond)
		}
	})
	result := c.Command("cert-pr", "--head", head, "7")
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
	head, base, ran, _ := certSetupRoutedCert(c, []string{"generic", "linux-x64"},
		"cert_host_wait = 600\ncert_host_poll = 30\n[certification.layers]\nlinux = \"platform\"\n",
		"[hosts.busy-linux]\nplatform = \"linux-x64\"\nslots = 1\n", &slots)
	releaseHost := certHoldLock(t, c, "cert-host-busy-linux-0.lock")
	releaseWt := certHoldLock(t, c, "worktree-pr-7.lock")
	result := c.Command("cert-pr", "--head", head, "7")
	releaseWt()
	releaseHost()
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
	head, base, ran, g := certSetupRoutedCert(c, nil, "", "", nil)
	g.fetchFailures = 2
	result := c.Command("cert-pr", "--head", head, "7")
	if g.routerFetches != 3 {
		t.Fatal(g.routerFetches)
	}
	if strings.Contains(result.Stdout, "hosted fallback") || c.ReadFile(ran) != "generic" {
		t.Fatal(result.Stdout)
	}
	AssertEqualJSON(t, certPlan(c, head, base), Must(`{"outcome": "complete", "hosted": []}`))
}

func TestRouterUnavailableExitsNonzeroWithoutSavingCompletePlan(t *testing.T) {
	c := NewFixture(t)
	head, base, ran, g := certSetupRoutedCert(c, nil, "", "", nil)
	planPath := c.DataPath("cert-plans", "7-"+head+"-"+base+".json")
	g.fetchFailures = 10
	failed := c.Try("cert-pr", "--head", head, "7")
	if failed.Code != 1 || g.routerFetches != 4 {
		t.Fatalf("exit %d attempts %d", failed.Code, g.routerFetches)
	}
	if !strings.Contains(failed.Stderr, "ready router unavailable") || !strings.Contains(failed.Stderr, "cannot lock ref") {
		t.Fatal(failed.Stderr)
	}
	if Exists(planPath) || Exists(ran) {
		t.Fatal("saved a plan or certified")
	}
	// Once the fetch/router recovers, a later run certifies locally instead of seeing a settled fallback plan.
	g.fetchFailures = 0
	recovered := c.Command("cert-pr", "--head", head, "7")
	if strings.Contains(recovered.Stdout, "hosted fallback") || c.ReadFile(ran) != "generic" {
		t.Fatal(recovered.Stdout)
	}
	AssertEqualJSON(t, c.ReadJSON(planPath), Must(`{"outcome": "complete", "hosted": []}`))
}

func TestRouterCommandFailureExitsNonzeroWithoutSavingCompletePlan(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("a", 40)
	certNewGit(c, head)
	base := certBase
	certFakeDraft(c, head, certDraftOpts{Base: base})
	c.Handle("router", func(inv *Invocation) int {
		inv.Errorf("router boom\n")
		return 2
	})
	c.AppendConfig(`
[certification]
ready_router = ["router"]
[certification.slots]
generic = ["local"]
[hosts.local]
`)
	failed := c.Try("cert-pr", "--head", head, "7")
	if failed.Code != 1 || !strings.Contains(failed.Stderr, "ready router unavailable") || !strings.Contains(failed.Stderr, "router boom") {
		t.Fatalf("exit %d: %s", failed.Code, failed.Stderr)
	}
	if Exists(c.DataPath("cert-plans", "7-"+head+"-"+base+".json")) {
		t.Fatal("saved a plan")
	}
}

func TestRtRefusesThirdIdenticalFailureBeforePreparingTheWorker(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	c.Handle("git", func(inv *Invocation) int {
		if !inv.Has("rev-parse") {
			inv.Errorf("unexpected git %v\n", inv.Args)
			return 1
		}
		inv.Printf("%s\n", strings.Repeat("a", 40))
		return 0
	})
	c.Handle("gh", Reply("", 0))
	c.Handle("rsync", Reply("", 0))
	var calls []string
	c.Handle("ssh", func(inv *Invocation) int {
		line := strings.Join(inv.Args[1:], " ")
		calls = append(calls, line)
		if strings.HasSuffix(line, "failing-command") {
			return 42
		}
		return 0
	})
	c.AppendConfig(`
[hosts.worker]
ssh = "worker"
rt = true
checkout = "~/src/gadgets"
[remote_tests]
prepare = ["prepare-worker"]
`)
	prepares := func() int { return strings.Count(strings.Join(calls, "\n"), "prepare-worker") }
	args := []string{"rt", "worker", c.Checkout, "--"}
	for range 2 {
		result := c.Try(append(args, "failing-command")...)
		if result.Code != 42 {
			t.Fatalf("exit %d: %s", result.Code, result.Stderr)
		}
	}
	if prepares() != 2 {
		t.Fatal(calls)
	}
	before := len(calls)
	result := c.Try(append(args, "failing-command")...)
	if result.Code == 0 || !strings.Contains(result.Stderr, "third identical attempt refused") {
		t.Fatalf("exit %d: %s", result.Code, result.Stderr)
	}
	if len(calls) != before {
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
	if !strings.HasSuffix(calls[len(calls)-1], "different-command") {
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
	result := c.Try("run-state", "--machine", "worker", "rt-1", "running")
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
	c.Handle("gh", Reply("", 91))
	c.Handle("ps", Reply("python3 pr-coord --project gadgets cert-pr 7\n", 0))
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
