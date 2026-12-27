package prcoord

// Per-PR landing state for the open owner backlog, one JSON object per
// line (the rows of DATA/triage.jsonl).

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// triageBatch is how many PRs one GraphQL query asks for.
const (
	triageBatch              = 10
	triageGraphQLConcurrency = 6
	triageStackConcurrency   = 8
)

// triageQ is the query for PRs, each under the alias pN.
func triageQ(numbers []int) string {
	const fields = `
 number title isDraft author{login} mergeable mergeStateStatus headRefName headRefOid baseRefOid
 autoMergeRequest{enabledAt} mergeQueueEntry{state position}
 reviewThreads(first:100){nodes{isResolved}}
 reviews(last:20){nodes{author{login} state submittedAt commit{oid}}}
 labels(first:20){nodes{name}}
 closingIssuesReferences(first:3){nodes{number labels(first:20){nodes{name}}}}
 commits(last:1){nodes{commit{statusCheckRollup{state contexts(first:100){nodes{
   ... on StatusContext{context state}
   ... on CheckRun{name conclusion status}}}}}}}
`
	var q strings.Builder
	for _, n := range numbers {
		fmt.Fprintf(&q, "p%d:pullRequest(number:%d){%s}", n, n, fields)
	}
	return P.GraphQL(q.String())
}

// triageGh runs gh and returns its standard output; a failed call is an
// error. Tests replace it.
var triageGh = func(args ...string) (string, error) {
	r, err := runCapture(context.Background(), GhArgv(args...), ghTimeout)
	if err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", fmt.Errorf("gh %s: exit status %d: %s", args[0], r.Code, strings.TrimSpace(r.Stderr))
	}
	return r.Stdout, nil
}

type triageLogin struct {
	Login string `json:"login"`
}

type triageName struct {
	Name string `json:"name"`
}

