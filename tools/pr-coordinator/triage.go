package main

// Per-PR landing state for the open owner backlog (JSON lines or table).

import (
	"fmt"
	"sort"
	"strings"
)

func triageQ() string {
	q := `
query($n:Int!){repository(owner:"__OWNER__",name:"__REPO__"){pullRequest(number:$n){
 number title isDraft author{login} mergeable mergeStateStatus headRefName headRefOid baseRefOid
 autoMergeRequest{enabledAt} mergeQueueEntry{state position}
 reviewThreads(first:100){nodes{isResolved}}
 reviews(last:20){nodes{author{login} state submittedAt commit{oid}}}
 labels(first:20){nodes{name}}
 closingIssuesReferences(first:3){nodes{number labels(first:20){nodes{name}}}}
 commits(last:1){nodes{commit{statusCheckRollup{state contexts(first:100){nodes{
   ... on StatusContext{context state}
   ... on CheckRun{name conclusion status}}}}}}}
}}}`
	return strings.ReplaceAll(strings.ReplaceAll(q, "__OWNER__", P.RepoOwner), "__REPO__", P.RepoName)
}

// triageGh is patchable for tests.
var triageGh = func(args ...string) string {
	return Run(GhArgv(args...), RunOpts{Capture: true, Check: true}).Stdout
}

func triageSortedSet(items []string) []any {
	seen := map[string]bool{}
	var out []string
	for _, s := range items {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return ToAny(out)
}

func triageInfo(n int) *Map {
	parsed, err := JSONLoadsString(triageGh("api", "graphql", "-f", "query="+triageQ(), "-F", fmt.Sprintf("n=%d", n)))
	if err != nil {
		panic(err)
	}
	d := IdxMap(parsed, "data", "repository", "pullRequest")
	head := IdxStr(d, "headRefOid")
	unresolved := 0
	for _, t := range IdxList(d, "reviewThreads", "nodes") {
		if !Truthy(Idx(t, "isResolved")) {
			unresolved++
		}
	}
	var cop []*Map
	for _, r := range IdxList(d, "reviews", "nodes") {
		if Truthy(Idx(r, "author")) && strings.Contains(strings.ToLower(IdxStr(r, "author", "login")), "copilot") {
			cop = append(cop, r.(*Map))
		}
	}
	copHead := false
	for _, r := range cop {
		if Truthy(Idx(r, "commit")) && Idx(r, "commit", "oid") == head {
			copHead = true
			break
		}
	}
	roll := IdxMap(d, "commits", "nodes", 0, "commit", "statusCheckRollup")
	var ctx []any
	if Truthy(roll) {
		ctx = IdxList(roll, "contexts", "nodes")
	}
	local := NewMap()
	var failing []string
	for _, c := range ctx {
		cm := c.(*Map)
		context := cm.GetOr("context", "")
		contextStr, _ := context.(string)
		if strings.HasPrefix(contextStr, P.Cfg.Certification.StatusPrefix) {
			local.Set(contextStr, Idx(cm, "state"))
		}
		conclusion, state := cm.Get("conclusion"), cm.Get("state")
		ctxName, _ := cm.Get("context").(string)
		if conclusion == "FAILURE" || conclusion == "TIMED_OUT" ||
			((state == "FAILURE" || state == "ERROR") && !strings.HasPrefix(ctxName, P.Cfg.Certification.StatusPrefix)) {
			name := cm.Get("name")
			if !Truthy(name) {
				name = cm.Get("context")
			}
			failing = append(failing, Str(name))
		}
	}
	machinePrefix := P.Cfg.Labels.MachinePrefix
	var machines []string
	var issues []any
	for _, i := range IdxList(d, "closingIssuesReferences", "nodes") {
		for _, lab := range IdxList(i, "labels", "nodes") {
			if name := IdxStr(lab, "name"); strings.HasPrefix(name, machinePrefix) {
				machines = append(machines, name)
			}
		}
		issues = append(issues, Idx(i, "number"))
	}
	var stack any
	if err := Try(func() {
		if row := stackMembershipRow(n); row != nil {
			found := stackParse(row, row.Int("number"), n)
			stack = NewMap("number", found.Number, "position", found.Position, "size", len(found.Members))
		}
	}, "StackError"); err != nil {
		stack = NewMap("unknown", true)
	}
	labels := []any{}
	for _, lab := range IdxList(d, "labels", "nodes") {
		labels = append(labels, Idx(lab, "name"))
	}
	var rollup, queue any
	if Truthy(roll) {
		rollup = Idx(roll, "state")
	}
	if Truthy(Idx(d, "mergeQueueEntry")) {
		queue = Idx(d, "mergeQueueEntry", "state")
	}
	author, _ := d.Get("author").(*Map)
	if issues == nil {
		issues = []any{}
	}
	return NewMap(
		"n", n,
		"author", author.Get("login"),
		"title", eventsSlice(Idx(d, "title"), 60),
		"draft", Idx(d, "isDraft"),
		"stack", stack,
		"merge", Idx(d, "mergeStateStatus"),
		"mergeable", Idx(d, "mergeable"),
		"head", lmPrefix(head, 9),
		"branch", Idx(d, "headRefName"),
		"unresolved", unresolved,
		"copilot_on_head", copHead,
		"copilot_reviews", len(cop),
		"local", local,
		"failing", triageSortedSet(failing),
		"rollup", rollup,
		"auto", Truthy(Idx(d, "autoMergeRequest")),
		"queue", queue,
		"machine", triageSortedSet(machines),
		"labels", labels,
		"issues", issues,
	)
}

func triageMain(args []string) int {
	var nums []int
	for _, x := range args {
		nums = append(nums, parseInt(x))
	}
	if len(nums) == 0 {
		parsed, err := JSONLoadsString(triageGh("pr", "list", "--state", "open", "--limit", "100", "--json", "number,author,labels"))
		if err != nil {
			panic(err)
		}
		for _, item := range eventsIter(parsed) {
			p := item.(*Map)
			author, _ := p.Get("author").(*Map)
			login, isStr := author.Get("login").(string)
			tracked := isStr && P.Authors[login]
			for _, lab := range asList(p.GetOr("labels", []any{})) {
				name := Idx(lab, "name")
				if name == P.Cfg.Labels.Priority || name == P.Cfg.Labels.LandAsap {
					tracked = true
				}
			}
			if tracked {
				nums = append(nums, IdxInt(p, "number"))
			}
		}
	}
	sort.Ints(nums)
	for _, n := range nums {
		fmt.Fprintln(app.Stdout, JSONCompact(triageInfo(n)))
	}
	return 0
}

func init() { registerCommand("triage", triageMain) }
