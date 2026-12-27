package meter

// Unified attribution linking coding-agent sessions, their subagents,
// agent-coord compute jobs, and pr-coord PR coordination state so users can
// trace token/cost/compute spend by session tree or by pull request.

import (
	"encoding/json"
	"math"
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
	Cwd     string     `json:"cwd,omitempty"`
	Repo    string     `json:"repo,omitempty"`
	FirstTS int64      `json:"first_ts,omitempty"`
	LastTS  int64      `json:"last_ts,omitempty"`
	Usage   TokenUsage `json:"usage"`
}

// LinkedCoordJob is an agent-coord job linked to a session or PR.
type LinkedCoordJob struct {
	ID           string  `json:"id"`
	Host         string  `json:"host,omitempty"`
	Agent        string  `json:"agent"`
	Label        string  `json:"label"`
	Repo         string  `json:"repo,omitempty"`
	Cores        float64 `json:"cores"`
	Mem          int64   `json:"mem"`
	RunSec       float64 `json:"run_sec"`
	EndedAt      int64   `json:"ended_at"`
	Why          string  `json:"why,omitempty"`
	ExitCode     *int    `json:"code,omitempty"`
	EnergyWh     float64 `json:"energy_wh,omitempty"`
	PowerCostUSD float64 `json:"power_cost_usd,omitempty"`
	Currency     string  `json:"currency,omitempty"`
}

