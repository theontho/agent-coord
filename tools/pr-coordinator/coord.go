package prcoord

// Update the coordinator dashboard state.
//
//	pr NUM STAGE [--machine M] [--note TEXT] [--title T]
//	machine NAME STATUS [--os OS] [--task TEXT]
//	cert PR STATUS [--target T] [--sha SHA] [--machine M] [--task PID]
//	agent NAME STATUS [--pr PR] [--task TEXT] [--machine M]
//	run ID STATUS [--machine M] [--task CMD] [--title LABEL]
//	log TEXT
//	headline TEXT
//	ask "QUESTION" [--owner] [--default TEXT] [--blocks TEXT]
//	answers            # print answered questions
//	sync               # refresh PR titles/list from gh

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// Record limits: older entries are dropped.
const (
	maxCerts  = 80
	maxAgents = 40
	maxRuns   = 40
	maxLog    = 200
)

// coordDeriveMachines rebuilds the machine cards from recorded work and
// the hosts' probes.
func coordDeriveMachines(s *state.State, hosts []*config.Host, busy map[string]bool) {
	if len(hosts) == 0 {
		return
	}
	machines := []state.Machine{}
	for _, spec := range hosts {
		host := spec.Key
		if !spec.Dashboard {
			continue
		}
		var parts, queued []string
		for _, c := range s.Certs {
			if c.Host != host {
				continue
			}
			switch c.Status {
			case "running":
				parts = append(parts, fmt.Sprintf("certifying #%d %s (%s)", c.PR, c.Target, c.SHA))
			case "queued":
				queued = append(queued, fmt.Sprintf("#%d %s", c.PR, c.Target))
			}
		}
		if len(queued) > 0 {
			parts = append(parts, "queued: "+strings.Join(queued, ", "))
		}
		for _, r := range s.Runs {
			if r.Host == host && r.Status == "running" {
				parts = append(parts, "tests for "+r.Label)
			}
		}
		if spec.SSH == "" {
			parts = append([]string{"coordinator, dashboard, implementer agents"}, parts...)
		}
		task := strings.Join(parts, "; ")
		probe := s.Hosts[host]
		var status string
		switch {
		case probe != nil && !probe.Reachable:
			status = "offline"
		case busy[host]:
			status = "busy"
		case probe != nil:
			status = "idle"
		default:
			status = "unknown"
		}
		if episode := s.HostIdle[host]; status == "idle" && episode != nil && episode.Since != nil {
			if task != "" {
				task += " · "
			}
			task += "idle since " + Strftime("%Y-%m-%d %H:%M", FromUnix(*episode.Since))
		}
		machines = append(machines, state.Machine{
			Name:   spec.DisplayName(),
			OS:     cmp.Or(spec.Description, spec.Platform),
			Status: status,
			Task:   task,
		})
	}
	s.Machines = machines
}

// lastN keeps the last n items of list.
func lastN[T any](list []T, n int) []T {
	if len(list) > n {
		return list[len(list)-n:]
	}
	return list
}

// find returns the first item of list matching match, appending made()
// when there is none.
func find[T any](list *[]T, match func(*T) bool, made func() T) *T {
	for i := range *list {
		if match(&(*list)[i]) {
			return &(*list)[i]
		}
	}
	*list = append(*list, made())
	return &(*list)[len(*list)-1]
}

// coordFlags are the state commands' options; a flag that was not given
// is absent from set.
type coordFlags struct {
	values map[string]*string
	set    map[string]bool
}

// get returns the flag's value and whether it was given.
func (f coordFlags) get(name string) (string, bool) { return *f.values[name], f.set[name] }

// ptr returns the flag's value, or nil when it was not given.
func (f coordFlags) ptr(name string) *string {
	if v, ok := f.get(name); ok {
		return &v
	}
	return nil
}

// setIf assigns the flag's value to *dst when it was given.
func (f coordFlags) setIf(dst *string, name string) {
	if v, ok := f.get(name); ok {
		*dst = v
	}
}

// coordSynopsis is each state command's positional arguments.
var coordSynopsis = map[string]struct {
	min  int
	args string
}{
	"pr": {2, "NUM STAGE"}, "machine": {2, "NAME STATUS"}, "cert": {2, "PR STATUS"},
	"agent": {2, "NAME STATUS"}, "run": {2, "ID STATUS"},
}

