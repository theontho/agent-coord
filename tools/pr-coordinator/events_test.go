package prcoord

// Events tests from test_coordinator.py (ProjectCLI) and the read group's
// shared test helpers.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// readDashboard renders a dashboard function (page or events_panel) for the
// fixture's project in process.
func readDashboard(c *Fixture, function string) (string, bool) {
	c.T.Helper()
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		c.T.Fatal(err)
	}
	old := P
	P = p
	defer func() { P = old }()
	switch function {
	case "page":
		page, err := dashboardMainPage()
		if err != nil {
			c.T.Fatal(err)
		}
		return page, true
	case "events_panel":
		j, _, err := readJournal()
		if err != nil {
			c.T.Fatal(err)
		}
		return dashboardEventsPanel(j), true
	}
	c.T.Fatalf("unknown dashboard function %s", function)
	return "", false
}

// readAgeSupervisorHeartbeat is age_supervisor_heartbeat.
func readAgeSupervisorHeartbeat(c *Fixture, minutes int) {
	c.T.Helper()
	path := c.DataPath("events_journal.json")
	journal := readJSONFile[Journal](c.T, path)
	if journal.Supervisor == nil {
		c.T.Fatal("the journal has no supervisor record")
	}
	journal.Supervisor.LastHeartbeat = IsoFormat(c.Clock.Now().UTC().Add(-time.Duration(minutes) * time.Minute).Truncate(time.Second))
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
		text += "\n[events]\nidle_minutes = " + strconv.Itoa(*threshold) + "\n"
	}
	c.AppendConfig(text)
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		c.T.Fatal(err)
	}
	return p
}

// fixtureUnixNow is the fixture clock's time.time().
func fixtureUnixNow(c *Fixture) float64 { return float64(c.Clock.Now().UnixNano()) / 1e9 }

// readCollectMessages runs event-collect --once and returns journal messages.
func readCollectMessages(c *Fixture) []string {
	c.T.Helper()
	c.Command("event-collect", "--once")
	var out []string
	for _, e := range readJSONFile[Journal](c.T, c.DataPath("events_journal.json")).Events {
		out = append(out, e.Message)
	}
	return out
}

// readWaitJSON runs events --wait --json with a timeout and decodes the batch.
func readWaitJSON(c *Fixture, timeout time.Duration) []Event {
	c.T.Helper()
	return decodeJSON[[]Event](c.T, c.Run(Opts{Check: true, Timeout: timeout}, "events", "--wait", "--json").Stdout)
}

