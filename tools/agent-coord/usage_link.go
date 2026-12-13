package main

// Unified attribution linking coding-agent sessions, their subagents,
// agent-coord compute jobs, and pr-coord PR coordination state so users can
// trace token/cost/compute spend by session tree or by pull request.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// LinkedSubagent is a child agent session rolled up into its parent session.
type LinkedSubagent struct {
	Session string     `json:"session"`
	Model   string     `json:"model,omitempty"`
	FirstTS int64      `json:"first_ts,omitempty"`
	LastTS  int64      `json:"last_ts,omitempty"`
	Usage   TokenUsage `json:"usage"`
}

// LinkedCoordJob is an agent-coord job linked to a session or PR.
type LinkedCoordJob struct {
	ID       string  `json:"id"`
	Agent    string  `json:"agent"`
	Label    string  `json:"label"`
	Repo     string  `json:"repo,omitempty"`
	Cores    float64 `json:"cores"`
	Mem      int64   `json:"mem"`
	RunSec   float64 `json:"run_sec"`
	EndedAt  int64   `json:"ended_at"`
	Why      string  `json:"why,omitempty"`
	ExitCode *int    `json:"code,omitempty"`
}

// LinkedSession is a root coding-agent session enriched with its subagent tree,
// overlapping agent-coord compute jobs, and matched pr-coord PR keys.
type LinkedSession struct {
	Kind          string           `json:"kind"`
	Session       string           `json:"session"`
	Repo          string           `json:"repo"`
	Cwd           string           `json:"cwd,omitempty"`
	Branch        string           `json:"branch,omitempty"`
	Model         string           `json:"model,omitempty"`
	Title         string           `json:"title,omitempty"`
	FirstTS       int64            `json:"first_ts"`
	LastTS        int64            `json:"last_ts"`
	OwnUsage      TokenUsage       `json:"own_usage"`
	SubagentCount int              `json:"subagent_count"`
	SubagentUsage TokenUsage       `json:"subagent_usage"`
	TotalUsage    TokenUsage       `json:"total_usage"`
	Subagents     []LinkedSubagent `json:"subagents,omitempty"`
	CoordJobCount int              `json:"coord_job_count"`
	CoordCoreSec  float64          `json:"coord_core_sec,omitempty"`
	CoordOOMs     int              `json:"coord_ooms,omitempty"`
	CoordJobs     []LinkedCoordJob `json:"coord_jobs,omitempty"`
	LinkedPRs     []string         `json:"linked_prs,omitempty"` // e.g. "agent-coord#64"
}

// LinkedPR aggregates token usage, subagents, agent-coord compute jobs, and
// pr-coord cert/run activity for one pull request.
type LinkedPR struct {
	Key            string     `json:"key"` // "<project>#<number>"
	Project        string     `json:"project"`
	Number         int        `json:"number"`
	Title          string     `json:"title,omitempty"`
	Stage          string     `json:"stage,omitempty"`
	Agents         []string   `json:"agents,omitempty"`
	SessionCount   int        `json:"session_count"`
	SubagentCount  int        `json:"subagent_count"`
	Usage          TokenUsage `json:"usage"`
	CoordJobCount  int        `json:"coord_job_count"`
	CoordCoreSec   float64    `json:"coord_core_sec,omitempty"`
	CoordOOMs      int        `json:"coord_ooms,omitempty"`
	PRCoordCerts   int        `json:"pr_coord_certs,omitempty"`
	PRCoordRuns    int        `json:"pr_coord_runs,omitempty"`
	LinkedSessions []string   `json:"linked_sessions,omitempty"`
}

// LinkedUsageReport combines session trees and PR attribution.
type LinkedUsageReport struct {
	SinceSec float64         `json:"since_seconds"`
	Sessions []LinkedSession `json:"sessions"`
	PRs      []LinkedPR      `json:"prs,omitempty"`
}

