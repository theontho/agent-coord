package prcoord

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// certFakes runs the in-process code under test with a fake runner and
// clock, gh answering with head as the PR head.
func certFakes(t *testing.T, head string) (*FakeRunner, *FakeClock) {
	runner := NewFakeRunner()
	clock := NewFakeClock(time.Now())
	clock.Limit = 7 * 24 * time.Hour
	a := *app
	a.Runner, a.Clock, a.Stdout, a.Stderr = runner, clock, io.Discard, io.Discard
	Patch(t, &app, &a)
	runner.Handle("gh", func(inv *Invocation) int {
		inv.Printf("{\"headRefOid\": %q}\n", head)
		return 0
	})
	runner.Handle("agent-coord", Reply("{}\n", 0))
	return runner, clock
}

// certPhases records the phases certify reports.
func certPhases(phases *[]string) certifyOpts {
	return certifyOpts{OnStatus: func(phase string) { *phases = append(*phases, phase) }}
}

func TestCertificationWaitsWhenTheControllerFindsTheHostBusy(t *testing.T) {
	root := realTempDir(t)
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
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	runner, _ := certFakes(t, a)
	calls := 0
	alwaysBusy := false
	runner.Handle("certify", func(inv *Invocation) int {
		calls++
		if alwaysBusy || calls == 1 {
			inv.Printf("No available certification host\n")
			return 1
		}
		inv.Printf("ok\n")
		return 0
	})
	ctx := context.Background()
	var states []string
	if code, err := remoteCertify(ctx, root, 7, "generic", a, b, certPhases(&states)); err != nil || code != 0 {
		t.Fatalf("code %d: %v", code, err)
	}
	if calls != 2 {
		t.Fatalf("calls %d", calls)
	}
	if slices.Contains(states, "error") || states[len(states)-1] != "pass" {
		t.Fatalf("states %v", states)
	}

	// #27: a controller that reports busy repeatedly must not provision a third time.
	alwaysBusy = true
	if code, err := remoteCertify(ctx, root, 7, "generic", a, b, certifyOpts{}); err != nil || code != 1 {
		t.Fatalf("code %d: %v", code, err)
	}
	_, refused := remoteCertify(ctx, root, 7, "generic", a, b, certifyOpts{})
	if refused == nil || !strings.Contains(refused.Error(), "third identical attempt refused") {
		t.Fatalf("refused: %v", refused)
	}
	if calls != 3 {
		t.Fatalf("calls %d", calls)
	}
	logs, _ := filepath.Glob(filepath.Join(root, "logs", "retry-cert-*.log"))
	sort.Strings(logs)
	if len(logs) != 2 {
		t.Fatalf("logs %v", logs)
	}
	for _, log := range logs {
		if !strings.Contains(refused.Error(), log) {
			t.Fatalf("%s not in %s", log, refused)
		}
		data, _ := os.ReadFile(log)
		if !strings.Contains(string(data), "busy:") {
			t.Fatalf("log %s", data)
		}
	}
	st, err := loadState()
	if err != nil || len(st.Certs) != 1 || st.Certs[0].Status != "error" || st.Certs[0].Host != "pending" {
		t.Fatalf("certs %+v: %v", st.Certs, err)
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
	runner, clock := certFakes(t, strings.Repeat("a", 40))
	runner.Handle("ssh", Reply("", 255))
	started := clock.Now()
	var states []string
	code, err := remoteCertify(context.Background(), root, 7, "macos", strings.Repeat("a", 40), strings.Repeat("b", 40), certPhases(&states))
	if err != nil || code != 0 {
		t.Fatalf("code %d: %v", code, err)
	}
	if states[len(states)-1] != "skipped" {
		t.Fatalf("states %v", states)
	}
	if clock.Now() != started {
		t.Fatal("waited for an offline host")
	}
	for _, call := range runner.Calls() {
		if call[0] != "agent-coord" && !slices.Equal(call[len(call)-2:], []string{"laptop", "exit 0"}) {
			t.Fatalf("ran %v", call)
		}
	}
}

func TestCertificationFiltersReservationsBeforeRemoteProvisioning(t *testing.T) {
	root := realTempDir(t)
	data := filepath.Join(root, "state")
	sha := strings.Repeat("a", 40)
	// agent-coord status replies.
	manual := `{"locks": {"mac-alias": {"reason": "whole-genome run"}}}`
	short := `{"locks": {"mac-alias": {"reason": "remote certification"}}}`
	long := `{"leases": [{"locks": ["mac-alias"], "label": "remote certification", "expect": 7200}]}`
	worker := `{"leases": [{"locks": ["worker-cert"], "label": "benchmark", "expect": 300}]}`
	empty := `{}`
	cases := []struct {
		name       string
		controller []string
		worker     string
		required   bool
		prepared   string
	}{
		{"optional", []string{manual}, empty, false, ""},
		{"long", []string{long}, empty, false, ""},
		{"required", []string{manual, manual, empty}, empty, true, "mac"},
		{"alternative", []string{manual}, empty, false, "spare"},
		{"transient", []string{short, empty}, empty, false, "mac"},
		{"worker", []string{empty}, worker, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slots := []string{"mac"}
			if tc.prepared == "spare" {
				slots = []string{"mac", "spare"}
			}
			mustRun := []string{}
			if tc.required {
				mustRun = []string{"macos"}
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
`, mustJSON(t, mustRun), mustJSON(t, slots)), data)
			runner, clock := certFakes(t, sha)
			next := 0
			var events [][2]string
			runner.Handle("agent-coord", func(inv *Invocation) int {
				if next >= len(tc.controller) {
					t.Errorf("unexpected controller read %v", inv.Args)
					return 1
				}
				inv.Printf("%s", tc.controller[next])
				next++
				return 0
			})
			hostOf := map[string]string{"mac-alias": "mac", "spare": "spare"}
			runner.Handle("ssh", func(inv *Invocation) int {
				command := shellWords(inv)
				switch command[0] {
				case "exit":
					return 0
				case "agent-coord":
					inv.Printf("%s", tc.worker)
					return 0
				}
				events = append(events, [2]string{hostOf[inv.Args[len(inv.Args)-2]], command[0]})
				return 0
			})
			runner.Handle("certify", func(inv *Invocation) int {
				events = append(events, [2]string{"controller", "certify"})
				return 0
			})
			started := clock.Now()
			var states []string
			if code, err := remoteCertify(context.Background(), root, 7, "macos", sha, strings.Repeat("b", 40), certPhases(&states)); err != nil || code != 0 {
				t.Fatalf("code %d: %v", code, err)
			}
			if waited, want := clock.Now().Sub(started), time.Duration(len(tc.controller)-1)*30*time.Second; waited != want {
				t.Fatalf("waited %s, want %s", waited, want)
			}
			var want [][2]string
			if tc.prepared != "" {
				want = [][2]string{{tc.prepared, "prepare"}, {"controller", "certify"}}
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
	stale := c.Invoke("cert-pr", "--head", strings.Repeat("c", 40), "7")
	if !strings.Contains(stale.Stderr, "head changed") {
		t.Fatal(stale.Stderr)
	}
	if Exists(filepath.Join(c.Root, "wt-cert7")) || g.Ran("worktree add") {
		t.Fatal("prepared a stale head")
	}
	result := c.Invoke("cert-pr", "--head", head, "7")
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
	if certs := readJSONFile[state.State](t, c.DataPath("state.json")).Certs; len(certs) == 0 || certs[0].Status != "pass" {
		t.Fatal(mustJSON(t, certs))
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
		result := c.Invoke("cert-pr", "7", "generic")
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
	assertJSONEqual(t, certPlan(c, head, base)["hosted"], `[]`)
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
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": []}`)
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
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": []}`)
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
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": ["generic"]}`)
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
	result := c.Invoke("cert-pr", "--head", head, "7")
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
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": ["macos-arm64"]}`)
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
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": []}`)
}

func TestAdmitCertHostDoesNotRetryAfterDeadlineExpires(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	targets := []layerTarget{{"generic", []string{"local"}}}
	_, clock := certFakes(t, a)
	checks, tries := 0, 0
	var started time.Time
	reset := func() { started, checks, tries = clock.Now(), 0, 0 }
	waited := func() time.Duration { return clock.Now().Sub(started) }
	ctx := context.Background()
	admit := func(wait, poll time.Duration, busy []string) bool {
		_, _, ok, err := remoteAdmitCertHost(ctx, 7, "generic", targets, a, b, false, &lockStack{},
			admitOpts{Wait: wait, Poll: poll, LogInterval: time.Hour, InitialBusy: busy})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	// Case 1: sleeping the remaining wait budget reaches the deadline;
	// neither the plan check nor admission runs after expiry.
	reset()
	Patch(t, &remoteCheckCertPlan, func(context.Context, int, string, string, bool) error { checks++; return nil })
	Patch(t, &remoteTryAdmitCertHost, func(context.Context, int, string, string, string, []string, *lockStack) (string, []string, error) {
		tries++
		return "local", nil, nil
	})
	if admit(10*time.Second, 30*time.Second, []string{"local"}) {
		t.Fatal("admitted")
	}
	if waited() != 10*time.Second || checks != 0 || tries != 0 {
		t.Fatalf("case 1: waited %s checks %d tries %d", waited(), checks, tries)
	}

	// Case 2: the first probe (no initial busy hosts) is busy, then sleeping
	// the remaining budget expires the deadline before any retry.
	reset()
	remoteTryAdmitCertHost = func(context.Context, int, string, string, string, []string, *lockStack) (string, []string, error) {
		tries++
		if tries == 1 {
			return "", []string{"local"}, nil
		}
		return "local", nil, nil
	}
	if admit(10*time.Second, 30*time.Second, nil) {
		t.Fatal("admitted")
	}
	if waited() != 10*time.Second || checks != 0 || tries != 1 {
		t.Fatalf("case 2: waited %s checks %d tries %d", waited(), checks, tries)
	}

	// Case 3: the deadline has not expired before the plan check but expires
	// during it; admission is not retried afterwards.
	reset()
	remoteCheckCertPlan = func(context.Context, int, string, string, bool) error {
		checks++
		clock.Sleep(6 * time.Second)
		return nil
	}
	remoteTryAdmitCertHost = func(context.Context, int, string, string, string, []string, *lockStack) (string, []string, error) {
		tries++
		return "local", nil, nil
	}
	if admit(10*time.Second, 4*time.Second, []string{"local"}) {
		t.Fatal("admitted")
	}
	if waited() != 10*time.Second || checks != 1 || tries != 0 {
		t.Fatalf("case 3: waited %s checks %d tries %d", waited(), checks, tries)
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
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": ["generic", "linux-x64"]}`)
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
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": []}`)
}

func TestRouterUnavailableExitsNonzeroWithoutSavingCompletePlan(t *testing.T) {
	c := NewFixture(t)
	head, base, ran, g := certSetupRoutedCert(c, nil, "", "", nil)
	planPath := c.DataPath("cert-plans", "7-"+head+"-"+base+".json")
	g.fetchFailures = 10
	failed := c.Invoke("cert-pr", "--head", head, "7")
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
	assertJSONEqual(t, readJSONFile[map[string]any](t, planPath), `{"outcome": "complete", "hosted": []}`)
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
	failed := c.Invoke("cert-pr", "--head", head, "7")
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
		result := c.Invoke(append(args, "failing-command")...)
		if result.Code != 42 {
			t.Fatalf("exit %d: %s", result.Code, result.Stderr)
		}
	}
	if prepares() != 2 {
		t.Fatal(calls)
	}
	before := len(calls)
	result := c.Invoke(append(args, "failing-command")...)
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
	// Each run is on the dashboard, finished.
	runs := readJSONFile[state.State](t, c.DataPath("state.json")).Runs
	if len(runs) != 3 {
		t.Fatal(mustJSON(t, runs))
	}
	last := runs[len(runs)-1]
	if last.Status != "done" || last.Host != "worker" || last.Cmd != "different-command" || last.Label != filepath.Base(c.Checkout) {
		t.Fatal(mustJSON(t, last))
	}
}

func Test1632ReconcileLeavesLiveRoutedCertificationRunning(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	c.Handle("gh", Reply("", 91))
	c.Handle("ps", Reply("python3 pr-coord --project gadgets cert-pr 7\n", 0))
	existing := `{"certs": [{"pr": 7, "target": "generic", "status": "running", "pid": 42, "sha": "` + strings.Repeat("a", 40) + `"}]}`
	c.WriteFile(c.DataPath("state.json"), existing)
	c.Command("reconcile")
	assertJSONEqual(t, decodeJSON[any](t, c.ReadFile(c.DataPath("state.json"))), existing)
}

// A Windows host runs commands through PowerShell, quoting each argument
// (PowerShell also ends a single-quoted string at U+2018..U+201B).
func TestCertRemotePowerShellQuoting(t *testing.T) {
	WithProject(t, "[hosts.w]\nssh = \"w\"\nwindows = true\n", "")
	script := func(argv []string, dir string) string {
		cmd, wd, err := hostCommand("w", argv, dir)
		if err != nil || wd != "" {
			t.Fatal(wd, err)
		}
		raw, err := base64.StdEncoding.DecodeString(cmd[len(cmd)-1])
		if err != nil {
			t.Fatal(err)
		}
		units := make([]uint16, len(raw)/2)
		for i := range units {
			units[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
		}
		return string(utf16.Decode(units))
	}
	seen := script([]string{"tool", "x’; Stop-Computer; #", "a‘b'c"}, "")
	if !strings.Contains(seen, "'x’’; Stop-Computer; #'") || !strings.Contains(seen, "'a‘‘b''c'") {
		t.Fatal(seen)
	}
	seen = script([]string{"powershell-script", "param($a) $a", "it's"}, "~/src")
	want := "$ErrorActionPreference='Stop'; Set-Location -LiteralPath (Join-Path $HOME 'src'); & {\nparam($a) $a\n} 'it''s'; exit $LASTEXITCODE"
	if seen != want {
		t.Fatalf("%q", seen)
	}
}

// A POSIX host runs commands through its login shell in the directory.
func TestHostCommandOnPosixAndLocalHosts(t *testing.T) {
	p := WithProject(t, "[hosts.p]\nssh = \"p\"\nshell_prefix = \"source ~/.env; \"\n[hosts.l]\n", "")
	cmd, wd, err := hostCommand("p", []string{"make", "it's"}, "~/src dir")
	want := strings.Join(append(sshArgv("p"), `source ~/.env; cd "$HOME"/'src dir' && make 'it'"'"'s'`), " ")
	if err != nil || wd != "" || strings.Join(cmd, " ") != want {
		t.Fatal(cmd, wd, err)
	}
	cmd, wd, err = hostCommand("l", []string{"make"}, "")
	if err != nil || wd != p.Checkout || strings.Join(cmd, " ") != "make" {
		t.Fatal(cmd, wd, err)
	}
	if _, _, err := hostCommand("nowhere", []string{"make"}, ""); err == nil {
		t.Fatal("unknown host accepted")
	}
}

// A routed plan's file keeps the shape the Python-era tool wrote.
func TestRoutedPlanFileShape(t *testing.T) {
	for _, c := range []struct {
		plan routedPlan
		want string
	}{
		{routedPlan{Outcome: "failure"}, `{"outcome":"failure"}`},
		{routedPlan{Outcome: "complete"}, `{"outcome":"complete","hosted":[]}`},
		{routedPlan{Outcome: "complete", Hosted: []string{"generic"}}, `{"outcome":"complete","hosted":["generic"]}`},
	} {
		raw, err := state.Marshal(c.plan)
		if err != nil || string(raw) != c.want {
			t.Fatal(string(raw), err)
		}
	}
}

// Waiting for a lock ends when the command is interrupted, and a lock
// taken afterwards is released at once.
func TestLockWaitStopsWhenInterrupted(t *testing.T) {
	WithProject(t, "", "")
	release := certHoldLockAt(t, filepath.Join(P.Data, "locks", "busy.lock"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := lockWait(ctx, "busy.lock")
		done <- err
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	release()
	for i := 0; ; i++ {
		if r, err := lockFile(filepath.Join(P.Data, "locks", "busy.lock"), false); err == nil {
			r()
			break
		}
		if i > 500 {
			t.Fatal("the abandoned wait kept the lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func certHoldLockAt(t *testing.T, path string) func() {
	release, err := lockFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

func TestSSHArgvMultiplexingPOSIXAndWindows(t *testing.T) {
	t.Parallel()
	sock := sshControlPath("linux", "worker", "/run/user/1000", 1000, func(string) bool { return true })
	if !strings.HasPrefix(sock, filepath.Join("/run/user/1000", "pcs-1000", "s-")) {
		t.Fatalf("unexpected POSIX ControlPath: %q", sock)
	}
	if len(sock) > maxSSHControlPathLen {
		t.Fatalf("ControlPath %q too long (%d > %d)", sock, len(sock), maxSSHControlPathLen)
	}

	posixArgv := sshArgvWithOptions("linux", "worker", sock)
	wantPosix := []string{
		"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4",
		"-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-o", "ControlPath=" + sock,
		"worker",
	}
	if !slices.Equal(posixArgv, wantPosix) {
		t.Fatalf("POSIX argv = %q, want %q", posixArgv, wantPosix)
	}
	// Alias remains last so callers replacing or inspecting the alias work uniformly.
	if posixArgv[len(posixArgv)-1] != "worker" {
		t.Fatalf("alias not last in %q", posixArgv)
	}

	// Windows omits ControlMaster/ControlPersist/ControlPath.
	if winSock := sshControlPath("windows", "worker", `C:\Temp`, 0, nil); winSock != "" {
		t.Fatalf("Windows ControlPath = %q, want empty", winSock)
	}
	winArgv := sshArgvWithOptions("windows", "worker", "")
	wantWin := []string{
		"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4",
		"worker",
	}
	if !slices.Equal(winArgv, wantWin) {
		t.Fatalf("Windows argv = %q, want %q", winArgv, wantWin)
	}

	// Custom or incompatible multiplexing args omit the default Control* options.
	for _, custom := range [][]string{
		{"-o", "ControlMaster=no"},
		{"-oControlPath=none"},
		{"-o", "ControlPersist=0"},
		{"-o", "ControlMaster no"},
		{"-S", "none"},
		{"-S/tmp/custom.sock"},
		{"-M"},
		{"-O", "check"},
		{"-Oexit"},
	} {
		got := sshArgvWithOptions("darwin", "worker", sock, custom...)
		joined := strings.Join(got, " ")
		if strings.Contains(joined, "ControlMaster=auto") || strings.Contains(joined, "ControlPersist=60") || strings.Contains(joined, "ControlPath="+sock) {
			t.Fatalf("custom %q should suppress default multiplexing, got %q", custom, got)
		}
		if got[len(got)-1] != "worker" {
			t.Fatalf("custom %q moved alias from end: %q", custom, got)
		}
	}

	// Overlong runtime dir falls back to /tmp if it fits, or disables ControlPath.
	tooLong := strings.Repeat("/longdir", 12)
	fallback := sshControlPath("darwin", "worker", tooLong, 501, func(dir string) bool {
		return strings.HasPrefix(dir, filepath.Join("/tmp", "pcs-501"))
	})
	if !strings.HasPrefix(fallback, filepath.Join("/tmp", "pcs-501", "s-")) {
		t.Fatalf("expected /tmp fallback for overlong dir, got %q", fallback)
	}
	if disabled := sshControlPath("darwin", "worker", tooLong, 501, func(string) bool { return false }); disabled != "" {
		t.Fatalf("expected empty ControlPath when ensureDir rejects, got %q", disabled)
	}
	if dir := sshRuntimeDir("linux", []string{"XDG_RUNTIME_DIR=/run/user/1000"}); dir != "/run/user/1000" {
		t.Fatalf("sshRuntimeDir = %q, want /run/user/1000", dir)
	}
	if dir := sshRuntimeDir("linux", []string{"XDG_RUNTIME_DIR=relative"}); dir != os.TempDir() {
		t.Fatalf("relative XDG_RUNTIME_DIR should fall back to os.TempDir(), got %q", dir)
	}
	for _, ws := range []string{"/run/user/my dir", "/run/user/my\tdir", "/run/user/my\rdir", "/run/user/my\ndir"} {
		if dir := sshRuntimeDir("linux", []string{"XDG_RUNTIME_DIR=" + ws, "TMPDIR=/tmp/clean"}); dir != "/tmp/clean" {
			t.Fatalf("whitespace XDG_RUNTIME_DIR %q should fall back to /tmp/clean, got %q", ws, dir)
		}
		if dir := sshRuntimeDir("linux", []string{"XDG_RUNTIME_DIR=" + ws, "TMPDIR=" + ws}); dir != "/tmp" {
			t.Fatalf("whitespace XDG_RUNTIME_DIR and TMPDIR %q should fall back to /tmp, got %q", ws, dir)
		}
		if dir := sshRuntimeDir("linux", []string{"TMPDIR=" + ws}); dir != "/tmp" {
			t.Fatalf("whitespace TMPDIR %q should fall back to /tmp, got %q", ws, dir)
		}
	}
	wsSock := sshControlPath("darwin", "worker", "/tmp/dir with space", 501, func(dir string) bool {
		return strings.HasPrefix(dir, filepath.Join("/tmp", "pcs-501"))
	})
	if !strings.HasPrefix(wsSock, filepath.Join("/tmp", "pcs-501", "s-")) {
		t.Fatalf("expected /tmp fallback for whitespace baseDir, got %q", wsSock)
	}
	if dir := sshRuntimeDir("windows", []string{"XDG_RUNTIME_DIR=/run/user/1000"}); dir != os.TempDir() {
		t.Fatalf("windows sshRuntimeDir = %q, want os.TempDir()", dir)
	}
}

func TestEnsurePrivateControlDirSecurity(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions only")
	}
	root := t.TempDir()
	priv := filepath.Join(root, "pcs-test")
	if !ensurePrivateControlDir(priv) {
		t.Fatalf("ensurePrivateControlDir(%q) failed", priv)
	}
	info, err := os.Lstat(priv)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("unexpected dir state: info=%v err=%v", info, err)
	}

	// Symlinks and regular files must be rejected.
	link := filepath.Join(root, "pcs-link")
	if err := os.Symlink(priv, link); err != nil {
		t.Fatal(err)
	}
	if ensurePrivateControlDir(link) {
		t.Fatalf("symlink %q should be rejected", link)
	}
	file := filepath.Join(root, "pcs-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ensurePrivateControlDir(file) {
		t.Fatalf("regular file %q should be rejected", file)
	}
}

func TestRemoteJobStopArgs(t *testing.T) {
	t.Parallel()
	def := remoteJobStopArgs("id1", defaultRemoteJobStopGrace)
	if !slices.Equal(def[4:], []string{"id1", "25", "0.2"}) {
		t.Fatalf("default stop args = %q", def)
	}
	fast := remoteJobStopArgs("id1", 150*time.Millisecond)
	if !slices.Equal(fast[4:], []string{"id1", "3", "0.05"}) {
		t.Fatalf("150ms stop args = %q", fast)
	}
	zero := remoteJobStopArgs("id1", 0)
	if !slices.Equal(zero[4:], []string{"id1", "0", "0"}) {
		t.Fatalf("0ms stop args = %q", zero)
	}
}

func TestOnHostJobStopTimeoutScalesWithGrace(t *testing.T) {
	if got := remoteJobStopTimeout(0); got != 30*time.Second {
		t.Fatalf("remoteJobStopTimeout(0) = %s, want 30s", got)
	}
	if got := remoteJobStopTimeout(defaultRemoteJobStopGrace); got != 30*time.Second {
		t.Fatalf("remoteJobStopTimeout(5s) = %s, want 30s", got)
	}
	if got := remoteJobStopTimeout(60 * time.Second); got != 85*time.Second {
		t.Fatalf("remoteJobStopTimeout(60s) = %s, want 85s", got)
	}

	WithProject(t, "[hosts.worker]\nssh = \"worker\"\n", "")
	runner := NewFakeRunner()
	a := *app
	a.Runner = runner
	a.Environ = append(slices.Clone(a.Environ), "PR_COORD_STOP_GRACE=60s")
	Patch(t, &app, &a)

	var stopRemaining time.Duration
	var stopWords []string
	calls := 0
	runner.Handle("ssh", func(inv *Invocation) int {
		calls++
		if calls == 1 {
			return ExitTimeout
		}
		deadline, ok := inv.Ctx.Deadline()
		if !ok {
			t.Fatal("cleanup ssh call has no deadline")
		}
		stopRemaining = time.Until(deadline)
		stopWords = shellWords(inv)
		return 0
	})

	_, err := onHostJob(context.Background(), "worker", []string{"sleep", "60"}, "", CmdOpts{Timeout: time.Second}, io.Discard, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("onHostJob err = %v, want DeadlineExceeded", err)
	}
	if calls != 2 {
		t.Fatalf("ssh calls = %d, want 2", calls)
	}
	if stopRemaining < 80*time.Second || stopRemaining > 86*time.Second {
		t.Fatalf("cleanup timeout remaining = %s, want ~85s", stopRemaining)
	}
	if len(stopWords) < 7 || stopWords[5] != "300" || stopWords[6] != "0.2" {
		t.Fatalf("stop args = %q, want 300 iterations of 0.2s", stopWords)
	}
}
