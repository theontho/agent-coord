package main

// Update the coordinator dashboard state.
//
//	pr NUM STAGE [--machine M] [--note TEXT] [--title T]
//	machine NAME STATUS [--os OS] [--task TEXT]
//	log TEXT
//	headline TEXT
//	ask "QUESTION" [--default TEXT]
//	answers            # print answered questions
//	sync               # refresh PR titles/list from gh

import (
	"cmp"
	"flag"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
)

func coordStatePath() string { return filepath.Join(P.Data, "state.json") }

// coordDeriveMachines builds machine cards from dashboard work and host probes.
func coordDeriveMachines(s *Map, hosts []*config.Host, busy map[string]bool) {
	certs := s.List("certs")
	machines := []any{}
	for _, spec := range hosts {
		host := spec.Key
		if !spec.Dashboard {
			continue
		}
		var running, queued []*Map
		for _, c := range certs {
			cm, _ := c.(*Map)
			if cm.Get("host") != host {
				continue
			}
			switch cm.Get("status") {
			case "running":
				running = append(running, cm)
			case "queued":
				queued = append(queued, cm)
			}
		}
		var parts []string
		for _, c := range running {
			parts = append(parts, fmt.Sprintf("certifying #%s %s (%s)", Str(c.Get("pr")), Str(c.Get("target")), Str(c.Get("sha"))))
		}
		task := strings.Join(parts, "; ")
		if len(queued) > 0 {
			q := make([]string, len(queued))
			for i, c := range queued {
				q[i] = fmt.Sprintf("#%s %s", Str(c.Get("pr")), Str(c.Get("target")))
			}
			if task != "" {
				task += "; "
			}
			task += "queued: " + strings.Join(q, ", ")
		}
		var tests []string
		for _, r := range s.List("runs") {
			rm, _ := r.(*Map)
			if rm.Get("host") == host && rm.Get("status") == "running" {
				tests = append(tests, "tests for "+Str(rm.Get("label")))
			}
		}
		if len(tests) > 0 {
			if task != "" {
				task += "; "
			}
			task += strings.Join(tests, "; ")
		}
		if spec.SSH == "" {
			prefix := "coordinator, dashboard, implementer agents"
			if task != "" {
				task = prefix + "; " + task
			} else {
				task = prefix
			}
		}
		reachable, hasReach := s.Map("hosts").Map(host).Lookup("reachable")
		var status string
		switch {
		case hasReach && reachable == false:
			status = "offline"
		case busy[host]:
			status = "busy"
		case Truthy(reachable):
			status = "idle"
		default:
			status = "unknown"
		}
		since := s.Map("host_idle").Map(host).Get("since")
		if status == "idle" && since != nil {
			f, _ := AsFloat(since)
			stamp := Strftime("%Y-%m-%d %H:%M", FromUnix(f))
			if task != "" {
				task += " · "
			}
			task += "idle since " + stamp
		}
		machines = append(machines, NewMap(
			"name", spec.DisplayName(),
			"os", cmp.Or(spec.Description, spec.Platform),
			"status", status,
			"task", task,
		))
	}
	s.Set("machines", machines)
}

// listOf returns d[k] as a list, creating it (setdefault(k, [])).
func listOf(d *Map, k string) []any {
	l, ok := d.Get(k).([]any)
	if !ok {
		l = []any{}
		d.Set(k, l)
	}
	return l
}

func lastN(list []any, n int) []any {
	if len(list) > n {
		return list[len(list)-n:]
	}
	return list
}