// LinkedSession is a root coding-agent session enriched with its subagent tree,
// overlapping agent-coord compute jobs, and matched pr-coord PR keys.
type LinkedSession struct {
	Host           string           `json:"host,omitempty"`
	Kind           string           `json:"kind"`
	Session        string           `json:"session"`
	Repo           string           `json:"repo"`
	Cwd            string           `json:"cwd,omitempty"`
	Branch         string           `json:"branch,omitempty"`
	Model          string           `json:"model,omitempty"`
	Title          string           `json:"title,omitempty"`
	FirstTS        int64            `json:"first_ts"`
	LastTS         int64            `json:"last_ts"`
	OwnUsage       TokenUsage       `json:"own_usage"`
	SubagentCount  int              `json:"subagent_count"`
	SubagentUsage  TokenUsage       `json:"subagent_usage"`
	TotalUsage     TokenUsage       `json:"total_usage"`
	Subagents      []LinkedSubagent `json:"subagents,omitempty"`
	CoordJobCount  int              `json:"coord_job_count"`
	CoordCoreSec   float64          `json:"coord_core_sec,omitempty"`
	CoordOOMs      int              `json:"coord_ooms,omitempty"`
	CoordEnergyWh  float64          `json:"coord_energy_wh,omitempty"`
	CoordPowerCost float64          `json:"coord_power_cost,omitempty"`
	CoordCurrency  string           `json:"coord_currency,omitempty"`
	CoordJobs      []LinkedCoordJob `json:"coord_jobs,omitempty"`
	LinkedPRs      []string         `json:"linked_prs,omitempty"` // e.g. "agent-coord#64"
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
	CoordEnergyWh  float64    `json:"coord_energy_wh,omitempty"`
	CoordPowerCost float64    `json:"coord_power_cost,omitempty"`
	CoordCurrency  string     `json:"coord_currency,omitempty"`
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
			ID:           str(r["id"]),
			Agent:        str(r["as"]),
			Label:        str(r["lb"]),
			Repo:         str(r["repo"]),
			Cores:        fv(r["c"]),
			Mem:          int64(fv(r["m"])),
			RunSec:       fv(r["r"]),
			EndedAt:      int64(fv(r["t"])),
			Why:          str(r["why"]),
			EnergyWh:     fv(r["ew"]),
			PowerCostUSD: fv(r["cost"]),
			Currency:     str(r["cur"]),
		}
		if j.PowerCostUSD > 0 && j.Currency == "" {
			j.Currency = "$"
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

// cloneTokenUsage copies src for a report, without the estimate's record.
func cloneTokenUsage(src TokenUsage) TokenUsage {
	src.Est = nil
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
		subRepo := ""
		if sub.cwd != "" {
			subRepo = repoLabel(sub.cwd)
		}
		parent.Subagents = append(parent.Subagents, LinkedSubagent{
			Session: sub.sessionID, Model: sub.model,
			Cwd: sub.cwd, Repo: subRepo,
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

type sessionIntervalEntry struct {
	ls      *LinkedSession
	origIdx int
	firstTS int64
	lastTS  int64
}

type sessionIntervalIndex struct {
	entries         []sessionIntervalEntry
	prefixMaxLastTS []int64
}

func buildSessionIntervalIndex(entries []sessionIntervalEntry) sessionIntervalIndex {
	if len(entries) > 1 {
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].firstTS != entries[j].firstTS {
				return entries[i].firstTS < entries[j].firstTS
			}
			return entries[i].origIdx < entries[j].origIdx
		})
	}
	maxLast := make([]int64, len(entries))
	var curMax int64
	for i, e := range entries {
		if i == 0 || e.lastTS > curMax {
			curMax = e.lastTS
		}
		maxLast[i] = curMax
	}
	return sessionIntervalIndex{entries: entries, prefixMaxLastTS: maxLast}
}

func (idx sessionIntervalIndex) consider(
	jobStart, jobEnd, overlapSlack int64,
	bucketRank int,
	best **LinkedSession,
	bestOverlap *int64,
	bestBucketRank *int,
	bestOrigIdx *int,
) {
	if len(idx.entries) == 0 {
		return
	}
	hi := sort.Search(len(idx.entries), func(i int) bool {
		return idx.entries[i].firstTS > jobEnd+overlapSlack
	})
	if hi == 0 {
		return
	}
	minLast := jobStart - overlapSlack
	lo := sort.Search(hi, func(i int) bool {
		return idx.prefixMaxLastTS[i] >= minLast
	})
	for k := lo; k < hi; k++ {
		e := idx.entries[k]
		if e.lastTS < minLast {
			continue
		}
		ov := min(jobEnd, e.lastTS) - max(jobStart, e.firstTS)
		if *best == nil || ov > *bestOverlap ||
			(ov == *bestOverlap && (bucketRank < *bestBucketRank || (bucketRank == *bestBucketRank && e.origIdx < *bestOrigIdx))) {
			*best = e.ls
			*bestOverlap = ov
			*bestBucketRank = bucketRank
			*bestOrigIdx = e.origIdx
		}
	}
}

func linkCoordJobsToSessions(sessions []*LinkedSession, jobs []LinkedCoordJob) {
	if len(sessions) == 0 || len(jobs) == 0 {
		return
	}
	const overlapSlack = int64(300)
	byRepoRaw := make(map[string][]sessionIntervalEntry, min(len(sessions), 64))
	byCwdTailRaw := make(map[string][]sessionIntervalEntry)
	for i, ls := range sessions {
		entry := sessionIntervalEntry{
			ls:      ls,
			origIdx: i,
			firstTS: ls.FirstTS,
			lastTS:  ls.LastTS,
		}
		if ls.Repo != "" {
			byRepoRaw[ls.Repo] = append(byRepoRaw[ls.Repo], entry)
		}
		if sep := strings.LastIndexByte(ls.Cwd, filepath.Separator); sep >= 0 && sep+1 < len(ls.Cwd) {
			tail := ls.Cwd[sep+1:]
			if tail != "" && tail != ls.Repo {
				byCwdTailRaw[tail] = append(byCwdTailRaw[tail], entry)
			}
		}
	}

	byRepo := make(map[string]sessionIntervalIndex, len(byRepoRaw))
	for k, v := range byRepoRaw {
		byRepo[k] = buildSessionIntervalIndex(v)
	}
	byCwdTail := make(map[string]sessionIntervalIndex, len(byCwdTailRaw))
	for k, v := range byCwdTailRaw {
		byCwdTail[k] = buildSessionIntervalIndex(v)
	}

	var allIndex sessionIntervalIndex
	var allIndexBuilt bool
	getAllIndex := func() sessionIntervalIndex {
		if !allIndexBuilt {
			all := make([]sessionIntervalEntry, len(sessions))
			for i, ls := range sessions {
				all[i] = sessionIntervalEntry{ls: ls, origIdx: i, firstTS: ls.FirstTS, lastTS: ls.LastTS}
			}
			allIndex = buildSessionIntervalIndex(all)
			allIndexBuilt = true
		}
		return allIndex
	}

	for _, job := range jobs {
		jobStart := job.EndedAt - int64(job.RunSec)
		jobEnd := job.EndedAt
		var best *LinkedSession
		bestOverlap := int64(-1)
		bestBucketRank := 0
		bestOrigIdx := 0
		if job.Agent != "" && strings.IndexByte(job.Agent, filepath.Separator) >= 0 {
			// Rare multi-segment agent name: preserve exact suffix semantics using interval index.
			suffix := string(filepath.Separator) + job.Agent
			idx := getAllIndex()
			hi := sort.Search(len(idx.entries), func(i int) bool {
				return idx.entries[i].firstTS > jobEnd+overlapSlack
			})
			minLast := jobStart - overlapSlack
			lo := sort.Search(hi, func(i int) bool {
				return idx.prefixMaxLastTS[i] >= minLast
			})
			for k := lo; k < hi; k++ {
				e := idx.entries[k]
				if e.lastTS < minLast {
					continue
				}
				ls := e.ls
				repoMatch := (job.Repo != "" && ls.Repo == job.Repo) ||
					ls.Repo == job.Agent || strings.HasSuffix(ls.Cwd, suffix)
				if !repoMatch {
					continue
				}
				ov := min(jobEnd, e.lastTS) - max(jobStart, e.firstTS)
				if best == nil || ov > bestOverlap || (ov == bestOverlap && e.origIdx < bestOrigIdx) {
					best = ls
					bestOverlap = ov
					bestOrigIdx = e.origIdx
				}
			}
		} else {
			if job.Repo != "" {
				if idx, ok := byRepo[job.Repo]; ok {
					idx.consider(jobStart, jobEnd, overlapSlack, 0, &best, &bestOverlap, &bestBucketRank, &bestOrigIdx)
				}
			}
			if job.Agent != "" {
				if job.Agent != job.Repo {
					if idx, ok := byRepo[job.Agent]; ok {
						idx.consider(jobStart, jobEnd, overlapSlack, 1, &best, &bestOverlap, &bestBucketRank, &bestOrigIdx)
					}
				}
				if idx, ok := byCwdTail[job.Agent]; ok {
					idx.consider(jobStart, jobEnd, overlapSlack, 2, &best, &bestOverlap, &bestBucketRank, &bestOrigIdx)
				}
			}
		}
		if best != nil {
			best.CoordJobCount++
			best.CoordCoreSec += job.Cores * job.RunSec
			if job.Why == "oom" || job.Why == "memory-cap" {
				best.CoordOOMs++
			}
			if job.EnergyWh > 0 {
				best.CoordEnergyWh += job.EnergyWh
			}
			if job.PowerCostUSD > 0 {
				best.CoordPowerCost += job.PowerCostUSD
				if best.CoordCurrency == "" && job.Currency != "" {
					best.CoordCurrency = job.Currency
				}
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
			if ls.CoordEnergyWh > 0 {
				p.CoordEnergyWh += ls.CoordEnergyWh
			}
			if ls.CoordPowerCost > 0 {
				p.CoordPowerCost += ls.CoordPowerCost
				if p.CoordCurrency == "" && ls.CoordCurrency != "" {
					p.CoordCurrency = ls.CoordCurrency
				}
			}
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
				if job.EnergyWh > 0 {
					p.CoordEnergyWh += job.EnergyWh
				}
				if job.PowerCostUSD > 0 {
					p.CoordPowerCost += job.PowerCostUSD
					if p.CoordCurrency == "" && job.Currency != "" {
						p.CoordCurrency = job.Currency
					}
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

// ---------------------------------------------------------------- Bidirectional Session <-> Subagent <-> Job Attribution

// TuiSubagentJobMap holds deterministic attribution of a session's CoordJobs
// to specific subagents vs direct root-session jobs.
type TuiSubagentJobMap struct {
	BySubagent map[string][]LinkedCoordJob // subagent Session ID -> attributed jobs
	JobOwner   map[string]string           // job key (ID or fallback) -> subagent Session ID
	RootJobs   []LinkedCoordJob            // jobs directly under the root session
}

// TuiJobLinkedSubagent describes a specific subagent inside an associated
// session that owns or overlaps a coord job.
type TuiJobLinkedSubagent struct {
	Subagent  LinkedSubagent
	MatchKind string // "direct" or "overlap"
}

// TuiJobLinkedSession describes a LinkedSession (and any specific matching
// subagents inside it) associated with a TuiJobSummary.
type TuiJobLinkedSession struct {
	Session   LinkedSession
	Subagents []TuiJobLinkedSubagent
	MatchKind string // "direct" (LinkedCoordJob.ID == job.ID) or "overlap" (repo/agent + time overlap)
	Overlap   int64  // overlap seconds for deterministic ranking
}

func linkedCoordJobKey(j LinkedCoordJob, idx int) string {
	if j.ID != "" {
		return j.ID
	}
	return j.Label + "#" + strconv.Itoa(idx)
}

func linkedJobTimeBounds(j LinkedCoordJob, fallbackEnd int64) (startTS, endTS int64) {
	endTS = j.EndedAt
	if endTS <= 0 {
		endTS = fallbackEnd
	}
	runSec := j.RunSec
	if math.IsNaN(runSec) || math.IsInf(runSec, 0) || runSec < 0 {
		runSec = 0
	}
	startTS = endTS - int64(math.Round(runSec))
	if startTS > endTS {
		startTS = endTS
	}
	return startTS, endTS
}

func linkedSubagentBounds(sub LinkedSubagent) (lo, hi int64, valid bool) {
	lo, hi = sub.FirstTS, sub.LastTS
	if lo <= 0 && hi <= 0 {
		return 0, 0, false
	}
	if lo <= 0 {
		lo = hi
	}
	if hi <= 0 || hi < lo {
		hi = lo
	}
	return lo, hi, true
}

func subagentExplicitMatch(job LinkedCoordJob, sub LinkedSubagent, parent LinkedSession) bool {
	agent := strings.TrimSpace(job.Agent)
	if agent == "" {
		return false
	}
	subID := strings.TrimSpace(sub.Session)
	if subID != "" {
		if strings.EqualFold(agent, subID) {
			return true
		}
		// Match distinct subagent IDs embedded in agent names (e.g. worktree or swarm worker IDs).
		if len(subID) >= 6 && !strings.EqualFold(subID, parent.Session) {
			if strings.Contains(strings.ToLower(agent), strings.ToLower(subID)) {
				return true
			}
		}
		if len(agent) >= 6 &&
			!strings.EqualFold(agent, parent.Repo) &&
			!strings.EqualFold(agent, parent.Session) &&
			(parent.Cwd == "" || !strings.EqualFold(agent, filepath.Base(parent.Cwd))) {
			if strings.Contains(strings.ToLower(subID), strings.ToLower(agent)) {
				return true
			}
		}
	}
	// Distinct subagent worktree directory matching job.Agent.
	if sub.Cwd != "" {
		subBase := filepath.Base(sub.Cwd)
		parentBase := ""
		if parent.Cwd != "" {
			parentBase = filepath.Base(parent.Cwd)
		}
		if subBase != "" && !strings.EqualFold(subBase, parentBase) && !strings.EqualFold(subBase, parent.Repo) {
			if strings.EqualFold(agent, subBase) ||
				(strings.IndexByte(agent, filepath.Separator) >= 0 && strings.HasSuffix(sub.Cwd, string(filepath.Separator)+agent)) {
				return true
			}
		}
	}
	return false
}

const subagentTightSlack = int64(15)

func packSubagentGram6(s string) uint64 {
	return uint64(s[0]) |
		uint64(s[1])<<8 |
		uint64(s[2])<<16 |
		uint64(s[3])<<24 |
		uint64(s[4])<<32 |
		uint64(s[5])<<40
}

// attributeSingleJobToSubagent deterministically finds the single best
// LinkedSubagent owner for one LinkedCoordJob without attributing all other
// jobs in sess or allocating maps. Returns "" if the job belongs to root.
func attributeSingleJobToSubagent(job LinkedCoordJob, sess LinkedSession) string {
	if len(sess.Subagents) == 0 {
		return ""
	}
	jStart, jEnd := linkedJobTimeBounds(job, sess.LastTS)
	jMid := jStart + (jEnd-jStart)/2
	hasJobTime := jStart > 0 || jEnd > 0

	bestIdx := -1
	bestExplicit := false
	bestStrict := false
	bestOverlap := int64(math.MinInt64)
	bestSpan := int64(math.MaxInt64)
	bestMidDist := int64(math.MaxInt64)

	for si, sub := range sess.Subagents {
		if sub.Session == "" {
			continue
		}
		explicit := subagentExplicitMatch(job, sub, sess)
		sLo, sHi, hasSubTime := linkedSubagentBounds(sub)

		if !explicit && job.Repo != "" && sub.Repo != "" && sub.Repo != "unknown" && !strings.EqualFold(job.Repo, sub.Repo) {
			continue
		}

		strict := false
		ov := int64(0)
		span := int64(math.MaxInt64)
		midDist := int64(math.MaxInt64)
		if hasJobTime && hasSubTime {
			ov = min(jEnd, sHi) - max(jStart, sLo)
			span = sHi - sLo
			sMid := sLo + span/2
			d := jMid - sMid
			if d < 0 {
				d = -d
			}
			midDist = d
			strict = (jStart <= sHi && jEnd >= sLo)
			if !explicit && !strict {
				if jStart < sLo-subagentTightSlack || jEnd > sHi+subagentTightSlack {
					continue
				}
			}
		} else if !explicit {
			continue
		}

		better := false
		if bestIdx < 0 {
			better = true
		} else if explicit != bestExplicit {
			better = explicit
		} else if strict != bestStrict {
			better = strict
		} else if ov != bestOverlap {
			better = ov > bestOverlap
		} else if span != bestSpan {
			better = span < bestSpan
		} else if midDist != bestMidDist {
			better = midDist < bestMidDist
		} else if sub.Session < sess.Subagents[bestIdx].Session {
			better = true
		}

		if better {
			bestIdx = si
			bestExplicit = explicit
			bestStrict = strict
			bestOverlap = ov
			bestSpan = span
			bestMidDist = midDist
		}
	}
	if bestIdx < 0 {
		return ""
	}
	return sess.Subagents[bestIdx].Session
}

type subagentPrecomp struct {
	session      string
	subIDLower   string
	subRepoLower string // empty when sub.Repo == "" || sub.Repo == "unknown"
	cwd          string
	sLo          int64
	sHi          int64
	span         int64
	sMid         int64
	hasTime      bool
	allowE2      bool // len(subID) >= 6 && !EqualFold(subID, parent.Session)
}

// AssociateSessionJobsToSubagents deterministically nests each LinkedCoordJob
// under the specific LinkedSubagent that owns or most tightly overlaps it,
// keeping root-only / unmatched jobs directly under the parent session.
func AssociateSessionJobsToSubagents(sess LinkedSession) TuiSubagentJobMap {
	res := TuiSubagentJobMap{
		BySubagent: make(map[string][]LinkedCoordJob),
		JobOwner:   make(map[string]string),
	}
	if len(sess.CoordJobs) == 0 {
		return res
	}
	if len(sess.Subagents) == 0 {
		res.RootJobs = append(res.RootJobs, sess.CoordJobs...)
		return res
	}
	if len(sess.CoordJobs) == 1 {
		job := sess.CoordJobs[0]
		if ownerID := attributeSingleJobToSubagent(job, sess); ownerID != "" {
			res.BySubagent[ownerID] = append(res.BySubagent[ownerID], job)
			res.JobOwner[linkedCoordJobKey(job, 0)] = ownerID
		} else {
			res.RootJobs = append(res.RootJobs, job)
		}
		return res
	}

	parentSessLower := strings.ToLower(sess.Session)
	parentRepoLower := strings.ToLower(sess.Repo)
	parentBase := ""
	parentBaseLower := ""
	if sess.Cwd != "" {
		parentBase = filepath.Base(sess.Cwd)
		parentBaseLower = strings.ToLower(parentBase)
	}

	subs := make([]subagentPrecomp, 0, len(sess.Subagents))
	bySubIDLower := make(map[string][]int, len(sess.Subagents))
	var bySubBaseLower map[string][]int
	var byE2Prefix6 map[uint64][]int
	var e2ShortFallback []int
	var byE3Gram6 map[uint64][]int
	var cwdSepCands []int
	timed := make([]int, 0, len(sess.Subagents))

	for _, sub := range sess.Subagents {
		if sub.Session == "" {
			continue
		}
		idx := len(subs)
		subID := strings.TrimSpace(sub.Session)
		subIDLower := strings.ToLower(subID)
		subRepoLower := ""
		if sub.Repo != "" && sub.Repo != "unknown" {
			subRepoLower = strings.ToLower(sub.Repo)
		}
		sLo, sHi, hasTime := linkedSubagentBounds(sub)
		span := int64(math.MaxInt64)
		sMid := int64(0)
		if hasTime {
			span = sHi - sLo
			sMid = sLo + span/2
		}
		allowE2 := len(subID) >= 6 && !strings.EqualFold(subID, sess.Session)

		subs = append(subs, subagentPrecomp{
			session:      sub.Session,
			subIDLower:   subIDLower,
			subRepoLower: subRepoLower,
			cwd:          sub.Cwd,
			sLo:          sLo,
			sHi:          sHi,
			span:         span,
			sMid:         sMid,
			hasTime:      hasTime,
			allowE2:      allowE2,
		})
		if hasTime {
			timed = append(timed, idx)
		}
		if subIDLower != "" {
			bySubIDLower[subIDLower] = append(bySubIDLower[subIDLower], idx)
			if allowE2 {
				if len(subIDLower) >= 6 {
					if byE2Prefix6 == nil {
						byE2Prefix6 = make(map[uint64][]int, len(sess.Subagents))
					}
					g := packSubagentGram6(subIDLower[:6])
					byE2Prefix6[g] = append(byE2Prefix6[g], idx)
				} else {
					e2ShortFallback = append(e2ShortFallback, idx)
				}
			}
			if len(subIDLower) >= 6 {
				if byE3Gram6 == nil {
					byE3Gram6 = make(map[uint64][]int, len(sess.Subagents)*4)
				}
				for k := 0; k+6 <= len(subIDLower); k++ {
					g := packSubagentGram6(subIDLower[k : k+6])
					list := byE3Gram6[g]
					if len(list) == 0 || list[len(list)-1] != idx {
						byE3Gram6[g] = append(list, idx)
					}
				}
			}
		}
		if sub.Cwd != "" {
			subBase := filepath.Base(sub.Cwd)
			if subBase != "" && !strings.EqualFold(subBase, parentBase) && !strings.EqualFold(subBase, sess.Repo) {
				if bySubBaseLower == nil {
					bySubBaseLower = make(map[string][]int)
				}
				sbLower := strings.ToLower(subBase)
				bySubBaseLower[sbLower] = append(bySubBaseLower[sbLower], idx)
				cwdSepCands = append(cwdSepCands, idx)
			}
		}
	}

	if len(subs) == 0 {
		res.RootJobs = append(res.RootJobs, sess.CoordJobs...)
		return res
	}

	if len(timed) > 1 {
		sort.Slice(timed, func(i, j int) bool {
			if subs[timed[i]].sLo != subs[timed[j]].sLo {
				return subs[timed[i]].sLo < subs[timed[j]].sLo
			}
			return timed[i] < timed[j]
		})
	}
	maxHiPrefix := make([]int64, len(timed))
	var curMaxHi int64
	for i, idx := range timed {
		if i == 0 || subs[idx].sHi > curMaxHi {
			curMaxHi = subs[idx].sHi
		}
		maxHiPrefix[i] = curMaxHi
	}

	// Cache explicit matching subagent indices per distinct trimmed job.Agent.
	explicitCache := make(map[string][]int)
	seenMark := make([]int, len(subs))
	markGen := 0

	getExplicitCands := func(rawAgent string) []int {
		agent := strings.TrimSpace(rawAgent)
		if agent == "" {
			return nil
		}
		if cached, ok := explicitCache[agent]; ok {
			return cached
		}
		markGen++
		var matched []int
		add := func(idx int) {
			if seenMark[idx] != markGen {
				seenMark[idx] = markGen
				matched = append(matched, idx)
			}
		}
		agentLower := strings.ToLower(agent)
		// E1: exact case-insensitive subagent Session ID match.
		for _, idx := range bySubIDLower[agentLower] {
			add(idx)
		}
		// E4a: distinct subagent Cwd basename match.
		if bySubBaseLower != nil {
			for _, idx := range bySubBaseLower[agentLower] {
				add(idx)
			}
		}
		// E4b: multi-segment agent path suffix match.
		if len(cwdSepCands) > 0 && strings.IndexByte(agent, filepath.Separator) >= 0 {
			suffix := string(filepath.Separator) + agent
			for _, idx := range cwdSepCands {
				if strings.HasSuffix(subs[idx].cwd, suffix) {
					add(idx)
				}
			}
		}
		// E2: subID (>=6 bytes, != parent.Session) is a substring of agent.
		if len(byE2Prefix6) > 0 && len(agentLower) >= 6 {
			for k := 0; k+6 <= len(agentLower); k++ {
				if cands := byE2Prefix6[packSubagentGram6(agentLower[k:k+6])]; len(cands) > 0 {
					for _, idx := range cands {
						if seenMark[idx] != markGen && strings.Contains(agentLower, subs[idx].subIDLower) {
							add(idx)
						}
					}
				}
			}
		}
		for _, idx := range e2ShortFallback {
			if seenMark[idx] != markGen && strings.Contains(agentLower, subs[idx].subIDLower) {
				add(idx)
			}
		}
		// E3: agent (>=6 bytes, distinct from parent repo/session/cwd-base) is a substring of subID.
		if len(agent) >= 6 &&
			agentLower != parentRepoLower &&
			agentLower != parentSessLower &&
			(sess.Cwd == "" || agentLower != parentBaseLower) {
			if len(agentLower) >= 6 && len(byE3Gram6) > 0 {
				for _, idx := range byE3Gram6[packSubagentGram6(agentLower[:6])] {
					if seenMark[idx] != markGen && strings.Contains(subs[idx].subIDLower, agentLower) {
						add(idx)
					}
				}
			} else {
				for idx := range subs {
					if seenMark[idx] != markGen && subs[idx].subIDLower != "" && strings.Contains(subs[idx].subIDLower, agentLower) {
						add(idx)
					}
				}
			}
		}
		explicitCache[agent] = matched
		return matched
	}

	for i, job := range sess.CoordJobs {
		jStart, jEnd := linkedJobTimeBounds(job, sess.LastTS)
		jMid := jStart + (jEnd-jStart)/2
		hasJobTime := jStart > 0 || jEnd > 0

		bestIdx := -1
		bestStrict := false
		bestOverlap := int64(math.MinInt64)
		bestSpan := int64(math.MaxInt64)
		bestMidDist := int64(math.MaxInt64)

		considerCand := func(idx int, explicit bool) {
			sc := &subs[idx]
			strict := false
			ov := int64(0)
			span := int64(math.MaxInt64)
			midDist := int64(math.MaxInt64)
			if hasJobTime && sc.hasTime {
				ov = min(jEnd, sc.sHi) - max(jStart, sc.sLo)
				span = sc.span
				d := jMid - sc.sMid
				if d < 0 {
					d = -d
				}
				midDist = d
				strict = (jStart <= sc.sHi && jEnd >= sc.sLo)
				if !explicit && !strict {
					if jStart < sc.sLo-subagentTightSlack || jEnd > sc.sHi+subagentTightSlack {
						return
					}
				}
			} else if !explicit {
				return
			}
			better := false
			if bestIdx < 0 {
				better = true
			} else if strict != bestStrict {
				better = strict
			} else if ov != bestOverlap {
				better = ov > bestOverlap
			} else if span != bestSpan {
				better = span < bestSpan
			} else if midDist != bestMidDist {
				better = midDist < bestMidDist
			} else if sc.session < subs[bestIdx].session {
				better = true
			}
			if better {
				bestIdx = idx
				bestStrict = strict
				bestOverlap = ov
				bestSpan = span
				bestMidDist = midDist
			}
		}

		// Any explicit match strictly beats all non-explicit time-overlap matches.
		if expCands := getExplicitCands(job.Agent); len(expCands) > 0 {
			for _, idx := range expCands {
				considerCand(idx, true)
			}
		} else if hasJobTime && len(timed) > 0 {
			maxLo := jEnd + subagentTightSlack
			hi := sort.Search(len(timed), func(k int) bool {
				return subs[timed[k]].sLo > maxLo
			})
			if hi > 0 {
				minHi := jStart - subagentTightSlack
				lo := sort.Search(hi, func(k int) bool {
					return maxHiPrefix[k] >= minHi
				})
				jobRepoLower := ""
				if job.Repo != "" {
					jobRepoLower = strings.ToLower(job.Repo)
				}
				for k := lo; k < hi; k++ {
					idx := timed[k]
					sc := &subs[idx]
					if sc.sHi < minHi {
						continue
					}
					if jobRepoLower != "" && sc.subRepoLower != "" && jobRepoLower != sc.subRepoLower {
						continue
					}
					considerCand(idx, false)
				}
			}
		}

		if bestIdx >= 0 {
			ownerID := subs[bestIdx].session
			res.BySubagent[ownerID] = append(res.BySubagent[ownerID], job)
			res.JobOwner[linkedCoordJobKey(job, i)] = ownerID
		} else {
			res.RootJobs = append(res.RootJobs, job)
		}
	}
	return res
}

func tuiJobSummaryBounds(job TuiJobSummary) (startTS, endTS int64, valid bool) {
	endTS = job.EndTS
	if endTS <= 0 && job.Active {
		endTS = int64(nowFn())
	}
	startTS = job.StartTS
	if startTS <= 0 && endTS > 0 {
		if job.WallSec > 0 {
			startTS = endTS - int64(math.Ceil(job.WallSec))
		} else {
			startTS = endTS
		}
	}
	if endTS <= 0 && startTS > 0 {
		if job.WallSec > 0 {
			endTS = startTS + int64(math.Ceil(job.WallSec))
		} else {
			endTS = startTS
		}
	}
	if startTS <= 0 && endTS <= 0 {
		return 0, 0, false
	}
	if endTS < startTS {
		endTS = startTS
	}
	return startTS, endTS, true
}

func jobMatchesSessionRepoOrAgent(job TuiJobSummary, sess LinkedSession) bool {
	jobRepo := strings.TrimSpace(job.Repo)
	jobAgent := strings.TrimSpace(job.Agent)
	if jobRepo != "" && sess.Repo != "" && sess.Repo != "unknown" && strings.EqualFold(sess.Repo, jobRepo) {
		return true
	}
	synth := LinkedCoordJob{
		ID:    job.ID,
		Agent: job.Agent,
		Label: job.Label,
		Repo:  job.Repo,
	}
	if jobAgent != "" {
		if sess.Repo != "" && sess.Repo != "unknown" && strings.EqualFold(sess.Repo, jobAgent) {
			return true
		}
		if sess.Session != "" && strings.EqualFold(sess.Session, jobAgent) {
			return true
		}
		if sess.Cwd != "" {
			if strings.EqualFold(filepath.Base(sess.Cwd), jobAgent) {
				return true
			}
			if strings.IndexByte(jobAgent, filepath.Separator) >= 0 &&
				strings.HasSuffix(sess.Cwd, string(filepath.Separator)+jobAgent) {
				return true
			}
		}
		for _, sub := range sess.Subagents {
			if subagentExplicitMatch(synth, sub, sess) {
				return true
			}
			if sub.Session != "" && strings.EqualFold(sub.Session, jobAgent) {
				return true
			}
			if sub.Cwd != "" && strings.EqualFold(filepath.Base(sub.Cwd), jobAgent) {
				return true
			}
			if sub.Repo != "" && sub.Repo != "unknown" && strings.EqualFold(sub.Repo, jobAgent) {
				return true
			}
		}
	}
	if jobRepo != "" {
		for _, sub := range sess.Subagents {
			if sub.Repo != "" && sub.Repo != "unknown" && strings.EqualFold(sub.Repo, jobRepo) {
				return true
			}
		}
	}
	return false
}

func matchSubagentsForJob(job TuiJobSummary, jStart, jEnd int64, hasJobTime bool, sess LinkedSession, directOwnerID string) []TuiJobLinkedSubagent {
	if len(sess.Subagents) == 0 {
		return nil
	}
	synth := LinkedCoordJob{
		ID:      job.ID,
		Agent:   job.Agent,
		Label:   job.Label,
		Repo:    job.Repo,
		RunSec:  job.WallSec,
		EndedAt: jEnd,
	}
	var out []TuiJobLinkedSubagent
	seen := make(map[string]bool, len(sess.Subagents))
	for _, sub := range sess.Subagents {
		if sub.Session == "" || seen[sub.Session] {
			continue
		}
		if directOwnerID != "" && sub.Session == directOwnerID {
			seen[sub.Session] = true
			subCopy := sub
			subCopy.Usage = cloneTokenUsage(sub.Usage)
			out = append(out, TuiJobLinkedSubagent{Subagent: subCopy, MatchKind: "direct"})
			continue
		}
		if subagentExplicitMatch(synth, sub, sess) {
			seen[sub.Session] = true
			subCopy := sub
			subCopy.Usage = cloneTokenUsage(sub.Usage)
			out = append(out, TuiJobLinkedSubagent{Subagent: subCopy, MatchKind: "direct"})
			continue
		}
		if hasJobTime {
			if job.Repo != "" && sub.Repo != "" && sub.Repo != "unknown" && !strings.EqualFold(job.Repo, sub.Repo) {
				continue
			}
			if sLo, sHi, ok := linkedSubagentBounds(sub); ok {
				if jStart <= sHi && jEnd >= sLo {
					seen[sub.Session] = true
					subCopy := sub
					subCopy.Usage = cloneTokenUsage(sub.Usage)
					out = append(out, TuiJobLinkedSubagent{Subagent: subCopy, MatchKind: "overlap"})
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].MatchKind != out[j].MatchKind {
			return out[i].MatchKind == "direct"
		}
		if out[i].Subagent.Usage.Total() != out[j].Subagent.Usage.Total() {
			return out[i].Subagent.Usage.Total() > out[j].Subagent.Usage.Total()
		}
		return out[i].Subagent.Session < out[j].Subagent.Session
	})
	return out
}

// FindSessionsForJob performs reverse lookup from a TuiJobSummary to every
// associated LinkedSession (and matching LinkedSubagents inside it), matching
// by LinkedCoordJob.ID == job.ID first, then by Repo/Agent + [StartTS, EndTS]
// time overlap.
func FindSessionsForJob(job TuiJobSummary, sessions []LinkedSession) []TuiJobLinkedSession {
	if len(sessions) == 0 {
		return nil
	}
	const overlapSlack = int64(300)
	jStart, jEnd, hasJobTime := tuiJobSummaryBounds(job)

	var out []TuiJobLinkedSession
	for _, sess := range sessions {
		if job.Host != "" && sess.Host != "" && !fleetHostsMatch(job.Host, sess.Host) {
			continue
		}
		sFirst, sLast := sess.FirstTS, sess.LastTS
		for _, sub := range sess.Subagents {
			if sub.FirstTS > 0 && (sFirst == 0 || sub.FirstTS < sFirst) {
				sFirst = sub.FirstTS
			}
			if sub.LastTS > sLast {
				sLast = sub.LastTS
			}
		}
		if sFirst == 0 {
			sFirst = sLast
		}
		if sLast < sFirst {
			sLast = sFirst
		}
		hasSessTime := sFirst > 0 || sLast > 0

		directMatch := false
		ownerID := ""
		if job.ID != "" {
			for _, cj := range sess.CoordJobs {
				if cj.ID == job.ID {
					directMatch = true
					if owner := attributeSingleJobToSubagent(cj, sess); owner != "" {
						ownerID = owner
					}
				}
			}
		}

		if directMatch {
			ov := int64(0)
			if hasJobTime && hasSessTime {
				ov = min(jEnd, sLast) - max(jStart, sFirst)
			}
			out = append(out, TuiJobLinkedSession{
				Session:   sess,
				Subagents: matchSubagentsForJob(job, jStart, jEnd, hasJobTime, sess, ownerID),
				MatchKind: "direct",
				Overlap:   ov,
			})
			continue
		}

		// Secondary overlap match: Repo/Agent compatibility + [StartTS, EndTS] time overlap.
		if !hasJobTime || !hasSessTime {
			continue
		}
		if jEnd < sFirst-overlapSlack || jStart > sLast+overlapSlack {
			continue
		}
		if !jobMatchesSessionRepoOrAgent(job, sess) {
			continue
		}
		ov := min(jEnd, sLast) - max(jStart, sFirst)
		out = append(out, TuiJobLinkedSession{
			Session:   sess,
			Subagents: matchSubagentsForJob(job, jStart, jEnd, hasJobTime, sess, ""),
			MatchKind: "overlap",
			Overlap:   ov,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].MatchKind != out[j].MatchKind {
			return out[i].MatchKind == "direct"
		}
		if out[i].Overlap != out[j].Overlap {
			return out[i].Overlap > out[j].Overlap
		}
		if out[i].Session.TotalUsage.Total() != out[j].Session.TotalUsage.Total() {
			return out[i].Session.TotalUsage.Total() > out[j].Session.TotalUsage.Total()
		}
		if out[i].Session.LastTS != out[j].Session.LastTS {
			return out[i].Session.LastTS > out[j].Session.LastTS
		}
		if out[i].Session.Kind != out[j].Session.Kind {
			return out[i].Session.Kind < out[j].Session.Kind
		}
		return out[i].Session.Session < out[j].Session.Session
	})
	return out
}
