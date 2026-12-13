package main

// Events tests from test_coordinator.py (ProjectCLI) and the read group's
// shared test helpers.

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// readPythonImpl reports whether the CLI under test is the Python reference.
func readPythonImpl() bool { return os.Getenv("PR_COORD_IMPL") == "python" }

// readDashboard renders a dashboard function (page or events_panel) for the
// fixture's project. Only the Python reference can render it until the Go
// dashboard lands; ok is false for Go (those assertions need dashboard).
func readDashboard(c *Fixture, function string) (string, bool) {
	c.T.Helper()
	if !readPythonImpl() {
		p, err := NewProject("gadgets", ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
		if err != nil {
			c.T.Fatal(err)
		}
		old := P
		P = p
		defer func() { P = old }()
		switch function {
		case "page":
			return dashboardPage(), true
		case "events_panel":
			return dashboardEventsPanel(), true
		}
		c.T.Fatalf("unknown dashboard function %s", function)
	}
	script := `import sys
sys.path.insert(0, sys.argv[1])
import runtime
runtime.P = runtime.Project("gadgets", config_file=sys.argv[2], data_dir=sys.argv[3])
import dashboard
sys.stdout.write(getattr(dashboard, sys.argv[4])())
`
	cmd := exec.Command("python3", "-c", script, toolDir(), c.Config, c.Data, function)
	cmd.Dir, cmd.Env = c.Root, c.Env
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		c.T.Fatalf("dashboard.%s: %v\n%s", function, err, stderr)
	}
	return string(out), true
}

// readGoHas reports whether the Go build implements a command (dispatch
// fails for commands whose modules are not ported yet).
func readGoHas(c *Fixture, command string) bool {
	cmd := exec.Command(implArgv(c.T)[0], "--project", c.Project, "--config", c.Config, "--data-dir", c.Data, command, "--help")
	cmd.Dir, cmd.Env = c.Root, c.Env
	return cmd.Run() == nil
}

// readStartService starts `run --port 0` in the background. The Go build
// starts only event-collect (the part these tests exercise) until its
// dashboard and collect loops are ported.
// It waits until the collector holds its lock so waiters never race it.
func readStartService(c *Fixture) *Proc2 {
	var service *Proc2
	if readPythonImpl() || (readGoHas(c, "dashboard") && readGoHas(c, "collect")) {
		service = c.Background("run", "--port", "0")
	} else {
		c.T.Log("needs dashboard: Go run unavailable; starting event-collect alone")
		service = c.Background("event-collect")
	}
	c.WaitUntil(func() bool { return readLockHeld(c, "event-collect.lock") })
	return service
}

// readAgeSupervisorHeartbeat is age_supervisor_heartbeat.
func readAgeSupervisorHeartbeat(c *Fixture, minutes int) {
	c.T.Helper()
	path := c.DataPath("events_journal.json")
	journal := c.ReadJSON(path).(*Map)
	journal.Map("supervisor").Set("last_heartbeat", IsoFormat(time.Now().UTC().Add(-time.Duration(minutes)*time.Minute).Truncate(time.Second)))
	c.WriteJSON(path, journal)
}

// readIdleProject is idle_project; threshold is nil for the default.
func readIdleProject(c *Fixture, threshold *int) *Project {
	c.T.Helper()
	text := `
[hosts.worker]
display = "Worker display"
ssh = "worker-alias"
[hosts.dedicated]
idle_alert = false
`
	if threshold != nil {
		text += "\n[events]\nidle_minutes = " + PyStr(*threshold) + "\n"
	}
	c.AppendConfig(text)
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		c.T.Fatal(err)
	}
	return p
}

func readIntPtr(n int) *int { return &n }

// readCollectMessages runs event-collect --once and returns journal messages.
func readCollectMessages(c *Fixture) []string {
	c.T.Helper()
	c.Command("event-collect", "--once")
	var out []string
	for _, row := range c.ReadJSON(c.DataPath("events_journal.json")).(*Map).List("events") {
		out = append(out, row.(*Map).Str("message"))
	}
	return out
}

