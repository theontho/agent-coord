package main

// Wait for a batch of main failures, queue drops, questions, or idle hosts
// (events.py).

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const (
	eventsJournal         = "events_journal.json"
	eventsDefaultConsumer = "supervisor"
	eventsProducerLock    = "event-collect.lock"
)

var eventsParkedLabels = map[string]bool{"check-later": true, "research-done": true, "hands-off": true}

// eventItem is an (id, message) pair.
type eventItem struct{ Key, Message string }

func eventsHere() string { return P.Data }

func eventsKnownFile() string { return filepath.Join(P.Data, "events_known.json") }

// eventsIgnoredChecks is IGNORED_CHECKS.
func eventsIgnoredChecks() []string {
	var out []string
	for _, p := range asList(P.Get("events", "ignored_check_prefixes", []any{P.CertPrefix})) {
		out = append(out, PyStr(p))
	}
	return out
}

func eventsEmptyJournal() *Map {
	return NewMap("events", []any{}, "consumers", NewMap(), "legacy_seen", []any{})
}

// eventsReadJournal reads the journal; only a missing file yields an empty one.
func eventsReadJournal() *Map {
	path := filepath.Join(eventsHere(), eventsJournal)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return eventsEmptyJournal()
		}
		panic(FromOSError(err, path))
	}
	v, perr := JSONLoads(data)
	if perr != nil {
		panic(perr)
	}
	m, ok := v.(*Map)
	if !ok {
		panic(TypeError("journal is not a JSON object"))
	}
	return m
}

func eventsTimestamp() string {
	return IsoFormat(time.Now().UTC().Truncate(time.Second))
}

// eventsGhRun is subprocess.run for events' gh calls (patched by tests).
var eventsGhRun = Run

func eventsGh(args ...string) string {
	r := eventsGhRun(GhArgv(args...), RunOpts{Capture: true, Timeout: 90})
	if r.Code != 0 {
		fmt.Fprintf(os.Stderr, "events: %s\n", strings.TrimSpace(r.Stderr))
		return ""
	}
	return r.Stdout
}

// eventsPartition is str.partition.
func eventsPartition(s, sep string) (string, string) {
	before, after, _ := strings.Cut(s, sep)
	return before, after
}

func eventsMainFailures() []eventItem {
	sha := strings.TrimSpace(eventsGh("api", fmt.Sprintf("repos/%s/commits/%s", P.Repo, P.Base), "--jq", ".sha"))
	if sha == "" {
		return nil
	}
	runs := eventsGh("api", fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=100", P.Repo, sha), "--paginate", "--jq",
		`.check_runs[] | select(.status=="completed" and (.conclusion=="failure" or .conclusion=="timed_out"))`+
			` | "\(.name)\t\(.html_url)"`)
	var events []eventItem
	known := map[string]bool{}
	for _, k := range asList(P.Get("events", "known_checks", []any{})) {
		known[PyRepr(k)] = true
	}
	for _, k := range asList(Load(eventsKnownFile(), []any{})) {
		known[PyRepr(k)] = true
	}
	ignored := eventsIgnoredChecks()
	for _, line := range splitLines(runs) {
		name, url := eventsPartition(line, "\t")
		skip := known[PyRepr(name)]
		for _, prefix := range ignored {
			if strings.HasPrefix(name, prefix) {
				skip = true
			}
		}
		if !skip {
			events = append(events, eventItem{
				fmt.Sprintf("main:%s:%s", sha, name),
				fmt.Sprintf("MAIN RED: '%s' failed on main %s — %s", name, lmPrefix(sha, 9), url),
			})
		}
	}
	return events
}