// prCoordSnapshot is the subset of pr-coord's state.json needed for linking.
type prCoordSnapshot struct {
	Project string
	PRs     []struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Stage   string `json:"stage"`
		Machine string `json:"machine"`
	} `json:"prs"`
	Agents []struct {
		Name    string `json:"name"`
		Status  string `json:"status"`
		Started string `json:"started"`
		At      string `json:"at"`
		PR      string `json:"pr"`
		Task    string `json:"task"`
		Machine string `json:"machine"`
	} `json:"agents"`
	Certs []struct {
		PR     int    `json:"pr"`
		Target string `json:"target"`
		Status string `json:"status"`
		At     string `json:"at"`
	} `json:"certs"`
	Runs []struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Started string `json:"started"`
		At      string `json:"at"`
		Label   string `json:"label"`
	} `json:"runs"`
}

var prNumberPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:^|[^a-z0-9])pr[-/_#]?([1-9][0-9]*)(?:$|[^0-9])`),
	regexp.MustCompile(`#([1-9][0-9]*)`),
}

// extractPRNumbers pulls PR numbers referenced in a branch name, worktree name,
// title, or pr-coord label (e.g. "pr-42", "pr/42", "#42", "sheprd-pr-1560").
func extractPRNumbers(texts ...string) []int {
	seen := map[int]bool{}
	var out []int
	for _, t := range texts {
		if t == "" {
			continue
		}
		for _, re := range prNumberPatterns {
			for _, m := range re.FindAllStringSubmatch(t, -1) {
				if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n < 10_000_000 && !seen[n] {
					seen[n] = true
					out = append(out, n)
				}
			}
		}
	}
	sort.Ints(out)
	return out
}

func discoverPRCoordStates(extraDirs []string) []prCoordSnapshot {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(expandUser(p))
		if info, err := os.Stat(clean); err == nil && info.IsDir() {
			cand := filepath.Join(clean, "state.json")
			if _, err := os.Stat(cand); err == nil {
				clean = cand
			} else {
				matches, _ := filepath.Glob(filepath.Join(clean, "*", "state.json"))
				for _, m := range matches {
					if !seen[m] {
						seen[m] = true
						paths = append(paths, m)
					}
				}
				return
			}
		}
		if _, err := os.Stat(clean); err == nil && !seen[clean] {
			seen[clean] = true
			paths = append(paths, clean)
		}
	}
	if env := strings.TrimSpace(os.Getenv("PR_COORD_DATA")); env != "" {
		add(env)
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = stateHome()
	}
	add(filepath.Join(base, "pr-coordinator"))
	for _, d := range extraDirs {
		add(d)
	}
	sort.Strings(paths)

	var snaps []prCoordSnapshot
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var snap prCoordSnapshot
		if json.Unmarshal(data, &snap) != nil {
			continue
		}
		if len(snap.PRs) == 0 && len(snap.Agents) == 0 && len(snap.Certs) == 0 && len(snap.Runs) == 0 {
			continue
		}
		snap.Project = filepath.Base(filepath.Dir(p))
		snaps = append(snaps, snap)
	}
	return snaps
}

func loadLinkedCoordJobs(sinceTS float64, jobsDir string) []LinkedCoordJob {
	records := readJobsFn(sinceTS, jobsDir)
	out := make([]LinkedCoordJob, 0, len(records))
	for _, r := range records {
		j := LinkedCoordJob{
			ID:      str(r["id"]),
			Agent:   str(r["as"]),
			Label:   str(r["lb"]),
			Repo:    str(r["repo"]),
			Cores:   fv(r["c"]),
			Mem:     int64(fv(r["m"])),
			RunSec:  fv(r["r"]),
			EndedAt: int64(fv(r["t"])),
			Why:     str(r["why"]),
		}
		if v, ok := num(r["code"]); ok {
			code := int(v)
			j.ExitCode = &code
		}
		out = append(out, j)
	}
	return out
}

