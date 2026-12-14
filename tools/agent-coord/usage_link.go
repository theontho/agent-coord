package main

// Unified attribution linking coding-agent sessions, their subagents,
// agent-coord compute jobs, and pr-coord PR coordination state so users can
// trace token/cost/compute spend by session tree or by pull request.

import (
	"encoding/json"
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

func hasASCIIDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

// extractPRNumbers pulls PR numbers referenced in a branch name, worktree name,
// title, or pr-coord label (e.g. "pr-42", "pr/42", "#42", "sheprd-pr-1560").
func extractPRNumbers(texts ...string) []int {
	var seen map[int]bool
	var out []int
	for _, t := range texts {
		if t == "" || !hasASCIIDigit(t) {
			continue
		}
		hasHash := strings.IndexByte(t, '#') >= 0
		for i, re := range prNumberPatterns {
			if i == 1 && !hasHash {
				continue
			}
			for _, m := range re.FindAllStringSubmatch(t, -1) {
				if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n < 10_000_000 {
					if seen == nil {
						seen = map[int]bool{}
					}
					if !seen[n] {
						seen[n] = true
						out = append(out, n)
					}
				}
			}
		}
	}
	if len(out) > 1 {
		sort.Ints(out)
	}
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

type linkedFileNode struct {
	kind      string
	sessionID string
	parentID  string
	cwd       string
	branch    string
	model     string
	title     string
	bg        int
	sum       TokenUsage
	firstTS   int64
	lastTS    int64
}

func cloneTokenUsage(src TokenUsage) TokenUsage {
	if src.Cost != nil {
		c := *src.Cost
		src.Cost = &c
	}
	return src
}

// snapshotLinkedNodesLocked filters u.state.Files by agent and time window
// while under u.mu, copying only active entries into lightweight nodes.
func (u *UsageTracker) snapshotLinkedNodesLocked(fromTS int64, filterAgent string) ([]linkedFileNode, map[string]string) {
	u.ensureLoaded()
	nodes := make([]linkedFileNode, 0, min(len(u.state.Files), 256))
	var childToParent map[string]string

	for path, tf := range u.state.Files {
		if tf == nil {
			continue
		}
		if filterAgent != "" && tf.Kind != filterAgent {
			continue
		}
		lastTS := tf.Ctx.LastTS
		if lastTS == 0 {
			lastTS = tf.MtimeNS / 1e9
		}
		if lastTS < fromTS {
			continue
		}
		if tf.Ctx.Sum.Total() == 0 && tf.Ctx.Sum.Turns == 0 && len(tf.Ctx.ChildSessions) == 0 {
			continue
		}
		firstTS := tf.Ctx.FirstTS
		if firstTS == 0 {
			firstTS = lastTS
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
		if len(tf.Ctx.ChildSessions) > 0 {
			if childToParent == nil {
				childToParent = make(map[string]string, len(tf.Ctx.ChildSessions))
			}
			for _, cid := range tf.Ctx.ChildSessions {
				childToParent[cid] = sid
			}
		}
		nodes = append(nodes, linkedFileNode{
			kind:      tf.Kind,
			sessionID: sid,
			parentID:  parentID,
			cwd:       tf.Ctx.Cwd,
			branch:    tf.Ctx.Branch,
			model:     tf.Ctx.Model,
			title:     tf.Ctx.Title,
			bg:        tf.Ctx.BG,
			sum:       cloneTokenUsage(tf.Ctx.Sum),
			firstTS:   firstTS,
			lastTS:    lastTS,
		})
	}
	return nodes, childToParent
}

func buildLinkedSessionTrees(nodes []linkedFileNode, childToParent map[string]string) []*LinkedSession {
	// Apply reverse child -> parent links (e.g. Agy invoke_subagent).
	if len(childToParent) > 0 {
		for i := range nodes {
			if nodes[i].parentID == "" {
				if p, ok := childToParent[nodes[i].sessionID]; ok && p != nodes[i].sessionID {
					nodes[i].parentID = p
				}
			}
		}
	}

	rootsByKey := make(map[string]*LinkedSession, len(nodes))
	var subNodes []int
	for i := range nodes {
		n := &nodes[i]
		if n.parentID != "" {
			subNodes = append(subNodes, i)
			continue
		}
		key := n.kind + "|" + n.sessionID
		ls := rootsByKey[key]
		if ls == nil {
			ls = &LinkedSession{
				Kind: n.kind, Session: n.sessionID, Repo: repoLabel(n.cwd),
				Cwd: n.cwd, Branch: n.branch, Model: n.model, Title: n.title,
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
		ls.OwnUsage.Add(n.sum)
		ls.TotalUsage.Add(n.sum)
		if n.bg > 0 {
			ls.SubagentCount += n.bg
		}
	}
	for _, idx := range subNodes {
		sub := &nodes[idx]
		key := sub.kind + "|" + sub.parentID
		parent := rootsByKey[key]
		if parent == nil {
			// Orphaned subagent whose parent session fell outside the window or was pruned:
			// create a synthetic root container so its tokens are still attributed.
			parent = &LinkedSession{
				Kind: sub.kind, Session: sub.parentID, Repo: repoLabel(sub.cwd),
				Cwd: sub.cwd, Branch: sub.branch, Model: sub.model,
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
		parent.SubagentUsage.Add(sub.sum)
		parent.TotalUsage.Add(sub.sum)
		parent.Subagents = append(parent.Subagents, LinkedSubagent{
			Session: sub.sessionID, Model: sub.model,
			FirstTS: sub.firstTS, LastTS: sub.lastTS, Usage: sub.sum,
		})
	}

	sessions := make([]*LinkedSession, 0, len(rootsByKey))
	for _, ls := range rootsByKey {
		if len(ls.Subagents) > 1 {
			sort.Slice(ls.Subagents, func(i, j int) bool { return ls.Subagents[i].Usage.Total() > ls.Subagents[j].Usage.Total() })
		}
		sessions = append(sessions, ls)
	}
	return sessions
}

func linkCoordJobsToSessions(sessions []*LinkedSession, jobs []LinkedCoordJob) {
	if len(sessions) == 0 || len(jobs) == 0 {
		return
	}
	const overlapSlack = int64(300)
	byRepo := make(map[string][]*LinkedSession, len(sessions))
	byCwdTail := make(map[string][]*LinkedSession)
	for _, ls := range sessions {
		if ls.Repo != "" {
			byRepo[ls.Repo] = append(byRepo[ls.Repo], ls)
		}
		if sep := strings.LastIndexByte(ls.Cwd, filepath.Separator); sep >= 0 && sep+1 < len(ls.Cwd) {
			tail := ls.Cwd[sep+1:]
			if tail != "" && tail != ls.Repo {
				byCwdTail[tail] = append(byCwdTail[tail], ls)
			}
		}
	}

	consider := func(cands []*LinkedSession, jobStart, jobEnd int64, best **LinkedSession, bestOverlap *int64) {
		for _, ls := range cands {
			if jobEnd < ls.FirstTS-overlapSlack || jobStart > ls.LastTS+overlapSlack {
				continue
			}
			ov := min(jobEnd, ls.LastTS) - max(jobStart, ls.FirstTS)
			if *best == nil || ov > *bestOverlap {
				*best = ls
				*bestOverlap = ov
			}
		}
	}

	for _, job := range jobs {
		jobStart := job.EndedAt - int64(job.RunSec)
		jobEnd := job.EndedAt
		var best *LinkedSession
		bestOverlap := int64(-1)
		if job.Agent != "" && strings.IndexByte(job.Agent, filepath.Separator) >= 0 {
			// Rare multi-segment agent name: preserve exact suffix semantics.
			suffix := string(filepath.Separator) + job.Agent
			for _, ls := range sessions {
				repoMatch := (job.Repo != "" && ls.Repo == job.Repo) ||
					ls.Repo == job.Agent || strings.HasSuffix(ls.Cwd, suffix)
				if !repoMatch {
					continue
				}
				if jobEnd < ls.FirstTS-overlapSlack || jobStart > ls.LastTS+overlapSlack {
					continue
				}
				ov := min(jobEnd, ls.LastTS) - max(jobStart, ls.FirstTS)
				if best == nil || ov > bestOverlap {
					best = ls
					bestOverlap = ov
				}
			}
		} else {
			if job.Repo != "" {
				consider(byRepo[job.Repo], jobStart, jobEnd, &best, &bestOverlap)
			}
			if job.Agent != "" {
				if job.Agent != job.Repo {
					consider(byRepo[job.Agent], jobStart, jobEnd, &best, &bestOverlap)
				}
				consider(byCwdTail[job.Agent], jobStart, jobEnd, &best, &bestOverlap)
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
}

func linkPRsToSessionsAndJobs(sessions []*LinkedSession, jobs []LinkedCoordJob, snaps []prCoordSnapshot) []LinkedPR {
	prMap := map[string]*LinkedPR{}
	prAgents := map[string]map[string]bool{} // prKey -> set of agent/worktree names

	ensurePR := func(project string, num int) *LinkedPR {
		k := project + "#" + strconv.Itoa(num)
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

	// Reverse index: agent/worktree name -> []prKey for O(1) lookups.
	agentToPRs := make(map[string][]string)
	for prKey, agSet := range prAgents {
		for ag := range agSet {
			agentToPRs[ag] = append(agentToPRs[ag], prKey)
		}
	}

	// Match each session to PRs by (a) explicit PR number in branch/title/cwd,
	// or (b) matching a pr-coord agent's worktree name in the same project.
	for _, ls := range sessions {
		var matched map[string]bool
		addMatch := func(k string) {
			if matched == nil {
				matched = make(map[string]bool, 2)
			}
			matched[k] = true
		}
		cwdBase := ""
		if ls.Cwd != "" {
			cwdBase = filepath.Base(ls.Cwd)
		}
		// (a) Explicit PR number in branch, title, or cwd.
		if ls.Repo != "" && ls.Repo != "unknown" {
			for _, n := range extractPRNumbers(ls.Branch, ls.Title, cwdBase) {
				p := ensurePR(ls.Repo, n)
				addMatch(p.Key)
			}
		}
		// (b) Match pr-coord agent/worktree names via reverse index.
		for _, prKey := range agentToPRs[ls.Repo] {
			addMatch(prKey)
		}
		if cwdBase != "" && cwdBase != ls.Repo {
			for _, prKey := range agentToPRs[cwdBase] {
				addMatch(prKey)
			}
		}
		if len(matched) == 0 {
			continue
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
		if len(ls.LinkedPRs) > 1 {
			sort.Strings(ls.LinkedPRs)
		}
	}

	// Also link any standalone coord jobs whose agent matches a pr-coord agent
	// (or whose label names a PR) even if no local agent session matched it.
	if len(jobs) > 0 {
		linkedJobIDs := make(map[string]bool, len(jobs))
		for _, ls := range sessions {
			for _, j := range ls.CoordJobs {
				linkedJobIDs[j.ID] = true
			}
		}
		for _, job := range jobs {
			if linkedJobIDs[job.ID] {
				continue
			}
			var matched map[string]bool
			addMatch := func(k string) {
				if matched == nil {
					matched = make(map[string]bool, 2)
				}
				matched[k] = true
			}
			for _, prKey := range agentToPRs[job.Agent] {
				addMatch(prKey)
			}
			if job.Repo != "" {
				for _, n := range extractPRNumbers(job.Label, job.Agent) {
					p := ensurePR(job.Repo, n)
					addMatch(p.Key)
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
	return prs
}

// BuildLinkedReport constructs the unified graph linking root agent sessions,
// subagents, agent-coord jobs, and pr-coord PRs for the window [now-sinceSec, now].
func (u *UsageTracker) BuildLinkedReport(sinceSec float64, filterAgent string, jobsDir string, prCoordDirs []string, now int64) LinkedUsageReport {
	if now <= 0 {
		now = int64(nowFn())
	}
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	fromTS := now - int64(sinceSec)
	filterAgent = strings.ToLower(strings.TrimSpace(filterAgent))

	u.mu.Lock()
	nodes, childToParent := u.snapshotLinkedNodesLocked(fromTS, filterAgent)
	u.mu.Unlock()

	// 1. Build session trees from active nodes.
	sessions := buildLinkedSessionTrees(nodes, childToParent)

	// 2. Link agent-coord jobs to overlapping sessions in the same repo/agent.
	jobs := loadLinkedCoordJobs(float64(fromTS), jobsDir)
	linkCoordJobsToSessions(sessions, jobs)

	// 3. Link pr-coord PRs <-> sessions & coord jobs.
	snaps := discoverPRCoordStates(prCoordDirs)
	prs := linkPRsToSessionsAndJobs(sessions, jobs, snaps)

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

	return LinkedUsageReport{
		SinceSec: sinceSec,
		Sessions: outSessions,
		PRs:      prs,
	}
}