func TestEventCutoverKeepsLegacySeenAndKnownChecksAndRetriesFailedOutput(t *testing.T) {
	c := NewFixture(t)
	c.Handle("gh", func(inv *Invocation) int {
		switch arg := inv.Args[2]; {
		case arg == "repos/example/gadgets/commits/trunk":
			inv.Printf("sha\n")
		case strings.Contains(arg, "check-runs"):
			inv.Printf("already seen\tURL\nknown check\tURL\nnew check\tURL\n")
		}
		return 0
	})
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
	defer writer.Close()
	var stderr strings.Builder
	code := runApp(context.Background(), &App{Stdin: strings.NewReader(""), Stdout: writer, Stderr: &stderr,
		Environ: c.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord"}, c.Argv("events", "--wait"))
	if code != 1 || !strings.Contains(stderr.String(), "broken pipe") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	result := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events", "1")
	if !strings.Contains(result.Stdout, "'new check'") || strings.Contains(result.Stdout, "'known check'") ||
		strings.Contains(result.Stdout, "'already seen'") {
		t.Fatal(result.Stdout)
	}
	if got := readJSONFile[[]string](t, seen); !slices.Equal(got, []string{"main:sha:already seen"}) {
		t.Fatal(got)
	}
	if got := readJSONFile[[]string](t, known); !slices.Equal(got, []string{"known check"}) {
		t.Fatal(got)
	}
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
	c.Handle("gh", func(inv *Invocation) int {
		if !inv.Prefix("issue") {
			return 0
		}
		if inv.After("--repo") != "example/gadgets" || inv.After("--search") != "label:efficiency" {
			return 1
		}
		inv.Printf("[{\"number\":42,\"state\":\"OPEN\",\"labels\":[]}]\n")
		return 0
	})
	c.Handle("sh", func(inv *Invocation) int {
		if strings.Contains(shellArgs(inv), "printf 'load") {
			inv.Printf("load\n")
		}
		return 0
	})
	c.Command("agent", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 2)
	c.Command("hosts")
	c.Command("event-collect", "--once")
	alerts := readWaitJSON(c, 10*time.Second)
	if len(alerts) != 1 {
		t.Fatal(alerts)
	}
	message := alerts[0].Message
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
	c.Command("ask", "--machine", "worker", "another event")
	c.Command("event-collect", "--once")
	other := readWaitJSON(c, 10*time.Second)
	if len(other) != 1 || !strings.Contains(other[0].Message, "another event") {
		t.Fatal(other)
	}
}

// idleGh answers `gh issue ...` with issues and `gh api user --jq .login`
// with login ("!" fails it; "" prints nothing).
func idleGh(issues, login string) Handler {
	return func(inv *Invocation) int {
		switch {
		case inv.Prefix("issue"):
			inv.Printf("%s\n", issues)
		case inv.Prefix("api", "user"):
			if login == "!" {
				return 1
			}
			if login != "" && inv.Prefix("api", "user", "--jq", ".login") {
				inv.Printf("%s\n", login)
			}
		}
		return 0
	}
}

func readSaveIdleState(c *Fixture, s *state.State) {
	c.T.Helper()
	if err := state.Save(c.DataPath("state.json"), s); err != nil {
		c.T.Fatal(err)
	}
}

// readReachableWorkerState is a state.json observing a reachable worker now.
func readReachableWorkerState(c *Fixture) *state.State {
	return &state.State{HostsObservedAt: ptr(fixtureUnixNow(c)), Hosts: map[string]*state.Host{"worker": {Reachable: true}}}
}

func TestSupervisorIdleRequiresThresholdReachableCapacityAndEligibleIssue(t *testing.T) {
	c := NewFixture(t)
	readIdleProject(c, nil)
	c.Command("agent", "supervisor", "heartbeat")
	s := readReachableWorkerState(c)
	worker := s.Hosts["worker"]
	readSaveIdleState(c, s)
	c.Handle("gh", idleGh(`[{"number":42,"state":"OPEN","labels":[]}]`, ""))
	expectNone := func() {
		t.Helper()
		if got := readCollectMessages(c); len(got) != 0 {
			t.Fatal(got)
		}
	}
	readAgeSupervisorHeartbeat(c, 29)
	expectNone()
	readAgeSupervisorHeartbeat(c, 30)
	worker.Leases = []state.Lease{{State: "held"}}
	readSaveIdleState(c, s)
	expectNone()
	worker.Leases = []state.Lease{}
	worker.Reachable = false
	readSaveIdleState(c, s)
	expectNone()
	worker.Reachable = true
	readSaveIdleState(c, s)
	c.Handle("gh", idleGh(`[{"number":1,"state":"OPEN","labels":[{"name":"check-later"}]},
    {"number":2,"state":"OPEN","labels":[{"name":"research-done"}]},
    {"number":3,"state":"OPEN","labels":[{"name":"hands-off"}]},
    {"number":4,"state":"OPEN","labels":[{"name":"Machine-Other"}]},
    {"number":5,"state":"CLOSED","labels":[]}]`, ""))
	expectNone()
	c.Handle("gh", Reply("", 1))
	expectNone()
	c.Handle("gh", idleGh(`[{"number":42,"state":"OPEN","labels":[]}]`, ""))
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
	readSaveIdleState(c, readReachableWorkerState(c))

	// Foreign author, missing author, and parked own-author issues are all skipped,
	// and `gh api user --jq .login` is queried only once per process.
	userCallCount := 0
	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("issue"):
			if inv.After("--json") != "number,state,labels,author" {
				return 1
			}
			inv.Printf(`[{"number":1,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"someone-else"}},
        {"number":2,"state":"OPEN","labels":[{"name":"Creator-Only"}],"author":null},
        {"number":3,"state":"OPEN","labels":[{"name":"creator-only"},{"name":"check-later"}],"author":{"login":"me"}}]` + "\n")
		case inv.Prefix("api", "user", "--jq", ".login"):
			userCallCount++
			inv.Printf("me\n")
		}
		return 0
	})
	if got := readCollectMessages(c); len(got) != 0 {
		t.Fatal(got)
	}
	if userCallCount != 1 {
		t.Fatalf("gh api user called %d times", userCallCount)
	}

	// Unknown signed-in login fails safe and skips creator-only issues.
	c.Handle("gh", idleGh(`[{"number":10,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"me"}}]`, "!"))
	if got := readCollectMessages(c); len(got) != 0 {
		t.Fatal(got)
	}

	// Unknown login skips creator-only issues without hiding later normal issues.
	c.Handle("gh", idleGh(`[{"number":10,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"me"}},
    {"number":11,"state":"OPEN","labels":[],"author":{"login":"someone-else"}}]`, "!"))
	if got := readCollectMessages(c); len(got) != 1 || !strings.Contains(got[0], "#11") {
		t.Fatal(got)
	}

	// Own signed-in login (case-insensitive) makes a creator-only issue eligible.
	c.Command("agent", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 31)
	c.Handle("gh", idleGh(`[{"number":12,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"other"}},
    {"number":13,"state":"OPEN","labels":[{"name":"Creator-Only"}],"author":{"login":"Me"}}]`, "me"))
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
	readSaveIdleState(c, readReachableWorkerState(c))

	c.Handle("gh", idleGh(`[{"number":21,"state":"OPEN","labels":[{"name":"author-only"}],"author":{"login":"other"}}]`, "me"))
	if got := readCollectMessages(c); len(got) != 0 {
		t.Fatal(got)
	}
	c.Handle("gh", idleGh(`[{"number":22,"state":"OPEN","labels":[{"name":"author-only"}],"author":{"login":"me"}}]`, "me"))
	if got := readCollectMessages(c); len(got) != 1 || !strings.Contains(got[0], "#22") {
		t.Fatal(got)
	}
	c.Command("agent", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 31)
	c.Handle("gh", idleGh(`[{"number":23,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"other"}}]`, ""))
	if got := readCollectMessages(c); len(got) != 2 || !strings.Contains(got[1], "#23") {
		t.Fatal(got)
	}

	bad := filepath.Join(c.Root, "bad-creator-only.toml")
	c.WriteFile(bad, "[github]\nrepo = \"example/gadgets\"\nowner = \"owner\"\n[labels]\ncreator_only = 42\n")
	_, err := NewProject("gadgets", ProjectOpts{ConfigFile: bad, DataDir: c.Data, ReadConfig: true})
	if err == nil || !strings.Contains(err.Error(), "labels.creator_only") {
		t.Fatal(err)
	}
}

