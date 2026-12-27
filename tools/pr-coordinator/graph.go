package prcoord

// Compute the open-PR dependency graph for the dashboard (stored under
// state["graph"]).
//
// Nodes: open tracked PRs (ours, bot, priority) with stage info.
// Edges:
//
//	conflict  — the two PR heads have a 3-way text conflict (git merge-tree), so they can't share the queue.
//	waits     — directed: a PR that conflicts with a queued PR or a lane holder must wait for it.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	graphCmdTimeout     = 180 * time.Second
	graphFetchBatchSize = 50
)

// graphG is G: git in the main checkout with the generated-file merge driver.
func graphG(args ...string) []string {
	return append([]string{"git", "-C", P.Checkout, "-c", "merge.generated.driver=git merge-file --marker-size=%L %A %O %B"}, args...)
}

// graphRun runs cmd and returns its exit status and output; a command
// that cannot run counts as failed.
func graphRun(ctx context.Context, cmd []string) (int, string) {
	r, err := runCapture(ctx, cmd, graphCmdTimeout)
	if err != nil {
		return 1, ""
	}
	return r.Code, r.Stdout
}

func graphRunFull(ctx context.Context, cmd []string, input string) (int, string, string) {
	r, err := runCaptureIn(ctx, cmd, CmdOpts{Input: input, Timeout: graphCmdTimeout})
	if err != nil {
		return 1, "", ""
	}
	return r.Code, r.Stdout, r.Stderr
}

func graphWorkers() int {
	return max(1, min(runtime.GOMAXPROCS(0), 8))
}