func readTake(c *Fixture, args ...string) []any {
	c.T.Helper()
	r := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, append([]string{"events", "--wait", "--json"}, args...)...)
	return Must(r.Stdout).([]any)
}

// readLockHeld reports whether another process holds DATA/locks/NAME.
func readLockHeld(c *Fixture, name string) bool {
	path := c.DataPath("locks", name)
	if !Exists(path) {
		return false
	}
	err := Try(func() { LockPath(path, false)() }, "BlockingIOError")
	return err != nil
}

func TestRunRecordsEventsWithoutWaitersAndCursorsSurviveRestarts(t *testing.T) {
	c := NewFixture(t)
	c.FakeGh("")
	os.MkdirAll(c.Checkout, 0o755)
	c.SetEnv("GIT_CEILING_DIRECTORIES", c.Root)
	c.AppendConfig("\n[events]\ninterval = 1\n")
	service := readStartService(c)

	c.Command("ask", "first <alert>", "--machine", "worker")
	if _, ok := readDashboard(c, "page"); ok {
		c.WaitUntil(func() bool { p, _ := readDashboard(c, "page"); return strings.Contains(p, "first &lt;alert&gt;") })
		if p, _ := readDashboard(c, "page"); !strings.Contains(p, "last consumed never · 1 pending") {
			t.Fatal("dashboard does not show the pending event")
		}
	} else {
		t.Log("needs dashboard: page assertions skipped; waiting for the journal instead")
		c.WaitUntil(func() bool {
			data, _ := os.ReadFile(c.DataPath("events_journal.json"))
			return strings.Contains(string(data), "first <alert>")
		})
	}
	first := readTake(c)
	if len(first) != 1 || !strings.Contains(first[0].(*Map).Str("message"), "first <alert>") {
		t.Fatal(JSONCompact(first))
	}
	if p, ok := readDashboard(c, "page"); ok && !regexp.MustCompile(`last consumed \d{4}-\d{2}-\d{2}T[^<]+ · 0 pending`).MatchString(p) {
		t.Fatal("dashboard does not show the consumed cursor")
	}

	waiter := c.Background("events", "--wait")
	c.WaitUntil(func() bool { return readLockHeld(c, "events-wait-supervisor.lock") })
	duplicate := c.Run(Opts{Timeout: 5 * time.Second}, "events", "--wait")
	if duplicate.Code == 0 || !strings.Contains(duplicate.Stderr, "already has a waiter") || duplicate.Stdout != "" {
		t.Fatalf("%+v", duplicate)
	}
	waiter.Cmd.Process.Kill()
	if _, stdout, _, ok := waiter.Wait(5 * time.Second); !ok || stdout != "" {
		t.Fatalf("waiter: %v %q", ok, stdout)
	}
	service.Terminate()
	if _, _, _, ok := service.Wait(15 * time.Second); !ok {
		t.Fatal("service did not stop")
	}

	c.Command("ask", "second alert", "--machine", "worker")
	readStartService(c)
	second := readTake(c)
	if len(second) != 1 || !strings.Contains(second[0].(*Map).Str("message"), "second alert") {
		t.Fatal(JSONCompact(second))
	}
	if first[0].(*Map).Get("id") == second[0].(*Map).Get("id") {
		t.Fatal("ids repeat")
	}
	AssertEqualJSON(t, readTake(c, "--consumer", "audit"), append(append([]any{}, first...), second...))
}

