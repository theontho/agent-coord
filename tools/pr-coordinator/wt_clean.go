package main

// Archive small evidence files and remove explicitly named finished
// worktrees (wt_clean.py).

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const wtCleanDoc = "Archive small evidence files and remove explicitly named finished worktrees."

func init() { registerCommand("worktree-clean", wtCleanMain) }

func wtCleanGit(worktree string, args ...string) string {
	return Run(append([]string{"git", "-C", worktree}, args...), RunOpts{Check: true, Capture: true, Timeout: 180}).Stdout
}

type wtCleanEntry struct {
	path  string
	parts []string
}

// wtCleanRegistered lists registered worktrees (resolved path -> porcelain
// fields) in git's order.
func wtCleanRegistered() []wtCleanEntry {
	var out []wtCleanEntry
	for _, record := range strings.Split(wtCleanGit(P.Checkout, "worktree", "list", "--porcelain", "-z"), "\x00\x00") {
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
	return out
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
func wtCleanArchive(worktree string) {
	output := filepath.Join(worktree, PyStr(P.Get("cleanup", "output_directory", "out")))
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
			panic(FromOSError(err, file))
		}
		if fi.Size() >= 1_000_000 {
			continue
		}
		rel, _ := filepath.Rel(output, file)
		target := filepath.Join(destination, rel)
		MkdirMode(filepath.Dir(target), 0o700, true, true)
		wtCleanCopy2(file, target, fi)
	}
}

// wtCleanCopy2 is shutil.copy2: contents, permission bits and times.
func wtCleanCopy2(src, dst string, fi os.FileInfo) {
	in, err := os.Open(src)
	if err != nil {
		panic(FromOSError(err, src))
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o666)
	if err != nil {
		panic(FromOSError(err, dst))
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); cerr == nil {
		cerr = err
	}
	Check(cerr)
	Check(os.Chmod(dst, fi.Mode().Perm()))
	Check(os.Chtimes(dst, fi.ModTime(), fi.ModTime()))
}

// wtCleanGlob is Path.glob("*") (sorted; hidden names included).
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
		for _, relative := range remoteStrings(P.Get("cleanup", "link_scan_roots", []any{"."})) {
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
	parser := NewParser(wtCleanDoc)
	parser.Add("paths").SetNargs("*")
	parser.Add("--from").SetDest("file").SetHelp("read one worktree path per line")
	parser.Add("--apply").SetAction("store_true").SetHelp("remove eligible worktrees; default is a dry run")
	opts := parser.Parse(args)
	paths := opts.List("paths")
	if file := opts.Str("file"); file != "" {
		for _, line := range splitLines(ReadText(file)) {
			if strings.TrimSpace(line) != "" {
				paths = append(paths, line)
			}
		}
	}
	entries := wtCleanRegistered()
	registered := map[string]bool{}
	for _, e := range entries {
		registered[e.path] = true
	}
	active := map[string]bool{}
	for _, r := range LoadList(filepath.Join(P.Data, "train.json")) {
		row, _ := r.(*Map)
		if st := row.Get("stage"); st != "closed" && st != "merged" {
			active[Resolve(PyStr(Idx(row, "worktree")))] = true
		}
	}
	for _, path := range paths {
		worktree := resolvePath(path)
		if worktree == P.Checkout || !registered[worktree] || active[worktree] ||
			!isRelativeTo(worktree, P.Worktrees) || worktree == P.Worktrees {
			fmt.Fprintf(app.Stdout, "SKIP %s: not a finished managed worktree\n", worktree)
			continue
		}
		if strings.TrimSpace(wtCleanGit(worktree, "status", "--porcelain", "--untracked-files=normal")) != "" {
			fmt.Fprintf(app.Stdout, "SKIP %s: dirty\n", worktree)
			continue
		}
		head := strings.TrimSpace(wtCleanGit(worktree, "rev-parse", "HEAD"))
		if strings.TrimSpace(wtCleanGit(P.Checkout, "for-each-ref", "--contains", head, "refs/remotes")) == "" {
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
		if opts.Bool("apply") {
			wtCleanArchive(worktree)
			wtCleanGit(P.Checkout, "worktree", "remove", worktree)
			fmt.Fprintf(app.Stdout, "Removed %s\n", worktree)
		} else {
			fmt.Fprintf(app.Stdout, "Would archive and remove %s\n", worktree)
		}
	}
	return 0
}
