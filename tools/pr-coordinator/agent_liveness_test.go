package prcoord

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// The host collector asks the launcher about the agents remote-agent
// started: one that is gone is lost, and no longer keeps its host busy.
func TestHostCollectorMarksDeadAgentsLost(t *testing.T) {
	e := newAgentsEnv(t)
	Patch(t, &remoteAgentsRemote, func(context.Context, string, []string, CmdOpts) (int, error) { return 0, nil })
	for _, name := range []string{"alive", "in.window", "dead", "finished"} {
		if r := e.run("remote-agent", agentsRunOpts{}, "posix", name, e.prompt); r.code != 0 {
			t.Fatal(r.stderr)
		}
		recordAgent(name, "working", "started", "posix")
	}
	recordAgent("finished", "done", "exited 0", "")
	recordAgent("self-reported", "working", "", "posix")
	clock := app.Clock.Now()
	Patch(t, &collectHostsTime, func() float64 { return float64(clock.Add(time.Minute).Unix()) })
	tmux := "PRCOORD-TMUX\nagent-alive bash\nshared agent-in_window\nshared agent-in.window\n"
	Patch(t, &collectHostsRun, func(cmd []string, _ float64) string {
		if strings.Contains(cmd[len(cmd)-1], "tmux list-windows") {
			return tmux
		}
		return ""
	})
	statuses := func() map[string]string {
		t.Helper()
		probe := collectHostsAgents(map[string]*state.Host{"posix": {Reachable: true}})
		if err := updateState(func(s *state.State) error { probe.apply(s); return nil }); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, name := range []string{"alive", "in.window", "dead", "finished", "self-reported"} {
			out[name] = e.agentStatus(name)
		}
		return out
	}
	// A failed probe says nothing.
	reply := tmux
	tmux = ""
	if got := statuses(); got["dead"] != "working" {
		t.Fatal(got)
	}
	tmux = reply
	got := statuses()
	want := map[string]string{"alive": "working", "in.window": "working", "dead": "lost", "finished": "done", "self-reported": "working"}
	for name, status := range want {
		if got[name] != status {
			t.Errorf("%s is %q, want %q", name, got[name], status)
		}
	}
	// An agent launched after the probe began is not in its answer.
	s, _ := loadState()
	stale := &agentProbe{at: 0, names: map[string]map[string]bool{"posix": {}}}
	stale.apply(s)
	for _, g := range s.Agents {
		if g.Name == "alive" && g.Status != "working" {
			t.Error("a probe from before the launch counted")
		}
	}
}

func TestHostCollectorAsksTheWindowsLauncher(t *testing.T) {
	e := newAgentsEnv(t)
	launched := 1.0
	if err := updateState(func(s *state.State) error {
		for _, name := range []string{"alive", "gone", "unsure"} {
			s.Agents = append(s.Agents, state.Agent{Name: name, Status: "working", Machine: "win", LaunchHost: "win", LaunchedAt: &launched})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: agentsOk(agentsList(t, "",
		agentsRunning("alive"), agentsRunning("gone", "live_created", 0),
		map[string]any{"name": "unsure", "untrusted": "is owned by another account"},
	))})
	Patch(t, &remoteAgentsWindowsTransport, transport.call)
	probe := collectHostsAgents(map[string]*state.Host{"win": {Reachable: true}})
	if err := updateState(func(s *state.State) error { probe.apply(s); return nil }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"alive": "working", "gone": "lost", "unsure": "working"} {
		if got := e.agentStatus(name); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
}

// An agent that stopped reporting hours ago does not keep its host busy,
// unless its launcher still sees it.
func TestStaleAgentsDoNotKeepTheirHostBusy(t *testing.T) {
	c := NewFixture(t)
	project := readIdleProject(c, nil)
	now := c.Clock.Now()
	at := func(d time.Duration) string { return Strftime("%Y-%m-%d %H:%M", now.Add(-d)) }
	seen := float64(now.Add(-time.Minute).Unix())
	for _, tc := range []struct {
		name  string
		agent state.Agent
		busy  bool
	}{
		{"recent", state.Agent{Status: "working", At: at(5 * time.Hour)}, true},
		{"old", state.Agent{Status: "working", At: at(7 * time.Hour)}, false},
		{"old waiting", state.Agent{Status: "waiting", At: at(72 * time.Hour)}, false},
		{"old but seen", state.Agent{Status: "working", At: at(72 * time.Hour), SeenAt: &seen}, true},
		{"undated", state.Agent{Status: "working"}, true},
		{"lost", state.Agent{Status: "lost", At: at(0)}, false},
	} {
		tc.agent.Name, tc.agent.Machine = "a", "worker"
		s := &state.State{Agents: []state.Agent{tc.agent}}
		if got := hostActivityBusyHosts(s, project.Cfg)["worker"]; got != tc.busy {
			t.Errorf("%s: busy %v", tc.name, got)
		}
	}
	project.Cfg.Events.AgentStaleHours = 0
	s := &state.State{Agents: []state.Agent{{Name: "a", Machine: "worker", Status: "working", At: at(72 * time.Hour)}}}
	if !hostActivityBusyHosts(s, project.Cfg)["worker"] {
		t.Error("agent_stale_hours = 0 expired a report")
	}
}

// An agent may report its machine by any of the host's names.
func TestLaunchedAgentsMatchHostNames(t *testing.T) {
	newAgentsEnv(t)
	spec, _ := P.Host("posix")
	spec.Display, spec.Aliases = "Big Box", []string{"bb"}
	at := 1.0
	for machine, want := range map[string]bool{"posix": true, "big box": true, "BB": true, "other": false, "": false} {
		g := &state.Agent{Name: "a", Status: "working", Machine: machine, LaunchHost: "posix", LaunchedAt: &at}
		if agentLaunched(g) != want {
			t.Errorf("machine %q: launched %v", machine, !want)
		}
	}
}
