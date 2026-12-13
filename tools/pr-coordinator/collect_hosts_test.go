package main

// Host collection tests from test_coordinator.py (ProjectCLI).

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestHostSnapshotReportsIoLeaseAsWork(t *testing.T) {
	Patch(t, &collectHostsRun, func(cmd []string, timeout float64) string {
		return "  L17 held    1-core cap, 0 used   0.5G     5 min  dev: download (pid 17)\n"
	})
	snapshot := collectHostsLeases(nil)
	if !snapshot.Reachable {
		t.Fatalf("%+v", snapshot)
	}
	var rows [][2]string
	for _, row := range snapshot.Leases {
		rows = append(rows, [2]string{row.State, row.Label})
	}
	if len(rows) != 1 || rows[0] != [2]string{"held", "dev: download"} {
		t.Fatal(rows)
	}
}

func readIdleKeys(items []eventItem) []string {
	var out []string
	for _, item := range items {
		out = append(out, strings.Split(item.Key, ":")[1])
	}
	return out
}

func TestIssue36ControllerLockKeepsMacbookWithoutAgentCoordBusy(t *testing.T) {
	c := NewFixture(t)
	project := readIdleProject(c, readIntPtr(1))
	project.Prepare()
	macbook, worker := config.DefaultHost("macbook"), config.DefaultHost("worker")
	macbook.SSH, macbook.Aliases, macbook.ProcessProbe = "macbook", []string{"mahyar-pro-14"}, "ps"
	worker.SSH, worker.ProcessProbe = "worker", "ps"
	project.Cfg.Hosts = []*config.Host{macbook, worker}
	snapshot := c.ReadJSON(filepath.Join(toolDir(), "fixtures/controller-reserved-host.json")).(*Map)
	Patch(t, &P, project)
	Patch(t, &collectHostsRun, func(argv []string, timeout float64) string {
		if argv[0] == "agent-coord" {
			return JSONCompact(snapshot)
		}
		if argv[len(argv)-1] != "ps" { // Neither worker has local agent-coord.
			t.Fatalf("unexpected probe %v", argv)
		}
		return "0.1 0.1 0.1\n"
	})
	var now float64
	Patch(t, &collectHostsTime, func() float64 { return now })
	path := filepath.Join(project.Data, "state.json")
	for _, at := range []float64{0, 60, 120} {
		now = at
		collectHostsMain(nil)
	}
	state := c.ReadJSON(path).(*Map)
	statuses := NewMap()
	for _, row := range state.List("machines") {
		statuses.Set(row.(*Map).Str("name"), row.(*Map).Get("status"))
	}
	AssertEqualJSON(t, statuses, Must(`{"macbook": "busy", "worker": "idle"}`))
	if got := readIdleKeys(eventsIdleHosts(state, project, 120)); len(got) != 1 || got[0] != "worker" {
		t.Fatal(got)
	}
	snapshot.Set("locks", NewMap())
	for _, at := range []float64{180, 240} {
		now = at
		collectHostsMain(nil)
	}
	state = c.ReadJSON(path).(*Map)
	if !JSONEqual(Idx(state, "host_idle", "macbook", "since"), 180) {
		t.Fatal(JSONCompact(state.Get("host_idle")))
	}
	found := false
	for _, k := range readIdleKeys(eventsIdleHosts(state, project, 240)) {
		if k == "macbook" {
			found = true
		}
	}
	if !found {
		t.Fatal("macbook did not become idle")
	}
}

func TestRegisteredDetachedDriverPreventsIdleEvenWithoutCpuUse(t *testing.T) {
	c := NewFixture(t)
	project := readIdleProject(c, readIntPtr(1))
	driver := func() *Map {
		return NewMap("id", "L8", "agent", "driver", "label", "unattended", "run_unit", "driver.service", "cores", 1, "mem", 512*1024*1024)
	}
	for _, tc := range []struct {
		field   string
		details *Map
	}{{"leases", NewMap("missing_since", 123)}, {"queue", NewMap()}} {
		t.Run(tc.field, func(t *testing.T) {
			status := NewMap("leases", []any{}, "queue", []any{})
			status.Set(tc.field, []any{driver().Update(tc.details)})
			status.Set("busy_cores", 0)
			Patch(t, &collectHostsRun, func(cmd []string, timeout float64) string { return JSONCompact(status) })
			observation := collectHostsLeases([]string{"ssh", "worker-alias"})
			s := &state.State{Hosts: map[string]*state.Host{"worker": observation}}
			for _, now := range []float64{0, 60, 120} {
				hostActivityUpdateIdle(s, project, &now)
				if got := eventsIdleHosts(stateMap(t, s), project, now); len(got) != 0 {
					t.Fatal(got)
				}
			}
			s.Hosts["worker"] = &state.Host{Reachable: true}
			for _, now := range []float64{180, 240} {
				hostActivityUpdateIdle(s, project, &now)
			}
			if got := eventsIdleHosts(stateMap(t, s), project, 240); len(got) == 0 {
				t.Fatal("worker did not become idle")
			}
		})
	}
}
