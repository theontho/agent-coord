package prcoord

// The train's state machine against a scripted GitHub: every way
// trainLandOnce and trainWaitMergedOrRemoved can end.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const passingChecks = `[{"name": "required", "bucket": "pass"}]`

// trainWorld is GitHub, Git and the passage of time as one train worker
// landing PR #7 sees them.
type trainWorld struct {
	t    *testing.T
	c    *Fixture
	head string
	pr   PullRequest
	// checks answers `gh pr checks` (standard output, standard error, exit
	// status).
	checks func() (string, string, int)
	// membership, if set, answers the stack membership probe.
	membership func() string
	removal    *QueueEvent // the latest removal from the merge queue
	jobs       string      // the merge-group run's jobs
	armOnly    bool        // `pr merge --auto` arms auto-merge without queueing
	// onSleep acts after the worker's nth wait (from 1).
	onSleep map[int]func()
	sleeps  int
	merges  []string // heads submitted
	undone  int      // `pr merge --disable-auto` calls
}

func newTrainWorld(t *testing.T) *trainWorld {
	c := NewFixture(t)
	c.AppendConfig("\n[drafts]\nreview_start_seconds = 60\n")
	landingInProcess(c)
	w := &trainWorld{t: t, c: c, head: strings.Repeat("a", 40),
		jobs: `[{"name": "required", "conclusion": "failure"}]`, onSleep: map[int]func(){}}
	w.pr = landingOpenPR(w.head)
	w.pr.HeadRefName = "feature"
	w.checks = func() (string, string, int) { return passingChecks, "", 0 }
	if err := os.MkdirAll(filepath.Join(c.Root, "wt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if raw, err := state.Marshal([]state.TrainEntry{w.entry()}); err != nil {
		t.Fatal(err)
	} else if err := state.WriteFileAtomicNoSync(trainPath(), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if raw, err := state.Marshal(map[int]readyAdmission{7: {Head: w.pr.HeadRefOid, Branch: w.pr.HeadRefName}}); err != nil {
		t.Fatal(err)
	} else if err := state.WriteFileAtomicNoSync(filepath.Join(P.Data, "ready-admission.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	c.Handle("gh", w.gh)
	c.Handle("git", w.git)
	Patch(t, &trainStatus, func(_ context.Context, n int, stage, note string) error {
		rows, err := trainRead()
		if err != nil {
			return err
		}
		for i := range rows {
			if rows[i].PR == n {
				rows[i].Stage, rows[i].Note, rows[i].At = stage, note, trainNow()
			}
		}
		raw, err := state.Marshal(rows)
		if err != nil {
			return err
		}
		return state.WriteFileAtomicNoSync(trainPath(), append(raw, '\n'), 0o644)
	})
	Patch(t, &trainSleep, func(ctx context.Context, d time.Duration) error {
		c.Clock.Sleep(d)
		w.sleeps++
		if act := w.onSleep[w.sleeps]; act != nil {
			act()
		}
		if w.sleeps > 500 {
			t.Fatal("the worker waits forever")
		}
		return ctx.Err()
	})
	return w
}

func (w *trainWorld) entry() state.TrainEntry {
	return state.TrainEntry{PR: 7, Head: w.head, Worktree: filepath.Join(w.c.Root, "wt"), Stage: "new", Added: "x", Token: "t"}
}

func (w *trainWorld) gh(inv *Invocation) int {
	line := strings.Join(inv.Args[1:], " ")
	switch {
	case strings.Contains(line, "stacks?pull_request="):
		if w.membership != nil {
			inv.Printf("%s", w.membership())
			return 0
		}
		inv.Printf("HTTP/2 200 OK\n\n[]\n")
	case strings.Contains(line, "/pulls/7/files"):
	case strings.Contains(line, "/reviews"):
		inv.Printf("[[]]")
	case inv.Prefix("api", "graphql"):
		pr := w.pr
		if strings.Contains(line, "REMOVED_FROM_MERGE_QUEUE_EVENT") && w.removal != nil {
			pr.TimelineItems.Nodes = []QueueEvent{*w.removal}
		}
		inv.Printf("%s", landingPullResponse(w.t, pr))
	case inv.Prefix("pr", "view"):
		inv.Printf("%s", mustJSON(w.t, prView{State: w.pr.State, HeadRefName: w.pr.HeadRefName, HeadRefOid: w.pr.HeadRefOid, BaseRefOid: "base"}))
	case inv.Prefix("pr", "checks"):
		out, errText, code := w.checks()
		inv.Printf("%s", out)
		inv.Errorf("%s", errText)
		return code
	case inv.Prefix("pr", "merge") && inv.Has("--disable-auto"):
		w.undone++
		w.pr.AutoMergeRequest = nil
	case inv.Prefix("pr", "merge"):
		w.merges = append(w.merges, inv.After("--match-head-commit"))
		if w.armOnly {
			w.pr.AutoMergeRequest = &struct {
				EnabledAt string `json:"enabledAt"`
			}{"2026-01-01T00:00:00Z"}
		} else {
			w.pr.MergeQueueEntry = &QueueEntry{Position: 1}
		}
	case inv.Prefix("run", "list"):
		inv.Printf(`[{"databaseId": 10, "headBranch": "gh-readonly-queue/trunk/pr-7-a"}]`)
	case inv.Prefix("run", "view"):
		inv.Printf(`{"jobs": %s}`, w.jobs)
	default:
		w.t.Errorf("unexpected gh %s", line)
		return 1
	}
	return 0
}

func (w *trainWorld) git(inv *Invocation) int {
	switch {
	case inv.Has("--git-common-dir"):
		inv.Printf("/git\n")
	case inv.Prefix("rev-parse", "refs/coord/train/7"):
		inv.Printf("%s\n", w.pr.HeadRefOid)
	case inv.Has("rev-parse"), inv.Has("merge-base"):
		inv.Printf("base\n") // the head contains the base
	case inv.Has("fetch"):
	default:
		w.t.Errorf("unexpected git %v", inv.Args)
		return 1
	}
	return 0
}

// leaveQueue removes the PR from the merge queue.
func (w *trainWorld) leaveQueue(reason string) {
	w.pr.MergeQueueEntry = nil
	w.removal = &QueueEvent{Reason: reason, CreatedAt: trainUTCStamp()}
}

func (w *trainWorld) merged() { w.pr.State, w.pr.MergeQueueEntry = "MERGED", nil }

// land runs the worker to its end and returns the entry.
func (w *trainWorld) land() state.TrainEntry {
	w.t.Helper()
	return w.landPause(120 * time.Second)
}

func (w *trainWorld) landPause(pause time.Duration) state.TrainEntry {
	w.t.Helper()
	rows, err := trainRead()
	if err != nil || len(rows) != 1 {
		w.t.Fatalf("train %+v: %v", rows, err)
	}
	trainLandSafely(context.Background(), rows[0], 3, pause)
	if rows, err = trainRead(); err != nil {
		w.t.Fatal(err)
	}
	if len(rows) == 0 {
		return state.TrainEntry{}
	}
	return rows[0]
}

// strikes counts the recorded failures.
func (w *trainWorld) strikes() int {
	n := 0
	paths, _ := filepath.Glob(w.c.DataPath("retries", "*.json"))
	for _, p := range paths {
		for _, logs := range readJSONFile[RetryRecord](w.t, p) {
			n += len(logs)
		}
	}
	return n
}

func TestTrainLandOutcomes(t *testing.T) {
	pushed := strings.Repeat("b", 40)
	failed := func() (string, string, int) {
		return `[{"name": "required", "bucket": "fail", "link": "https://x/runs/1/job/1"}]`, "", 1
	}
	pending := func() (string, string, int) { return `[{"name": "required", "bucket": "pending"}]`, "", 8 }
	for _, tc := range []struct {
		name        string
		set         func(w *trainWorld)
		stage, note string
		merges      int
		strikes     int
	}{
		{"lands", func(w *trainWorld) { w.onSleep[1] = w.merged }, "merged", "landed by the train", 1, 0},
		{"waits for pending checks", func(w *trainWorld) {
			w.checks = pending
			w.onSleep[1] = func() { w.checks = func() (string, string, int) { return passingChecks, "", 0 } }
			w.onSleep[2] = w.merged
		}, "merged", "", 1, 0},
		{"closed before landing", func(w *trainWorld) { w.pr.State = "CLOSED" }, "closed", "no longer open", 0, 0},
		{"returned to draft", func(w *trainWorld) { w.pr.IsDraft = true }, "blocked", "not an eligible", 0, 0},
		{"head changed before landing", func(w *trainWorld) { w.pr.HeadRefOid = pushed }, "blocked", "head changed from aaaaaaaaa to bbbbbbbbb", 0, 0},
		{"head changed while checks ran", func(w *trainWorld) {
			w.checks = pending
			w.onSleep[1] = func() {
				w.pr.HeadRefOid = pushed
				w.checks = func() (string, string, int) { return passingChecks, "", 0 }
			}
		}, "blocked", "head changed", 0, 0},
		{"checks failed", func(w *trainWorld) { w.checks = failed }, "blocked", "PR checks failed", 0, 1},
		{"unresolved thread", func(w *trainWorld) {
			w.pr.ReviewThreads.Nodes = append(w.pr.ReviewThreads.Nodes, struct {
				IsResolved bool `json:"isResolved"`
			}{false})
		}, "blocked", "enqueue gate rejected", 0, 0},
		{"paused, then landed", func(w *trainWorld) {
			hold := w.c.DataPath("locks", "hold")
			w.c.WriteFile(hold, "")
			w.onSleep[3] = func() {
				if len(w.merges) != 0 {
					w.t.Error("enqueued while paused")
				}
				os.Remove(hold)
			}
			w.onSleep[4] = w.merged
		}, "merged", "", 1, 0},
		{"withdrawn while checks ran", func(w *trainWorld) {
			w.checks = pending
			w.onSleep[1] = func() { state.SaveTrain(trainPath(), nil) }
		}, "", "", 0, 0},
		{"merge group failed", func(w *trainWorld) {
			w.jobs = `[{"name": "test", "conclusion": "failure"}]`
			w.onSleep[1] = func() { w.leaveQueue("failed_checks") }
		}, "blocked", "removed from the merge queue (failed_checks", 1, 1},
		{"dequeued by hand", func(w *trainWorld) {
			w.onSleep[1] = func() { w.leaveQueue("manual") }
		}, "blocked", "removed from the merge queue (manual", 1, 1},
		{"merge group cancelled once", func(w *trainWorld) {
			w.jobs = `[{"name": "test", "conclusion": "cancelled"}]`
			w.onSleep[1] = func() { w.leaveQueue("failed_checks") }
			w.onSleep[2] = w.merged
		}, "merged", "", 2, 1},
		{"closed while queued", func(w *trainWorld) {
			w.onSleep[1] = func() { w.pr.State, w.pr.MergeQueueEntry = "CLOSED", nil }
		}, "closed", "closed without merging", 1, 0},
		{"armed, then merged", func(w *trainWorld) {
			w.armOnly = true
			w.onSleep[5] = w.merged
		}, "merged", "landed by the train", 1, 0},
		{"head changed while armed", func(w *trainWorld) {
			w.armOnly = true
			w.onSleep[1] = func() { w.pr.HeadRefOid = pushed }
			w.onSleep[2] = func() { w.t.Error("kept waiting") }
		}, "blocked", "head changed from aaaaaaaaa to bbbbbbbbb", 1, 0},
		{"merged at another head", func(w *trainWorld) {
			w.armOnly = true
			w.onSleep[1] = func() { w.pr.HeadRefOid = pushed; w.merged() }
		}, "merged", "merged at bbbbbbbbb", 1, 0},
		{"withdrawn while queued", func(w *trainWorld) {
			w.onSleep[1] = func() { state.SaveTrain(trainPath(), nil) }
		}, "", "", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTrainWorld(t)
			tc.set(w)
			got := w.land()
			if got.Stage != tc.stage || !strings.Contains(got.Note, tc.note) {
				t.Errorf("entry %q: %q", got.Stage, got.Note)
			}
			if len(w.merges) != tc.merges || w.strikes() != tc.strikes {
				t.Errorf("merges %v, strikes %d", w.merges, w.strikes())
			}
			for _, head := range w.merges {
				if head != w.head {
					t.Errorf("submitted %s", head)
				}
			}
		})
	}
}

// A PR whose auto-merge stays armed without reaching the queue is given up
// after landing.auto_merge_hours, and auto-merge is turned off.
func TestTrainDisarmsAutoMerge(t *testing.T) {
	t.Run("after the time limit", func(t *testing.T) {
		w := newTrainWorld(t)
		w.armOnly = true
		P.Cfg.Landing.AutoMergeHours = 3
		started := w.c.Clock.Now()
		got := w.land()
		if got.Stage != "blocked" || !strings.Contains(got.Note, "not reached the merge queue") || w.undone != 1 {
			t.Fatalf("%q %q, disarmed %d", got.Stage, got.Note, w.undone)
		}
		if waited := w.c.Clock.Now().Sub(started); waited < 3*time.Hour || waited > 4*time.Hour {
			t.Fatalf("waited %s", waited)
		}
	})
	t.Run("when the head changes", func(t *testing.T) {
		w := newTrainWorld(t)
		w.armOnly = true
		w.onSleep[1] = func() { w.pr.HeadRefOid = strings.Repeat("b", 40) }
		if got := w.land(); got.Stage != "blocked" || w.undone != 1 {
			t.Fatalf("%q %q, disarmed %d", got.Stage, got.Note, w.undone)
		}
	})
	// The train was down when the push arrived.
	t.Run("after a restart", func(t *testing.T) {
		w := newTrainWorld(t)
		w.armOnly = true
		w.gh(&Invocation{Args: []string{"gh", "pr", "merge", "--match-head-commit", w.head}})
		w.pr.HeadRefOid = strings.Repeat("b", 40)
		if got := w.land(); got.Stage != "blocked" || w.undone != 1 {
			t.Fatalf("%q %q, disarmed %d", got.Stage, got.Note, w.undone)
		}
	})
	t.Run("merged at another head while the train was down", func(t *testing.T) {
		w := newTrainWorld(t)
		w.pr.HeadRefOid = strings.Repeat("b", 40)
		w.merged()
		if got := w.land(); got.Stage != "merged" || len(landingQuestions(w.c)) != 1 {
			t.Fatalf("%q %q, questions %v", got.Stage, got.Note, landingQuestions(w.c))
		}
	})
}

// A stack member waits for its lower members: the train never submits it
// first.
func TestTrainLandOnceParksAnUpperStackMember(t *testing.T) {
	s := newStackFixture(t)
	s.target, s.upper.Draft = 102, false
	head := s.upper.Head.SHA
	var asked []string
	Patch(t, &trainPrInfo, func(context.Context, int) (*prView, error) {
		return &prView{State: "OPEN", HeadRefOid: head, HeadRefName: s.upper.Head.Ref}, nil
	})
	Patch(t, &trainNeedAgent, func(_ context.Context, n int, why string) error { asked = append(asked, why); return nil })
	l := &trainLanding{TrainEntry: state.TrainEntry{PR: 102, Head: head}}
	if done, err := trainLandOnce(context.Background(), l, "wt", trainAlways); err != nil || !done {
		t.Fatalf("done %v: %v", done, err)
	}
	if len(asked) != 1 || !strings.Contains(asked[0], "lower stack members first: #101") || len(s.submissions) != 0 {
		t.Fatalf("asked %v, submissions %v", asked, s.submissions)
	}
}
