package prcoord

// Failures of GitHub and of the network are not failures of the work: they
// are retried and never counted against the retry limit.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestTrainOutlastsAGitHubOutageWithoutStrikes(t *testing.T) {
	for name, outage := range map[string]func() (string, string, int){
		"rate limit":        func() (string, string, int) { return "", "gh: API rate limit exceeded (HTTP 403)\n", 1 },
		"bad gateway":       func() (string, string, int) { return "<html>502</html>", "HTTP 502\n", 1 },
		"no checks yet":     func() (string, string, int) { return "", "no checks reported on the 'feature' branch\n", 1 },
		"truncated success": func() (string, string, int) { return `[{"name":`, "", 0 },
	} {
		t.Run(name, func(t *testing.T) {
			w := newTrainWorld(t)
			w.checks = outage
			w.onSleep[2] = func() { w.checks = func() (string, string, int) { return passingChecks, "", 0 } }
			w.onSleep[3] = w.merged
			got := w.land()
			if got.Stage != "merged" || len(w.merges) != 1 || w.strikes() != 0 {
				t.Fatalf("entry %q %q, merges %v, strikes %d", got.Stage, got.Note, w.merges, w.strikes())
			}
		})
	}
}

// A long outage asks for help, and `train retry` then works: nothing
// refuses the head.
func TestTrainAsksAfterALongOutageAndCanBeRetried(t *testing.T) {
	w := newTrainWorld(t)
	passing := w.checks
	w.checks = func() (string, string, int) { return "", "HTTP 503\n", 1 }
	started := w.c.Clock.Now()
	got := w.landPause(20 * time.Minute)
	if got.Stage != "blocked" || !strings.Contains(got.Note, "HTTP 503") || !strings.Contains(got.Note, "train retry") || w.strikes() != 0 {
		t.Fatalf("entry %q %q, strikes %d", got.Stage, got.Note, w.strikes())
	}
	if waited := w.c.Clock.Now().Sub(started); waited < time.Hour || waited > 2*time.Hour {
		t.Fatalf("waited %s", waited)
	}
	w.checks = passing
	if err := state.SaveTrain(trainPath(), []state.TrainEntry{w.entry()}); err != nil {
		t.Fatal(err)
	}
	w.onSleep[w.sleeps+1] = w.merged
	if got := w.land(); got.Stage != "merged" {
		t.Fatalf("entry %q %q", got.Stage, got.Note)
	}
}

// GitHub computes mergeability lazily: UNKNOWN says nothing about the PR.
func TestUnknownMergeabilityIsNotAStrike(t *testing.T) {
	w := newTrainWorld(t)
	w.pr.Mergeable = "UNKNOWN"
	w.onSleep[3] = func() { w.pr.Mergeable = "MERGEABLE" }
	w.onSleep[4] = w.merged
	if got := w.land(); got.Stage != "merged" || w.strikes() != 0 {
		t.Fatalf("entry %q %q, strikes %d", got.Stage, got.Note, w.strikes())
	}
}

// Rerun checks are a changed input: two failed runs do not refuse the
// head once a third one passes, but the same failed runs still do.
func TestFailedChecksAreRefusedOnlyWhileUnchanged(t *testing.T) {
	w := newTrainWorld(t)
	job := "1"
	w.checks = func() (string, string, int) {
		return `[{"name": "required", "bucket": "fail", "link": "https://x/actions/runs/9/job/` + job + `"}]`, "", 1
	}
	retry := func() state.TrainEntry {
		if err := state.SaveTrain(trainPath(), []state.TrainEntry{w.entry()}); err != nil {
			t.Fatal(err)
		}
		return w.land()
	}
	for range 2 {
		if got := retry(); got.Stage != "blocked" || !strings.Contains(got.Note, "PR checks failed") {
			t.Fatalf("%+v", got)
		}
	}
	if got := retry(); !strings.Contains(got.Note, "third identical attempt refused") {
		t.Fatalf("%+v", got)
	}
	job = "2"
	if got := retry(); !strings.Contains(got.Note, "PR checks failed") {
		t.Fatalf("rerun that failed again: %+v", got)
	}
	w.checks = func() (string, string, int) { return passingChecks, "", 0 }
	w.onSleep[w.sleeps+1] = w.merged
	if got := retry(); got.Stage != "merged" {
		t.Fatalf("passing rerun: %+v", got)
	}
}