func TestEventCutoverKeepsLegacySeenAndKnownChecksAndRetriesFailedOutput(t *testing.T) {
	c := NewFixture(t)
	c.FakeGh(`case "$2" in
  repos/example/gadgets/commits/trunk) printf 'sha\n' ;;
  *check-runs*) printf 'already seen\tURL\nknown check\tURL\nnew check\tURL\n' ;;
esac
`)
	os.MkdirAll(c.Data, 0o755)
	seen := c.DataPath("events_seen.json")
	known := c.DataPath("events_known.json")
	c.WriteFile(seen, `["main:sha:already seen"]`)
	c.WriteFile(known, `["known check"]`)
	c.Command("agent", "supervisor", "heartbeat")
	c.Command("event-collect", "--once")
	// With no reader, writing the batch must fail without consuming it.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	argv := c.Argv("events", "--wait")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout = c.Root, c.Env, writer
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("waiter did not exit")
	}
	if cmd.ProcessState.ExitCode() == 0 || !strings.Contains(stderr.String(), "Broken pipe") {
		t.Fatalf("exit %d: %s", cmd.ProcessState.ExitCode(), stderr.String())
	}

	result := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events", "1")
	if !strings.Contains(result.Stdout, "'new check'") || strings.Contains(result.Stdout, "'known check'") ||
		strings.Contains(result.Stdout, "'already seen'") {
		t.Fatal(result.Stdout)
	}
	AssertEqualJSON(t, c.ReadJSON(seen), Must(`["main:sha:already seen"]`))
	AssertEqualJSON(t, c.ReadJSON(known), Must(`["known check"]`))
}

func TestSupervisorIdleWaiterAndDashboardAlertOnceUntilHeartbeat(t *testing.T) {
	c := NewFixture(t)
	os.MkdirAll(c.Checkout, 0o755)
	c.SetEnv("GIT_CEILING_DIRECTORIES", c.Root)
	c.AppendConfig(`
[events]
interval = 1
supervisor_idle_minutes = 1
queue_search = "label:efficiency"
[hosts.worker]
display = "Worker"
process_probe = "printf 'load\\n'"
`)
	c.FakeGh(`
if [ "$1" = issue ]; then
  case " $* " in
    *' --repo example/gadgets '*' --search label:efficiency '*)
      printf '[{"number":42,"state":"OPEN","labels":[]}]\n' ;;
    *) exit 1 ;;
  esac
fi
`)
	c.Command("agent", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 2)
	c.Command("hosts")
	readStartService(c)
	alerts := Must(c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "events", "--wait", "--json").Stdout).([]any)
	if len(alerts) != 1 {
		t.Fatal(JSONCompact(alerts))
	}
	message := alerts[0].(*Map).Str("message")
	for _, want := range []string{"SUPERVISOR-IDLE:", "Worker", "#42"} {
		if !strings.Contains(message, want) {
			t.Fatalf("%q lacks %q", message, want)
		}
	}
	if panel, ok := readDashboard(c, "events_panel"); ok {
		if !strings.Contains(panel, "SUPERVISOR-IDLE:") {
			t.Fatal("events panel lacks the alert")
		}
	} else {
		t.Log("needs dashboard: events_panel assertion skipped")
	}
	// Reading the alert isn't a heartbeat; intervening batches have no repeat.
	c.Command("ask", "another event", "--machine", "worker")
	other := Must(c.Run(Opts{Check: true, Timeout: 10 * time.Second}, "events", "--wait", "--json").Stdout).([]any)
	if len(other) != 1 || !strings.Contains(other[0].(*Map).Str("message"), "another event") {
		t.Fatal(JSONCompact(other))
	}
}

func readSaveIdleState(c *Fixture, state *Map) {
	Save(c.DataPath("state.json"), state)
}

