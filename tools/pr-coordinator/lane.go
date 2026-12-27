package prcoord

// Conflict-aware reservations for PRs that touch generated files.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	laneDriver      = "merge.generated.driver=git merge-file --marker-size=%L %A %O %B"
	laneConcurrency = 8
)

func init() { registerCommand("lane", laneMain) }

func laneHolders() string { return filepath.Join(P.Data, "locks", "lane.holders") }

// laneGit runs git with the generated-files merge driver in cwd (the
// checkout when empty).
func laneGit(ctx context.Context, cwd string, args ...string) (*Proc, error) {
	if cwd == "" {
		cwd = P.Checkout
	}
	return runCaptureIn(ctx, append([]string{"git", "-c", laneDriver}, args...), CmdOpts{Dir: cwd, Timeout: 180 * time.Second})
}

// laneGitOK is laneGit failing on a nonzero exit.
func laneGitOK(ctx context.Context, cwd string, args ...string) (string, error) {
	r, err := laneGit(ctx, cwd, args...)
	if err != nil {
		return "", err
	}
	return r.Stdout, checkExit(r)
}

// laneTouches reports whether the PR changes a generated file. The files API
// pages up to 3,000 files; `gh pr diff` refuses PRs over 300 (HTTP 406).
func laneTouches(ctx context.Context, number int) (bool, error) {
	result, err := landingGh(ctx, ghTimeout, "api", "--paginate",
		fmt.Sprintf("repos/%s/pulls/%d/files?per_page=100", P.Repo, number), "--jq", ".[].filename")
	if err != nil {
		return false, err
	}
	if err := checkExit(result); err != nil {
		return false, ghError(err, result.Stderr)
	}
	return slices.ContainsFunc(splitLines(result.Stdout), P.GeneratedFull), nil
}

// laneResolveRef returns the train worktree's HEAD when it builds on remote,
// else remote.
func laneResolveRef(ctx context.Context, number int, worktrees map[int]string) (string, error) {
	remote := fmt.Sprintf("refs/coord/lane/%d", number)
	if wt, ok := worktrees[number]; ok {
		out, err := laneGitOK(ctx, wt, "rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		head := strings.TrimSpace(out)
		r, err := laneGit(ctx, "", "merge-base", "--is-ancestor", remote, head)
		if err != nil {
			return "", err
		}
		if r.Code == 0 {
			return head, nil
		}
	}
	return remote, nil
}

// laneFetchRefs fetches all given PR heads into refs/coord/lane/<n> in a
// single batched git fetch call.
func laneFetchRefs(ctx context.Context, numbers []int) error {
	if len(numbers) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(numbers))
	args := make([]string, 0, 3+len(numbers))
	args = append(args, "fetch", "-q", P.Remote)
	for _, n := range numbers {
		if seen[n] {
			continue
		}
		seen[n] = true
		args = append(args, fmt.Sprintf("+pull/%d/head:refs/coord/lane/%d", n, n))
	}
	_, err := laneGitOK(ctx, "", args...)
	return err
}

func laneOpenPr(ctx context.Context, number int) (bool, error) {
	var pr struct {
		State string `json:"state"`
	}
	if err := ghJSON(ctx, &pr, "pr", "view", strconv.Itoa(number), "--json", "state"); err != nil {
		return false, err
	}
	return pr.State == "OPEN", nil
}

// laneOpenPRs checks whether each PR in numbers is OPEN, batching up to 50
// PRs per GraphQL query and falling back to laneOpenPr only if an alias is
// absent from the GraphQL reply.
func laneOpenPRs(ctx context.Context, numbers []int) (map[int]bool, error) {
	seen := make(map[int]bool, len(numbers))
	unique := make([]int, 0, len(numbers))
	for _, n := range numbers {
		if !seen[n] {
			seen[n] = true
			unique = append(unique, n)
		}
	}
	out := make(map[int]bool, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	var fallback []int
	for chunk := range slices.Chunk(unique, 50) {
		var sel strings.Builder
		for _, n := range chunk {
			fmt.Fprintf(&sel, "p%d:pullRequest(number:%d){state} ", n, n)
		}
		repo, err := landingQuery[map[string]json.RawMessage](ctx, sel.String())
		if err != nil {
			return nil, err
		}
		for _, n := range chunk {
			raw, present := (*repo)["p"+strconv.Itoa(n)]
			if !present {
				fallback = append(fallback, n)
				continue
			}
			var pr *struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal(raw, &pr); err != nil {
				return nil, fmt.Errorf("PR #%d state: %w", n, err)
			}
			out[n] = pr != nil && pr.State == "OPEN"
		}
	}
	if len(fallback) > 0 {
		type res struct {
			open bool
			err  error
		}
		results := make([]res, len(fallback))
		fbCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		workers := min(len(fallback), laneConcurrency)
		ch := make(chan int, len(fallback))
		for i := range fallback {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					if err := fbCtx.Err(); err != nil {
						results[i].err = err
						continue
					}
					if githubPause() > 0 {
						results[i].err = &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}
						cancel()
						continue
					}
					open, err := laneOpenPr(fbCtx, fallback[i])
					if err != nil {
						results[i].err = err
						cancel()
						continue
					}
					results[i].open = open
				}
			}()
		}
		wg.Wait()
		fbErrs := make([]error, len(fallback))
		for i := range fallback {
			fbErrs[i] = results[i].err
		}
		if err := firstPoolErr(ctx, fbErrs...); err != nil {
			return nil, err
		}
		for i, n := range fallback {
			out[n] = results[i].open
		}
	}
	return out, nil
}