func coordMain(argv []string) int {
	cl := newCommandLine(argv[0], "[ARGS...]", "read or update coordinator state")
	values := map[string]*string{}
	for _, f := range []struct{ name, usage string }{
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
		values[f.name] = cl.String(f.name, "", f.usage)
	}
	cl.StringVar(values["title"], "pr", "", "same as --title")
	owner := cl.Bool("owner", false, "coordinator only: queue for the repository owner")
	ownerResume := cl.Bool("owner-resume", false, "record a long gap ended by an owner nudge (agent supervisor heartbeat)")
	args, err := cl.Parse(argv[1:])
	if err != nil {
		return cl.Fail(err)
	}
	set := map[string]bool{}
	cl.Visit(func(f *flag.Flag) { set[f.Name] = true })
	set["title"] = set["title"] || set["pr"]
	cmd := argv[0]
	if cmd == "agent" && len(args) == 2 && args[0] == "supervisor" && args[1] == "heartbeat" {
		eventsHeartbeat(*ownerResume)
		return 0
	}
	if *ownerResume {
		return cl.Fail(usagef("--owner-resume requires agent supervisor heartbeat"))
	}
	// optional is a flag's value, or nil when it was not given.
	optional := func(k string) any {
		if !set[k] {
			return nil
		}
		return *values[k]
	}
	arg := func(i int) string {
		if i >= len(args) {
			panic(&PyErr{Type: "IndexError", Msg: "list index out of range"})
		}
		return args[i]
	}
	atoi := func(s string) int {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			panic(ValueError(fmt.Sprintf("invalid integer %s", strconv.Quote(s))))
		}
		return n
	}
	release := LockPath(filepath.Join(P.Data, "state.lock"), true)
	defer release()
	s, ok := Load(coordStatePath(), nil).(*Map)
	if !ok {
		s = NewMap("prs", []any{}, "machines", []any{}, "log", []any{})
	}
	switch {
	case cmd == "pr":
		num, stage := atoi(arg(0)), arg(1)
		prs := listOf(s, "prs")
		var pr *Map
		for _, x := range prs {
			if xm, _ := x.(*Map); xm != nil && xm.Int("number") == num && IsInt(xm.Get("number")) {
				pr = xm
				break
			}
		}
		if pr == nil {
			pr = NewMap("number", num)
			prs = append(prs, pr)
		}
		pr.Set("stage", stage)
		for _, k := range []string{"machine", "note", "title"} {
			if v := optional(k); v != nil {
				pr.Set(k, v)
			}
		}
		sortByNumber(prs)
		s.Set("prs", prs)
	case cmd == "machine":
		machines := listOf(s, "machines")
		var m *Map
		for _, x := range machines {
			if xm, _ := x.(*Map); xm != nil && xm.Get("name") == arg(0) {
				m = xm
				break
			}
		}
		if m == nil {
			m = NewMap("name", arg(0))
			machines = append(machines, m)
			s.Set("machines", machines)
		}
		m.Set("status", arg(1))
		for _, k := range []string{"os", "task"} {
			if v := optional(k); v != nil {
				m.Set(k, v)
			}
		}
	case cmd == "cert":
		certs := listOf(s, "certs")
		pr := atoi(arg(0))
		target := optional("target")
		var c *Map
		for _, x := range certs {
			if xm, _ := x.(*Map); xm != nil && xm.Get("pr") == any(pr) && xm.Get("target") == target {
				c = xm
				break
			}
		}
		if c == nil {
			c = NewMap("pr", pr, "target", target)
			certs = append(certs, c)
		}
		c.UpdateKV("status", arg(1), "sha", optional("sha"), "host", optional("machine"), "at", Now())
		if Truthy(optional("task")) {
			c.Set("pid", optional("task"))
		}
		sort.SliceStable(certs, func(i, j int) bool {
			ci, cj := certs[i].(*Map), certs[j].(*Map)
			if ci.Int("pr") != cj.Int("pr") {
				return ci.Int("pr") < cj.Int("pr")
			}
			return ci.Str("target") < cj.Str("target")
		})
		s.Set("certs", lastN(certs, 80))
	case cmd == "agent":
		agents := listOf(s, "agents")
		var g *Map
		for _, x := range agents {
			if xm, _ := x.(*Map); xm != nil && xm.Get("name") == arg(0) {
				g = xm
				break
			}
		}
		if g == nil {
			g = NewMap("name", arg(0), "started", Now())
			agents = append(agents, g)
		}
		g.Set("status", arg(1))
		g.Set("at", Now())
		for _, kv := range [][2]string{{"pr", "title"}, {"task", "task"}, {"machine", "machine"}} {
			if v := optional(kv[1]); v != nil {
				g.Set(kv[0], v)
			}
		}
		today := Now()[:10]
		kept := []any{}
		for _, x := range agents {
			xm := x.(*Map)
			if xm.Get("status") != "done" || xm.Str("at") >= today {
				kept = append(kept, x)
			}
		}
		s.Set("agents", lastN(kept, 40))
	case cmd == "run":
		runs := listOf(s, "runs")
		var r *Map
		for _, x := range runs {
			if xm, _ := x.(*Map); xm != nil && xm.Get("id") == arg(0) {
				r = xm
				break
			}
		}
		if r == nil {
			r = NewMap("id", arg(0), "started", Now())
			runs = append(runs, r)
		}
		r.UpdateKV("status", arg(1), "at", Now())
		for _, kv := range [][2]string{{"host", "machine"}, {"cmd", "task"}, {"label", "title"}} {
			if v := optional(kv[1]); v != nil {
				r.Set(kv[0], v)
			}
		}
		s.Set("runs", lastN(runs, 40))
	case cmd == "log":
		log := append(append([]any{}, s.List("log")...), []any{Now(), strings.Join(args, " ")})
		s.Set("log", lastN(log, 200))
	case cmd == "headline":
		s.Set("headline", strings.Join(args, " "))
	case cmd == "ask" && !*owner:
		// Agents' questions go to the coordinator, who answers or rewrites them for the owner.
		Questions(true, func(rows []any) []any {
			agent := optional("machine")
			if !Truthy(agent) {
				agent = "agent"
			}
			pr := optional("title")
			if !Truthy(pr) {
				pr = ""
			}
			return append(rows, NewMap(
				"id", UUID4Hex(),
				"agent", agent,
				"pr", pr,
				"question", strings.Join(args, " "),
				"default", optional("default"),
				"asked", UTCNowISO(),
				"blocks", optional("blocks"),
			))
		})
		fmt.Fprintln(app.Stdout, "sent to the coordinator")
		return 0
	case cmd == "ask":
		rows := Questions(false, func(rows []any) []any {
			qid := 0
			for _, q := range rows {
				if n, ok := AsInt(q.(*Map).Get("id")); ok && n > qid {
					qid = n
				}
			}
			pr := optional("title")
			if !Truthy(pr) {
				pr = ""
			}
			return append(rows, NewMap(
				"id", qid+1,
				"question", strings.Join(args, " "),
				"pr", pr,
				"default", optional("default"),
				"asked", UTCNowISO(),
				"blocks", optional("blocks"),
			))
		})
		fmt.Fprintln(app.Stdout, Str(rows[len(rows)-1].(*Map).Get("id")))
		return 0
	case cmd == "answers":
		for _, q := range LoadList(filepath.Join(P.Data, "questions.json")) {
			qm := q.(*Map)
			at := qm.Get("answered_at")
			if !Truthy(at) {
				at = "open"
			}
			fmt.Fprintf(app.Stdout, "Q%s [%s] %s\n   -> %s\n", Str(qm.Get("id")), Str(at), Str(qm.Get("question")), Str(qm.Get("answer")))
		}
		return 0
	case cmd == "sync":
		out := Run(GhArgv("pr", "list", "--state", "open", "--limit", "100", "--json", "number,title,author,labels"),
			RunOpts{Capture: true, Check: true}).Stdout
		parsed, err := JSONLoadsString(out)
		if err != nil {
			panic(err)
		}
		openNums := NewMap()
		for _, x := range asList(parsed) {
			pr := x.(*Map)
			tracked := P.Authors[pr.Map("author").Str("login")] && pr.Map("author").Get("login") != nil
			for _, l := range pr.List("labels") {
				name := l.(*Map).Str("name")
				if name == P.Cfg.Labels.Priority || name == P.Cfg.Labels.LandAsap {
					tracked = true
				}
			}
			if tracked {
				openNums.Set(strconv.Itoa(pr.Int("number")), pr.Get("title"))
			}
		}
		prs := listOf(s, "prs")
		for _, x := range prs {
			pr := x.(*Map)
			stage := pr.Get("stage")
			if !openNums.Has(strconv.Itoa(pr.Int("number"))) && stage != "merged" && stage != "closed" {
				res := Run(GhArgv("pr", "view", strconv.Itoa(pr.Int("number")), "--json", "state", "--jq", ".state"),
					RunOpts{Capture: true})
				state := strings.ToLower(strings.TrimSpace(res.Stdout))
				if state != "" {
					pr.Set("stage", state)
				} else {
					pr.Set("stage", pr.Get("stage"))
				}
			}
		}
		known := map[int]bool{}
		for _, x := range prs {
			known[x.(*Map).Int("number")] = true
		}
		for _, key := range openNums.Keys() {
			num, _ := strconv.Atoi(key)
			title := openNums.Get(key)
			if !known[num] {
				prs = append(prs, NewMap("number", num, "title", title, "stage", "todo"))
			} else {
				for _, x := range prs {
					if x.(*Map).Int("number") == num {
						x.(*Map).Set("title", title)
						break
					}
				}
			}
		}
		sortByNumber(prs)
		s.Set("prs", prs)
	}
	coordDeriveMachines(s, P.Cfg.Hosts, hostActivityUpdateIdle(s, P, nil))
	s.Set("updated", Now())
	Save(coordStatePath(), s)
	return 0
}

func sortByNumber(list []any) {
	sort.SliceStable(list, func(i, j int) bool {
		return list[i].(*Map).Int("number") < list[j].(*Map).Int("number")
	})
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("state.json", "questions.json", "agent_questions.json")