func eventsQueueRemovals() []eventItem {
	q := `{repository(owner:"__OWNER__",name:"__REPO__"){pullRequests(states:OPEN,first:60,` +
		"orderBy:{field:UPDATED_AT,direction:DESC}){nodes{number title timelineItems(last:1," +
		"itemTypes:[REMOVED_FROM_MERGE_QUEUE_EVENT]){nodes{... on RemovedFromMergeQueueEvent{reason createdAt}}}}}}}"
	q = strings.ReplaceAll(q, "__OWNER__", P.RepoOwner)
	q = strings.ReplaceAll(q, "__REPO__", P.RepoName)
	q = strings.ReplaceAll(q, `branch:"main"`, fmt.Sprintf(`branch:"%s"`, P.Base))
	out := eventsGh("api", "graphql", "-f", "query="+q)
	var events []eventItem
	if out == "" {
		return events
	}
	parsed, err := JSONLoadsString(out)
	if err != nil {
		panic(err)
	}
	for _, pr := range IdxList(parsed, "data", "repository", "pullRequests", "nodes") {
		for _, ev := range IdxList(pr, "timelineItems", "nodes") {
			if !Truthy(ev) {
				continue
			}
			reason := ev.(*Map).Get("reason")
			if reason == nil || reason == "manual" || reason == "merged" {
				continue
			}
			number := PyStr(Idx(pr, "number"))
			created := PyStr(Idx(ev, "createdAt"))
			events = append(events, eventItem{
				fmt.Sprintf("dropped:%s:%s", number, created),
				fmt.Sprintf("DROPPED: #%s (%s) removed from merge queue: %s at %s",
					number, eventsSlice(Idx(pr, "title"), 60), PyStr(Idx(ev, "reason")), created),
			})
		}
	}
	return events
}

// eventsSlice is value[:n] for a str (TypeError otherwise).
func eventsSlice(value any, n int) string {
	s, ok := value.(string)
	if !ok {
		panic(TypeError("'" + pyTypeName(value) + "' object is not subscriptable"))
	}
	return lmPrefix(s, n)
}

// eventsReadQueue is json.loads(path.read_text()) or nil on OSError/ValueError.
func eventsReadQueue(name string) (any, bool) {
	data, err := os.ReadFile(filepath.Join(eventsHere(), name))
	if err != nil {
		return nil, false
	}
	v, perr := JSONLoads(data)
	if perr != nil {
		return nil, false
	}
	return v, true
}

// eventsIter iterates a JSON value like a Python for loop.
func eventsIter(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case *Map:
		return ToAny(x.Keys())
	case string:
		out := []any{}
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	}
	panic(TypeError("'" + pyTypeName(v) + "' object is not iterable"))
}

// eventsGet is q.get(key) on a row that must be a dict.
func eventsGet(q any, key string) any {
	m, ok := q.(*Map)
	if !ok {
		panic(&PyErr{Type: "AttributeError", Msg: "'" + pyTypeName(q) + "' object has no attribute 'get'"})
	}
	return m.Get(key)
}

func eventsAnswers() []eventItem {
	qs, ok := eventsReadQueue("questions.json")
	if !ok {
		return nil
	}
	var out []eventItem
	for _, q := range eventsIter(qs) {
		if !Truthy(eventsGet(q, "answer")) || strings.HasPrefix(PyStr(Idx(q, "answer")), "(coordinator)") {
			continue
		}
		id := PyStr(Idx(q, "id"))
		out = append(out, eventItem{
			fmt.Sprintf("answer:%s:%s", id, PyStr(eventsGet(q, "answered_at"))),
			fmt.Sprintf("ANSWER Q%s: %s  (question: %s)", id, PyStr(Idx(q, "answer")), eventsSlice(Idx(q, "question"), 160)),
		})
	}
	return out
}

func eventsAgentQuestions() []eventItem {
	qs, ok := eventsReadQueue("agent_questions.json")
	if !ok {
		return nil
	}
	var out []eventItem
	for _, q := range eventsIter(qs) {
		if Truthy(eventsGet(q, "answer")) {
			continue
		}
		msg := fmt.Sprintf("AGENT QUESTION from %s about %s: %s", PyStr(Idx(q, "agent")), PyStr(eventsGet(q, "pr")), PyStr(Idx(q, "question")))
		if Truthy(eventsGet(q, "default")) {
			msg += fmt.Sprintf(" [default: %s]", PyStr(Idx(q, "default")))
		}
		if Truthy(eventsGet(q, "blocks")) {
			msg += fmt.Sprintf(" [blocks: %s]", PyStr(Idx(q, "blocks")))
		}
		out = append(out, eventItem{"agentq:" + PyStr(Idx(q, "id")), msg})
	}
	return out
}

func eventsReachableIdleHosts(state *Map, project *Project, now float64) []string {
	observed := state.Get("hosts_observed_at")
	if observed == nil {
		return nil
	}
	o, _ := AsFloat(observed)
	if d := now - o; !(0 <= d && d <= hostActivityProbeWindow(project)) {
		return nil
	}
	busy := hostActivityBusyHosts(state, project.Hosts)
	hosts := state.Map("hosts")
	var out []string
	for _, key := range project.Hosts.Keys() {
		spec := project.Hosts.Map(key)
		obs := hosts.Map(key)
		if Truthy(spec.GetOr("idle_alert", true)) && !busy[key] && obs.Truthy("reachable") && Truthy(obs.GetOr("activity_known", true)) {
			out = append(out, key)
		}
	}
	return out
}