func coordMain(argv []string) int {
	cmd := argv[0]
	cl := newCommandLine(cmd, "[ARGS...]", "read or update coordinator state")
	f := coordFlags{values: map[string]*string{}, set: map[string]bool{}}
	for _, o := range []struct{ name, usage string }{
		{"machine", "machine or agent name"},
		{"note", "note text"},
		{"title", "PR title (or the PR of a question)"},
		{"os", "operating system"},
		{"task", "task or process ID"},
		{"default", "default answer of a question"},
		{"blocks", "action or work item parked until the question is answered"},
		{"target", "certification target"},
		{"sha", "commit SHA"},
	} {
		f.values[o.name] = cl.String(o.name, "", o.usage)
	}
	cl.StringVar(f.values["title"], "pr", "", "same as --title")
	owner := cl.Bool("owner", false, "coordinator only: queue for the repository owner")
	ownerResume := cl.Bool("owner-resume", false, "record a long gap ended by an owner nudge (agent supervisor heartbeat)")
	args, err := cl.Parse(argv[1:])
	if err != nil {
		return cl.Fail(err)
	}
	cl.Visit(func(fl *flag.Flag) { f.set[fl.Name] = true })
	f.set["title"] = f.set["title"] || f.set["pr"]
	if cmd == "agent" && len(args) == 2 && args[0] == "supervisor" && args[1] == "heartbeat" {
		if err := eventsHeartbeat(*ownerResume); err != nil {
			fmt.Fprintf(app.Stderr, "pr-coord: %v\n", err)
			return 1
		}
		return 0
	}
	if *ownerResume {
		return cl.Fail(usagef("--owner-resume requires agent supervisor heartbeat"))
	}
	if syn, ok := coordSynopsis[cmd]; ok {
		if err := wantArgs(args, syn.min, -1, syn.args); err != nil {
			return cl.Fail(err)
		}
	}
	var num int
	if cmd == "pr" || cmd == "cert" {
		if num, err = positionalInt(strings.Fields(coordSynopsis[cmd].args)[0], strings.TrimSpace(args[0])); err != nil {
			return cl.Fail(err)
		}
	}
	text := strings.Join(args, " ")
	switch cmd {
	case "ask":
		return fail(coordAsk(text, f, *owner))
	case "answers":
		return fail(coordAnswers())
	}
	var synced *coordSynced
	if cmd == "sync" {
		ctx, stop := signalContext()
		defer stop()
		if synced, err = coordFetch(ctx); err != nil {
			return fail(err)
		}
	}
	return fail(updateState(func(s *state.State) error {
		switch cmd {
		case "pr":
			pr := find(&s.PRs, func(p *state.PR) bool { return p.Number == num }, func() state.PR { return state.PR{Number: num} })
			pr.Stage = args[1]
			f.setIf(&pr.Machine, "machine")
			f.setIf(&pr.Note, "note")
			f.setIf(&pr.Title, "title")
			sortPRs(s.PRs)
		case "machine":
			m := find(&s.Machines, func(m *state.Machine) bool { return m.Name == args[0] },
				func() state.Machine { return state.Machine{Name: args[0]} })
			m.Status = args[1]
			f.setIf(&m.OS, "os")
			f.setIf(&m.Task, "task")
		case "cert":
			u := certUpdate{PR: num, Status: args[1]}
			u.Target, _ = f.get("target")
			u.SHA, _ = f.get("sha")
			u.Host, _ = f.get("machine")
			u.Task, _ = f.get("task")
			applyCert(s, u)
		case "agent":
			applyAgent(s, agentUpdate{Name: args[0], Status: args[1], PR: f.ptr("title"), Task: f.ptr("task"), Machine: f.ptr("machine")})
		case "run":
			applyRun(s, runUpdate{ID: args[0], Status: args[1], Host: f.ptr("machine"), Cmd: f.ptr("task"), Label: f.ptr("title")})
		case "log":
			applyLog(s, text)
		case "headline":
			s.Headline = text
		case "sync":
			synced.apply(s)
		}
		if cmd == "machine" {
			s.Updated = Now()
		} else {
			coordRefresh(s)
		}
		return nil
	}))
}

// coordRefresh rebuilds the derived machine cards and stamps the update.
func coordRefresh(s *state.State) {
	coordDeriveMachines(s, P.Cfg.Hosts, hostActivityUpdateIdle(s, P, nil))
	s.Updated = Now()
}

// recordState applies update to state.json like the state commands do.
// Callers record bookkeeping that must not fail the work it describes, so
// a failure is reported on standard error and otherwise ignored.
func recordState(update func(*state.State)) {
	err := updateState(func(s *state.State) error {
		update(s)
		coordRefresh(s)
		return nil
	})
	if err != nil {
		fmt.Fprintf(app.Stderr, "pr-coord: recording state: %v\n", err)
	}
}