// BuildLinkedReport constructs the unified graph linking root agent sessions,
// subagents, agent-coord jobs, and pr-coord PRs for the window [now-sinceSec, now].
func (u *UsageTracker) BuildLinkedReport(sinceSec float64, filterAgent string, jobsDir string, prCoordDirs []string, now int64) LinkedUsageReport {
	u.mu.Lock()
	u.ensureLoaded()
	files := make(map[string]*TrackedFile, len(u.state.Files))
	for k, v := range u.state.Files {
		cp := *v
		files[k] = &cp
	}
	u.mu.Unlock()

	if now <= 0 {
		now = int64(nowFn())
	}
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	fromTS := now - int64(sinceSec)
	filterAgent = strings.ToLower(strings.TrimSpace(filterAgent))

	// 1. Collect all sessions active in window and resolve parent -> child relationships.
	type fileNode struct {
		path      string
		kind      string
		sessionID string
		parentID  string
		ctx       ParseCtx
		firstTS   int64
		lastTS    int64
	}
	var nodes []*fileNode
	childToParent := map[string]string{} // childSessionID -> parentSessionID (e.g. Agy invoke_subagent)

	for path, tf := range files {
		if filterAgent != "" && tf.Kind != filterAgent {
			continue
		}
		lastTS := tf.Ctx.LastTS
		if lastTS == 0 {
			lastTS = tf.MtimeNS / 1e9
		}
		firstTS := tf.Ctx.FirstTS
		if firstTS == 0 {
			firstTS = lastTS
		}
		if lastTS < fromTS {
			continue
		}
		if tf.Ctx.Sum.Total() == 0 && tf.Ctx.Sum.Turns == 0 && len(tf.Ctx.ChildSessions) == 0 {
			continue
		}
		sid := tf.Ctx.Session
		if sid == "" {
			sid = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		}
		parentID := tf.Ctx.ParentSession
		// Claude subagent files live in <project>/<parentSession>/subagents/agent-<id>.jsonl:
		// ctx.Session is the parent's sessionId, and the filename identifies the subagent.
		if tf.Kind == "claude" && tf.Ctx.Sub && parentID == "" {
			parentID = sid
			sid = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		}
		for _, cid := range tf.Ctx.ChildSessions {
			childToParent[cid] = sid
		}
		nodes = append(nodes, &fileNode{
			path: path, kind: tf.Kind, sessionID: sid, parentID: parentID,
			ctx: tf.Ctx, firstTS: firstTS, lastTS: lastTS,
		})
	}
	// Apply reverse child -> parent links (e.g. Agy invoke_subagent).
	for _, n := range nodes {
		if n.parentID == "" {
			if p, ok := childToParent[n.sessionID]; ok && p != n.sessionID {
				n.parentID = p
			}
		}
	}

	// Group into root LinkedSessions + Subagents.
	rootsByKey := map[string]*LinkedSession{}
	var subNodes []*fileNode
	for _, n := range nodes {
		if n.parentID != "" {
			subNodes = append(subNodes, n)
			continue
		}
		key := n.kind + "|" + n.sessionID
		ls := rootsByKey[key]
		if ls == nil {
			ls = &LinkedSession{
				Kind: n.kind, Session: n.sessionID, Repo: repoLabel(n.ctx.Cwd),
				Cwd: n.ctx.Cwd, Branch: n.ctx.Branch, Model: n.ctx.Model, Title: n.ctx.Title,
				FirstTS: n.firstTS, LastTS: n.lastTS,
			}
			rootsByKey[key] = ls
		} else {
			if n.firstTS < ls.FirstTS {
				ls.FirstTS = n.firstTS
			}
			if n.lastTS > ls.LastTS {
				ls.LastTS = n.lastTS
			}
		}
		ls.OwnUsage.Add(n.ctx.Sum)
		ls.TotalUsage.Add(n.ctx.Sum)
		if n.ctx.BG > 0 {
			ls.SubagentCount += n.ctx.BG
		}
	}
	for _, sub := range subNodes {
		key := sub.kind + "|" + sub.parentID
		parent := rootsByKey[key]
		if parent == nil {
			// Orphaned subagent whose parent session fell outside the window or was pruned:
			// create a synthetic root container so its tokens are still attributed.
			parent = &LinkedSession{
				Kind: sub.kind, Session: sub.parentID, Repo: repoLabel(sub.ctx.Cwd),
				Cwd: sub.ctx.Cwd, Branch: sub.ctx.Branch, Model: sub.ctx.Model,
				FirstTS: sub.firstTS, LastTS: sub.lastTS,
			}
			rootsByKey[key] = parent
		}
		if sub.firstTS < parent.FirstTS {
			parent.FirstTS = sub.firstTS
		}
		if sub.lastTS > parent.LastTS {
			parent.LastTS = sub.lastTS
		}
		parent.SubagentCount++
		parent.SubagentUsage.Add(sub.ctx.Sum)
		parent.TotalUsage.Add(sub.ctx.Sum)
		parent.Subagents = append(parent.Subagents, LinkedSubagent{
			Session: sub.sessionID, Model: sub.ctx.Model,
			FirstTS: sub.firstTS, LastTS: sub.lastTS, Usage: sub.ctx.Sum,
		})
	}

	sessions := make([]*LinkedSession, 0, len(rootsByKey))
	for _, ls := range rootsByKey {
		sort.Slice(ls.Subagents, func(i, j int) bool { return ls.Subagents[i].Usage.Total() > ls.Subagents[j].Usage.Total() })
		sessions = append(sessions, ls)
	}

	// 2. Link agent-coord jobs to overlapping sessions in the same repo/agent.
	jobs := loadLinkedCoordJobs(float64(fromTS), jobsDir)
	const overlapSlack = int64(300)
	for _, job := range jobs {
		jobStart := job.EndedAt - int64(job.RunSec)
		jobEnd := job.EndedAt
		var best *LinkedSession
		bestOverlap := int64(-1)
		for _, ls := range sessions {
			repoMatch := (job.Repo != "" && ls.Repo == job.Repo) ||
				(job.Agent != "" && (ls.Repo == job.Agent || strings.HasSuffix(ls.Cwd, string(filepath.Separator)+job.Agent)))
			if !repoMatch {
				continue
			}
			// Check temporal overlap with ±5 min slack.
			if jobEnd < ls.FirstTS-overlapSlack || jobStart > ls.LastTS+overlapSlack {
				continue
			}
			ov := min(jobEnd, ls.LastTS) - max(jobStart, ls.FirstTS)
			if best == nil || ov > bestOverlap {
				best = ls
				bestOverlap = ov
			}
		}
		if best != nil {
			best.CoordJobCount++
			best.CoordCoreSec += job.Cores * job.RunSec
			if job.Why == "oom" || job.Why == "memory-cap" {
				best.CoordOOMs++
			}
			best.CoordJobs = append(best.CoordJobs, job)
		}
	}

	// 3. Link pr-coord PRs <-> sessions & coord jobs.
	snaps := discoverPRCoordStates(prCoordDirs)
	prMap := map[string]*LinkedPR{}
	prAgents := map[string]map[string]bool{} // prKey -> set of agent/worktree names

	ensurePR := func(project string, num int) *LinkedPR {
		k := fmt.Sprintf("%s#%d", project, num)
		p := prMap[k]
		if p == nil {
			p = &LinkedPR{Key: k, Project: project, Number: num}
			prMap[k] = p
			prAgents[k] = map[string]bool{}
		}
		return p
	}
	for _, snap := range snaps {
		for _, pr := range snap.PRs {
			p := ensurePR(snap.Project, pr.Number)
			p.Title = pr.Title
			p.Stage = pr.Stage
		}
		for _, ag := range snap.Agents {
			nums := extractPRNumbers(ag.PR, ag.Task, ag.Name)
			for _, n := range nums {
				p := ensurePR(snap.Project, n)
				if ag.Name != "" {
					prAgents[p.Key][ag.Name] = true
				}
			}
		}
		for _, cert := range snap.Certs {
			if cert.PR > 0 {
				p := ensurePR(snap.Project, cert.PR)
				p.PRCoordCerts++
			}
		}
		for _, run := range snap.Runs {
			for _, n := range extractPRNumbers(run.Label, run.ID) {
				p := ensurePR(snap.Project, n)
				p.PRCoordRuns++
			}
		}
	}

	// Match each session to PRs by (a) explicit PR number in branch/title/cwd,
	// or (b) matching a pr-coord agent's worktree name in the same project.
	for _, ls := range sessions {
		matched := map[string]bool{}
		// (a) Explicit PR number in branch, title, or cwd.
		for _, n := range extractPRNumbers(ls.Branch, ls.Title, filepath.Base(ls.Cwd)) {
			proj := ls.Repo
			if proj == "" || proj == "unknown" {
				continue
			}
			// If a pr-coord snapshot has this project (or base repo name), link it;
			// otherwise still record "<repo>#<N>" so PR attribution works even without pr-coord!
			p := ensurePR(proj, n)
			matched[p.Key] = true
		}
		// (b) Match pr-coord agent/worktree names.
		for prKey, agSet := range prAgents {
			if agSet[ls.Repo] || agSet[filepath.Base(ls.Cwd)] {
				matched[prKey] = true
			}
		}
		for prKey := range matched {
			p := prMap[prKey]
			p.SessionCount++
			p.SubagentCount += ls.SubagentCount
			p.Usage.Add(ls.TotalUsage)
			p.CoordJobCount += ls.CoordJobCount
			p.CoordCoreSec += ls.CoordCoreSec
			p.CoordOOMs += ls.CoordOOMs
			p.LinkedSessions = append(p.LinkedSessions, ls.Kind+":"+ls.Session)
			ls.LinkedPRs = append(ls.LinkedPRs, prKey)
		}
		sort.Strings(ls.LinkedPRs)
	}

	// Also link any standalone coord jobs whose agent matches a pr-coord agent
	// (or whose label names a PR) even if no local agent session matched it.
	linkedJobIDs := map[string]bool{}
	for _, ls := range sessions {
		for _, j := range ls.CoordJobs {
			linkedJobIDs[j.ID] = true
		}
	}
	for _, job := range jobs {
		if linkedJobIDs[job.ID] {
			continue
		}
		matched := map[string]bool{}
		for prKey, agSet := range prAgents {
			if agSet[job.Agent] {
				matched[prKey] = true
			}
		}
		if job.Repo != "" {
			for _, n := range extractPRNumbers(job.Label, job.Agent) {
				p := ensurePR(job.Repo, n)
				matched[p.Key] = true
			}
		}
		for prKey := range matched {
			p := prMap[prKey]
			p.CoordJobCount++
			p.CoordCoreSec += job.Cores * job.RunSec
			if job.Why == "oom" || job.Why == "memory-cap" {
				p.CoordOOMs++
			}
		}
	}

	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].TotalUsage.Total() != sessions[j].TotalUsage.Total() {
			return sessions[i].TotalUsage.Total() > sessions[j].TotalUsage.Total()
		}
		return sessions[i].LastTS > sessions[j].LastTS
	})
	outSessions := make([]LinkedSession, len(sessions))
	for i, s := range sessions {
		outSessions[i] = *s
	}

	prs := make([]LinkedPR, 0, len(prMap))
	for k, p := range prMap {
		if p.SessionCount == 0 && p.CoordJobCount == 0 && p.PRCoordCerts == 0 && p.PRCoordRuns == 0 {
			continue
		}
		for ag := range prAgents[k] {
			p.Agents = append(p.Agents, ag)
		}
		sort.Strings(p.Agents)
		sort.Strings(p.LinkedSessions)
		prs = append(prs, *p)
	}
	sort.Slice(prs, func(i, j int) bool {
		if prs[i].Usage.Total() != prs[j].Usage.Total() {
			return prs[i].Usage.Total() > prs[j].Usage.Total()
		}
		if prs[i].CoordCoreSec != prs[j].CoordCoreSec {
			return prs[i].CoordCoreSec > prs[j].CoordCoreSec
		}
		return prs[i].Key < prs[j].Key
	})

	return LinkedUsageReport{
		SinceSec: sinceSec,
		Sessions: outSessions,
		PRs:      prs,
	}
}
