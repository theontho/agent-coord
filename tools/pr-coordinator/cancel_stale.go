package main

// Cancel stale work when a PR's head moves: hosted pull_request runs and
// local certification jobs (cancel_stale.py).
//
// Runs every minute from collect_loop.sh. Skips `priority` (human
// collaborator) PRs entirely; a collaborator's runs are never cancelled.
// Merge-group runs are never touched.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func init() { registerCommand("cancel-stale", cancelStaleMain) }

// cancelStaleRun returns stdout of a successful command, else "".
func cancelStaleRun(cmd []string) string {
	r := Run(cmd, RunOpts{Capture: true})
	if r.Code == 0 {
		return r.Stdout
	}
	return ""
}

func cancelStaleLog(msg string) { Run(CLI("log", msg), RunOpts{}) }

// cancelStaleKey makes a Python-equality dict key for PR numbers.
func cancelStaleKey(v any) string {
	if f, ok := AsFloat(v); ok && IsNumber(v) {
		return "n:" + PyFloatRepr(f)
	}
	return "r:" + PyRepr(v)
}

func cancelStaleLoads(text, fallback string) any {
	if text == "" {
		text = fallback
	}
	v, err := JSONLoadsString(text)
	if err != nil {
		panic(err)
	}
	return v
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
	repo := P.Repo
	prs := cancelStaleLoads(cancelStaleRun(GhArgv("pr", "list", "--state", "open", "--limit", "100", "--json",
		"number,headRefName,headRefOid,labels,author,isCrossRepository")), "[]")
	heads := map[string]*Map{}
	var headOrder []string
	for _, x := range asList(prs) {
		p, _ := x.(*Map)
		author, _ := p.Get("author").(*Map)
		if author.Get("login") != P.Owner || Truthy(p.Get("isCrossRepository")) {
			continue
		}
		skip := false
		for _, l := range IdxList(p, "labels") {
			name := Idx(l, "name")
			if name == P.Priority || name == P.LandAsap || name == P.HandsOff {
				skip = true
			}
		}
		if skip {
			continue
		}
		branch := IdxStr(p, "headRefName")
		if _, ok := heads[branch]; !ok {
			headOrder = append(headOrder, branch)
		}
		heads[branch] = p
	}
	// 1. hosted pull_request runs on an old head of the same branch
	for _, status := range []string{"queued", "in_progress"} {
		data := cancelStaleLoads(cancelStaleRun(GhArgv("api",
			fmt.Sprintf("repos/%s/actions/runs?event=pull_request&status=%s&per_page=100", repo, status))), "{}")
		m, _ := data.(*Map)
		for _, x := range asList(m.GetOr("workflow_runs", []any{})) {
			r, _ := x.(*Map)
			p := heads[PyStr(Idx(r, "head_branch"))]
			if p == nil {
				continue
			}
			headRepo, _ := r.Get("head_repository").(*Map)
			if strings.ToLower(PyStr(headRepo.GetOr("full_name", ""))) != strings.ToLower(repo) ||
				PyEqual(Idx(r, "head_sha"), Idx(p, "headRefOid")) {
				continue
			}
			id := PyStr(Idx(r, "id"))
			if Run(GhArgv("run", "cancel", id), RunOpts{Capture: true}).Code == 0 {
				headSHA := IdxStr(r, "head_sha")
				cancelStaleLog(fmt.Sprintf("stale: cancelled run %s (%s) for #%s old head %s",
					id, PyStr(Idx(r, "name")), PyStr(Idx(p, "number")), headSHA[:min(9, len(headSHA))]))
			}
		}
	}
	// 2. local certification jobs still running for a superseded head
	byNumber := map[string]*Map{}
	for _, branch := range headOrder {
		p := heads[branch]
		byNumber[cancelStaleKey(Idx(p, "number"))] = p
	}
	certs := asList(LoadMap(filepath.Join(P.Data, "state.json")).GetOr("certs", []any{}))
	type proc struct {
		pid, parent int
		args        string
	}
	var table []proc
	for _, x := range splitLines(cancelStaleRun([]string{"ps", "-eo", "pid=,ppid=,args="})) {
		parts := cancelStaleSplit(x)
		if len(parts) == 3 {
			table = append(table, proc{PyInt(parts[0]), PyInt(parts[1]), parts[2]})
		}
	}
	stopped := map[int]bool{}
	for _, x := range certs {
		c, _ := x.(*Map)
		p := byNumber[cancelStaleKey(Idx(c, "pr"))]
		prefix := "~"
		if s := c.Get("sha"); Truthy(s) {
			prefix = PyStr(s)
		}
		if c.Get("status") != "running" || p == nil || strings.HasPrefix(IdxStr(p, "headRefOid"), prefix) {
			continue
		}
		// only cancel when the certified commit is an ancestor of the new head (the head moved on)
		main := P.Checkout
		Run([]string{"git", "-C", main, "fetch", "-q", P.Remote, fmt.Sprintf("pull/%s/head", PyStr(Idx(c, "pr")))}, RunOpts{Capture: true})
		if Run([]string{"git", "-C", main, "merge-base", "--is-ancestor", PyStr(Idx(c, "sha")), IdxStr(p, "headRefOid")}, RunOpts{Capture: true}).Code != 0 {
			continue
		}
		root := reconcileCertPid(c, false)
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
		matches := remoteStrings(P.Get("certification", "cancel_process_matches", []any{}))
		for _, t := range table {
			if stopped[t.pid] || !family[t.pid] {
				continue
			}
			matched := false
			for _, token := range matches {
				if strings.Contains(t.args, token) {
					matched = true
				}
			}
			if !matched {
				continue
			}
			// the controller marks the status `error` and cleans up the worker
			if process, err := os.FindProcess(t.pid); err == nil && process.Signal(sigTERM) == nil {
				stopped[t.pid] = true
				headOid := IdxStr(p, "headRefOid")
				cancelStaleLog(fmt.Sprintf("stale: stopped %s certification of #%s at %s (head is now %s)",
					PyStr(Idx(c, "target")), PyStr(Idx(c, "pr")), PyStr(Idx(c, "sha")), headOid[:min(9, len(headOid))]))
			}
		}
	}
	return 0
}
