package main

// Prepare a local branch checkout without replacing local commits
// (worktrees.py).
//
// Certification always uses pr-coord's own worktree, so preparing
// environments and inputs never touches an implementer's checkout. When the PR
// branch is already checked out elsewhere, the certification worktree shares
// that branch (the project's certifier requires the branch to be checked out)
// but never moves it.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// worktreesIsCertTree reports whether path matches paths.cert_pattern.
func worktreesIsCertTree(path string) bool {
	rel, err := filepath.Rel(Resolve(P.Worktrees), Resolve(path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	rel = filepath.ToSlash(rel)
	pattern := filepath.ToSlash(filepath.Clean(PyStr(P.Get("paths", "cert_pattern", "wt-cert{pr}"))))
	regex := strings.ReplaceAll(regexp.QuoteMeta(pattern), regexp.QuoteMeta("{pr}"), `\d+`)
	return regexp.MustCompile(`\A(?:` + regex + `)\z`).MatchString(rel)
}

// worktreesGit runs git -C WT ARGS (check=True) and strips newlines.
func worktreesGit(wt string, args ...string) string {
	out := Run(append([]string{"git", "-C", wt}, args...), RunOpts{Capture: true, Check: true, Timeout: 180}).Stdout
	return strings.Trim(out, "\n")
}

type worktreeEntry struct {
	path   string
	branch *string
}

// worktreesBranches maps each registered worktree to its branch ref (nil
// if detached), in git's order.
func worktreesBranches() []worktreeEntry {
	var trees []worktreeEntry
	for _, entry := range strings.Split(worktreesGit(P.Checkout, "worktree", "list", "--porcelain", "-z"), "\x00\x00") {
		fields := strings.Split(entry, "\x00")
		if !strings.HasPrefix(fields[0], "worktree ") {
			continue
		}
		var branch *string
		for _, f := range fields {
			if strings.HasPrefix(f, "branch ") {
				b := f[7:]
				branch = &b
				break
			}
		}
		path := Resolve(strings.TrimPrefix(fields[0], "worktree "))
		replaced := false
		for i := range trees {
			if trees[i].path == path {
				trees[i].branch, replaced = branch, true
			}
		}
		if !replaced {
			trees = append(trees, worktreeEntry{path, branch})
		}
	}
	return trees
}

func worktreesAdd(wt, branch, remoteRef string, shared bool) {
	if Exists(wt) || IsSymlink(wt) {
		panic(ValueError("worktree destination already exists: " + wt))
	}
	if worktreesGit(P.Checkout, "branch", "--list", branch) != "" {
		// --force lets the certification worktree share a branch checked out elsewhere.
		args := []string{"worktree", "add", "-q"}
		if shared {
			args = append(args, "--force")
		}
		worktreesGit(P.Checkout, append(args, wt, branch)...)
	} else {
		worktreesGit(P.Checkout, "worktree", "add", "-q", "--track", "-b", branch, wt, remoteRef)
	}
}

func worktreesPreparedTipPath(pr int) string {
	return filepath.Join(P.Data, "cert-worktrees", fmt.Sprintf("%d.json", pr))
}

func worktreesRecordPreparedTip(pr int, wt, sha string) {
	path := worktreesPreparedTipPath(pr)
	MkdirMode(filepath.Dir(path), 0o700, true, true)
	Save(path, NewMap("worktree", wt, "tip", sha))
}

// worktreesRestoreMovedBranch updates wt's files when another worktree moved
// their shared branch to sha. Only a checkout whose index and files still
// hold the tip pr-coord last prepared there is updated, and only once the
// shared branch reached a newly published head; the ref is never moved.
func worktreesRestoreMovedBranch(pr int, wt, sha string) {
	prepared := LoadMap(worktreesPreparedTipPath(pr))
	tip := ""
	if prepared.Get("worktree") == wt {
		tip = prepared.Str("tip")
	}
	if tip == "" || tip == sha || worktreesGit(wt, "rev-parse", "HEAD") != sha {
		return
	}
	if worktreesGit(wt, "ls-files", "--others", "--exclude-standard") != "" {
		return
	}
	if Run([]string{"git", "-C", wt, "diff", "--quiet"}, RunOpts{}).Code != 0 {
		return
	}
	if worktreesGit(wt, "write-tree") == worktreesGit(wt, "rev-parse", tip+"^{tree}") {
		worktreesGit(wt, "reset", "-q", "--hard")
	}
}

// worktreesPrepare returns the worktree for pr ("cert" or "train" kind).
func worktreesPrepare(pr int, info *Map, kind string) string {
	sha, branch := info.Str("headRefOid"), info.Str("headRefName")
	remoteRef := fmt.Sprintf("refs/remotes/%s/%s", P.Remote, branch)
	branchRef := "refs/heads/" + branch
	worktreesGit(P.Checkout, "fetch", "-q", P.Remote, "+"+branchRef+":"+remoteRef)
	if worktreesGit(P.Checkout, "rev-parse", remoteRef) != sha {
		panic(ValueError("published head changed while fetching; retry"))
	}
	trees := worktreesBranches()
	refOf := func(path string) (*string, bool) {
		for _, t := range trees {
			if t.path == path {
				return t.branch, true
			}
		}
		return nil, false
	}
	var others []string
	var wt string
	if kind == "cert" {
		wt = Resolve(P.Worktree(pr, "cert"))
		for _, t := range trees {
			if t.branch != nil && *t.branch == branchRef && t.path != wt {
				others = append(others, t.path)
			}
		}
		if len(others) > 0 && worktreesGit(P.Checkout, "rev-parse", branchRef) != sha {
			panic(ValueError(fmt.Sprintf("%s in %s is not at the published head; not certifying", branch, others[0])))
		}
		ref, registered := refOf(wt)
		switch {
		case !registered:
			worktreesAdd(wt, branch, remoteRef, len(others) > 0)
			fmt.Fprintf(app.Stdout, "PR #%d: prepared %s worktree %s at %s\n", pr, kind, wt, sha[:min(9, len(sha))])
		case ref == nil || *ref != branchRef:
			panic(ValueError(fmt.Sprintf("certification worktree is not on %s: %s", branch, wt)))
		default:
			worktreesRestoreMovedBranch(pr, wt, sha)
		}
	} else {
		// Never train in a certification worktree: a fast-forward in the
		// implementer's or a training checkout keeps its files in step, and a
		// certification worktree catches up when its shared branch moves.
		var holders []string
		sharedCert := false
		for _, t := range trees {
			if t.branch != nil && *t.branch == branchRef {
				if worktreesIsCertTree(t.path) {
					sharedCert = true
				} else {
					holders = append(holders, t.path)
				}
			}
		}
		if len(holders) > 0 {
			wt = holders[0]
		} else {
			wt = P.Worktree(pr, kind)
			worktreesAdd(wt, branch, remoteRef, sharedCert)
			fmt.Fprintf(app.Stdout, "PR #%d: prepared %s worktree %s at %s\n", pr, kind, wt, sha[:min(9, len(sha))])
		}
	}
	if wt == P.Checkout || worktreesGit(wt, "status", "--porcelain") != "" {
		panic(ValueError("refusing to use primary checkout or dirty worktree: " + wt))
	}
	if worktreesGit(wt, "rev-parse", "HEAD") != sha {
		if kind == "cert" && len(others) > 0 {
			panic(ValueError(fmt.Sprintf("%s in %s is not at the published head; not certifying", branch, others[0])))
		}
		worktreesGit(wt, "merge", "--ff-only", sha)
		if worktreesGit(wt, "rev-parse", "HEAD") != sha {
			panic(ValueError("worktree contains unpushed commits: " + wt))
		}
	}
	if kind == "cert" {
		worktreesRecordPreparedTip(pr, wt, sha)
	}
	return wt
}