// certUpdate is a certification's reported status (cert-state).
type certUpdate struct {
	PR                        int
	Target, Status, SHA, Host string
	Task                      string // the certifying process ID
}

func applyCert(s *state.State, u certUpdate) {
	c := find(&s.Certs, func(c *state.Cert) bool { return c.PR == u.PR && c.Target == u.Target },
		func() state.Cert { return state.Cert{PR: u.PR, Target: u.Target} })
	c.Status, c.At = u.Status, Now()
	c.SHA, c.Host = u.SHA, u.Host
	if u.Task != "" {
		c.PID = state.TextID(u.Task)
	}
	slices.SortStableFunc(s.Certs, func(a, b state.Cert) int {
		return cmp.Or(cmp.Compare(a.PR, b.PR), cmp.Compare(a.Target, b.Target))
	})
	s.Certs = lastN(s.Certs, maxCerts)
}

// agentUpdate is an agent's reported status; nil fields keep their
// recorded values.
type agentUpdate struct {
	Name, Status      string
	PR, Task, Machine *string
}

func applyAgent(s *state.State, u agentUpdate) {
	now := Now()
	g := find(&s.Agents, func(g *state.Agent) bool { return g.Name == u.Name },
		func() state.Agent { return state.Agent{Name: u.Name, Started: now} })
	g.Status, g.At = u.Status, now
	setIf(&g.PR, u.PR)
	setIf(&g.Task, u.Task)
	setIf(&g.Machine, u.Machine)
	today := now[:10]
	s.Agents = slices.DeleteFunc(s.Agents, func(g state.Agent) bool { return (g.Status == "done" || g.Status == "lost") && g.At < today })
	s.Agents = lastN(s.Agents, maxAgents)
}

// runUpdate is a remote test run's reported status; nil fields keep their
// recorded values.
type runUpdate struct {
	ID, Status       string
	Host, Cmd, Label *string
}

func applyRun(s *state.State, u runUpdate) {
	now := Now()
	r := find(&s.Runs, func(r *state.Run) bool { return r.ID == u.ID },
		func() state.Run { return state.Run{ID: u.ID, Started: now} })
	r.Status, r.At = u.Status, now
	setIf(&r.Host, u.Host)
	setIf(&r.Cmd, u.Cmd)
	setIf(&r.Label, u.Label)
	s.Runs = lastN(s.Runs, maxRuns)
}

func applyLog(s *state.State, text string) {
	s.Log = lastN(append(s.Log, state.LogEntry{At: Now(), Text: text}), maxLog)
}

func setIf(dst *string, v *string) {
	if v != nil {
		*dst = *v
	}
}

// coordAsk queues a question: agents' questions go to the coordinator,
// who answers them or rewrites them for the owner (--owner).
func coordAsk(text string, f coordFlags, owner bool) error {
	pr, _ := f.get("title")
	def, _ := f.get("default")
	blocks, _ := f.get("blocks")
	q := state.Question{PR: pr, Question: text, Default: def, Asked: UTCNowISO(), Blocks: blocks}
	if !owner {
		q.ID = state.TextID(UUID4Hex())
		q.Agent = cmp.Or(*f.values["machine"], "agent")
	}
	err := updateQuestions(!owner, func(rows []state.Question) ([]state.Question, bool) {
		if owner {
			last := 0
			for _, r := range rows {
				if n, ok := r.ID.Number(); ok {
					last = max(last, n)
				}
			}
			q.ID = state.NumberID(last + 1)
		}
		return append(rows, q), true
	})
	if err != nil {
		return err
	}
	if owner {
		fmt.Fprintln(app.Stdout, q.ID)
	} else {
		fmt.Fprintln(app.Stdout, "sent to the coordinator")
	}
	return nil
}

// coordAnswers prints the owner's questions and their answers.
func coordAnswers() error {
	rows, err := state.LoadQuestions(questionsPath(false))
	if err != nil {
		return err
	}
	for _, q := range rows {
		fmt.Fprintf(app.Stdout, "Q%s [%s] %s\n   -> %s\n", q.ID, cmp.Or(q.AnsweredAt, "open"), q.Question, q.Answer)
	}
	return nil
}