func TestOwnerResumeRecordsLongGapWithoutReadingChat(t *testing.T) {
	c := NewFixture(t)
	// The Python test reaches the real gh here; keep the collection offline.
	c.Handle("gh", Reply("", 0))
	c.Command("agent", "--owner-resume", "supervisor", "heartbeat")
	readAgeSupervisorHeartbeat(c, 31)
	c.Command("agent", "--owner-resume", "supervisor", "heartbeat")
	c.Command("agent", "--owner-resume", "supervisor", "heartbeat")
	incidents := readWaitJSON(c, 5*time.Second)
	if len(incidents) != 1 {
		t.Fatal(incidents)
	}
	message := incidents[0].Message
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
	c.Handle("gh", Reply("", 0))
	c.Command("ask", "--machine", "worker", "handoff without a watcher")
	result := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events", "--wait", "--json")
	if !strings.Contains(result.Stderr, "no collector is running") {
		t.Fatal(result.Stderr)
	}
	if batch := decodeJSON[[]Event](t, result.Stdout); len(batch) == 0 || !strings.Contains(batch[0].Message, "handoff without a watcher") {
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
			s := parseState(t, tc.work)
			s.Hosts = map[string]*state.Host{"worker": parseHost(t, tc.worker), "dedicated": {Reachable: true}}
			var matches []eventItem
			var now float64
			for minute := 0; minute < 46; minute++ {
				now = float64(minute * 60)
				hostActivityUpdateIdle(s, project, &now)
				matches = eventsIdleHosts(s, project, now)
				if (len(matches) > 0) != (tc.expected && minute == 45) {
					t.Fatalf("minute %d: %v", minute, matches)
				}
			}
			if tc.expected {
				if matches[0].Message != "IDLE: Worker display has had no agent, lease or long run for 45 min" {
					t.Fatal(matches[0].Message)
				}
				if got := eventsIdleHosts(s, project, now+3600); len(got) != 0 {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestIdleEventRearmsOnlyAfterWorkAndSharesDashboardMarker(t *testing.T) {
	c := NewFixture(t)
	project := readIdleProject(c, ptr(1))
	os.MkdirAll(c.Data, 0o755)
	path := c.DataPath("state.json")
	c.Handle("gh", Reply("", 0))
	start := float64(int(fixtureUnixNow(c)) - 190)
	s := parseState(t, `{"hosts": {"worker": {"reachable": true}}, "prs": [], "log": []}`)
	qualify := func(since float64) {
		hostActivityUpdateIdle(s, project, &since)
		later := since + 60
		busy := hostActivityUpdateIdle(s, project, &later)
		coordDeriveMachines(s, project.Cfg.Hosts, busy)
		if err := state.Save(path, s); err != nil {
			t.Fatal(err)
		}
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
	s.Hosts["worker"].Reachable = false
	at := start + 61
	hostActivityUpdateIdle(s, project, &at)
	s.Hosts["worker"].Reachable = true
	qualify(start + 63)
	c.Command("ask", "--machine", "worker", "next question")
	result := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events").Stdout
	if !strings.Contains(result, "AGENT QUESTION") || strings.Contains(result, "IDLE:") {
		t.Fatal(result)
	}

	c.Command("agent", "--machine", "worker-alias", "brief-worker", "working")
	c.Command("agent", "brief-worker", "done")
	s, err := state.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	qualify(start + 126)
	if out := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events").Stdout; !strings.Contains(out, "IDLE: Worker display") {
		t.Fatal(out)
	}
}

// parseState decodes a state.json document.
func parseState(t *testing.T, text string) *state.State {
	t.Helper()
	s := &state.State{}
	if err := json.Unmarshal([]byte(text), s); err != nil {
		t.Fatal(err)
	}
	return s
}

func parseHost(t *testing.T, text string) *state.Host {
	t.Helper()
	h := &state.Host{}
	if err := json.Unmarshal([]byte(text), h); err != nil {
		t.Fatal(err)
	}
	return h
}