func eventsIdleHosts(state *Map, project *Project, now float64) []eventItem {
	threshold, _ := AsFloat(project.Get("events", "idle_minutes", 45))
	var events []eventItem
	for _, key := range eventsReachableIdleHosts(state, project, now) {
		observedAt, _ := AsFloat(Idx(state, "hosts_observed_at"))
		episode := state.Map("host_idle").Map(key)
		since := episode.Get("since")
		if since == nil {
			continue
		}
		s, _ := AsFloat(since)
		if observedAt-s >= threshold*60 {
			minutes := int(math.Floor((observedAt - s) / 60))
			host := PyStr(project.Hosts.Map(key).GetOr("display", key))
			events = append(events, eventItem{
				fmt.Sprintf("idle:%s:%s", key, PyStr(Idx(episode, "id"))),
				fmt.Sprintf("IDLE: %s has had no agent, lease or long run for %d min", host, minutes),
			})
		}
	}
	if len(events) > 0 {
		if hint := azureBudgetSuggestion(project, FromUnix(now).UTC()); hint != "" {
			for i := range events {
				events[i].Message += "; " + hint
			}
		}
	}
	return events
}

var eventsSignedInLoginCache string

// eventsSignedInLogin caches only a successful lookup so a transient gh
// failure is retried. It returns "" when unknown.
func eventsSignedInLogin() string {
	if eventsSignedInLoginCache != "" {
		return eventsSignedInLoginCache
	}
	var login string
	if err := Try(func() { login = strings.TrimSpace(eventsGh("api", "user", "--jq", ".login")) }, "OSError", "SubprocessError"); err != nil {
		fmt.Fprintf(os.Stderr, "events: viewer login: %s\n", err.Msg)
		return ""
	}
	if login == "" || login == "null" || strings.IndexFunc(login, unicode.IsSpace) >= 0 {
		return ""
	}
	eventsSignedInLoginCache = casefold(login)
	return eventsSignedInLoginCache
}

// eventsEligibleIssue returns the first eligible open issue number (nil if none).
func eventsEligibleIssue() any {
	args := []string{"issue", "list", "--repo", P.Repo, "--state", "open", "--limit", "1000", "--json", "number,state,labels,author"}
	if search := P.Get("events", "queue_search", ""); Truthy(search) {
		args = append(args, "--search", PyStr(search))
	}
	out := eventsGh(args...)
	if out == "" {
		return nil
	}
	machinePrefix := casefold(PyStr(P.Get("labels", "machine_prefix", "machine-")))
	creatorOnly := casefold(PyStr(P.Get("labels", "creator_only", "creator-only")))
	parsed, err := JSONLoadsString(out)
	if err != nil {
		panic(err)
	}
	for _, issue := range eventsIter(parsed) {
		if Idx(issue, "state") != "OPEN" {
			continue
		}
		labels := map[string]bool{}
		for _, label := range eventsIter(Idx(issue, "labels")) {
			name, ok := Idx(label, "name").(string)
			if !ok {
				panic(&PyErr{Type: "AttributeError", Msg: "object has no attribute 'casefold'"})
			}
			labels[casefold(name)] = true
		}
		parked := false
		for l := range labels {
			if eventsParkedLabels[l] || strings.HasPrefix(l, machinePrefix) {
				parked = true
			}
		}
		if parked {
			continue
		}
		if creatorOnly != "" && labels[creatorOnly] {
			viewer := eventsSignedInLogin()
			author, _ := eventsGet(issue, "author").(*Map)
			authorLogin, isStr := author.Get("login").(string)
			if viewer == "" || !isStr || casefold(authorLogin) != viewer {
				continue
			}
		}
		return Idx(issue, "number")
	}
	return nil
}

func eventsInactiveMinutes(since, at any) int {
	parse := func(v any) time.Time {
		s, ok := v.(string)
		if !ok {
			panic(TypeError("fromisoformat: argument must be str"))
		}
		t, _, ok := ParseISO(s)
		if !ok {
			panic(ValueError("Invalid isoformat string: " + pyStrRepr(s)))
		}
		return t
	}
	return int(math.Floor(parse(at).Sub(parse(since)).Seconds() / 60))
}