func TestSupervisorIdleRequiresThresholdReachableCapacityAndEligibleIssue(t *testing.T) {
	c := NewFixture(t)
	readIdleProject(c, nil)
	c.Command("agent", "supervisor", "heartbeat")
	worker := NewMap("reachable", true)
	state := NewMap("hosts_observed_at", UnixNow(), "hosts", NewMap("worker", worker))
	readSaveIdleState(c, state)
	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":42,"state":"OPEN","labels":[]}]\n'
fi
`)
	expectNone := func() {
		t.Helper()
		if got := readCollectMessages(c); len(got) != 0 {
			t.Fatal(got)
		}
	}
	readAgeSupervisorHeartbeat(c, 29)
	expectNone()
	readAgeSupervisorHeartbeat(c, 30)
	worker.Set("leases", []any{NewMap("state", "held")})
	readSaveIdleState(c, state)
	expectNone()
	worker.Set("leases", []any{})
	worker.Set("reachable", false)
	readSaveIdleState(c, state)
	expectNone()
	worker.Set("reachable", true)
	readSaveIdleState(c, state)
	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":1,"state":"OPEN","labels":[{"name":"check-later"}]},
    {"number":2,"state":"OPEN","labels":[{"name":"research-done"}]},
    {"number":3,"state":"OPEN","labels":[{"name":"hands-off"}]},
    {"number":4,"state":"OPEN","labels":[{"name":"Machine-Other"}]},
    {"number":5,"state":"CLOSED","labels":[]}]\n'
fi
`)
	expectNone()
	c.FakeGh("exit 1\n")
	expectNone()
	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":42,"state":"OPEN","labels":[]}]\n'
fi
`)
	if got := readCollectMessages(c); len(got) == 0 || !strings.Contains(got[0], "#42") {
		t.Fatal(got)
	}
	c.Command("agent", "supervisor", "heartbeat")
	if got := readCollectMessages(c); len(got) != 1 {
		t.Fatal(got)
	}
	readAgeSupervisorHeartbeat(c, 31)
	if got := readCollectMessages(c); len(got) != 2 {
		t.Fatal(got)
	}
}

func TestSupervisorIdleSkipsForeignAndUnknownCreatorOnlyIssues(t *testing.T) {
	c := NewFixture(t)
	readIdleProject(c, nil)
	c.Command("agent", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 30)
	readSaveIdleState(c, NewMap("hosts_observed_at", UnixNow(), "hosts", NewMap("worker", NewMap("reachable", true))))
	userCalls := filepath.Join(c.Root, "user-calls")

	// Foreign author, missing author, and parked own-author issues are all skipped,
	// and `gh api user --jq .login` is queried only once per process.
	c.FakeGh(`
if [ "$1" = issue ]; then
  case " $* " in
    *' --json number,state,labels,author '*)
      printf '[{"number":1,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"someone-else"}},
        {"number":2,"state":"OPEN","labels":[{"name":"Creator-Only"}],"author":null},
        {"number":3,"state":"OPEN","labels":[{"name":"creator-only"},{"name":"check-later"}],"author":{"login":"me"}}]\n' ;;
    *) exit 1 ;;
  esac
elif [ "$1" = api ] && [ "$2" = user ] && [ "$3" = --jq ] && [ "$4" = .login ]; then
  printf 'x\n' >> ` + jsonQuote(userCalls) + `
  printf 'me\n'
fi
`)
	if got := readCollectMessages(c); len(got) != 0 {
		t.Fatal(got)
	}
	if got := splitLines(c.ReadFile(userCalls)); len(got) != 1 || got[0] != "x" {
		t.Fatal(got)
	}

	// Unknown signed-in login fails safe and skips creator-only issues.
	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":10,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"me"}}]\n'
elif [ "$1" = api ] && [ "$2" = user ]; then
  exit 1
fi
`)
	if got := readCollectMessages(c); len(got) != 0 {
		t.Fatal(got)
	}

	// Unknown login skips creator-only issues without hiding later normal issues.
	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":10,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"me"}},
    {"number":11,"state":"OPEN","labels":[],"author":{"login":"someone-else"}}]\n'
elif [ "$1" = api ] && [ "$2" = user ]; then
  exit 1
fi
`)
	if got := readCollectMessages(c); len(got) != 1 || !strings.Contains(got[0], "#11") {
		t.Fatal(got)
	}

	// Own signed-in login (case-insensitive) makes a creator-only issue eligible.
	c.Command("agent", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 31)
	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":12,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"other"}},
    {"number":13,"state":"OPEN","labels":[{"name":"Creator-Only"}],"author":{"login":"Me"}}]\n'
elif [ "$1" = api ] && [ "$2" = user ] && [ "$3" = --jq ] && [ "$4" = .login ]; then
  printf 'me\n'
fi
`)
	if got := readCollectMessages(c); len(got) != 2 || !strings.Contains(got[1], "#13") {
		t.Fatal(got)
	}
}

