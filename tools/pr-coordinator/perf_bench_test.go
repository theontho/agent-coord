package prcoord

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func setupBenchDashboardDir(b *testing.B, journalEvents int) {
	b.Helper()
	root := b.TempDir()
	data := filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(data, "locks"), 0o700); err != nil {
		b.Fatal(err)
	}
	cfg := DefaultConfig(filepath.Join(root, "checkout"), root) + "\n[dashboard]\nshow_agent_questions = true\n"
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: writeBenchFile(b, filepath.Join(root, "gadgets.toml"), cfg), DataDir: data, ReadConfig: true})
	if err != nil {
		b.Fatal(err)
	}
	oldP := P
	P = p
	b.Cleanup(func() { P = oldP })

	s := &state.State{
		Updated:  "2026-01-02 10:00",
		Headline: "Landing fast",
	}
	for i := range 30 {
		s.PRs = append(s.PRs, state.PR{Number: 100 + i, Title: fmt.Sprintf("PR %d", 100+i), Stage: "ready", Machine: "m1"})
		s.Certs = append(s.Certs, state.Cert{PR: 100 + i, Target: "linux", Status: "pass", SHA: fmt.Sprintf("%09x", i+1), Host: "m1"})
		s.Log = append(s.Log, state.LogEntry{At: "2026-01-02 09:00", Text: fmt.Sprintf("log entry %d", i)})
	}
	if err := state.Save(statePath(), s); err != nil {
		b.Fatal(err)
	}
	qs := make([]state.Question, 10)
	for i := range qs {
		qs[i] = state.Question{ID: state.NumberID(i + 1), PR: fmt.Sprintf("#%d", 100+i), Question: "Approve?"}
	}
	if err := state.SaveQuestions(questionsPath(false), qs); err != nil {
		b.Fatal(err)
	}
	if err := state.SaveQuestions(questionsPath(true), qs[:5]); err != nil {
		b.Fatal(err)
	}

	// Populate heavy unrelated files that /state.json should not parse.
	var triage strings.Builder
	for i := range 100 {
		fmt.Fprintf(&triage, `{"n":%d,"title":"PR %d","merge":"CLEAN","unresolved":0,"labels":["priority"]}`+"\n", 100+i, 100+i)
	}
	writeBenchFile(b, filepath.Join(data, "triage.jsonl"), triage.String())

	rounds := make([]lcReviewRound, 100)
	for i := range rounds {
		rounds[i] = lcReviewRound{PR: 100 + i, Rounds: i % 5}
	}
	if err := state.WriteJSON(filepath.Join(data, "lifecycle.json"), dashboardLifecycle{
		ReviewRounds:  rounds,
		WeeklyReviews: &lcWeekly{PRs: 10, P90: ptr(3), FourOrMore: 1},
	}); err != nil {
		b.Fatal(err)
	}
	train := make([]state.TrainEntry, 50)
	for i := range train {
		train[i] = state.TrainEntry{PR: 100 + i, Stage: "waiting-capacity", Worktree: fmt.Sprintf("/tmp/wt-%d", i)}
	}
	if err := state.SaveTrain(filepath.Join(data, "train.json"), train); err != nil {
		b.Fatal(err)
	}
	j := &Journal{
		Events:    make([]Event, journalEvents),
		Consumers: map[string]Consumer{"supervisor": {Cursor: journalEvents, LastConsumed: "2026-01-02T10:00:00+00:00"}},
		Supervisor: &Supervisor{
			LastHeartbeat: "2026-01-02T10:00:00+00:00",
		},
	}
	for i := range journalEvents {
		j.Events[i] = Event{
			ID:      fmt.Sprintf("main:%09x:check-%d", i, i%20),
			At:      "2026-01-02T09:00:00+00:00",
			Message: fmt.Sprintf("MAIN RED: check-%d failed on main", i%20),
		}
	}
	if err := state.WriteJSON(eventsJournalPath(), j); err != nil {
		b.Fatal(err)
	}
}

func writeBenchFile(b *testing.B, path, content string) string {
	b.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		b.Fatal(err)
	}
	return path
}

func BenchmarkDashboardStateJSON(b *testing.B) {
	setupBenchDashboardDir(b, 2000)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := dashboardStateJSON(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDashboardMainPage(b *testing.B) {
	setupBenchDashboardDir(b, 500)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := dashboardMainPage(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEventsJournalPollAndSeen(b *testing.B) {
	for _, n := range []int{500, 5000} {
		b.Run(fmt.Sprintf("events=%d", n), func(b *testing.B) {
			setupBenchDashboardDir(b, n)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				j, _, err := readJournal()
				if err != nil {
					b.Fatal(err)
				}
				_ = j.Seen()
			}
		})
	}
}

func BenchmarkEventsDeliverNoOp(b *testing.B) {
	setupBenchDashboardDir(b, 2000)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		delivered, err := eventsDeliver("supervisor", false)
		if err != nil || delivered {
			b.Fatalf("delivered=%v err=%v", delivered, err)
		}
	}
}

func BenchmarkEventsJournalCompacted(b *testing.B) {
	setupBenchDashboardDir(b, 5000)
	// Compact once (as production event-collect / eventsDeliver does).
	if err := updateJournal(func(j *Journal, _ bool) (bool, error) {
		return j.compact(), nil
	}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		j, _, err := readJournal()
		if err != nil {
			b.Fatal(err)
		}
		_ = j.Seen()
	}
}