// coordSynced is what sync read from GitHub, before it takes the state lock.
type coordSynced struct {
	open  map[int]string // the tracked open PRs' titles
	order []int
	// stages are the stages of the recorded PRs that are no longer open,
	// with the stage each had when it was looked up.
	stages map[int]struct{ from, to string }
}

// coordFetch reads the tracked PRs' titles and stages from GitHub.
func coordFetch(ctx context.Context) (*coordSynced, error) {
	var listed []struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Author struct {
			Login string `json:"login"`
		} `json:"author"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := ghJSON(ctx, &listed, openPRListing("number,title,author,labels")...); err != nil {
		return nil, err
	}
	c := &coordSynced{open: map[int]string{}, stages: map[int]struct{ from, to string }{}}
	for _, pr := range listed {
		tracked := pr.Author.Login != "" && P.Authors[pr.Author.Login]
		for _, l := range pr.Labels {
			if l.Name == P.Cfg.Labels.Priority || l.Name == P.Cfg.Labels.LandAsap {
				tracked = true
			}
		}
		if tracked {
			if _, seen := c.open[pr.Number]; !seen {
				c.order = append(c.order, pr.Number)
			}
			c.open[pr.Number] = pr.Title
		}
	}
	if !openPRsComplete(len(listed)) {
		return c, nil // a PR that is not listed may still be open
	}
	s, err := loadState()
	if err != nil {
		return nil, err
	}
	var missing []state.PR
	for _, pr := range s.PRs {
		if _, ok := c.open[pr.Number]; ok || pr.Stage == "merged" || pr.Stage == "closed" {
			continue
		}
		missing = append(missing, pr)
	}
	stages := make([]string, len(missing))
	if len(missing) > 0 {
		unique := make([]int, 0, len(missing))
		seen := make(map[int]bool, len(missing))
		for _, pr := range missing {
			if !seen[pr.Number] {
				seen[pr.Number] = true
				unique = append(unique, pr.Number)
			}
		}
		resolved := make(map[int]string, len(unique))
		var fallback []int
		for chunk := range slices.Chunk(unique, 50) {
			var sel strings.Builder
			for _, n := range chunk {
				fmt.Fprintf(&sel, "p%d:pullRequest(number:%d){state} ", n, n)
			}
			repo, err := landingQuery[map[string]*struct {
				State string `json:"state"`
			}](ctx, sel.String())
			if err != nil {
				var unavail *unavailableError
				if ctx.Err() != nil || errors.As(err, &unavail) {
					return nil, err
				}
				fallback = append(fallback, chunk...)
				continue
			}
			for _, n := range chunk {
				pr, ok := (*repo)[fmt.Sprintf("p%d", n)]
				if !ok {
					fallback = append(fallback, n)
					continue
				}
				if pr != nil {
					resolved[n] = strings.ToLower(strings.TrimSpace(pr.State))
				} else {
					resolved[n] = ""
				}
			}
		}
		if len(fallback) > 0 {
			fbStages := make([]string, len(fallback))
			if err := parallel(len(fallback), 6, func(k int) error {
				res, err := runCapture(ctx, GhArgv("pr", "view", strconv.Itoa(fallback[k]), "--json", "state", "--jq", ".state"), ghTimeout)
				if err != nil {
					return err
				}
				fbStages[k] = strings.ToLower(strings.TrimSpace(res.Stdout))
				return nil
			}); err != nil {
				return nil, err
			}
			for k, n := range fallback {
				resolved[n] = fbStages[k]
			}
		}
		for k, pr := range missing {
			stages[k] = resolved[pr.Number]
		}
	}
	for k, pr := range missing {
		if stages[k] != "" {
			c.stages[pr.Number] = struct{ from, to string }{pr.Stage, stages[k]}
		}
	}
	return c, nil
}

// apply records what was read. A stage another command changed meanwhile
// stays.
func (c *coordSynced) apply(s *state.State) {
	for i := range s.PRs {
		pr := &s.PRs[i]
		if stage, ok := c.stages[pr.Number]; ok && pr.Stage == stage.from {
			pr.Stage = stage.to
		}
	}
	for _, n := range c.order {
		pr := find(&s.PRs, func(p *state.PR) bool { return p.Number == n }, func() state.PR { return state.PR{Number: n, Stage: "todo"} })
		pr.Title = c.open[n]
	}
	sortPRs(s.PRs)
}

func sortPRs(prs []state.PR) {
	slices.SortStableFunc(prs, func(a, b state.PR) int { return cmp.Compare(a.Number, b.Number) })
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("state.json", "questions.json", "agent_questions.json")