// eventsActivitySince is supervisor.get("last_heartbeat") or
// supervisor.get("monitoring_since").
func eventsActivitySince(supervisor *Map) any {
	if v := supervisor.Get("last_heartbeat"); Truthy(v) {
		return v
	}
	return supervisor.Get("monitoring_since")
}

func eventsSetDefaultMap(m *Map, key string) *Map {
	if v, ok := m.Lookup(key); ok {
		sm, isMap := v.(*Map)
		if !isMap {
			panic(TypeError("'" + pyTypeName(v) + "' object does not support item assignment"))
		}
		return sm
	}
	sm := NewMap()
	m.Set(key, sm)
	return sm
}

func eventsAppend(journal *Map, row *Map) {
	events, ok := Idx(journal, "events").([]any)
	if !ok {
		panic(&PyErr{Type: "AttributeError", Msg: "object has no attribute 'append'"})
	}
	journal.Set("events", append(events, row))
}

func eventsHeartbeat(ownerResume bool) {
	WithLock("events-journal.lock", true, "", func() {
		journal := eventsReadJournal()
		path := filepath.Join(eventsHere(), eventsJournal)
		if !Exists(path) {
			// Let the first collector still import legacy seen IDs.
			journal.Set("collection_pending", true)
		}
		supervisor := eventsSetDefaultMap(journal, "supervisor")
		at := eventsTimestamp()
		since := eventsActivitySince(supervisor)
		if ownerResume && Truthy(since) {
			minutes := eventsInactiveMinutes(since, at)
			limit, _ := AsInt(P.Get("events", "supervisor_idle_minutes", 30))
			if minutes >= limit {
				eventsAppend(journal, NewMap(
					"id", "owner-resume:"+PyStr(since),
					"at", at,
					"message", fmt.Sprintf("OWNER-RESUME: owner prompted the supervisor after %d min without a heartbeat", minutes),
				))
			}
		}
		supervisor.Set("last_heartbeat", at)
		Save(path, journal)
	})
}

func eventsCollect(legacyBaseline bool) {
	events := append(eventsAnswers(), eventsAgentQuestions()...)
	lifecycle := Load(filepath.Join(eventsHere(), "lifecycle.json"), NewMap())
	for _, r := range eventsIter(eventsGetOr(lifecycle, "review_rounds", []any{})) {
		row := r
		if Idx(row, "merged") != nil {
			continue
		}
		if rounds, _ := AsFloat(Idx(row, "rounds")); rounds >= lifecycleModelReviewEscalation {
			pr := PyStr(Idx(row, "pr"))
			events = append(events, eventItem{
				"review-rounds:" + pr,
				fmt.Sprintf("REVIEW ESCALATION: PR #%s has %s Copilot review rounds; check the recurring findings before another push — %s/pull/%s",
					pr, PyStr(Idx(row, "rounds")), P.Web, pr),
			})
		}
	}
	for _, source := range []func() []eventItem{eventsMainFailures, eventsQueueRemovals} {
		var found []eventItem
		if err := Try(func() { found = source() }, "OSError", "ValueError", "KeyError", "TypeError", "SubprocessError"); err != nil {
			fmt.Fprintf(os.Stderr, "events: %s\n", err.Msg)
		}
		events = append(events, found...)
	}
	state, _ := Load(filepath.Join(eventsHere(), "state.json"), NewMap()).(*Map)
	events = append(events, eventsIdleHosts(state, P, UnixNow())...)
	var since any
	var at string
	seen := map[string]bool{}
	WithLock("events-journal.lock", true, "", func() {
		path := filepath.Join(eventsHere(), eventsJournal)
		journal := eventsReadJournal()
		first := !Exists(path)
		if !first {
			first = Truthy(journal.Pop("collection_pending", false))
		}
		if first {
			seenPath := filepath.Join(eventsHere(), "events_seen.json")
			data, err := os.ReadFile(seenPath)
			switch {
			case err == nil:
				v, perr := JSONLoads(data)
				if perr != nil {
					panic(perr)
				}
				journal.Set("legacy_seen", v)
			case errors.Is(err, os.ErrNotExist):
				legacy := []any{}
				if legacyBaseline {
					keys := map[string]bool{}
					for _, e := range events {
						if !strings.HasPrefix(e.Key, "idle:") && !strings.HasPrefix(e.Key, "review-rounds:") {
							keys[e.Key] = true
						}
					}
					sorted := make([]string, 0, len(keys))
					for k := range keys {
						sorted = append(sorted, k)
					}
					sort.Strings(sorted)
					legacy = ToAny(sorted)
				}
				journal.Set("legacy_seen", legacy)
			default:
				panic(FromOSError(err, seenPath))
			}
		}
		for _, k := range eventsIter(Idx(journal, "legacy_seen")) {
			seen[PyStr(k)] = true
		}
		for _, row := range eventsIter(Idx(journal, "events")) {
			seen[PyStr(Idx(row, "id"))] = true
		}
		at = eventsTimestamp()
		changed := first
		supervisor := eventsSetDefaultMap(journal, "supervisor")
		since = eventsActivitySince(supervisor)
		if since == nil {
			since = at
			supervisor.Set("monitoring_since", at)
			changed = true
		}
		for _, e := range events {
			if !seen[e.Key] {
				eventsAppend(journal, NewMap("id", e.Key, "at", at, "message", e.Message))
				seen[e.Key] = true
				changed = true
			}
		}
		if changed {
			Save(path, journal)
		}
	})
	key := "supervisor-idle:" + PyStr(since)
	limit, _ := AsInt(P.Get("events", "supervisor_idle_minutes", 30))
	if !seen[key] && eventsInactiveMinutes(since, at) >= limit {
		eventsCollectSupervisorIdle(key, since)
	}
}