func graphIsTransportError(stderr string) bool {
	if stderr == "" {
		return false
	}
	s := strings.ToLower(stderr)
	for _, needle := range []string{
		"could not read from remote repository",
		"unable to access",
		"could not resolve host",
		"connection refused",
		"connection timed out",
		"authentication failed",
		"permission denied",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// graphFetchChunk fetches PR heads in a batch, bisecting on failure to isolate
// missing or deleted PR refs without hammering an unreachable remote.
func graphFetchChunk(ctx context.Context, chunk []int) {
	if len(chunk) == 0 || ctx.Err() != nil {
		return
	}
	args := make([]string, 0, 3+len(chunk))
	args = append(args, "fetch", "-q", P.Remote)
	for _, n := range chunk {
		args = append(args, fmt.Sprintf("+pull/%d/head:refs/coord/graph/%d", n, n))
	}
	code, _, stderr := graphRunFull(ctx, graphG(args...), "")
	if code == 0 || len(chunk) == 1 || ctx.Err() != nil {
		return
	}
	if graphIsTransportError(stderr) {
		return
	}
	if len(chunk) <= 4 {
		_ = parallel(len(chunk), min(len(chunk), graphWorkers()), func(i int) error {
			n := chunk[i]
			graphRun(ctx, graphG("fetch", "-q", P.Remote, fmt.Sprintf("+pull/%d/head:refs/coord/graph/%d", n, n)))
			return nil
		})
		return
	}
	mid := len(chunk) / 2
	graphFetchChunk(ctx, chunk[:mid])
	graphFetchChunk(ctx, chunk[mid:])
}

// graphMergeTreeMode inspects `git --version` and reports whether
// `merge-tree --write-tree --name-only --no-messages -z --stdin` is supported
// (Git >= 2.39). It returns an error if git reports a version older than 2.38,
// which lacks `--write-tree`. Unparseable/empty version output falls back to
// single-pair `--write-tree --name-only`.
func graphMergeTreeMode(ctx context.Context) (useStdin bool, err error) {
	code, out := graphRun(ctx, []string{"git", "--version"})
	if code != 0 {
		return false, nil
	}
	major, minor, ok := parseGitVersion(out)
	if !ok {
		return false, nil
	}
	if major < 2 || (major == 2 && minor < 38) {
		return false, fmt.Errorf("git >= 2.38 required for merge-tree --write-tree (got %d.%d)", major, minor)
	}
	return major > 2 || (major == 2 && minor >= 39), nil
}

func parseGitVersion(versionOut string) (major, minor int, ok bool) {
	const prefix = "git version "
	idx := strings.Index(versionOut, prefix)
	if idx < 0 {
		return 0, 0, false
	}
	rest := versionOut[idx+len(prefix):]
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return 0, 0, false
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	var err1, err2 error
	major, err1 = strconv.Atoi(parts[0])
	minor, err2 = strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return major, minor, true
}

type graphPair struct {
	a, b int
}

func graphIsUnsupportedFlag(code int, stderr string) bool {
	if code == 129 {
		return true
	}
	s := strings.ToLower(stderr)
	return strings.Contains(s, "unknown option") ||
		strings.Contains(s, "unrecognized") ||
		strings.Contains(s, "usage:")
}

func graphMergeTreeSingle(ctx context.Context, pair graphPair) (*GraphConflict, error) {
	code, out, stderr := graphRunFull(ctx, graphG("merge-tree", "--write-tree", "--name-only",
		fmt.Sprintf("refs/coord/graph/%d", pair.a), fmt.Sprintf("refs/coord/graph/%d", pair.b)), "")
	if code == 0 {
		return nil, nil
	}
	if code != 1 {
		if graphIsUnsupportedFlag(code, stderr) {
			return nil, fmt.Errorf("git merge-tree --write-tree unsupported (exit %d): %s", code, strings.TrimSpace(stderr))
		}
		return nil, nil
	}
	paths := []string{}
	lines := splitLines(out)
	if len(lines) > 0 {
		for _, p := range lines[1:] {
			if p != "" && !strings.HasPrefix(p, "Auto-merging") && !strings.HasPrefix(p, "CONFLICT") {
				paths = append(paths, p)
			}
		}
	}
	return &GraphConflict{A: pair.a, B: pair.b, Files: paths[:min(6, len(paths))]}, nil
}

// parseMergeTreeStdinOutput parses the NUL-delimited output of
// `git merge-tree --write-tree --name-only --no-messages -z --stdin` for shard.
// Returns (conflicts, true) iff every pair produced a well-formed record.
func parseMergeTreeStdinOutput(out string, shard []graphPair) ([]GraphConflict, bool) {
	pos := 0
	n := len(out)
	nextToken := func() (string, bool) {
		if pos >= n {
			return "", false
		}
		nul := strings.IndexByte(out[pos:], 0)
		if nul < 0 {
			return "", false
		}
		tok := out[pos : pos+nul]
		pos += nul + 1
		return tok, true
	}
	var conflicts []GraphConflict
	for _, pair := range shard {
		status, ok := nextToken()
		if !ok || (status != "0" && status != "1") {
			return nil, false
		}
		oid, ok := nextToken()
		if !ok || oid == "" {
			return nil, false
		}
		paths := []string{}
		for {
			tok, ok := nextToken()
			if !ok {
				return nil, false
			}
			if tok == "" {
				break
			}
			if len(paths) < 6 {
				paths = append(paths, tok)
			}
		}
		// In --stdin mode, merge status 0 means conflict and 1 means clean.
		if status == "0" {
			conflicts = append(conflicts, GraphConflict{A: pair.a, B: pair.b, Files: paths})
		}
	}
	if pos != n {
		return nil, false
	}
	return conflicts, true
}

func graphMergeTreeShard(ctx context.Context, shard []graphPair) ([]GraphConflict, error) {
	var in strings.Builder
	in.Grow(len(shard) * 44)
	for _, pair := range shard {
		fmt.Fprintf(&in, "refs/coord/graph/%d refs/coord/graph/%d\n", pair.a, pair.b)
	}
	code, out, _ := graphRunFull(ctx, graphG("merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", "--stdin"), in.String())
	if code == 0 {
		if conflicts, ok := parseMergeTreeStdinOutput(out, shard); ok {
			return conflicts, nil
		}
	}
	// Fallback when a ref is missing or git output didn't match --stdin format.
	var conflicts []GraphConflict
	for _, pair := range shard {
		c, err := graphMergeTreeSingle(ctx, pair)
		if err != nil {
			return nil, err
		}
		if c != nil {
			conflicts = append(conflicts, *c)
		}
	}
	return conflicts, nil
}

// graphTriage is the part of a triage.jsonl row the graph shows.
type graphTriage struct {
	N      int      `json:"n"`
	Title  string   `json:"title"`
	Draft  bool     `json:"draft"`
	Queue  *string  `json:"queue"` // merge queue entry state
	Merge  *string  `json:"merge"` // mergeStateStatus
	Labels []string `json:"labels"`
}

// Graph is state.json's "graph".
type Graph struct {
	Nodes     []GraphNode     `json:"nodes"`
	Conflicts []GraphConflict `json:"conflicts"`
	Waits     []GraphWait     `json:"waits"`
	At        string          `json:"at"`
}

// GraphNode is an open tracked PR.
type GraphNode struct {
	N      int      `json:"n"`
	Title  string   `json:"title"`
	Draft  bool     `json:"draft"`
	Queue  *string  `json:"queue"`
	Merge  *string  `json:"merge"`
	Holder bool     `json:"holder"` // holds a lane slot
	Labels []string `json:"labels"`
}

// GraphConflict is a pair of PRs whose heads conflict, with up to six of
// the conflicting files.
type GraphConflict struct {
	A     int      `json:"a"`
	B     int      `json:"b"`
	Files []string `json:"files"`
}

// GraphWait is a PR (From) that must wait for a queued PR or lane holder.
type GraphWait struct {
	From int `json:"from"`
	To   int `json:"to"`
}

func graphMain(args []string) int {
	ctx, stop := signalContext()
	defer stop()
	if err := graphCollect(ctx); err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

func graphCollect(ctx context.Context) error {
	here := P.Data
	raw, err := os.ReadFile(filepath.Join(here, "triage.jsonl"))
	if err != nil {
		return err
	}
	triage := map[int]graphTriage{}
	for _, line := range splitLines(string(raw)) {
		var row graphTriage
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return fmt.Errorf("triage.jsonl: %w", err)
		}
		triage[row.N] = row
	}
	nums := slices.Sorted(maps.Keys(triage))
	train := map[int]string{}
	if data, err := os.ReadFile(filepath.Join(here, "train.json")); err == nil {
		var rows []struct {
			PR       int    `json:"pr"`
			Worktree string `json:"worktree"`
		}
		if json.Unmarshal(data, &rows) == nil {
			for _, e := range rows {
				train[e.PR] = e.Worktree
			}
		}
	}
	// Batch fetch PR heads in chunks, bisecting on failure if any ref is missing.
	for off := 0; off < len(nums); off += graphFetchBatchSize {
		graphFetchChunk(ctx, nums[off:min(off+graphFetchBatchSize, len(nums))])
	}
	// Prefer the worktree's unpushed resolution when it builds on the pushed head.
	var wtPRs []int
	for _, n := range nums {
		if train[n] != "" {
			wtPRs = append(wtPRs, n)
		}
	}
	if len(wtPRs) > 0 {
		_ = parallel(len(wtPRs), min(len(wtPRs), graphWorkers()), func(i int) error {
			n := wtPRs[i]
			wt := train[n]
			code, head := graphRun(ctx, []string{"git", "-C", wt, "rev-parse", "HEAD"})
			if code == 0 {
				head = strings.TrimSpace(head)
				ref := fmt.Sprintf("refs/coord/graph/%d", n)
				if c, _ := graphRun(ctx, graphG("merge-base", "--is-ancestor", ref, head)); c == 0 {
					graphRun(ctx, graphG("update-ref", ref, head))
				}
			}
			return nil
		})
	}
	// Compute changed files per PR in parallel using a single 3-dot git diff.
	baseRef := P.BaseRef()
	prFiles := make([][]string, len(nums))
	_ = parallel(len(nums), min(len(nums), graphWorkers()), func(i int) error {
		ref := fmt.Sprintf("refs/coord/graph/%d", nums[i])
		code, out := graphRun(ctx, graphG("diff", "--name-only", baseRef+"..."+ref))
		if code == 0 && out != "" {
			prFiles[i] = strings.Fields(out)
		}
		return nil
	})
	// Build inverted file index -> overlapping (a, b) pairs in deterministic sorted order.
	byFile := map[string][]int{}
	for idx, flist := range prFiles {
		if len(flist) == 0 {
			continue
		}
		var seen map[string]struct{}
		if len(flist) > 1 {
			seen = make(map[string]struct{}, len(flist))
		}
		for _, f := range flist {
			if seen != nil {
				if _, dup := seen[f]; dup {
					continue
				}
				seen[f] = struct{}{}
			}
			byFile[f] = append(byFile[f], idx)
		}
	}
	var pairs []graphPair
	seenPair := map[uint64]struct{}{}
	for _, list := range byFile {
		if len(list) < 2 {
			continue
		}
		for p := 0; p < len(list); p++ {
			i := list[p]
			for q := p + 1; q < len(list); q++ {
				j := list[q]
				key := uint64(i)<<32 | uint64(j)
				if _, ok := seenPair[key]; ok {
					continue
				}
				seenPair[key] = struct{}{}
				pairs = append(pairs, graphPair{a: nums[i], b: nums[j]})
			}
		}
	}
	slices.SortFunc(pairs, func(x, y graphPair) int {
		return cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.b, y.b))
	})

	conflicts := []GraphConflict{}
	if len(pairs) > 0 {
		useStdin, err := graphMergeTreeMode(ctx)
		if err != nil {
			return err
		}
		if useStdin {
			numShards := min(graphWorkers(), max(1, (len(pairs)+7)/8))
			shardResults := make([][]GraphConflict, numShards)
			shardSize := (len(pairs) + numShards - 1) / numShards
			if err := parallel(numShards, numShards, func(si int) error {
				lo := si * shardSize
				if lo >= len(pairs) {
					return nil
				}
				hi := min(lo+shardSize, len(pairs))
				var merr error
				shardResults[si], merr = graphMergeTreeShard(ctx, pairs[lo:hi])
				return merr
			}); err != nil {
				return err
			}
			for _, list := range shardResults {
				conflicts = append(conflicts, list...)
			}
		} else if len(pairs) <= 2 {
			for _, pair := range pairs {
				c, err := graphMergeTreeSingle(ctx, pair)
				if err != nil {
					return err
				}
				if c != nil {
					conflicts = append(conflicts, *c)
				}
			}
		} else {
			singleResults := make([]*GraphConflict, len(pairs))
			if err := parallel(len(pairs), min(len(pairs), graphWorkers()), func(i int) error {
				var merr error
				singleResults[i], merr = graphMergeTreeSingle(ctx, pairs[i])
				return merr
			}); err != nil {
				return err
			}
			for _, c := range singleResults {
				if c != nil {
					conflicts = append(conflicts, *c)
				}
			}
		}
	}
	holders := map[int]bool{}
	if data, err := os.ReadFile(filepath.Join(here, "locks/lane.holders")); err == nil {
		for _, line := range splitLines(string(data)) {
			if fields := strings.Fields(line); len(fields) > 0 {
				n, err := strconv.Atoi(fields[0])
				if err != nil {
					return fmt.Errorf("lane.holders: %w", err)
				}
				holders[n] = true
			}
		}
	}
	blockers := maps.Clone(holders)
	for _, n := range nums {
		if q := triage[n].Queue; q != nil && *q != "" {
			blockers[n] = true
		}
	}
	waits := []GraphWait{}
	for _, c := range conflicts {
		if blockers[c.A] && !blockers[c.B] {
			waits = append(waits, GraphWait{c.B, c.A})
		} else if blockers[c.B] && !blockers[c.A] {
			waits = append(waits, GraphWait{c.A, c.B})
		}
	}
	nodes := []GraphNode{}
	for _, n := range nums {
		t := triage[n]
		nodes = append(nodes, GraphNode{N: n, Title: t.Title, Draft: t.Draft, Queue: t.Queue, Merge: t.Merge,
			Holder: holders[n], Labels: nonNilSlice(t.Labels)})
	}
	graph, err := state.Marshal(Graph{nodes, conflicts, waits, Strftime("%Y-%m-%d %H:%M", app.Clock.Now())})
	if err != nil {
		return err
	}
	return updateState(func(s *state.State) error {
		s.Graph = graph
		return nil
	})
}

// nonNilSlice returns s, or an empty slice for nil (a JSON [] not null).
func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func init() { registerCommand("graph", graphMain) }
