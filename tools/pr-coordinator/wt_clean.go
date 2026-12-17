package prcoord

// Archive small evidence files and remove explicitly named finished
// worktrees.

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const wtCleanDoc = "Archive small evidence files and remove explicitly named finished worktrees."

func init() { registerCommand("worktree-clean", wtCleanMain) }

func wtCleanGit(ctx context.Context, worktree string, args ...string) (string, error) {
	r, err := runCaptureIn(ctx, append([]string{"git", "-C", worktree}, args...), CmdOpts{Timeout: 180 * time.Second})
	if err != nil {
		return "", err
	}
	return r.Stdout, checkExit(r)
}

type wtCleanEntry struct {
	path  string
	parts []string
}

// wtCleanRegistered lists registered worktrees (resolved path -> porcelain
// fields) in git's order.
func wtCleanRegistered(ctx context.Context) ([]wtCleanEntry, error) {
	list, err := wtCleanGit(ctx, P.Checkout, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var out []wtCleanEntry
	for _, record := range strings.Split(list, "\x00\x00") {
		parts := strings.Split(record, "\x00")
		if !strings.HasPrefix(parts[0], "worktree ") {
			continue
		}
		path := Resolve(parts[0][len("worktree "):])
		replaced := false
		for i := range out {
			if out[i].path == path {
				out[i].parts, replaced = parts, true
			}
		}
		if !replaced {
			out = append(out, wtCleanEntry{path, parts})
		}
	}
	return out, nil
}

var wtCleanSuffixes = map[string]bool{".log": true, ".md": true, ".json": true, ".txt": true, ".xml": true}

// wtCleanSuffix is PurePath.suffix.
func wtCleanSuffix(name string) string {
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 {
		return ""
	}
	return name[i:]
}

// wtCleanArchive copies small evidence files from the worktree's output
// directory into DATA/archive/NAME.
func wtCleanArchive(worktree string) error {
	output := filepath.Join(worktree, P.Cfg.Cleanup.OutputDirectory)
	destination := filepath.Join(P.Data, "archive", filepath.Base(worktree))
	var files []string
	filepath.WalkDir(output, func(path string, d fs.DirEntry, err error) error {
		if err == nil && path != output {
			files = append(files, path)
		}
		return nil
	})
	for _, file := range files {
		if IsSymlink(file) || !IsFile(file) || !wtCleanSuffixes[wtCleanSuffix(filepath.Base(file))] {
			continue
		}
		fi, err := os.Stat(file)
		if err != nil {
			return err
		}
		if fi.Size() >= 1_000_000 {
			continue
		}
		rel, _ := filepath.Rel(output, file)
		target := filepath.Join(destination, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := wtCleanCopy2(file, target, fi); err != nil {
			return err
		}
	}
	return nil
}

// wtCleanCopy2 is shutil.copy2: contents, permission bits and times.
func wtCleanCopy2(src, dst string, fi os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); cerr == nil {
		cerr = err
	}
	if cerr != nil {
		return cerr
	}
	if err := os.Chmod(dst, fi.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}

// wtCleanGlob lists dir's entries, sorted, hidden names included.
func wtCleanGlob(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, filepath.Join(dir, e.Name()))
	}
	sort.Strings(out)
	return out
}

// wtCleanInboundLink returns a symlink in another worktree that points into
// worktree, or "".
func wtCleanInboundLink(worktree string, others []string) string {
	ignore := map[string]bool{".git": true, ".venv": true, "node_modules": true, ".pixi": true, "out": true, "target": true}
	for _, other := range others {
		for _, relative := range P.Cfg.Cleanup.LinkScanRoots {
			start := filepath.Join(other, relative)
			for _, entry := range wtCleanGlob(start) {
				if ignore[filepath.Base(entry)] {
					continue
				}
				candidates := []string{entry}
				if IsDir(entry) && !IsSymlink(entry) {
					children := wtCleanGlob(entry)
					candidates = append(candidates, children...)
					for _, child := range children {
						if IsDir(child) {
							candidates = append(candidates, wtCleanGlob(child)...)
						}
					}
				}
				for _, path := range candidates {
					if IsSymlink(path) && isRelativeTo(Resolve(path), worktree) {
						return path
					}
				}
			}
		}
	}
	return ""
}

func wtCleanMain(args []string) int {
	cl := newCommandLine("worktree-clean", "[PATH...]", wtCleanDoc)
	from := cl.String("from", "", "read one worktree path per line from `file`")
	apply := cl.Bool("apply", false, "remove eligible worktrees; default is a dry run")
	paths, err := cl.Parse(args)
	if err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	if err := wtClean(ctx, paths, *from, *apply); err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

func wtClean(ctx context.Context, paths []string, from string, apply bool) error {
	if from != "" {
		data, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		for _, line := range splitLines(string(data)) {
			if strings.TrimSpace(line) != "" {
				paths = append(paths, line)
			}
		}
	}
	entries, err := wtCleanRegistered(ctx)
	if err != nil {
		return err
	}
	registered := map[string]bool{}
	for _, e := range entries {
		registered[e.path] = true
	}
	train, err := trainRead()
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, row := range train {
		if row.Stage != "closed" && row.Stage != "merged" {
			active[Resolve(row.Worktree)] = true
		}
	}
	for _, path := range paths {
		worktree := resolvePath(path)
		if worktree == P.Checkout || !registered[worktree] || active[worktree] ||
			!isRelativeTo(worktree, P.Worktrees) || worktree == P.Worktrees {
			fmt.Fprintf(app.Stdout, "SKIP %s: not a finished managed worktree\n", worktree)
			continue
		}
		status, err := wtCleanGit(ctx, worktree, "status", "--porcelain", "--untracked-files=normal")
		if err != nil {
			return err
		}
		if strings.TrimSpace(status) != "" {
			fmt.Fprintf(app.Stdout, "SKIP %s: dirty\n", worktree)
			continue
		}
		head, err := wtCleanGit(ctx, worktree, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		containing, err := wtCleanGit(ctx, P.Checkout, "for-each-ref", "--contains", strings.TrimSpace(head), "refs/remotes")
		if err != nil {
			return err
		}
		if strings.TrimSpace(containing) == "" {
			fmt.Fprintf(app.Stdout, "SKIP %s: local head not reachable from a remote-tracking ref\n", worktree)
			continue
		}
		var others []string
		for _, e := range entries {
			if e.path != worktree {
				others = append(others, e.path)
			}
		}
		if link := wtCleanInboundLink(worktree, others); link != "" {
			fmt.Fprintf(app.Stdout, "SKIP %s: %s depends on it; relocate the shared input first\n", worktree, link)
			continue
		}
		if !apply {
			fmt.Fprintf(app.Stdout, "Would archive and remove %s\n", worktree)
			continue
		}
		if err := wtCleanArchive(worktree); err != nil {
			return err
		}
		if _, err := wtCleanGit(ctx, P.Checkout, "worktree", "remove", worktree); err != nil {
			return err
		}
		fmt.Fprintf(app.Stdout, "Removed %s\n", worktree)
	}
	return nil
}
