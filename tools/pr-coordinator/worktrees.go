package prcoord

// Prepare a local branch checkout without replacing local commits.
//
// Certification always uses pr-coord's own worktree, so preparing
// environments and inputs never touches an implementer's checkout. When the PR
// branch is already checked out elsewhere, the certification worktree shares
// that branch (the project's certifier requires the branch to be checked out)
// but never moves it.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// worktreesIsCertTree reports whether path matches paths.cert_pattern.
func worktreesIsCertTree(path string) bool {
	rel, err := filepath.Rel(Resolve(P.Worktrees), Resolve(path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	rel = filepath.ToSlash(rel)
	pattern := filepath.ToSlash(filepath.Clean(P.Cfg.Paths.CertPattern))
	regex := strings.ReplaceAll(regexp.QuoteMeta(pattern), regexp.QuoteMeta("{pr}"), `\d+`)
	return regexp.MustCompile(`\A(?:` + regex + `)\z`).MatchString(rel)
}

// worktreesGit runs git -C WT ARGS and returns its output without
// surrounding newlines; a nonzero exit is an *ExitError.
func worktreesGit(ctx context.Context, wt string, args ...string) (string, error) {
	r, err := runCaptureIn(ctx, append([]string{"git", "-C", wt}, args...), CmdOpts{Timeout: 180 * time.Second})
	if err != nil {
		return "", err
	}
	return strings.Trim(r.Stdout, "\n"), checkExit(r)
}

type worktreeEntry struct {
	path   string
	branch string // a ref; "" when detached
}

// worktreesBranches lists the registered worktrees and their branches, in
// git's order.
func worktreesBranches(ctx context.Context) ([]worktreeEntry, error) {
	out, err := worktreesGit(ctx, P.Checkout, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var trees []worktreeEntry
	for _, entry := range strings.Split(out, "\x00\x00") {
		fields := strings.Split(entry, "\x00")
		if !strings.HasPrefix(fields[0], "worktree ") {
			continue
		}
		branch := ""
		for _, f := range fields {
			if b, ok := strings.CutPrefix(f, "branch "); ok {
				branch = b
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
	return trees, nil
}

func worktreesAdd(ctx context.Context, wt, branch, remoteRef string, shared bool) error {
	if Exists(wt) || IsSymlink(wt) {
		return errors.New("worktree destination already exists: " + wt)
	}
	listed, err := worktreesGit(ctx, P.Checkout, "branch", "--list", branch)
	if err != nil {
		return err
	}
	if listed != "" {
		// --force lets the certification worktree share a branch checked out elsewhere.
		args := []string{"worktree", "add", "-q"}
		if shared {
			args = append(args, "--force")
		}
		_, err = worktreesGit(ctx, P.Checkout, append(args, wt, branch)...)
	} else {
		_, err = worktreesGit(ctx, P.Checkout, "worktree", "add", "-q", "--track", "-b", branch, wt, remoteRef)
	}
	return err
}

// preparedTip is DATA/cert-worktrees/PR.json: the tip pr-coord last
// prepared in the PR's certification worktree.
type preparedTip struct {
	Worktree string `json:"worktree"`
	Tip      string `json:"tip"`
}

func worktreesPreparedTipPath(pr int) string {
	return filepath.Join(P.Data, "cert-worktrees", fmt.Sprintf("%d.json", pr))
}

func worktreesRecordPreparedTip(pr int, wt, sha string) error {
	path := worktreesPreparedTipPath(pr)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return state.WriteJSON(path, preparedTip{Worktree: wt, Tip: sha})
}

// worktreesRestoreMovedBranch updates wt's files when another worktree moved
// their shared branch to sha. Only a checkout whose index and files still
// hold the tip pr-coord last prepared there is updated, and only once the
// shared branch reached a newly published head; the ref is never moved.
func worktreesRestoreMovedBranch(ctx context.Context, pr int, wt, sha string) error {
	var prepared preparedTip
	if state.ReadJSON(worktreesPreparedTipPath(pr), &prepared) != nil || prepared.Worktree != wt {
		return nil
	}
	tip := prepared.Tip
	if tip == "" || tip == sha {
		return nil
	}
	if head, err := worktreesGit(ctx, wt, "rev-parse", "HEAD"); err != nil || head != sha {
		return err
	}
	if untracked, err := worktreesGit(ctx, wt, "ls-files", "--others", "--exclude-standard"); err != nil || untracked != "" {
		return err
	}
	diff, err := runCaptureIn(ctx, []string{"git", "-C", wt, "diff", "--quiet"}, CmdOpts{})
	if err != nil || diff.Code != 0 {
		return err
	}
	index, err := worktreesGit(ctx, wt, "write-tree")
	if err != nil {
		return err
	}
	tree, err := worktreesGit(ctx, wt, "rev-parse", tip+"^{tree}")
	if err != nil || index != tree {
		return err
	}
	_, err = worktreesGit(ctx, wt, "reset", "-q", "--hard")
	return err
}

// prepareWorktree returns the PR's worktree of kind "cert" or "train" at
// its published head and branch.
func prepareWorktree(ctx context.Context, pr int, sha, branch, kind string) (string, error) {
	remoteRef := fmt.Sprintf("refs/remotes/%s/%s", P.Remote, branch)
	branchRef := "refs/heads/" + branch
	if _, err := worktreesGit(ctx, P.Checkout, "fetch", "-q", P.Remote, "+"+branchRef+":"+remoteRef); err != nil {
		return "", err
	}
	if published, err := worktreesGit(ctx, P.Checkout, "rev-parse", remoteRef); err != nil {
		return "", err
	} else if published != sha {
		return "", errors.New("published head changed while fetching; retry")
	}
	trees, err := worktreesBranches(ctx)
	if err != nil {
		return "", err
	}
	var others []string
	var wt string
	if kind == "cert" {
		wt = Resolve(P.Worktree(pr, "cert"))
		registered := false
		ref := ""
		for _, t := range trees {
			if t.branch == branchRef && t.path != wt {
				others = append(others, t.path)
			}
			if t.path == wt && !registered {
				registered, ref = true, t.branch
			}
		}
		if len(others) > 0 {
			local, err := worktreesGit(ctx, P.Checkout, "rev-parse", branchRef)
			if err != nil {
				return "", err
			}
			if local != sha {
				return "", fmt.Errorf("%s in %s is not at the published head; not certifying", branch, others[0])
			}
		}
		switch {
		case !registered:
			if err := worktreesAdd(ctx, wt, branch, remoteRef, len(others) > 0); err != nil {
				return "", err
			}
			fmt.Fprintf(app.Stdout, "PR #%d: prepared %s worktree %s at %s\n", pr, kind, wt, sha[:min(9, len(sha))])
		case ref != branchRef:
			return "", fmt.Errorf("certification worktree is not on %s: %s", branch, wt)
		default:
			if err := worktreesRestoreMovedBranch(ctx, pr, wt, sha); err != nil {
				return "", err
			}
		}
	} else {
		// Never train in a certification worktree: a fast-forward in the
		// implementer's or a training checkout keeps its files in step, and a
		// certification worktree catches up when its shared branch moves.
		var holders []string
		sharedCert := false
		for _, t := range trees {
			if t.branch == branchRef {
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
			if err := worktreesAdd(ctx, wt, branch, remoteRef, sharedCert); err != nil {
				return "", err
			}
			fmt.Fprintf(app.Stdout, "PR #%d: prepared %s worktree %s at %s\n", pr, kind, wt, sha[:min(9, len(sha))])
		}
	}
	if wt == P.Checkout {
		return "", errors.New("refusing to use primary checkout or dirty worktree: " + wt)
	}
	if status, err := worktreesGit(ctx, wt, "status", "--porcelain"); err != nil {
		return "", err
	} else if status != "" {
		return "", errors.New("refusing to use primary checkout or dirty worktree: " + wt)
	}
	head, err := worktreesGit(ctx, wt, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if head != sha {
		if kind == "cert" && len(others) > 0 {
			return "", fmt.Errorf("%s in %s is not at the published head; not certifying", branch, others[0])
		}
		if _, err := worktreesGit(ctx, wt, "merge", "--ff-only", sha); err != nil {
			return "", err
		}
		if head, err = worktreesGit(ctx, wt, "rev-parse", "HEAD"); err != nil {
			return "", err
		} else if head != sha {
			return "", errors.New("worktree contains unpushed commits: " + wt)
		}
	}
	if kind == "cert" {
		if err := worktreesRecordPreparedTip(pr, wt, sha); err != nil {
			return "", err
		}
	}
	return wt, nil
}
