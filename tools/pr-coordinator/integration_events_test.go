//go:build integration

package prcoord

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The foreground `run` stack (dashboard, collectors) as separate processes,
// with a concurrent `events --wait` waiter.

// readStartService starts `run --port 0` in the background and waits until
// the collector holds its lock so waiters never race it.
func readStartService(c *Fixture) *BackgroundProc {
	service := c.Background("run", "--port", "0")
	c.WaitUntil(func() bool { return readLockHeld(c, "event-collect.lock") })
	return service
}

// readTake runs events --wait --json and decodes the delivered batch.
func readTake(c *Fixture, args ...string) []Event {
	c.T.Helper()
	r := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, append([]string{"events", "--wait", "--json"}, args...)...)
	return decodeJSON[[]Event](c.T, r.Stdout)
}

// readLockHeld reports whether another process holds DATA/locks/NAME.
func readLockHeld(c *Fixture, name string) bool {
	path := c.DataPath("locks", name)
	if !Exists(path) {
		return false
	}
	return lockHeld(c.T, path)
}

func TestRunRecordsEventsWithoutWaitersAndCursorsSurviveRestarts(t *testing.T) {
	c := NewIntegrationFixture(t)
	c.Handle("gh", Reply("", 0))
	os.MkdirAll(c.Checkout, 0o755)
	c.SetEnv("GIT_CEILING_DIRECTORIES", c.Root)
	c.AppendConfig("\n[events]\ninterval = 1\n")
	service := readStartService(c)

	c.Command("ask", "--machine", "worker", "first <alert>")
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
	if len(first) != 1 || !strings.Contains(first[0].Message, "first <alert>") {
		t.Fatal(first)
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

	c.Command("ask", "--machine", "worker", "second alert")
	readStartService(c)
	second := readTake(c)
	if len(second) != 1 || !strings.Contains(second[0].Message, "second alert") {
		t.Fatal(second)
	}
	if first[0].ID == second[0].ID {
		t.Fatal("ids repeat")
	}
	if audit, want := readTake(c, "--consumer", "audit"), append(slices.Clone(first), second...); !slices.Equal(audit, want) {
		t.Fatalf("audit consumer got %v, want %v", audit, want)
	}
}