func TestSupervisorIdleRespectsConfiguredCreatorOnlyLabel(t *testing.T) {
	c := NewFixture(t)
	readIdleProject(c, nil)
	c.AppendConfig("\n[labels]\ncreator_only = \"author-only\"\n")
	c.Command("agent", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 30)
	readSaveIdleState(c, NewMap("hosts_observed_at", UnixNow(), "hosts", NewMap("worker", NewMap("reachable", true))))

	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":21,"state":"OPEN","labels":[{"name":"author-only"}],"author":{"login":"other"}}]\n'
elif [ "$1" = api ] && [ "$2" = user ] && [ "$3" = --jq ] && [ "$4" = .login ]; then
  printf 'me\n'
fi
`)
	if got := readCollectMessages(c); len(got) != 0 {
		t.Fatal(got)
	}
	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":22,"state":"OPEN","labels":[{"name":"author-only"}],"author":{"login":"me"}}]\n'
elif [ "$1" = api ] && [ "$2" = user ] && [ "$3" = --jq ] && [ "$4" = .login ]; then
  printf 'me\n'
fi
`)
	if got := readCollectMessages(c); len(got) != 1 || !strings.Contains(got[0], "#22") {
		t.Fatal(got)
	}
	c.Command("agent", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 31)
	c.FakeGh(`
if [ "$1" = issue ]; then
  printf '[{"number":23,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"other"}}]\n'
fi
`)
	if got := readCollectMessages(c); len(got) != 2 || !strings.Contains(got[1], "#23") {
		t.Fatal(got)
	}

	bad := filepath.Join(c.Root, "bad-creator-only.toml")
	c.WriteFile(bad, "[github]\nrepo = \"example/gadgets\"\nowner = \"owner\"\n[labels]\ncreator_only = 42\n")
	_, err := NewProject("gadgets", ProjectOpts{ConfigFile: bad, DataDir: c.Data, ReadConfig: true})
	if err == nil || err.Type != "ValueError" || !strings.Contains(err.Msg, "invalid labels.creator_only") {
		t.Fatal(err)
	}
}

