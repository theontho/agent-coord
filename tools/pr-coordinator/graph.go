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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	graphCmdTimeout           = 180 * time.Second
	graphFetchBatchSize       = 50
	graphLSRemoteChunkSize    = 200
	graphMergeCacheFile       = "graph-merge-cache.json"
	graphMergeCacheVersion    = 1
	graphMergeCacheMaxEntries = 4096
)

type graphMergeCacheEntry struct {
	Conflict bool     `json:"conflict"`
	Files    []string `json:"files,omitempty"`
	At       int64    `json:"at,omitempty"`
}

type graphMergeCache struct {
	Version int                             `json:"version"`
	Entries map[string]graphMergeCacheEntry `json:"entries"`
}

func graphMergeCacheKey(shaA, shaB string) string {
	if shaA == "" || shaB == "" {
		return ""
	}
	if shaA <= shaB {
		return shaA + ":" + shaB
	}
	return shaB + ":" + shaA
}

func loadGraphMergeCache(path string) graphMergeCache {
	empty := graphMergeCache{
		Version: graphMergeCacheVersion,
		Entries: map[string]graphMergeCacheEntry{},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return empty
	}
	var c graphMergeCache
	if err := json.Unmarshal(raw, &c); err != nil || c.Version != graphMergeCacheVersion || c.Entries == nil {
		return empty
	}
	return c
}

func pruneGraphMergeCache(c *graphMergeCache, active map[string]bool) {
	if len(c.Entries) <= graphMergeCacheMaxEntries {
		return
	}
	type item struct {
		key string
		at  int64
	}
	evictOldest := func(candidates []item, limit int) {
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].at != candidates[j].at {
				return candidates[i].at < candidates[j].at
			}
			return candidates[i].key < candidates[j].key
		})
		for i := 0; i < len(candidates) && i < limit; i++ {
			delete(c.Entries, candidates[i].key)
		}
	}

	inactive := make([]item, 0, len(c.Entries))
	for k, v := range c.Entries {
		if !active[k] {
			inactive = append(inactive, item{key: k, at: v.At})
		}
	}
	evictOldest(inactive, len(c.Entries)-graphMergeCacheMaxEntries)

	// Hard cap: if active pairs alone exceed graphMergeCacheMaxEntries,
	// evict oldest remaining entries so the cache never grows unbounded.
	if len(c.Entries) > graphMergeCacheMaxEntries {
		rem := make([]item, 0, len(c.Entries))
		for k, v := range c.Entries {
			rem = append(rem, item{key: k, at: v.At})
		}
		evictOldest(rem, len(c.Entries)-graphMergeCacheMaxEntries)
	}
}

func graphLocalRefs(ctx context.Context) map[int]string {
	out := map[int]string{}
	code, stdout := graphRun(ctx, graphG("for-each-ref", "--format=%(refname) %(objectname)", "refs/coord/graph/"))
	if code != 0 {
		return out
	}
	const prefix = "refs/coord/graph/"
	for _, line := range splitLines(stdout) {
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.HasPrefix(fields[0], prefix) {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(fields[0], prefix)); err == nil && n > 0 && fields[1] != "" {
			out[n] = fields[1]
		}
	}
	return out
}