// eventsGetOr is d.get(key, def) on a value that must be a dict.
func eventsGetOr(d any, key string, def any) any {
	m, ok := d.(*Map)
	if !ok {
		panic(&PyErr{Type: "AttributeError", Msg: "'" + pyTypeName(d) + "' object has no attribute 'get'"})
	}
	return m.GetOr(key, def)
}

func eventsCollectSupervisorIdle(key string, since any) {
	idleNow := func() []string {
		state, _ := Load(filepath.Join(eventsHere(), "state.json"), NewMap()).(*Map)
		return eventsReachableIdleHosts(state, P, UnixNow())
	}
	if len(idleNow()) == 0 {
		return
	}
	var issue any
	if err := Try(func() { issue = eventsEligibleIssue() }, "OSError", "ValueError", "KeyError", "TypeError", "SubprocessError"); err != nil {
		fmt.Fprintf(os.Stderr, "events: issue queue: %s\n", err.Msg)
		return
	}
	if issue == nil {
		return
	}
	WithLock("events-journal.lock", true, "", func() {
		journal := eventsReadJournal()
		// A heartbeat or host update may have arrived during the GitHub query.
		if !PyEqual(eventsActivitySince(IdxMap(journal, "supervisor")), since) {
			return
		}
		hosts := idleNow()
		if len(hosts) == 0 {
			return
		}
		names := make([]string, len(hosts))
		for i, host := range hosts {
			names[i] = PyStr(P.Hosts.Map(host).GetOr("display", host))
		}
		at := eventsTimestamp()
		minutes := eventsInactiveMinutes(since, at)
		eventsAppend(journal, NewMap(
			"id", key,
			"at", at,
			"message", fmt.Sprintf("SUPERVISOR-IDLE: no heartbeat for %d min; idle hosts: %s; eligible queue item: #%s",
				minutes, strings.Join(names, ", "), PyStr(issue)),
		))
		Save(filepath.Join(eventsHere(), eventsJournal), journal)
	})
}

// eventsSleep is time.sleep (patched by tests).
var eventsSleep = func(seconds float64) { time.Sleep(time.Duration(seconds * float64(time.Second))) }

func eventsCollectMain(args []string) int {
	parser := NewParser("Collect events independently of waiters.")
	parser.Add("--once").SetAction("store_true")
	ns := parser.Parse(args)
	interval, _ := AsFloat(P.Get("events", "interval", 90))
	release := Locked(eventsProducerLock, true, "")
	defer release()
	for {
		if err := Try(func() { eventsCollect(false) }, "OSError", "ValueError", "KeyError", "TypeError"); err != nil {
			fmt.Fprintf(os.Stderr, "event-collect: %s\n", err.Msg)
			if ns.Bool("once") {
				return 1
			}
		}
		if ns.Bool("once") {
			return 0
		}
		eventsSleep(interval)
	}
}

// eventsPySlice is list[start:] with Python's index clamping.
func eventsPySlice(list []any, start int) []any {
	if start < 0 {
		start += len(list)
		if start < 0 {
			start = 0
		}
	}
	if start > len(list) {
		return []any{}
	}
	return list[start:]
}