// lanePriority is the configured lane.NAME list (top or priority) plus the
// PR numbers in the lane.NAME lock file.
func lanePriority(name string, configured []int) ([]int, error) {
	all := slices.Clone(configured)
	path := filepath.Join(P.Data, "locks", "lane."+name)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, f := range strings.Fields(string(data)) {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid PR number %q", path, f)
		}
		all = append(all, n)
	}
	out := []int{}
	for _, n := range all {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

// laneHolder is a line of lane.holders: a PR holding a slot since a Unix
// time.
type laneHolder struct{ pr, since int }

func readLaneHolders() ([]laneHolder, error) {
	data, err := os.ReadFile(laneHolders())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []laneHolder
	for _, line := range splitLines(string(data)) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("%s: malformed line %q", laneHolders(), line)
		}
		pr, err1 := strconv.Atoi(fields[0])
		since, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("%s: malformed line %q", laneHolders(), line)
		}
		out = append(out, laneHolder{pr, since})
	}
	return out, nil
}

// laneAcquire reserves a generated-files lane slot for the PR when its
// head merges cleanly with every holder's, queued PR's and favoured PR's.
func laneAcquire(ctx context.Context, number int) (bool, error) {
	release, err := lockFile(filepath.Join(P.Data, "locks", "lane.lock"), true)
	if err != nil {
		return false, err
	}
	defer release()
	if landingPaused() {
		return false, nil
	}
	now := int(UnixNow())
	queuedList, err := landingQueueNumbers(ctx)
	if err != nil {
		return false, err
	}
	queued := map[int]bool{}
	for _, n := range queuedList {
		queued[n] = true
	}
	rows, err := readLaneHolders()
	if err != nil {
		return false, err
	}
	top, err := lanePriority("top", P.Cfg.Lane.Top)
	if err != nil {
		return false, err
	}
	favored, err := lanePriority("priority", P.Cfg.Lane.Priority)
	if err != nil {
		return false, err
	}
	var waitFor []int
	if !slices.Contains(top, number) {
		waitFor = append(waitFor, top...)
		if !slices.Contains(favored, number) {
			waitFor = append(waitFor, favored...)
		}
	}
	hold := P.Cfg.Lane.HoldSeconds
	var activeRows []laneHolder
	var openCheck []int
	for _, row := range rows {
		if !queued[row.pr] && float64(now-row.since) > hold {
			continue
		}
		activeRows = append(activeRows, row)
		openCheck = append(openCheck, row.pr)
	}
	for _, n := range waitFor {
		if n != number {
			openCheck = append(openCheck, n)
		}
	}
	openMap, err := laneOpenPRs(ctx, openCheck)
	if err != nil {
		return false, err
	}
	holders := map[int]int{}
	var order []int
	for _, row := range activeRows {
		if openMap[row.pr] {
			if _, ok := holders[row.pr]; !ok {
				order = append(order, row.pr)
			}
			holders[row.pr] = row.since
		}
	}
	if _, ok := holders[number]; ok {
		return true, nil
	}
	entries, err := trainRead()
	if err != nil {
		return false, err
	}
	allTrain := map[int]string{}
	for _, e := range entries {
		allTrain[e.PR] = e.Worktree
	}
	union := map[int]bool{}
	for n := range queued {
		union[n] = true
	}
	for n := range holders {
		union[n] = true
	}
	candidates := make([]int, 0, len(union))
	for n := range union {
		if n != number {
			candidates = append(candidates, n)
		}
	}
	sort.Ints(candidates)
	var others []int
	if len(candidates) > 0 {
		type touchRes struct {
			touches bool
			err     error
		}
		touchResults := make([]touchRes, len(candidates))
		tCtx, cancelTouch := context.WithCancel(ctx)
		defer cancelTouch()
		workers := min(len(candidates), laneConcurrency)
		ch := make(chan int, len(candidates))
		for i := range candidates {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					if err := tCtx.Err(); err != nil {
						touchResults[i].err = err
						continue
					}
					touches, err := laneTouches(tCtx, candidates[i])
					if err != nil {
						touchResults[i].err = err
						cancelTouch()
						continue
					}
					touchResults[i].touches = touches
				}
			}()
		}
		wg.Wait()
		touchErrs := make([]error, len(candidates))
		for i := range candidates {
			touchErrs[i] = touchResults[i].err
		}
		if err := firstPoolErr(ctx, touchErrs...); err != nil {
			return false, err
		}
		for i, n := range candidates {
			if touchResults[i].touches {
				others = append(others, n)
			}
		}
	}
	for _, n := range waitFor {
		if n == number || slices.Contains(others, n) {
			continue
		}
		if openMap[n] {
			others = append(others, n)
		}
	}
	fetchNums := make([]int, 0, 1+len(others))
	fetchNums = append(fetchNums, number)
	fetchNums = append(fetchNums, others...)
	if err := laneFetchRefs(ctx, fetchNums); err != nil {
		return false, err
	}
	mine, err := laneResolveRef(ctx, number, allTrain)
	if err != nil {
		return false, err
	}
	if len(others) > 0 {
		otherRefs := make([]string, len(others))
		for i, n := range others {
			ref, err := laneResolveRef(ctx, n, allTrain)
			if err != nil {
				return false, err
			}
			otherRefs[i] = ref
		}
		type mergeRes struct {
			proc *Proc
			err  error
		}
		mergeResults := make([]mergeRes, len(others))
		mCtx, cancelMerge := context.WithCancel(ctx)
		defer cancelMerge()
		workers := min(len(others), laneConcurrency)
		ch := make(chan int, len(others))
		for i := range others {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					if err := mCtx.Err(); err != nil {
						mergeResults[i].err = err
						continue
					}
					proc, err := laneGit(mCtx, "", "merge-tree", "--write-tree", "--name-only", otherRefs[i], mine)
					if err != nil {
						mergeResults[i].err = err
						cancelMerge()
						continue
					}
					mergeResults[i].proc = proc
				}
			}()
		}
		wg.Wait()
		mergeErrs := make([]error, len(others))
		for i := range others {
			mergeErrs[i] = mergeResults[i].err
		}
		if err := firstPoolErr(ctx, mergeErrs...); err != nil {
			return false, err
		}
		// Inspect in deterministic order so the first blocker always wins.
		for i, n := range others {
			merge := mergeResults[i].proc
			if merge.Code != 0 {
				report := fmt.Sprintf("Blocked by #%d\n%s%s", n, merge.Stdout, merge.Stderr)
				return false, state.WriteFileAtomic(filepath.Join(P.Data, "locks", fmt.Sprintf("lane-sim-%d.txt", number)), []byte(report))
			}
		}
	}
	order = append(order, number)
	holders[number] = now
	var b strings.Builder
	for _, n := range order {
		fmt.Fprintf(&b, "%d %d\n", n, holders[n])
	}
	if err := state.WriteFileAtomic(laneHolders(), []byte(b.String())); err != nil {
		return false, err
	}
	fmt.Fprintf(app.Stdout, "PR #%d: reserved a generated-files lane slot\n", number)
	return true, nil
}

