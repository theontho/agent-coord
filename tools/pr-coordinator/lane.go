package main

// Conflict-aware reservations for PRs that touch generated files.

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const laneDriver = "merge.generated.driver=git merge-file --marker-size=%L %A %O %B"

// Patchable for tests.
var (
	laneGh    = Gh
	laneSleep = sleepSeconds
)

func init() { registerCommand("lane", laneMain) }

func laneHolders() string { return filepath.Join(P.Data, "locks/lane.holders") }

func laneGit(cwd string, check bool, args ...string) *Proc {
	if cwd == "" {
		cwd = P.Checkout
	}
	return Run(append([]string{"git", "-c", laneDriver}, args...), RunOpts{Cwd: cwd, Capture: true, Timeout: 180, Check: check})
}

// laneTouches reports whether the PR changes a generated file. The files API
// pages up to 3,000 files; `gh pr diff` refuses PRs over 300 (HTTP 406).
func laneTouches(number int) bool {
	result := laneGh(RunOpts{Capture: true, Timeout: 90, Check: true}, "api", "--paginate",
		fmt.Sprintf("repos/%s/pulls/%d/files?per_page=100", P.Repo, number), "--jq", ".[].filename")
	for _, path := range splitLines(result.Stdout) {
		if P.GeneratedFull(path) {
			return true
		}
	}
	return false
}

func laneRef(number int, worktrees map[int]string) string {
	remote := fmt.Sprintf("refs/coord/lane/%d", number)
	laneGit("", true, "fetch", "-q", P.Remote, fmt.Sprintf("+pull/%d/head:%s", number, remote))
	if wt, ok := worktrees[number]; ok {
		head := strings.TrimSpace(laneGit(wt, true, "rev-parse", "HEAD").Stdout)
		if laneGit("", false, "merge-base", "--is-ancestor", remote, head).Code == 0 {
			return head
		}
	}
	return remote
}

func laneOpenPr(number string) bool {
	return Idx(landingJSONGh("pr", "view", number, "--json", "state"), "state") == "OPEN"
}

// lanePyInt is int(value) for config and file values.
func lanePyInt(v any) int {
	if s, ok := v.(string); ok {
		return parseInt(s)
	}
	if n, ok := v.(float64); ok {
		return int(n)
	}
	n, ok := AsInt(v)
	if !ok {
		panic(TypeError(fmt.Sprintf("int() argument must be a string, a bytes-like object or a real number, not '%s'", typeName(v))))
	}
	return n
}

func lanePriority(name string) []int {
	values := asList(P.Get("lane", name, []any{}))
	path := filepath.Join(P.Data, "locks", "lane."+name)
	var all []int
	for _, v := range values {
		all = append(all, lanePyInt(v))
	}
	if Exists(path) {
		for _, f := range strings.Fields(ReadText(path)) {
			all = append(all, parseInt(f))
		}
	}
	seen := map[int]bool{}
	out := []int{}
	for _, n := range all {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func laneContains(list []int, n int) bool {
	for _, x := range list {
		if x == n {
			return true
		}
	}
	return false
}

func laneAcquire(number int) bool {
	release := Locked("lane.lock", true, "")
	defer release()
	if landingPaused() {
		return false
	}
	now := int(UnixNow())
	queued := map[int]bool{}
	for _, n := range landingQueueNumbers() {
		queued[n] = true
	}
	var rows []string
	if Exists(laneHolders()) {
		rows = splitLines(ReadText(laneHolders()))
	}
	hold, _ := AsFloat(P.Get("lane", "hold_seconds", 7200))
	holders := map[int]int{}
	var order []int
	for _, row := range rows {
		if strings.TrimSpace(row) == "" {
			continue
		}
		fields := strings.Fields(row)
		if len(fields) > 2 {
			panic(ValueError("too many values to unpack (expected 2)"))
		}
		if len(fields) < 2 {
			panic(ValueError(fmt.Sprintf("not enough values to unpack (expected 2, got %d)", len(fields))))
		}
		n, since := parseInt(fields[0]), parseInt(fields[1])
		if (queued[n] || float64(now-since) <= hold) && laneOpenPr(fields[0]) {
			if _, ok := holders[n]; !ok {
				order = append(order, n)
			}
			holders[n] = since
		}
	}
	if _, ok := holders[number]; ok {
		return true
	}
	allTrain := map[int]string{}
	for _, row := range trainRows(Load(filepath.Join(P.Data, "train.json"), []any{})) {
		allTrain[IdxInt(row, "pr")] = Str(Idx(row, "worktree"))
	}
	mine := laneRef(number, allTrain)
	top, favored := lanePriority("top"), lanePriority("priority")
	var waitFor []int
	if !laneContains(top, number) {
		waitFor = append(waitFor, top...)
		if !laneContains(favored, number) {
			waitFor = append(waitFor, favored...)
		}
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
		candidates = append(candidates, n)
	}
	sort.Ints(candidates)
	var others []int
	for _, n := range candidates {
		if n != number && laneTouches(n) {
			others = append(others, n)
		}
	}
	for _, n := range waitFor {
		if n != number && !laneContains(others, n) && laneOpenPr(strconv.Itoa(n)) {
			others = append(others, n)
		}
	}
	for _, n := range others {
		merge := laneGit("", false, "merge-tree", "--write-tree", "--name-only", laneRef(n, allTrain), mine)
		if merge.Code != 0 {
			AtomicText(filepath.Join(P.Data, "locks", fmt.Sprintf("lane-sim-%d.txt", number)),
				fmt.Sprintf("Blocked by #%d\n%s%s", n, merge.Stdout, merge.Stderr))
			return false
		}
	}
	if _, ok := holders[number]; !ok {
		order = append(order, number)
	}
	holders[number] = now
	var b strings.Builder
	for _, n := range order {
		fmt.Fprintf(&b, "%d %d\n", n, holders[n])
	}
	AtomicText(laneHolders(), b.String())
	fmt.Fprintf(app.Stdout, "PR #%d: reserved a generated-files lane slot\n", number)
	return true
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
	if !laneTouches(pr) {
		if *touches {
			return 1
		}
		return 0
	}
	if *touches {
		return 0
	}
	for !laneAcquire(pr) {
		if *once {
			return 3
		}
		laneSleep(120)
	}
	fmt.Fprintf(app.Stdout, "PR #%d has a conflict-free lane slot.\n", pr)
	return 0
}
