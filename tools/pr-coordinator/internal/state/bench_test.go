package state

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

func benchSampleState() *State {
	obs := 1765500000.0
	since := 1765499000.0
	s := &State{
		Updated:         "2026-01-02 10:00",
		Headline:        "42 PRs merged since 2026-01-01T00:00:00Z · merge queue: #10 #11 · landing train: 5 PRs",
		HostsAt:         "2026-01-02 09:59:55",
		HostsObservedAt: &obs,
		ControllerLocks: []string{"train", "cert"},
		Hosts:           map[string]*Host{},
		HostIdle:        map[string]*IdleEpisode{},
		Runners: &RunnerUsage{
			Running:       map[string]float64{"Linux": 6, "macOS": 2, "Windows": 1},
			Waiting:       map[string]float64{"Linux": 3, "Windows": 1},
			ByKind:        map[string]float64{"agent PR": 5, "merge queue": 3, "priority PR": 1},
			OldestWaitMin: map[string]float64{"agent PR": 4},
			At:            "09:59:50",
		},
	}
	for i := range 40 {
		s.PRs = append(s.PRs, PR{
			Number:  100 + i,
			Title:   fmt.Sprintf("Fix issue #%d in subsystem %d", 100+i, i%7),
			Stage:   []string{"ready", "review", "queued", "conflict", "todo"}[i%5],
			Machine: fmt.Sprintf("host-%d", i%6),
			Note:    fmt.Sprintf("status note %d", i),
		})
	}
	for i := range 6 {
		name := fmt.Sprintf("host-%d", i)
		s.Machines = append(s.Machines, Machine{
			Name:   name,
			OS:     "Linux",
			Status: "busy",
			Task:   fmt.Sprintf("certifying #%d linux", 100+i),
		})
		leases := make([]Lease, 4)
		for j := range 4 {
			leases[j] = Lease{
				ID:      fmt.Sprintf("L%d", i*10+j),
				State:   "held",
				Cores:   4,
				Mem:     "8.0G",
				Minutes: Minutes{N: 5 + j},
				Label:   fmt.Sprintf("agent-%d: pytest", j),
				Unit:    fmt.Sprintf("unit-%d-%d", i, j),
			}
		}
		s.Hosts[name] = &Host{
			Reachable: true,
			Leases:    leases,
			Locks:     []string{"gpu"},
			Summary:   "cores busy now (measured): 8.5",
		}
		s.HostIdle[name] = &IdleEpisode{Since: &since, ID: fmt.Sprintf("idle-%d", i)}
	}
	for i := range 50 {
		s.Certs = append(s.Certs, Cert{
			PR:     100 + i%40,
			Target: []string{"linux", "mac", "win"}[i%3],
			Status: []string{"pass", "running", "queued", "fail"}[i%4],
			SHA:    fmt.Sprintf("%09x", 0xabc000000+i),
			Host:   fmt.Sprintf("host-%d", i%6),
			At:     "2026-01-02 09:55",
			PID:    NumberID(10000 + i),
		})
	}
	for i := range 20 {
		s.Agents = append(s.Agents, Agent{
			Name:    fmt.Sprintf("worker-%d", i),
			Status:  "working",
			Started: "2026-01-02 08:00",
			At:      "2026-01-02 09:58",
			PR:      fmt.Sprintf("#%d", 100+i),
			Task:    "implementing optimization",
			Machine: fmt.Sprintf("host-%d", i%6),
		})
	}
	for i := range 20 {
		s.Runs = append(s.Runs, Run{
			ID:      fmt.Sprintf("run-%d", i),
			Status:  "running",
			Started: "2026-01-02 09:30",
			At:      "2026-01-02 09:58",
			Host:    fmt.Sprintf("host-%d", i%6),
			Cmd:     "go test -race ./...",
			Label:   fmt.Sprintf("PR #%d tests", 100+i),
		})
	}
	for i := range 100 {
		s.Log = append(s.Log, LogEntry{
			At:   fmt.Sprintf("2026-01-02 09:%02d", i%60),
			Text: fmt.Sprintf("supervisor: updated PR #%d status", 100+i%40),
		})
	}
	for i := range 60 {
		s.RunnerHistory = append(s.RunnerHistory, RunnerSample{
			At:      fmt.Sprintf("09:%02d:00", i),
			Running: float64(i % 10),
			Waiting: float64(i % 4),
		})
	}
	return s
}

func BenchmarkStateMarshal(b *testing.B) {
	s := benchSampleState()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := Marshal(s); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStateUnmarshal(b *testing.B) {
	raw, err := Marshal(benchSampleState())
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var s State
		if err := json.Unmarshal(raw, &s); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStateLoad(b *testing.B) {
	path := filepath.Join(b.TempDir(), "state.json")
	if err := Save(path, benchSampleState()); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := Load(path); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStateSave(b *testing.B) {
	path := filepath.Join(b.TempDir(), "state.json")
	s := benchSampleState()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := Save(path, s); err != nil {
			b.Fatal(err)
		}
	}
}
