package main

// Drop the records of finished work that nothing else removes: rows of
// closed PRs, old logs, retry records, plans and markers, refs of closed PRs
// and event consumers that went away. collect runs it once a day.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// pruneFiles are the files to prune by age, by directory under DATA. A first
// group is the PR a file belongs to: files of open PRs stay. Anything else in
// these directories (daemon locks, a manual hold, other logs) stays too.
var pruneFiles = []struct {
	dir  string
	name *regexp.Regexp
}{
	{"retries", regexp.MustCompile(`\A[0-9a-f]{64}\.json\z`)}, // before the logs they name
	{"logs", regexp.MustCompile(`\Aretry-.*\.log\z`)},
	{"logs", regexp.MustCompile(`\Acert-(?:pr-)?(\d+)-.*\.log\z`)},
	{"logs", regexp.MustCompile(`\Astack-merge-(\d+)-.*\.json\z`)},
	{"cert-plans", regexp.MustCompile(`\A(\d+)-.*\.json\z`)},
	{"bot-admissions", regexp.MustCompile(`\A(\d+)\.json\z`)},
	{".", regexp.MustCompile(`\Adraft-prerequisites-(\d+)\b.*\.json\z`)},
	{"locks", regexp.MustCompile(`\Arerun-\d+\z`)},
	{"locks", regexp.MustCompile(`\A(?:jumped-(\d+)-.*|lane-sim-\d+\.txt)\z`)},
	{"locks", regexp.MustCompile(`\A(?:land-pr|finish-draft|worktree-pr|cert-pr|draft-prerequisites|stack-merge)-(\d+)\b.*\.lock\z`)},
	{"locks", regexp.MustCompile(`\Aretry-[0-9a-f]{64}\.lock\z`)},
}

func prunedPath() string { return filepath.Join(P.Data, "locks", "pruned") }

// pruneDue reports that the last prune is a day old.
func pruneDue() bool {
	fi, err := os.Stat(prunedPath())
	return err != nil || app.Clock.Now().Sub(fi.ModTime()) >= 24*time.Hour
}

func closedStage(stage string) bool { return stage == "merged" || stage == "closed" }