// triageContext is a status context or check run of the head commit.
type triageContext struct {
	Context    string `json:"context"`
	State      string `json:"state"`
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

// triagePR is the part of the triage query's pull request read.
type triagePR struct {
	Title            string       `json:"title"`
	IsDraft          bool         `json:"isDraft"`
	Author           *triageLogin `json:"author"`
	Mergeable        string       `json:"mergeable"`
	MergeStateStatus string       `json:"mergeStateStatus"`
	HeadRefName      string       `json:"headRefName"`
	HeadRefOid       string       `json:"headRefOid"`
	AutoMergeRequest *struct{}    `json:"autoMergeRequest"`
	MergeQueueEntry  *struct {
		State string `json:"state"`
	} `json:"mergeQueueEntry"`
	ReviewThreads struct {
		Nodes []struct {
			IsResolved bool `json:"isResolved"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	Reviews struct {
		Nodes []struct {
			Author *triageLogin `json:"author"`
			Commit *struct {
				Oid string `json:"oid"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"reviews"`
	Labels struct {
		Nodes []triageName `json:"nodes"`
	} `json:"labels"`
	ClosingIssuesReferences struct {
		Nodes []struct {
			Number int `json:"number"`
			Labels struct {
				Nodes []triageName `json:"nodes"`
			} `json:"labels"`
		} `json:"nodes"`
	} `json:"closingIssuesReferences"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State    string `json:"state"`
					Contexts struct {
						Nodes []triageContext `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

// TriageRow is a PR's landing state, a row of triage.jsonl.
type TriageRow struct {
	N              int               `json:"n"`
	Author         *string           `json:"author"`
	Title          string            `json:"title"`
	Draft          bool              `json:"draft"`
	Stack          *TriageStack      `json:"stack"`
	Merge          string            `json:"merge"`
	Mergeable      string            `json:"mergeable"`
	Head           string            `json:"head"`
	Branch         string            `json:"branch"`
	Unresolved     int               `json:"unresolved"`
	CopilotOnHead  bool              `json:"copilot_on_head"`
	CopilotReviews int               `json:"copilot_reviews"`
	Local          map[string]string `json:"local"` // certification status contexts
	Failing        []string          `json:"failing"`
	Rollup         *string           `json:"rollup"`
	Auto           bool              `json:"auto"`
	Queue          *string           `json:"queue"`
	Machine        []string          `json:"machine"`
	Labels         []string          `json:"labels"`
	Issues         []int             `json:"issues"`
}

// TriageStack is the PR's native stack membership; Unknown when the stack
// API failed.
type TriageStack struct {
	Number, Position, Size int
	Unknown                bool
}

func (s TriageStack) MarshalJSON() ([]byte, error) {
	if s.Unknown {
		return []byte(`{"unknown":true}`), nil
	}
	return state.Marshal(struct {
		Number   int `json:"number"`
		Position int `json:"position"`
		Size     int `json:"size"`
	}{s.Number, s.Position, s.Size})
}

// triageSortedSet is the sorted distinct items, never nil.
func triageSortedSet(items []string) []string {
	out := slices.Clone(items)
	slices.Sort(out)
	return append([]string{}, slices.Compact(out)...)
}

// triageStackCache deduplicates native stack lookups across a pass:
// once any member of a stack is fetched, all members of that stack are cached.
type triageStackCache struct {
	mu     sync.Mutex
	known  map[int]bool
	values map[int]*TriageStack
	paused atomic.Bool
}

func newTriageStackCache() *triageStackCache {
	return &triageStackCache{
		known:  map[int]bool{},
		values: map[int]*TriageStack{},
	}
}

func (c *triageStackCache) set(n int, s *TriageStack) {
	c.mu.Lock()
	c.known[n] = true
	c.values[n] = s
	c.mu.Unlock()
}

func (c *triageStackCache) get(n int) (*TriageStack, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known[n] {
		return nil, false
	}
	return c.values[n], true
}

func (c *triageStackCache) lookup(ctx context.Context, n int) *TriageStack {
	if s, ok := c.get(n); ok {
		return s
	}
	if c.paused.Load() || githubPause() > 0 {
		return &TriageStack{Unknown: true}
	}
	number, row, err := stackMembershipRow(ctx, n)
	if err == nil && number == 0 {
		c.set(n, nil)
		return nil
	}
	var found *Stack
	if err == nil {
		found, err = stackParse(row, number, n)
	}
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "rate limit") || strings.Contains(err.Error(), "HTTP 429") {
			c.paused.Store(true)
		}
		return &TriageStack{Unknown: true}
	}
	c.mu.Lock()
	for i, m := range found.Members {
		c.known[m.Number] = true
		c.values[m.Number] = &TriageStack{Number: found.Number, Position: i + 1, Size: len(found.Members)}
	}
	c.mu.Unlock()
	return &TriageStack{Number: found.Number, Position: found.Position, Size: len(found.Members)}
}

// lookupNumber returns the PR's stack number (0 if confirmed non-stacked),
// reusing cached membership when available and failing closed on API errors.
func (c *triageStackCache) lookupNumber(ctx context.Context, n int) (int, error) {
	if c != nil {
		if s, ok := c.get(n); ok {
			if s == nil {
				return 0, nil
			}
			return s.Number, nil
		}
	}
	number, row, err := stackMembershipRow(ctx, n)
	if err != nil {
		return 0, err
	}
	if number == 0 {
		if c != nil {
			c.set(n, nil)
		}
		return 0, nil
	}
	if c != nil {
		if found, perr := stackParse(row, number, n); perr == nil {
			c.mu.Lock()
			for i, m := range found.Members {
				c.known[m.Number] = true
				c.values[m.Number] = &TriageStack{Number: found.Number, Position: i + 1, Size: len(found.Members)}
			}
			c.mu.Unlock()
		}
	}
	return number, nil
}

// triageRows reads the PRs' landing state, triageBatch per query, using
// bounded concurrent GraphQL chunks and deduplicated parallel stack lookups.
func triageRows(ctx context.Context, numbers []int) ([]*TriageRow, error) {
	if len(numbers) == 0 {
		return nil, nil
	}
	chunks := slices.Collect(slices.Chunk(numbers, triageBatch))
	type chunkRes struct {
		repo map[string]*triagePR
		err  error
	}
	chunkResults := make([]chunkRes, len(chunks))
	gqlCtx, cancelGQL := context.WithCancel(ctx)
	defer cancelGQL()

	gqlWorkers := min(len(chunks), triageGraphQLConcurrency)
	gqlJobs := make(chan int, len(chunks))
	for i := range chunks {
		gqlJobs <- i
	}
	close(gqlJobs)
	var gqlWG sync.WaitGroup
	for range gqlWorkers {
		gqlWG.Add(1)
		go func() {
			defer gqlWG.Done()
			for idx := range gqlJobs {
				if err := gqlCtx.Err(); err != nil {
					chunkResults[idx].err = err
					continue
				}
				if githubPause() > 0 {
					chunkResults[idx].err = &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}
					cancelGQL()
					continue
				}
				chunk := chunks[idx]
				out, err := triageGh("api", "graphql", "-f", "query="+triageQ(chunk))
				if err != nil {
					chunkResults[idx].err = err
					cancelGQL()
					continue
				}
				var resp struct {
					Data struct {
						Repository map[string]*triagePR `json:"repository"`
					} `json:"data"`
				}
				if err := json.Unmarshal([]byte(out), &resp); err != nil {
					chunkResults[idx].err = fmt.Errorf("PRs %v: %w", chunk, err)
					cancelGQL()
					continue
				}
				chunkResults[idx].repo = resp.Data.Repository
			}
		}()
	}
	gqlWG.Wait()

	chunkErrs := make([]error, len(chunks))
	for idx := range chunks {
		chunkErrs[idx] = chunkResults[idx].err
	}
	if err := firstPoolErr(ctx, chunkErrs...); err != nil {
		return nil, err
	}
	prs := make([]*triagePR, 0, len(numbers))
	for idx, chunk := range chunks {
		for _, n := range chunk {
			d := chunkResults[idx].repo[fmt.Sprintf("p%d", n)]
			if d == nil {
				return nil, fmt.Errorf("PR #%d not found", n)
			}
			prs = append(prs, d)
		}
	}

	// Partition indices into contiguous slices across workers so workers start
	// at distinct stacks and populate stackCache for neighboring PRs in each stack.
	stacks := make([]*TriageStack, len(numbers))
	cache := newTriageStackCache()
	stackWorkers := min(len(numbers), triageStackConcurrency)
	var stackWG sync.WaitGroup
	for w := range stackWorkers {
		lo := w * len(numbers) / stackWorkers
		hi := (w + 1) * len(numbers) / stackWorkers
		stackWG.Add(1)
		go func(lo, hi int) {
			defer stackWG.Done()
			for i := lo; i < hi; i++ {
				if ctx.Err() != nil {
					return
				}
				if s, ok := cache.get(numbers[i]); ok {
					stacks[i] = s
					continue
				}
				if cache.paused.Load() || githubPause() > 0 {
					stacks[i] = &TriageStack{Unknown: true}
					continue
				}
				stacks[i] = cache.lookup(ctx, numbers[i])
			}
		}(lo, hi)
	}
	stackWG.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rows := make([]*TriageRow, len(numbers))
	for i, n := range numbers {
		rows[i] = triageRowWithStack(n, prs[i], stacks[i])
	}
	return rows, nil
}

func triageRowWithStack(n int, d *triagePR, stack *TriageStack) *TriageRow {
	row := &TriageRow{
		N:         n,
		Title:     runePrefix(d.Title, 60),
		Draft:     d.IsDraft,
		Stack:     stack,
		Merge:     d.MergeStateStatus,
		Mergeable: d.Mergeable,
		Head:      runePrefix(d.HeadRefOid, 9),
		Branch:    d.HeadRefName,
		Local:     map[string]string{},
		Auto:      d.AutoMergeRequest != nil,
		Labels:    []string{},
		Issues:    []int{},
	}
	if d.Author != nil {
		row.Author = &d.Author.Login
	}
	for _, t := range d.ReviewThreads.Nodes {
		if !t.IsResolved {
			row.Unresolved++
		}
	}
	for _, r := range d.Reviews.Nodes {
		if r.Author != nil && strings.Contains(strings.ToLower(r.Author.Login), "copilot") {
			row.CopilotReviews++
			row.CopilotOnHead = row.CopilotOnHead || (r.Commit != nil && r.Commit.Oid == d.HeadRefOid)
		}
	}
	prefix := P.Cfg.Certification.StatusPrefix
	var failing []string
	if len(d.Commits.Nodes) > 0 {
		if roll := d.Commits.Nodes[0].Commit.StatusCheckRollup; roll != nil {
			row.Rollup = &roll.State
			for _, c := range roll.Contexts.Nodes {
				certification := strings.HasPrefix(c.Context, prefix)
				if certification {
					row.Local[c.Context] = c.State
				}
				if c.Conclusion == "FAILURE" || c.Conclusion == "TIMED_OUT" ||
					((c.State == "FAILURE" || c.State == "ERROR") && !certification) {
					failing = append(failing, cmp.Or(c.Name, c.Context))
				}
			}
		}
	}
	row.Failing = triageSortedSet(failing)
	var machines []string
	for _, i := range d.ClosingIssuesReferences.Nodes {
		for _, lab := range i.Labels.Nodes {
			if strings.HasPrefix(lab.Name, P.Cfg.Labels.MachinePrefix) {
				machines = append(machines, lab.Name)
			}
		}
		row.Issues = append(row.Issues, i.Number)
	}
	row.Machine = triageSortedSet(machines)
	for _, lab := range d.Labels.Nodes {
		row.Labels = append(row.Labels, lab.Name)
	}
	if d.MergeQueueEntry != nil {
		row.Queue = &d.MergeQueueEntry.State
	}
	return row
}

// triageTracked lists the open PRs by tracked authors or with a priority
// label.
func triageTracked() ([]int, error) {
	out, err := triageGh(openPRListing("number,author,labels")...)
	if err != nil {
		return nil, err
	}
	var prs []struct {
		Number int          `json:"number"`
		Author *triageLogin `json:"author"`
		Labels []triageName `json:"labels"`
	}
	if err := json.Unmarshal([]byte(out), &prs); err != nil {
		return nil, fmt.Errorf("pr list: %w", err)
	}
	openPRsComplete(len(prs))
	var nums []int
	for _, p := range prs {
		tracked := p.Author != nil && P.Authors[p.Author.Login]
		for _, lab := range p.Labels {
			tracked = tracked || lab.Name == P.Cfg.Labels.Priority || lab.Name == P.Cfg.Labels.LandAsap
		}
		if tracked {
			nums = append(nums, p.Number)
		}
	}
	return nums, nil
}

func triageMain(args []string) int {
	ctx, stop := signalContext()
	defer stop()
	var nums []int
	for _, x := range args {
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return commandFailed(ctx, fmt.Errorf("invalid integer %q", x))
		}
		nums = append(nums, n)
	}
	if len(nums) == 0 {
		var err error
		if nums, err = triageTracked(); err != nil {
			return commandFailed(ctx, err)
		}
	}
	slices.Sort(nums)
	rows, err := triageRows(ctx, slices.Compact(nums))
	if err != nil {
		return commandFailed(ctx, err)
	}
	for _, row := range rows {
		raw, err := state.Marshal(row)
		if err != nil {
			return commandFailed(ctx, err)
		}
		fmt.Fprintln(app.Stdout, string(raw))
	}
	return 0
}

func init() { registerCommand("triage", triageMain) }
