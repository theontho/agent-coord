package prcoord

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// agePRs makes the closed PRs' rows d older.
func agePRs(t *testing.T, d time.Duration) {
	t.Helper()
	if err := updateState(func(s *state.State) error {
		for i := range s.PRs {
			if at, _, ok := ParseISO(s.PRs[i].ClosedAt); ok {
				s.PRs[i].ClosedAt = IsoFormat(at.Add(-d))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPruneDropsOldRecordsOfClosedWork(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	day := 24 * time.Hour
	old := c.Clock.Now().Add(-40 * day)
	key := strings.Repeat("ab", 32)
	fresh := strings.Repeat("cd", 32)
	file := func(name string, at time.Time) {
		path := c.DataPath(filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		text := "{}"
		if name == "retries/"+fresh+".json" {
			text = mustJSON(t, RetryRecord{"x": {c.DataPath("logs", "retry-rt-kept.log")}})
		}
		c.WriteFile(path, text)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	// PR 7 is open, PR 8 closed.
	gone := []string{
		"logs/cert-8-linux-abc.log", "logs/cert-pr-8-abc-auto.log", "logs/retry-train-land-1.log", "logs/stack-merge-8-abc.json",
		"retries/" + key + ".json", "cert-plans/8-a-b.json", "bot-admissions/8.json",
		"locks/rerun-123", "locks/jumped-8-abc", "locks/lane-sim-8.txt",
	}
	kept := []string{
		"logs/cert-7-linux-abc.log", "logs/retry-rt-kept.log", "logs/stack-merge-7-abc.json", "cert-plans/7-a-b.json",
		"bot-admissions/7.json", "locks/hold", "locks/train.lock", "locks/stack.lock", "locks/lane.top", "locks/land-pr-7.lock",
		"locks/land-pr-8.lock", "locks/cert-pr-8-abc.lock", "locks/retry-" + key + ".lock",
		"logs/notes.log", "archive/wt/notes.md", "events_known.json",
	}
	for _, name := range slices.Concat(gone, kept) {
		file(name, old)
	}
	recent := []string{"logs/cert-8-mac-abc.log", "retries/" + fresh + ".json", "cert-plans/8-c-d.json", "locks/jumped-8-def"}
	for _, name := range recent {
		file(name, c.Clock.Now().Add(-29*day))
	}
	if err := updateState(func(s *state.State) error {
		s.PRs = []state.PR{{Number: 7, Stage: "open"}, {Number: 8, Stage: "merged"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveTrain(trainPath(), []state.TrainEntry{{PR: 8, Stage: "merged"}, {PR: 7, Stage: "queued"}}); err != nil {
		t.Fatal(err)
	}
	if err := updateJournal(func(j *Journal, _ bool) (bool, error) {
		at := func(d time.Duration) string { return IsoFormat(c.Clock.Now().Add(-d).UTC()) }
		j.Consumers = map[string]Consumer{"supervisor": {LastConsumed: at(90 * day)}, "idle": {LastConsumed: at(40 * day)}, "busy": {LastConsumed: at(day)}}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	var deleted string
	c.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("for-each-ref"):
			inv.Printf("refs/coord/graph/7\nrefs/coord/graph/8\nrefs/coord/lane/8\nrefs/coord/train/9\n")
		case inv.Has("update-ref"):
			raw, _ := io.ReadAll(inv.Stdin)
			deleted = string(raw)
		default:
			t.Errorf("unexpected git %v", inv.Args)
			return 1
		}
		return 0
	})

	c.Command("prune")
	for _, name := range gone {
		if Exists(c.DataPath(filepath.FromSlash(name))) {
			t.Errorf("%s was kept", name)
		}
	}
	for _, name := range slices.Concat(kept, recent) {
		if !Exists(c.DataPath(filepath.FromSlash(name))) {
			t.Errorf("%s was deleted", name)
		}
	}
	if deleted != "delete refs/coord/graph/8\ndelete refs/coord/lane/8\ndelete refs/coord/train/9\n" {
		t.Errorf("deleted refs %q", deleted)
	}
	j, _, err := readJournal()
	if err != nil || len(j.Consumers) != 2 || j.Consumers["idle"].LastConsumed != "" {
		t.Errorf("consumers %v: %v", j.Consumers, err)
	}
	numbers := func() (prs, train []int) {
		s, err := loadState()
		if err != nil {
			t.Fatal(err)
		}
		for _, pr := range s.PRs {
			prs = append(prs, pr.Number)
		}
		rows, _ := trainRead()
		for _, r := range rows {
			train = append(train, r.PR)
		}
		return
	}
	// A closed PR's row goes two weeks after it was first seen closed.
	if prs, train := numbers(); len(prs) != 2 || len(train) != 2 {
		t.Fatal(prs, train)
	}
	agePRs(t, 13*day)
	c.Command("prune")
	if prs, _ := numbers(); len(prs) != 2 {
		t.Fatal(prs)
	}
	agePRs(t, 2*day)
	c.Command("prune")
	if prs, train := numbers(); !slices.Equal(prs, []int{7}) || !slices.Equal(train, []int{7}) {
		t.Fatal(prs, train)
	}
}

func TestPruneForgetsTheClosingOfAReopenedPR(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	c.Handle("git", Reply("", 0))
	stage := func(text string) {
		t.Helper()
		c.Command("pr", "7", text)
		c.Command("prune")
	}
	stage("closed")
	agePRs(t, 13*24*time.Hour)
	stage("open")
	stage("closed")
	agePRs(t, 2*24*time.Hour)
	c.Command("prune")
	if s, _ := loadState(); len(s.PRs) != 1 {
		t.Fatal(s.PRs)
	}
}

func TestPruneKeepsEverythingWhenRetentionIsOff(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("\n[retention]\nclosed_pr_days = 0\nfile_days = 0\n")
	landingInProcess(c)
	c.Handle("git", Reply("", 0))
	log := c.DataPath("logs", "cert-8-linux-abc.log")
	os.MkdirAll(filepath.Dir(log), 0o755)
	c.WriteFile(log, "")
	old := c.Clock.Now().Add(-400 * 24 * time.Hour)
	os.Chtimes(log, old, old)
	if err := updateState(func(s *state.State) error {
		s.PRs = []state.PR{{Number: 8, Stage: "merged", ClosedAt: "2020-01-01T00:00:00Z"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c.Command("prune")
	if s, _ := loadState(); len(s.PRs) != 1 || !Exists(log) {
		t.Fatalf("%v, log kept %v", s.PRs, Exists(log))
	}
}

// collect prunes once a day.
func TestCollectPrunesDaily(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	c.Handle("git", Reply("", 0))
	runs := 0
	c.Handle("pr-coord", func(inv *Invocation) int {
		if inv.Args[len(inv.Args)-1] == "prune" {
			runs++
			return c.Invoke("prune").Code
		}
		return 0
	})
	for range 50 { // two days of hourly cycles
		if err := loopsCollectCycle(t.Context(), 1, true); err != nil {
			t.Fatal(err)
		}
		c.Clock.Sleep(time.Hour)
	}
	if runs != 3 {
		t.Fatalf("pruned %d times", runs)
	}
}

// A PR that any source has as open keeps its records.
func TestPruneKeepsWorkThatOneSourceHasAsClosed(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	c.WriteFile(c.DataPath("triage.jsonl"), `{"n":7}`+"\n")
	if err := updateState(func(s *state.State) error {
		s.PRs = []state.PR{{Number: 7, Stage: "closed"}, {Number: 8, Stage: "closed"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveTrain(trainPath(), []state.TrainEntry{{PR: 8, Stage: "queued"}, {PR: 9, Stage: "merged"}}); err != nil {
		t.Fatal(err)
	}
	open, err := pruneOpen()
	if err != nil || !open[7] || !open[8] || open[9] {
		t.Fatalf("open %v: %v", open, err)
	}
}

// A retry limit that is still in force outlives the file retention.
func TestPruneKeepsRetryLimitsInForce(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	P.Cfg.Retries.ExpireDays = 90
	path := c.DataPath("retries", strings.Repeat("ab", 32)+".json")
	c.WriteFile(path, "{}")
	for _, days := range []int{40, 100} {
		at := c.Clock.Now().Add(-time.Duration(days) * 24 * time.Hour)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		if _, err := pruneOldFiles(nil, 30*24*time.Hour); err != nil || Exists(path) != (days == 40) {
			t.Fatalf("at %d days: kept %v, %v", days, Exists(path), err)
		}
	}
}