// pruneRows drops the rows of PRs first seen closed more than keep ago, here
// and in the train, and returns how many.
func pruneRows(keep time.Duration) (int, error) {
	now := app.Clock.Now()
	dropped := map[int]bool{}
	err := updateState(func(s *state.State) error {
		s.PRs = slices.DeleteFunc(s.PRs, func(pr state.PR) bool {
			at, _, ok := ParseISO(pr.ClosedAt)
			dropped[pr.Number] = closedStage(pr.Stage) && ok && now.Sub(at) > keep
			return dropped[pr.Number]
		})
		for i := range s.PRs {
			switch pr := &s.PRs[i]; {
			case !closedStage(pr.Stage):
				pr.ClosedAt = ""
			case pr.ClosedAt == "":
				pr.ClosedAt = UTCNowISO()
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, gone := range dropped {
		if gone {
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, trainUpdate(func(rows []state.TrainEntry) ([]state.TrainEntry, error) {
		return slices.DeleteFunc(rows, func(r state.TrainEntry) bool { return closedStage(r.Stage) && dropped[r.PR] }), nil
	})
}

// pruneOpen is the set of PRs that still need their records.
func pruneOpen() (map[int]bool, error) {
	s, err := loadState()
	if err != nil {
		return nil, err
	}
	rows, err := trainRead()
	if err != nil {
		return nil, err
	}
	triage, err := loadTriageRows()
	if err != nil {
		return nil, err
	}
	open := map[int]bool{}
	for n := range triage {
		open[n] = true
	}
	for _, r := range rows {
		open[r.PR] = !closedStage(r.Stage)
	}
	for _, pr := range s.PRs {
		open[pr.Number] = !closedStage(pr.Stage)
	}
	return open, nil
}

// pruneOldFiles deletes the files of pruneFiles older than keep and returns
// how many. Retry records that never expire stay, as do the logs that
// remaining records name.
func pruneOldFiles(open map[int]bool, keep time.Duration) (int, error) {
	now, n := app.Clock.Now(), 0
	var named map[string]bool
	for _, f := range pruneFiles {
		if f.dir == "retries" && P.Cfg.Retries.ExpireDays <= 0 {
			continue
		}
		if f.dir == "logs" && named == nil {
			var err error
			if named, err = pruneNamedLogs(); err != nil {
				return n, err
			}
		}
		dir := filepath.Join(P.Data, f.dir)
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return n, err
		}
		for _, e := range entries {
			m := f.name.FindStringSubmatch(e.Name())
			if m == nil || !e.Type().IsRegular() || named[e.Name()] {
				continue
			}
			if len(m) > 1 && m[1] != "" {
				if pr, err := strconv.Atoi(m[1]); err != nil || open[pr] {
					continue
				}
			}
			fi, err := e.Info()
			if err != nil || now.Sub(fi.ModTime()) <= keep {
				continue
			}
			path := filepath.Join(dir, e.Name())
			release := func() {}
			if strings.HasSuffix(path, ".lock") {
				if release, err = lockFile(path, false); err != nil {
					continue // in use
				}
				if runtime.GOOS == "windows" {
					// An open file cannot be deleted there, so one that
					// another process opens meanwhile is kept.
					release()
					release = func() {}
				}
			}
			if os.Remove(path) == nil {
				n++
			}
			release()
		}
	}
	return n, nil
}

// pruneNamedLogs are the names of the logs that retry records point to.
func pruneNamedLogs() (map[string]bool, error) {
	named := map[string]bool{}
	paths, err := filepath.Glob(filepath.Join(P.Data, "retries", "*.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		var record RetryRecord
		if err := readOptionalJSON(path, &record); err != nil {
			return nil, err
		}
		for _, logs := range record {
			for _, log := range logs {
				named[filepath.Base(log)] = true
			}
		}
	}
	return named, nil
}

// pruneRefs deletes the checkout's refs/coord refs of PRs that are not open:
// they keep the PRs' commits from being collected. Their users fetch them
// anew each time.
func pruneRefs(ctx context.Context, open map[int]bool) (int, error) {
	list, err := runCaptureIn(ctx, []string{"git", "for-each-ref", "--format=%(refname)",
		"refs/coord/graph", "refs/coord/lane", "refs/coord/train"}, CmdOpts{Dir: P.Checkout, Timeout: time.Minute})
	if err == nil {
		err = checkExit(list)
	}
	if err != nil {
		return 0, err
	}
	var commands strings.Builder
	n := 0
	for _, ref := range splitLines(list.Stdout) {
		pr, err := strconv.Atoi(ref[strings.LastIndex(ref, "/")+1:])
		if err != nil || open[pr] {
			continue
		}
		fmt.Fprintf(&commands, "delete %s\n", ref)
		n++
	}
	if n == 0 {
		return 0, nil
	}
	r, err := runCaptureIn(ctx, []string{"git", "update-ref", "--stdin"},
		CmdOpts{Dir: P.Checkout, Input: commands.String(), Timeout: time.Minute})
	if err == nil {
		err = checkExit(r)
	}
	return n, err
}

// pruneConsumers drops the event consumers, other than the supervisor, that
// have read nothing for keep: the journal is kept for the slowest one.
func pruneConsumers(keep time.Duration) (int, error) {
	n := 0
	err := updateJournal(func(j *Journal, exists bool) (bool, error) {
		for name, c := range j.Consumers {
			at, _, ok := ParseISO(c.LastConsumed)
			if name != eventsDefaultConsumer && ok && app.Clock.Now().Sub(at) > keep {
				delete(j.Consumers, name)
				n++
			}
		}
		return exists && n > 0, nil
	})
	return n, err
}

func prune(ctx context.Context) error {
	days := func(n float64) time.Duration { return time.Duration(n * 24 * float64(time.Hour)) }
	var rows, refs, files, consumers int
	var errs []error
	step := func(n *int, run func() (int, error)) {
		var err error
		if *n, err = run(); err != nil {
			errs = append(errs, err)
		}
	}
	prKeep, fileKeep := days(P.Cfg.Retention.ClosedPRDays), days(P.Cfg.Retention.FileDays)
	if prKeep > 0 {
		step(&rows, func() (int, error) { return pruneRows(prKeep) })
	}
	open, err := pruneOpen()
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	if prKeep > 0 {
		step(&refs, func() (int, error) { return pruneRefs(ctx, open) })
	}
	if fileKeep > 0 {
		step(&files, func() (int, error) { return pruneOldFiles(open, fileKeep) })
		step(&consumers, func() (int, error) { return pruneConsumers(fileKeep) })
	}
	if rows+refs+files+consumers > 0 {
		fmt.Fprintf(app.Stdout, "pruned %d closed PRs, %d refs, %d files and %d event consumers\n", rows, refs, files, consumers)
	}
	// Also after an error: it is reported once a day, not every minute.
	now := app.Clock.Now()
	if err := state.WriteFileAtomic(prunedPath(), nil); err != nil {
		errs = append(errs, err)
	} else if err := os.Chtimes(prunedPath(), now, now); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func init() {
	registerCommand("prune", func(args []string) int {
		cl := newCommandLine("prune", "", localDesc("prune"))
		rest, err := cl.Parse(args)
		if err == nil {
			err = wantArgs(rest, 0, 0, "")
		}
		if err != nil {
			return cl.Fail(err)
		}
		ctx, stop := signalContext()
		defer stop()
		if err := prune(ctx); err != nil {
			return commandFailed(ctx, err)
		}
		return 0
	})
}
