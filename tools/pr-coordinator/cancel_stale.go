package prcoord

// Cancel stale work when a PR's head moves: hosted pull_request runs and
// local certification jobs.
//
// Runs every minute from the collect loop. Skips `priority` (human
// collaborator) PRs entirely; a collaborator's runs are never cancelled.
// Merge-group runs are never touched.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const cancelStaleConcurrency = 8

func init() { registerCommand("cancel-stale", cancelStaleMain) }

// openPR is a row of `gh pr list --json
// number,headRefName,headRefOid,labels,author,isCrossRepository`.
type openPR struct {
	Number            int    `json:"number"`
	HeadRefName       string `json:"headRefName"`
	HeadRefOid        string `json:"headRefOid"`
	IsCrossRepository bool   `json:"isCrossRepository"`
	Author            struct {
		Login string `json:"login"`
	} `json:"author"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// labels is the set of label names.
func (p *openPR) labels() map[string]bool {
	out := map[string]bool{}
	for _, l := range p.Labels {
		out[l.Name] = true
	}
	return out
}

// workflowRun is a GitHub Actions workflow run from the REST API.
type workflowRun struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	Event          string `json:"event"`
	Status         string `json:"status"`
	Conclusion     string `json:"conclusion"`
	HeadBranch     string `json:"head_branch"`
	HeadSHA        string `json:"head_sha"`
	DisplayTitle   string `json:"display_title"`
	HeadRepository *struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	PullRequests []struct {
		Number int `json:"number"`
	} `json:"pull_requests"`
}

// repo is the full name of the repository the run's head is in.
func (r *workflowRun) repo() string {
	if r.HeadRepository == nil {
		return ""
	}
	return r.HeadRepository.FullName
}

func (r *workflowRun) id() string { return strconv.FormatInt(r.ID, 10) }

// cancelStaleRun returns the output of a successful command, else "".
func cancelStaleRun(ctx context.Context, argv []string) (string, error) {
	r, err := runCaptureIn(ctx, argv, CmdOpts{Timeout: ghTimeout})
	if err != nil || r.Code != 0 {
		return "", err
	}
	return r.Stdout, nil
}

// cancelStaleDecode decodes the output of a successful command, if any.
func cancelStaleDecode(ctx context.Context, v any, argv []string) error {
	out, err := cancelStaleRun(ctx, argv)
	if err != nil || out == "" {
		return err
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(argv[:min(3, len(argv))], " "), err)
	}
	return nil
}

func cancelStaleLog(_ context.Context, msg string) error {
	return appendLogsInProcess(msg)
}

func cancelStaleMain(args []string) int {
	ctx, stop := signalContext()
	defer stop()
	if err := cancelStale(ctx); err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

func cancelStale(ctx context.Context) error {
	repo := P.Repo
	// Runs are listed before the PRs: a push in between then only makes an
	// old run look current, never the new head's run look old.
	var queuedPage, inProgressPage struct {
		WorkflowRuns []workflowRun `json:"workflow_runs"`
	}
	var queuedErr, inProgressErr error
	var runWG sync.WaitGroup
	runWG.Add(2)
	go func() {
		defer runWG.Done()
		queuedErr = cancelStaleDecode(ctx, &queuedPage, GhArgv("api",
			fmt.Sprintf("repos/%s/actions/runs?event=pull_request&status=queued&per_page=100", repo)))
	}()
	go func() {
		defer runWG.Done()
		inProgressErr = cancelStaleDecode(ctx, &inProgressPage, GhArgv("api",
			fmt.Sprintf("repos/%s/actions/runs?event=pull_request&status=in_progress&per_page=100", repo)))
	}()
	runWG.Wait()
	if queuedErr != nil {
		return queuedErr
	}
	if inProgressErr != nil {
		return inProgressErr
	}
	runs := make([]workflowRun, 0, len(queuedPage.WorkflowRuns)+len(inProgressPage.WorkflowRuns))
	runs = append(runs, queuedPage.WorkflowRuns...)
	runs = append(runs, inProgressPage.WorkflowRuns...)

	var prs []openPR
	if err := cancelStaleDecode(ctx, &prs, GhArgv(openPRListing(
		"number,headRefName,headRefOid,labels,author,isCrossRepository")...)); err != nil {
		return err
	}
	openPRsComplete(len(prs))
	heads := map[string]openPR{}
	for _, p := range prs {
		labels := p.labels()
		if p.Author.Login != P.Owner || p.IsCrossRepository ||
			labels[P.Cfg.Labels.Priority] || labels[P.Cfg.Labels.LandAsap] || labels[P.Cfg.Labels.HandsOff] {
			continue
		}
		heads[p.HeadRefName] = p
	}
	// 1. hosted pull_request runs on an old head of the same branch
	type staleTarget struct {
		run workflowRun
		pr  int
	}
	var staleRuns []staleTarget
	for _, r := range runs {
		p, ok := heads[r.HeadBranch]
		if !ok || !strings.EqualFold(r.repo(), repo) || r.HeadSHA == p.HeadRefOid {
			continue
		}
		staleRuns = append(staleRuns, staleTarget{run: r, pr: p.Number})
	}
	type cancelRes struct {
		ok  bool
		err error
	}
	cancelResults := make([]cancelRes, len(staleRuns))
	if len(staleRuns) > 0 {
		cancelCtx, stopCancel := context.WithCancel(ctx)
		defer stopCancel()
		workers := min(len(staleRuns), cancelStaleConcurrency)
		ch := make(chan int, len(staleRuns))
		for i := range staleRuns {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					if err := cancelCtx.Err(); err != nil {
						cancelResults[i].err = err
						continue
					}
					if githubPause() > 0 {
						cancelResults[i].err = &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}
						stopCancel()
						continue
					}
					cancel, err := runCapture(cancelCtx, GhArgv("run", "cancel", staleRuns[i].run.id()), ghTimeout)
					if err != nil {
						cancelResults[i].err = err
						stopCancel()
						continue
					}
					cancelResults[i].ok = cancel.Code == 0
				}
			}()
		}
		wg.Wait()
	}
	var logs []string
	var cancelErr error
	for i, t := range staleRuns {
		if cancelResults[i].ok {
			logs = append(logs, fmt.Sprintf("stale: cancelled run %s (%s) for #%d old head %s",
				t.run.id(), t.run.Name, t.pr, t.run.HeadSHA[:min(9, len(t.run.HeadSHA))]))
		} else if cancelResults[i].err != nil && cancelErr == nil {
			cancelErr = cancelResults[i].err
		}
	}
	if cancelErr != nil {
		_ = appendLogsInProcess(logs...)
		return cancelErr
	}
	// 2. local certification jobs still running for a superseded head
	byNumber := map[int]openPR{}
	for _, p := range heads {
		byNumber[p.Number] = p
	}
	s, err := loadState()
	if err != nil {
		_ = appendLogsInProcess(logs...)
		return err
	}
	type staleCert struct {
		cert state.Cert
		pr   openPR
	}
	var certCandidates []staleCert
	for _, c := range s.Certs {
		p, ok := byNumber[c.PR]
		prefix := "~"
		if c.SHA != "" {
			prefix = c.SHA
		}
		if c.Status != "running" || !ok || strings.HasPrefix(p.HeadRefOid, prefix) {
			continue
		}
		certCandidates = append(certCandidates, staleCert{cert: c, pr: p})
	}
	if len(certCandidates) == 0 {
		return appendLogsInProcess(logs...)
	}
	table, err := listProcesses(ctx)
	if err != nil {
		_ = appendLogsInProcess(logs...)
		return err
	}
	// Batch git fetch refspecs across all distinct candidate PRs.
	main := P.Checkout
	var refspecs []string
	seenPR := map[int]bool{}
	for _, cand := range certCandidates {
		if !seenPR[cand.cert.PR] {
			seenPR[cand.cert.PR] = true
			refspecs = append(refspecs, fmt.Sprintf("pull/%d/head", cand.cert.PR))
		}
	}
	fetchArgs := append([]string{"git", "-C", main, "fetch", "-q", P.Remote}, refspecs...)
	if _, err := runCaptureIn(ctx, fetchArgs, CmdOpts{Timeout: 180 * time.Second}); err != nil {
		_ = appendLogsInProcess(logs...)
		return err
	}
	stopped := map[int]bool{}
	for _, cand := range certCandidates {
		c, p := cand.cert, cand.pr
		// only cancel when the certified commit is an ancestor of the new head (the head moved on)
		ancestor, err := runCaptureIn(ctx, []string{"git", "-C", main, "merge-base", "--is-ancestor", c.SHA, p.HeadRefOid}, CmdOpts{})
		if err != nil {
			_ = appendLogsInProcess(logs...)
			return err
		}
		if ancestor.Code != 0 {
			continue
		}
		root := certProcess(certPID(c.PID.String()), false)
		if root == 0 {
			continue
		}
		family, frontier := map[int]bool{}, map[int]bool{root: true}
		for len(frontier) > 0 { // all descendants of that certification
			next := map[int]bool{}
			for _, t := range table {
				if frontier[t.parent] && !family[t.pid] {
					next[t.pid] = true
				}
			}
			for pid := range next {
				family[pid] = true
			}
			frontier = next
		}
		for _, t := range table {
			if stopped[t.pid] || !family[t.pid] || !cancelStaleMatches(t.args) {
				continue
			}
			// the controller marks the status `error` and cleans up the worker
			if cancelStaleSignal(t.pid, sigTERM) {
				stopped[t.pid] = true
				logs = append(logs, fmt.Sprintf("stale: stopped %s certification of #%d at %s (head is now %s)",
					c.Target, c.PR, c.SHA, p.HeadRefOid[:min(9, len(p.HeadRefOid))]))
			}
		}
	}
	return appendLogsInProcess(logs...)
}

// parsePSProcessTable parses `ps -eo pid=,ppid=,args=` output.
func parsePSProcessTable(listing string) []osProc {
	var table []osProc
	for _, x := range splitLines(listing) {
		parts := splitFieldsN(x, 2)
		if len(parts) != 3 {
			continue
		}
		pid, err1 := strconv.Atoi(parts[0])
		parent, err2 := strconv.Atoi(parts[1])
		if err1 == nil && err2 == nil {
			table = append(table, osProc{pid, parent, parts[2]})
		}
	}
	return table
}

// cancelStaleSignal delivers a signal to a matched stale worker process;
// tests replace it to avoid signalling real OS PIDs.
var cancelStaleSignal = signalProcess

// cancelStaleMatches reports a process the certification may be stopped
// through (certification.cancel_process_matches).
func cancelStaleMatches(args string) bool {
	for _, token := range P.Cfg.Certification.CancelProcessMatches {
		if strings.Contains(args, token) {
			return true
		}
	}
	return false
}
