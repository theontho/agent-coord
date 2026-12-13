package main

// Cancel stale work when a PR's head moves: hosted pull_request runs and
// local certification jobs.
//
// Runs every minute from the collect loop. Skips `priority` (human
// collaborator) PRs entirely; a collaborator's runs are never cancelled.
// Merge-group runs are never touched.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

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
	r, err := runCaptureIn(ctx, argv, CmdOpts{})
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

func cancelStaleLog(ctx context.Context, msg string) error {
	_, err := runInherit(ctx, CLI("log", msg), CmdOpts{})
	return err
}

// cancelStaleSplit is str.split(None, 2).
func cancelStaleSplit(line string) []string {
	var out []string
	rest := strings.TrimLeft(line, " \t\n\r\v\f")
	for len(out) < 2 && rest != "" {
		i := strings.IndexAny(rest, " \t\n\r\v\f")
		if i < 0 {
			break
		}
		out = append(out, rest[:i])
		rest = strings.TrimLeft(rest[i:], " \t\n\r\v\f")
	}
	if rest != "" {
		out = append(out, rest)
	}
	return out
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
	var prs []openPR
	if err := cancelStaleDecode(ctx, &prs, GhArgv("pr", "list", "--state", "open", "--limit", "100", "--json",
		"number,headRefName,headRefOid,labels,author,isCrossRepository")); err != nil {
		return err
	}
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
	for _, status := range []string{"queued", "in_progress"} {
		var page struct {
			WorkflowRuns []workflowRun `json:"workflow_runs"`
		}
		if err := cancelStaleDecode(ctx, &page, GhArgv("api",
			fmt.Sprintf("repos/%s/actions/runs?event=pull_request&status=%s&per_page=100", repo, status))); err != nil {
			return err
		}
		for _, r := range page.WorkflowRuns {
			p, ok := heads[r.HeadBranch]
			if !ok || strings.ToLower(r.repo()) != strings.ToLower(repo) || r.HeadSHA == p.HeadRefOid {
				continue
			}
			cancel, err := runCaptureIn(ctx, GhArgv("run", "cancel", r.id()), CmdOpts{})
			if err != nil {
				return err
			}
			if cancel.Code == 0 {
				if err := cancelStaleLog(ctx, fmt.Sprintf("stale: cancelled run %s (%s) for #%d old head %s",
					r.id(), r.Name, p.Number, r.HeadSHA[:min(9, len(r.HeadSHA))])); err != nil {
					return err
				}
			}
		}
	}
	// 2. local certification jobs still running for a superseded head
	byNumber := map[int]openPR{}
	for _, p := range heads {
		byNumber[p.Number] = p
	}
	s, err := loadState()
	if err != nil {
		return err
	}
	type proc struct {
		pid, parent int
		args        string
	}
	var table []proc
	listing, err := cancelStaleRun(ctx, []string{"ps", "-eo", "pid=,ppid=,args="})
	if err != nil {
		return err
	}
	for _, x := range splitLines(listing) {
		parts := cancelStaleSplit(x)
		if len(parts) != 3 {
			continue
		}
		pid, err1 := strconv.Atoi(parts[0])
		parent, err2 := strconv.Atoi(parts[1])
		if err1 == nil && err2 == nil {
			table = append(table, proc{pid, parent, parts[2]})
		}
	}
	stopped := map[int]bool{}
	for _, c := range s.Certs {
		p, ok := byNumber[c.PR]
		prefix := "~"
		if c.SHA != "" {
			prefix = c.SHA
		}
		if c.Status != "running" || !ok || strings.HasPrefix(p.HeadRefOid, prefix) {
			continue
		}
		// only cancel when the certified commit is an ancestor of the new head (the head moved on)
		main := P.Checkout
		if _, err := runCaptureIn(ctx, []string{"git", "-C", main, "fetch", "-q", P.Remote, fmt.Sprintf("pull/%d/head", c.PR)}, CmdOpts{}); err != nil {
			return err
		}
		ancestor, err := runCaptureIn(ctx, []string{"git", "-C", main, "merge-base", "--is-ancestor", c.SHA, p.HeadRefOid}, CmdOpts{})
		if err != nil {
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
			if process, err := os.FindProcess(t.pid); err == nil && process.Signal(sigTERM) == nil {
				stopped[t.pid] = true
				if err := cancelStaleLog(ctx, fmt.Sprintf("stale: stopped %s certification of #%d at %s (head is now %s)",
					c.Target, c.PR, c.SHA, p.HeadRefOid[:min(9, len(p.HeadRefOid))])); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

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