// eventsWrite prints text and flushes; a closed reader raises
// BrokenPipeError like Python's print.
func eventsWrite(text string) {
	if _, err := os.Stdout.WriteString(text); err != nil {
		if errors.Is(err, syscall.EPIPE) {
			panic(&PyErr{Type: "BrokenPipeError", Msg: "[Errno 32] Broken pipe", Cause: err})
		}
		panic(FromOSError(err, ""))
	}
}

func eventsDeliver(consumer string, asJSON bool) bool {
	journal := eventsReadJournal()
	cursor, _ := AsInt(eventsGetOr(eventsGetOr(Idx(journal, "consumers"), consumer, NewMap()), "cursor", 0))
	batch := eventsPySlice(IdxList(journal, "events"), cursor)
	if len(batch) == 0 {
		return false
	}
	var body string
	if asJSON {
		body = JSONCompact(batch)
	} else {
		lines := make([]string, len(batch))
		for i, row := range batch {
			lines[i] = PyStr(Idx(row, "message"))
		}
		body = strings.Join(lines, "\n")
	}
	eventsWrite(body + "\n")
	// A failed output never advances the cursor. The waiter lock keeps reads for
	// this consumer exclusive even while the producer appends to the journal.
	WithLock("events-journal.lock", true, "", func() {
		journal := eventsReadJournal()
		IdxMap(journal, "consumers").Set(consumer, NewMap(
			"cursor", cursor+len(batch),
			"last_consumed", eventsTimestamp(),
		))
		Save(filepath.Join(eventsHere(), eventsJournal), journal)
	})
	return true
}

func eventsWaitForEvents(consumer string, asJSON bool, interval float64, legacyBaseline bool) {
	var pollAt time.Time
	var previous os.FileInfo
	announced := false
	path := filepath.Join(eventsHere(), eventsJournal)
	for {
		if fi, err := os.Stat(path); err == nil {
			if previous == nil || !os.SameFile(previous, fi) || !previous.ModTime().Equal(fi.ModTime()) {
				if eventsDeliver(consumer, asJSON) {
					return
				}
				previous = fi
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			panic(FromOSError(err, path))
		}
		if !time.Now().Before(pollAt) {
			collected := false
			err := Try(func() {
				release := Locked(eventsProducerLock, false, "")
				defer release()
				if !announced && !legacyBaseline {
					fmt.Fprintln(os.Stderr, "events: no collector is running; collecting while waiting")
					announced = true
				}
				eventsCollect(legacyBaseline)
				collected = true
			}, "BlockingIOError")
			// BlockingIOError: the run service (or another legacy waiter) owns detection.
			if err == nil && collected {
				pollAt = time.Now().Add(time.Duration(interval * float64(time.Second)))
				continue
			}
		}
		eventsSleep(1)
	}
}

func eventsMain(args []string) int {
	parser := NewParser("Wait for a batch of main failures, queue drops, questions, or idle hosts.")
	parser.Add("interval").SetNargs("?").SetType("int").SetHelp("legacy poll interval")
	parser.Add("--wait").SetAction("store_true").SetHelp("read the journal, collecting if no service is running")
	parser.Add("--consumer").SetDefault(eventsDefaultConsumer).SetHelp("cursor name (default: supervisor)")
	parser.Add("--json").SetAction("store_true").SetHelp("include stable event IDs")
	ns := parser.Parse(args)
	if ns.Bool("wait") && ns["interval"] != nil {
		parser.Error("interval is for legacy polling, not --wait")
	}
	consumer := ns.Str("consumer")
	if len([]rune(consumer)) > 64 || !slugRe.MatchString(consumer) {
		parser.Error("consumer must be a slug of at most 64 characters")
	}
	var interval float64
	if ns["interval"] != nil {
		interval = float64(ns.Int("interval"))
	} else {
		interval, _ = AsFloat(P.Get("events", "interval", 90))
	}
	if interval < 1 {
		parser.Error("interval must be positive")
	}
	var release func()
	if err := Try(func() { release = Locked(fmt.Sprintf("events-wait-%s.lock", consumer), false, "") }, "BlockingIOError"); err != nil {
		fmt.Fprintf(os.Stderr, "events: consumer %s already has a waiter\n", pyStrRepr(consumer))
		return 1
	}
	defer release()
	// Let a closed reader surface as EPIPE (BrokenPipeError) instead of SIGPIPE.
	signal.Ignore(syscall.SIGPIPE)
	eventsWaitForEvents(consumer, ns.Bool("json"), interval, !ns.Bool("wait"))
	return 0
}

func init() {
	registerCommand("events", eventsMain)
	registerCommand("event-collect", eventsCollectMain)
}