func laneMain(args []string) int {
	cl := newCommandLine("lane", "PR", "Conflict-aware reservations for PRs that touch generated files.")
	once := cl.Bool("try", false, "try once instead of waiting (exit 3 when busy)")
	touches := cl.Bool("touches", false, "only report whether the PR touches generated files (exit 0 if so)")
	rest, err := cl.Parse(args)
	if err == nil && *once && *touches {
		err = usagef("--try and --touches are mutually exclusive")
	}
	if err == nil {
		err = wantArgs(rest, 1, 1, "PR")
	}
	var pr int
	if err == nil {
		pr, err = positionalInt("PR", rest[0])
	}
	if err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	touched, err := laneTouches(ctx, pr)
	if err != nil {
		return commandFailed(ctx, err)
	}
	if !touched {
		if *touches {
			return 1
		}
		return 0
	}
	if *touches {
		return 0
	}
	for {
		ok, err := laneAcquire(ctx, pr)
		if err != nil {
			return commandFailed(ctx, err)
		}
		if ok {
			break
		}
		if *once {
			return 3
		}
		if err := sleepContext(ctx, 120*time.Second); err != nil {
			return commandFailed(ctx, err)
		}
	}
	fmt.Fprintf(app.Stdout, "PR #%d has a conflict-free lane slot.\n", pr)
	return 0
}
