package prcoord

// How the loops spend GitHub calls: batches, no calls under the state lock,
// no silent truncation, and a pause when GitHub limits the rate.

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestTriageBatchesItsQueries(t *testing.T) {
	c := NewFixture(t)
	var numbers []string
	for n := 1; n <= 23; n++ {
		numbers = append(numbers, fmt.Sprintf(`{"number": %d, "author": {"login": "owner"}, "labels": []}`, n))
	}
	alias := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)
	var queries atomic.Int64
	c.Handle("gh", func(inv *Invocation) int {
		line := strings.Join(inv.Args[1:], " ")
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf("[%s]", strings.Join(numbers, ","))
		case strings.Contains(line, "stacks?pull_request="):
			inv.Printf("HTTP/2 200 OK\n\n[]\n")
		case inv.Prefix("api", "graphql"):
			queries.Add(1)
			var prs []string
			for _, m := range alias.FindAllStringSubmatch(line, -1) {
				prs = append(prs, fmt.Sprintf(`"p%s": {"title": "PR %s", "headRefOid": "abc"}`, m[1], m[2]))
			}
			inv.Printf(`{"data": {"repository": {%s}}}`, strings.Join(prs, ","))
		default:
			t.Errorf("unexpected gh %s", line)
			return 1
		}
		return 0
	})
	lines := strings.Split(strings.TrimSpace(c.Command("triage").Stdout), "\n")
	if len(lines) != 23 || queries.Load() > 3 {
		t.Fatalf("%d rows from %d queries", len(lines), queries.Load())
	}
	for i, line := range lines {
		if row := decodeJSON[TriageRow](t, line); row.N != i+1 || row.Title != fmt.Sprintf("PR %d", i+1) {
			t.Fatal(line)
		}
	}
}

// sync asks GitHub first: while it waits, other writers of state.json go on,
// and what they wrote wins over what sync read before.
func TestSyncDoesNotHoldTheStateLockDuringGitHubCalls(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	if err := updateState(func(s *state.State) error {
		s.PRs = []state.PR{{Number: 7, Stage: "todo"}, {Number: 8, Stage: "todo"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	held := 0
	var one sync.Mutex // the lookups run in parallel
	c.Handle("gh", func(inv *Invocation) int {
		one.Lock()
		defer one.Unlock()
		release, err := lockFile(c.DataPath("state.lock"), false)
		if err != nil {
			held++
		} else {
			release()
			if inv.Prefix("pr", "view") {
				if err := updateState(func(s *state.State) error {
					s.PRs[1].Stage = "merged" // the train landed #8 meanwhile
					return nil
				}); err != nil {
					t.Error(err)
				}
			}
		}
		if inv.Prefix("pr", "list") {
			inv.Printf(`[{"number": 9, "title": "New", "author": {"login": "owner"}, "labels": []}]`)
		} else {
			inv.Printf("CLOSED\n")
		}
		return 0
	})
	c.Command("sync")
	if held != 0 {
		t.Fatalf("the state lock was held during %d calls", held)
	}
	s, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	stages := map[int]string{}
	for _, pr := range s.PRs {
		stages[pr.Number] = pr.Stage
	}
	if len(stages) != 3 || stages[7] != "closed" || stages[8] != "merged" || stages[9] != "todo" {
		t.Fatal(stages)
	}
}

// Every list of open PRs asks for more than a page, and says so when even
// that was not all.
func TestOpenPRListsAreNotSilentlyTruncated(t *testing.T) {
	for _, command := range []string{"triage", "sync", "cancel-stale", "yield-runners"} {
		c := NewFixture(t)
		limit := 0
		c.Handle("ps", Reply("", 0))
		c.Handle("gh", func(inv *Invocation) int {
			if inv.Prefix("pr", "list") {
				limit, _ = strconv.Atoi(inv.After("--limit"))
				rows := make([]string, limit)
				for i := range rows {
					rows[i] = fmt.Sprintf(`{"number": %d, "author": {"login": "stranger"}, "labels": []}`, i+1)
				}
				inv.Printf("[%s]", strings.Join(rows, ","))
				return 0
			}
			inv.Printf(`{"login": "owner"}`)
			return 0
		})
		r := c.Command(command)
		if limit < 500 || !strings.Contains(r.Stderr, "more open PRs") {
			t.Errorf("%s: limit %d, stderr %q", command, limit, r.Stderr)
		}
	}
}

func TestLoopsPauseWhenGitHubLimitsTheRate(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	limited, calls := true, 0
	c.Handle("gh", func(inv *Invocation) int {
		calls++
		if limited {
			inv.Errorf("gh: You have exceeded a secondary rate limit (HTTP 403)\n")
			return 1
		}
		inv.Printf("[]")
		return 0
	})
	var rows []any
	ask := func() { _ = ghJSON(context.Background(), &rows, "pr", "list") }
	if githubPause() != 0 {
		t.Fatal("paused without a reason")
	}
	ask()
	first := githubPause()
	if first < time.Minute || first > 10*time.Minute {
		t.Fatalf("paused %s", first)
	}
	ask() // another process meets the same limit
	if githubPause() > first {
		t.Fatal("one limit was counted twice")
	}
	c.Clock.Sleep(first + time.Second)
	if githubPause() != 0 {
		t.Fatal("the pause does not end")
	}
	ask()
	second := githubPause()
	if second <= first {
		t.Fatalf("second pause %s after %s", second, first)
	}
	// A collect cycle still probes the hosts, but leaves GitHub alone.
	var ran []string
	c.Handle("pr-coord", func(inv *Invocation) int { ran = append(ran, inv.Args[len(inv.Args)-1]); return 0 })
	calls = 0
	if err := loopsCollectCycle(context.Background(), 0, true); err != nil || calls != 0 || strings.Join(ran, " ") != "hosts prune" {
		t.Fatalf("ran %v, %d gh calls: %v", ran, calls, err)
	}
	limited = false
	c.Clock.Sleep(2 * time.Hour)
	ask()
	limited = true
	ask()
	if third := githubPause(); third > first {
		t.Fatalf("paused %s long after the last limit", third)
	}
}