func TestOwnerResumeRecordsLongGapWithoutReadingChat(t *testing.T) {
	c := NewFixture(t)
	// The Python test reaches the real gh here; keep the collection offline.
	c.FakeGh("")
	c.Command("agent", "supervisor", "heartbeat", "--owner-resume")
	readAgeSupervisorHeartbeat(c, 31)
	c.Command("agent", "supervisor", "heartbeat", "--owner-resume")
	c.Command("agent", "supervisor", "heartbeat", "--owner-resume")
	incidents := Must(c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events", "--wait", "--json").Stdout).([]any)
	if len(incidents) != 1 {
		t.Fatal(JSONCompact(incidents))
	}
	message := incidents[0].(*Map).Str("message")
	if !strings.Contains(message, "OWNER-RESUME:") || !strings.Contains(message, "31 min") {
		t.Fatal(message)
	}
	if panel, ok := readDashboard(c, "events_panel"); ok {
		if !strings.Contains(panel, "Owner-resume incidents: 1") {
			t.Fatal("events panel lacks the incident count")
		}
	} else {
		t.Log("needs dashboard: events_panel assertion skipped")
	}
}

func TestEventWaitCollectsIfTheServiceWatcherIsMissing(t *testing.T) {
	c := NewFixture(t)
	c.FakeGh("")
	c.Command("ask", "handoff without a watcher", "--machine", "worker")
	result := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events", "--wait", "--json")
	if !strings.Contains(result.Stderr, "no collector is running") {
		t.Fatal(result.Stderr)
	}
	if !strings.Contains(Idx(Must(result.Stdout), 0, "message").(string), "handoff without a watcher") {
		t.Fatal(result.Stdout)
	}
}

func TestIdleEventUsesContinuousReachableObservations(t *testing.T) {
	c := NewFixture(t)
	project := readIdleProject(c, nil)
	cases := []struct {
		name, work, worker string
		expected           bool
	}{
		{"idle", `{}`, `{"reachable": true}`, true},
		{"unreachable", `{}`, `{"reachable": false}`, false},
		{"activity probe failed", `{}`, `{"reachable": true, "activity_known": false}`, false},
		{"missing observation", `{}`, `{}`, false},
		{"agent key", `{"agents": [{"machine": "worker", "status": "working"}]}`, `{"reachable": true}`, false},
		{"agent display", `{"agents": [{"machine": "Worker display", "status": "waiting"}]}`, `{"reachable": true}`, false},
		{"agent alias", `{"agents": [{"machine": "worker-alias", "status": "working"}]}`, `{"reachable": true}`, false},
		{"held lease", `{}`, `{"reachable": true, "leases": [{"state": "held"}]}`, false},
		{"waiting lease", `{}`, `{"reachable": true, "leases": [{"state": "waiting"}]}`, true},
		{"certification", `{"certs": [{"host": "worker", "status": "running"}]}`, `{"reachable": true}`, false},
		{"remote tests", `{"runs": [{"host": "worker", "status": "running"}]}`, `{"reachable": true}`, false},
		{"heavy process", `{}`, `{"reachable": true, "leases": [{"state": "running"}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := Must(tc.work).(*Map)
			state.Set("hosts", NewMap("worker", Must(tc.worker), "dedicated", NewMap("reachable", true)))
			var matches []eventItem
			var now float64
			for minute := 0; minute < 46; minute++ {
				now = float64(minute * 60)
				hostActivityUpdateIdle(state, project, &now)
				matches = eventsIdleHosts(state, project, now)
				if (len(matches) > 0) != (tc.expected && minute == 45) {
					t.Fatalf("minute %d: %v", minute, matches)
				}
			}
			if tc.expected {
				if matches[0].Message != "IDLE: Worker display has had no agent, lease or long run for 45 min" {
					t.Fatal(matches[0].Message)
				}
				if got := eventsIdleHosts(state, project, now+3600); len(got) != 0 {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestIdleEventRearmsOnlyAfterWorkAndSharesDashboardMarker(t *testing.T) {
	c := NewFixture(t)
	project := readIdleProject(c, readIntPtr(1))
	os.MkdirAll(c.Data, 0o755)
	path := c.DataPath("state.json")
	c.FakeGh("")
	start := float64(int(UnixNow()) - 190)
	state := Must(`{"hosts": {"worker": {"reachable": true}}, "prs": [], "log": []}`).(*Map)
	qualify := func(since float64) {
		hostActivityUpdateIdle(state, project, &since)
		later := since + 60
		busy := hostActivityUpdateIdle(state, project, &later)
		coordDeriveMachines(state, project.Hosts, busy)
		c.WriteJSON(path, state)
	}
	qualify(start)
	if page, ok := readDashboard(c, "page"); ok {
		if !strings.Contains(page, "idle since ") {
			t.Fatal("dashboard lacks the idle marker")
		}
	} else {
		t.Log("needs dashboard: page assertion skipped")
	}
	if out := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events").Stdout; !strings.Contains(out, "IDLE: Worker display") {
		t.Fatal(out)
	}
	state.Map("hosts").Map("worker").Set("reachable", false)
	at := start + 61
	hostActivityUpdateIdle(state, project, &at)
	state.Map("hosts").Map("worker").Set("reachable", true)
	qualify(start + 63)
	c.Command("ask", "next question", "--machine", "worker")
	result := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events").Stdout
	if !strings.Contains(result, "AGENT QUESTION") || strings.Contains(result, "IDLE:") {
		t.Fatal(result)
	}

	c.Command("agent", "brief-worker", "working", "--machine", "worker-alias")
	c.Command("agent", "brief-worker", "done")
	state = c.ReadJSON(path).(*Map)
	qualify(start + 126)
	if out := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events").Stdout; !strings.Contains(out, "IDLE: Worker display") {
		t.Fatal(out)
	}
}