func TestRetryResetClearsOnePRAndSaysWho(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	refused := func(pr int) bool { return trainRetry(pr, "head", "enqueue").Check() != nil }
	for _, pr := range []int{7, 8} {
		for range 2 {
			if _, err := trainRetry(pr, "head", "enqueue").Record("merge-exit-1", "boom"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !refused(7) || !refused(8) {
		t.Fatal("not refused")
	}
	out := c.Command("retry-reset", "--by", "alice", "7").Stdout
	if refused(7) || !refused(8) || !strings.Contains(out, "cleared 1 retry record") {
		t.Fatalf("7 refused %v, 8 refused %v: %s", refused(7), refused(8), out)
	}
	log := readJSONFile[state.State](t, c.DataPath("state.json")).Log
	if len(log) != 1 || !strings.Contains(log[0].Text, "#7") || !strings.Contains(log[0].Text, "alice") || !strings.Contains(log[0].Text, "train-enqueue") {
		t.Fatalf("log %+v", log)
	}
	if logs, _ := filepath.Glob(c.DataPath("logs", "retry-*.log")); len(logs) != 4 {
		t.Fatalf("logs %v", logs)
	}
	if out := c.Command("retry-reset", "7").Stdout; !strings.Contains(out, "no retry records") {
		t.Fatal(out)
	}
}

func TestRetryRecordsExpire(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	r := trainRetry(7, "head", "enqueue")
	for range 2 {
		if _, err := r.Record("merge-exit-1", "boom"); err != nil {
			t.Fatal(err)
		}
	}
	age := func(d time.Duration) {
		at := c.Clock.Now().Add(-d)
		if err := os.Chtimes(r.Path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	age(6 * 24 * time.Hour)
	if r.Check() == nil {
		t.Fatal("expired after 6 days")
	}
	age(8 * 24 * time.Hour)
	if err := r.Check(); err != nil {
		t.Fatal(err)
	}
	// The next failure starts a new count.
	if _, err := r.Record("merge-exit-1", "boom"); err != nil {
		t.Fatal(err)
	}
	if err := r.Check(); err != nil {
		t.Fatal(err)
	}
}

func TestRtDroppedConnectionIsNotATestFailure(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	c.Handle("git", Reply(strings.Repeat("a", 40)+"\n", 0))
	c.Handle("gh", Reply("", 0))
	c.Handle("rsync", Reply("", 0))
	failOn := ""
	c.Handle("ssh", func(inv *Invocation) int {
		if failOn != "" && strings.Contains(inv.Args[len(inv.Args)-1], failOn) {
			return 255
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
	for _, failOn = range []string{"prepare-worker", "run-tests"} {
		for range 3 {
			r := c.Invoke("rt", "worker", c.Checkout, "--", "run-tests")
			if r.Code == 0 || !strings.Contains(r.Stderr, "worker: ssh") {
				t.Fatalf("%s: %+v", failOn, r)
			}
		}
	}
	failOn = ""
	c.Command("rt", "worker", c.Checkout, "--", "run-tests")
}

// An admission hook that cannot be reached means an offline host, not a
// busy one worth waiting for.
func TestRoutedCertDoesNotWaitForAHostThatDropsOut(t *testing.T) {
	c := NewFixture(t)
	slots := "generic = [\"worker\"]\n"
	head, base, _, _ := certSetupRoutedCert(c, nil, "cert_host_wait = 2700\ncert_host_poll = 30\n",
		"[hosts.worker]\nssh = \"worker\"\ncheckout = \"~/src/gadgets\"\ncert_admission = [\"admission\"]\n", &slots)
	c.Handle("ssh", func(inv *Invocation) int {
		if strings.Contains(inv.Args[len(inv.Args)-1], "admission") {
			return 255
		}
		return 0
	})
	started := c.Clock.Now()
	result := c.Command("cert-pr", "--head", head, "7")
	if !strings.Contains(result.Stdout, "hosted fallback for generic") {
		t.Fatal(result.Stdout)
	}
	if waited := c.Clock.Now().Sub(started); waited > time.Minute {
		t.Fatalf("waited %s", waited)
	}
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": ["generic"]}`)
}