func graphRemotePRSHAs(ctx context.Context, nums []int) (map[int]string, bool) {
	if len(nums) == 0 {
		return map[int]string{}, true
	}
	out := make(map[int]string, len(nums))
	const prefix = "refs/pull/"
	const suffix = "/head"
	for start := 0; start < len(nums); start += graphLSRemoteChunkSize {
		end := min(len(nums), start+graphLSRemoteChunkSize)
		args := make([]string, 0, 2+(end-start))
		args = append(args, "ls-remote", P.Remote)
		for _, n := range nums[start:end] {
			args = append(args, fmt.Sprintf("refs/pull/%d/head", n))
		}
		code, stdout := graphRun(ctx, graphG(args...))
		if code != 0 {
			return nil, false
		}
		for _, line := range splitLines(stdout) {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			sha, ref := fields[0], fields[1]
			if strings.HasPrefix(ref, prefix) && strings.HasSuffix(ref, suffix) {
				mid := ref[len(prefix) : len(ref)-len(suffix)]
				if n, err := strconv.Atoi(mid); err == nil && n > 0 && sha != "" {
					out[n] = sha
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func graphParseMergeTreeConflicts(out string) []string {
	paths := []string{}
	lines := splitLines(out)
	if len(lines) > 0 {
		for _, p := range lines[1:] {
			if p != "" && !strings.HasPrefix(p, "Auto-merging") && !strings.HasPrefix(p, "CONFLICT") {
				paths = append(paths, p)
			}
		}
	}
	return paths[:min(6, len(paths))]
}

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

func graphRunFull(ctx context.Context, cmd []string, input string) (int, string, string, error) {
	r, err := runCaptureIn(ctx, cmd, CmdOpts{Input: input, Timeout: graphCmdTimeout})
	if err != nil {
		return 1, "", "", err
	}
	return r.Code, r.Stdout, r.Stderr, nil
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
	code, _, stderr, err := graphRunFull(ctx, graphG(args...), "")
	if err != nil || code == 0 || len(chunk) == 1 || ctx.Err() != nil {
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
	code, out, _, rerr := graphRunFull(ctx, []string{"git", "--version"}, "")
	if rerr != nil {
		if ctx.Err() != nil {
			return false, rerr
		}
		return false, nil
	}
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

type graphMergePairResult struct {
	conflict  *GraphConflict
	cacheable bool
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

func graphMergeTreeSingle(ctx context.Context, pair graphPair) (*GraphConflict, bool, error) {
	code, out, stderr, err := graphRunFull(ctx, graphG("merge-tree", "--write-tree", "--name-only",
		fmt.Sprintf("refs/coord/graph/%d", pair.a), fmt.Sprintf("refs/coord/graph/%d", pair.b)), "")
	if err != nil {
		return nil, false, err
	}
	if code == 0 {
		return nil, true, nil
	}
	if code != 1 {
		if graphIsUnsupportedFlag(code, stderr) {
			return nil, false, fmt.Errorf("git merge-tree --write-tree unsupported (exit %d): %s", code, strings.TrimSpace(stderr))
		}
		return nil, false, nil
	}
	return &GraphConflict{A: pair.a, B: pair.b, Files: graphParseMergeTreeConflicts(out)}, true, nil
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

func graphMergeTreeShard(ctx context.Context, shard []graphPair) ([]graphMergePairResult, error) {
	var in strings.Builder
	in.Grow(len(shard) * 44)
	for _, pair := range shard {
		fmt.Fprintf(&in, "refs/coord/graph/%d refs/coord/graph/%d\n", pair.a, pair.b)
	}
	code, out, _, err := graphRunFull(ctx, graphG("merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", "--stdin"), in.String())
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
	} else if code == 0 {
		if conflicts, ok := parseMergeTreeStdinOutput(out, shard); ok {
			res := make([]graphMergePairResult, len(shard))
			byPair := make(map[graphPair]GraphConflict, len(conflicts))
			for _, c := range conflicts {
				byPair[graphPair{a: c.A, b: c.B}] = c
			}
			for i, pair := range shard {
				var cp *GraphConflict
				if c, hit := byPair[pair]; hit {
					cc := c
					cp = &cc
				}
				res[i] = graphMergePairResult{conflict: cp, cacheable: true}
			}
			return res, nil
		}
	}
	// Fallback when a ref is missing, stdin output didn't match, or stdin failed.
	res := make([]graphMergePairResult, len(shard))
	for i, pair := range shard {
		c, cacheable, serr := graphMergeTreeSingle(ctx, pair)
		if serr != nil {
			return nil, serr
		}
		res[i] = graphMergePairResult{conflict: c, cacheable: cacheable}
	}
	return res, nil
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
	headSHAs := map[int]string{}
	if len(nums) > 0 {
		localSHAs := graphLocalRefs(ctx)
		remoteSHAs, lsOK := graphRemotePRSHAs(ctx, nums)
		fetchedAny := false
		if !lsOK {
			// Transparent fallback when ls-remote fails or returns empty
			// (e.g. offline/dropped networks or fake-git unit tests).
			for off := 0; off < len(nums); off += graphFetchBatchSize {
				graphFetchChunk(ctx, nums[off:min(off+graphFetchBatchSize, len(nums))])
			}
			fetchedAny = true
		} else {
			var needFetch []int
			for _, n := range nums {
				if rsha, ok := remoteSHAs[n]; ok && rsha != "" && localSHAs[n] == rsha {
					continue
				}
				needFetch = append(needFetch, n)
			}
			if len(needFetch) > 0 {
				for off := 0; off < len(needFetch); off += graphFetchBatchSize {
					graphFetchChunk(ctx, needFetch[off:min(off+graphFetchBatchSize, len(needFetch))])
				}
				fetchedAny = true
			}
		}
		if fetchedAny {
			headSHAs = graphLocalRefs(ctx)
		} else {
			headSHAs = localSHAs
		}
	}
	hasLocalRefs := len(headSHAs) > 0
	// Prefer the worktree's unpushed resolution when it builds on the post-fetch pushed head.
	var wtPRs []int
	for _, n := range nums {
		if train[n] != "" {
			wtPRs = append(wtPRs, n)
		}
	}
	if len(wtPRs) > 0 {
		promoted := make([]string, len(wtPRs))
		_ = parallel(len(wtPRs), min(len(wtPRs), graphWorkers()), func(i int) error {
			n := wtPRs[i]
			wt := train[n]
			code, head := graphRun(ctx, []string{"git", "-C", wt, "rev-parse", "HEAD"})
			if code == 0 {
				h := strings.TrimSpace(head)
				if h != "" && h != headSHAs[n] {
					ref := fmt.Sprintf("refs/coord/graph/%d", n)
					if c, _ := graphRun(ctx, graphG("merge-base", "--is-ancestor", ref, h)); c == 0 {
						if uc, _ := graphRun(ctx, graphG("update-ref", ref, h)); uc == 0 {
							promoted[i] = h
						}
					}
				}
			}
			return nil
		})
		for i, n := range wtPRs {
			if promoted[i] != "" {
				headSHAs[n] = promoted[i]
			}
		}
	}
	// Compute changed files per PR in parallel using a single 3-dot git diff.
	baseRef := P.BaseRef()
	prFiles := make([][]string, len(nums))
	if err := parallel(len(nums), min(len(nums), graphWorkers()), func(i int) error {
		if hasLocalRefs && headSHAs[nums[i]] == "" {
			return nil
		}
		ref := fmt.Sprintf("refs/coord/graph/%d", nums[i])
		code, out := graphRun(ctx, graphG("diff", "--name-only", baseRef+"..."+ref))
		if code != 0 {
			return fmt.Errorf("git diff --name-only %s failed (exit %d)", ref, code)
		}
		for _, f := range splitLines(out) {
			if f != "" {
				prFiles[i] = append(prFiles[i], f)
			}
		}
		return nil
	}); err != nil {
		return err
	}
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

	cachePath := filepath.Join(here, graphMergeCacheFile)
	cache := loadGraphMergeCache(cachePath)
	activeKeys := make(map[string]bool, len(pairs))
	nowUnix := app.Clock.Now().Unix()

	results := make([]graphMergePairResult, len(pairs))
	pairKeys := make([]string, len(pairs))
	var uncachedIndices []int
	var uncachedPairs []graphPair
	for idx, pair := range pairs {
		key := graphMergeCacheKey(headSHAs[pair.a], headSHAs[pair.b])
		pairKeys[idx] = key
		if key != "" {
			activeKeys[key] = true
			if entry, ok := cache.Entries[key]; ok {
				var cp *GraphConflict
				if entry.Conflict {
					cp = &GraphConflict{A: pair.a, B: pair.b, Files: nonNilSlice(slices.Clone(entry.Files))}
				}
				results[idx] = graphMergePairResult{conflict: cp}
				continue
			}
		}
		uncachedIndices = append(uncachedIndices, idx)
		uncachedPairs = append(uncachedPairs, pair)
	}

	if len(uncachedPairs) > 0 {
		useStdin, err := graphMergeTreeMode(ctx)
		if err != nil {
			return err
		}
		if useStdin {
			numShards := min(graphWorkers(), max(1, (len(uncachedPairs)+7)/8))
			shardResults := make([][]graphMergePairResult, numShards)
			shardSize := (len(uncachedPairs) + numShards - 1) / numShards
			if err := parallel(numShards, numShards, func(si int) error {
				lo := si * shardSize
				if lo >= len(uncachedPairs) {
					return nil
				}
				hi := min(lo+shardSize, len(uncachedPairs))
				var merr error
				shardResults[si], merr = graphMergeTreeShard(ctx, uncachedPairs[lo:hi])
				return merr
			}); err != nil {
				return err
			}
			uIdx := 0
			for _, list := range shardResults {
				for _, r := range list {
					results[uncachedIndices[uIdx]] = r
					uIdx++
				}
			}
		} else if len(uncachedPairs) <= 2 {
			for i, pair := range uncachedPairs {
				c, cacheable, merr := graphMergeTreeSingle(ctx, pair)
				if merr != nil {
					return merr
				}
				results[uncachedIndices[i]] = graphMergePairResult{conflict: c, cacheable: cacheable}
			}
		} else {
			singleResults := make([]graphMergePairResult, len(uncachedPairs))
			if err := parallel(len(uncachedPairs), min(len(uncachedPairs), graphWorkers()), func(i int) error {
				c, cacheable, merr := graphMergeTreeSingle(ctx, uncachedPairs[i])
				if merr != nil {
					return merr
				}
				singleResults[i] = graphMergePairResult{conflict: c, cacheable: cacheable}
				return nil
			}); err != nil {
				return err
			}
			for i, r := range singleResults {
				results[uncachedIndices[i]] = r
			}
		}
	}

	conflicts := []GraphConflict{}
	cacheDirty := false
	for idx, res := range results {
		if res.conflict != nil {
			conflicts = append(conflicts, *res.conflict)
		}
		if res.cacheable && pairKeys[idx] != "" {
			var files []string
			if res.conflict != nil {
				files = res.conflict.Files
			}
			cache.Entries[pairKeys[idx]] = graphMergeCacheEntry{
				Conflict: res.conflict != nil,
				Files:    files,
				At:       nowUnix,
			}
			cacheDirty = true
		}
	}
	if cacheDirty {
		pruneGraphMergeCache(&cache, activeKeys)
		_ = state.WriteJSON(cachePath, cache)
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
