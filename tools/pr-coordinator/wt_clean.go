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
	"runtime"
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

// Prune generated trees before walking: small text fixtures are not run evidence.
func wtCleanGeneratedDir(name string) bool {
	switch name {
	case "tmp", "basetemp", "test-fixtures", "fake_30x", "ci-installer",
		"node_modules", ".pixi", ".venv", "venv", ".git", "__pycache__",
		".cache", ".pytest_cache", ".mypy_cache", ".ruff_cache", ".hypothesis",
		"gocache", "go-modules", "bld":
		return true
	}
	return strings.HasPrefix(name, "tmp-") || strings.HasPrefix(name, "pytest-") ||
		strings.HasPrefix(name, "popen-gw") || strings.HasSuffix(name, "-tmp")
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
			if d.IsDir() && wtCleanGeneratedDir(d.Name()) {
				return filepath.SkipDir
			}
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

var wtCleanIgnoreDirs = map[string]bool{
	".git": true, ".venv": true, "node_modules": true, ".pixi": true, "out": true, "target": true,
}

type wtSymlink struct {
	path   string
	target string
}

// wtScanWorktreeSymlinks collects symlinks up to 3 levels deep under each
// LinkScanRoot of wt in deterministic sorted order, using DirEntry.Type() so
// regular files require zero stat/lstat syscalls.
func wtScanWorktreeSymlinks(wt string) []wtSymlink {
	var links []wtSymlink
	for _, relative := range P.Cfg.Cleanup.LinkScanRoots {
		start := filepath.Join(wt, relative)
		entries, err := os.ReadDir(start)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if wtCleanIgnoreDirs[e.Name()] {
				continue
			}
			entryPath := filepath.Join(start, e.Name())
			typ := e.Type()
			if typ&fs.ModeSymlink != 0 {
				links = append(links, wtSymlink{path: entryPath, target: Resolve(entryPath)})
				continue
			}
			if !typ.IsDir() {
				continue
			}
			children, err := os.ReadDir(entryPath)
			if err != nil {
				continue
			}
			var subdirs []string
			for _, child := range children {
				childPath := filepath.Join(entryPath, child.Name())
				ctyp := child.Type()
				if ctyp&fs.ModeSymlink != 0 {
					links = append(links, wtSymlink{path: childPath, target: Resolve(childPath)})
					if IsDir(childPath) {
						subdirs = append(subdirs, childPath)
					}
				} else if ctyp.IsDir() {
					subdirs = append(subdirs, childPath)
				}
			}
			for _, sub := range subdirs {
				grandchildren, err := os.ReadDir(sub)
				if err != nil {
					continue
				}
				for _, gc := range grandchildren {
					if gc.Type()&fs.ModeSymlink != 0 {
						gcPath := filepath.Join(sub, gc.Name())
						links = append(links, wtSymlink{path: gcPath, target: Resolve(gcPath)})
					}
				}
			}
		}
	}
	return links
}

type wtSymlinkIndex struct {
	owners []string
	links  [][]wtSymlink
}

func newWTSymlinkIndex(entries []wtCleanEntry) *wtSymlinkIndex {
	idx := &wtSymlinkIndex{
		owners: make([]string, len(entries)),
		links:  make([][]wtSymlink, len(entries)),
	}
	for i, e := range entries {
		idx.owners[i] = e.path
	}
	workers := max(1, min(runtime.GOMAXPROCS(0), 8))
	_ = parallel(len(entries), min(len(entries), workers), func(i int) error {
		idx.links[i] = wtScanWorktreeSymlinks(idx.owners[i])
		return nil
	})
	return idx
}

func (idx *wtSymlinkIndex) inboundLink(worktree string, removed map[string]bool) string {
	for i, owner := range idx.owners {
		if owner == worktree || removed[owner] {
			continue
		}
		for _, link := range idx.links[i] {
			if isRelativeTo(link.target, worktree) {
				return link.path
			}
		}
	}
	return ""
}

// wtCleanInboundLink returns a symlink in another worktree that points into
// worktree, or "".
func wtCleanInboundLink(worktree string, others []string) string {
	for _, other := range others {
		for _, link := range wtScanWorktreeSymlinks(other) {
			if isRelativeTo(link.target, worktree) {
				return link.path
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
	var symlinkIdx *wtSymlinkIndex
	removed := map[string]bool{}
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
		if symlinkIdx == nil {
			symlinkIdx = newWTSymlinkIndex(entries)
		}
		if link := symlinkIdx.inboundLink(worktree, removed); link != "" {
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
		removed[worktree] = true
		fmt.Fprintf(app.Stdout, "Removed %s\n", worktree)
	}
	return nil
}
