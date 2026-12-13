package main

// Read local efficiency evidence without uploading session or log contents
// (efficiency_local.py). The Copilot session index is read with the sqlite3
// command-line tool (read-only, JSON output); a missing tool or any sqlite3
// failure is treated like Python's sqlite3.Error.

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// efficiencyLocalJSONLines decodes JSON lines (with their line endings). A
// final line without a newline that fails to decode is ignored: it may be
// in the middle of being appended.
func efficiencyLocalJSONLines(lines []string) []any {
	out := []any{}
	for _, line := range lines {
		v, err := JSONLoadsString(line)
		if err != nil {
			if strings.HasSuffix(line, "\n") {
				panic(err)
			}
			continue
		}
		out = append(out, v)
	}
	return out
}

// evidenceFileLines reads a text file as Python's text-mode iteration does
// (universal newlines, each line keeping its "\n"). replace decodes
// invalid UTF-8 as U+FFFD; otherwise it raises UnicodeDecodeError.
func evidenceFileLines(path string, replace bool) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		panic(FromOSError(err, path))
	}
	text := string(data)
	if !utf8.ValidString(text) {
		if !replace {
			panic(&PyErr{Type: "UnicodeDecodeError", Msg: "'utf-8' codec can't decode bytes in " + pyStrRepr(path)})
		}
		text = strings.ToValidUTF8(text, "�")
	}
	lines := strings.SplitAfter(evidenceUniversalNewlines(text), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// evidenceSplitLinesKeep is str.splitlines(keepends=True).
func evidenceSplitLinesKeep(s string) []string {
	var out []string
	rs := []rune(s)
	start := 0
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', ' ', ' ':
			out = append(out, string(rs[start:i+1]))
			start = i + 1
		case '\r':
			if i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			out = append(out, string(rs[start:i+1]))
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// efficiencyLocalCertification counts certification attempts and busy
// refusals in cert-*.log files ending in [lo, hi), and returns each PR's
// certified (sha, start, end) spans and the count of legacy undated exits.
func efficiencyLocalCertification(logdir string, lo, hi float64, markers []string) (map[int][]efficiencyCert, *Map, int) {
	byPR := map[int][]efficiencyCert{}
	busy, legacy, count := 0, 0, 0
	for _, path := range evidenceGlob(logdir, "cert-*.log") {
		m := evidenceFull(`cert-(\d+)-.+-([0-9a-f]{7,40})\.log`, filepath.Base(path))
		if m == nil {
			continue
		}
		fi, err := os.Stat(path)
		if err != nil {
			panic(FromOSError(err, path))
		}
		mtime := evidenceMtime(fi)
		if mtime < lo {
			continue
		}
		pr := PyInt(m[1])
		refused := false
		var undated []bool
		var legacyAt *float64
		ended, start := 0.0, 0.0
		for _, line := range evidenceFileLines(path, true) {
			switch {
			case strings.HasPrefix(line, "CERT START "):
				started := strings.Fields(strings.TrimPrefix(line, "CERT START "))
				if len(started) == 0 {
					panic(&PyErr{Type: "IndexError", Msg: "list index out of range"})
				}
				start = efficiencyGithubStamp(started[0])
				if legacyAt == nil && len(started) == 2 {
					v := PyFloat(started[1])
					legacyAt = &v
				}
			case strings.HasPrefix(line, "CERT END "):
				ended = efficiencyGithubStamp(strings.TrimSpace(strings.TrimPrefix(line, "CERT END ")))
			default:
				if code := evidenceFull(`EXIT (\d+)\s*`, line); code != nil {
					refusal := PyInt(code[1]) != 0 && refused
					if ended == 0 {
						undated = append(undated, refusal)
					} else if lo <= ended && ended < hi {
						count++
						if refusal {
							busy++
						} else {
							s := start
							if s == 0 {
								s = ended
							}
							byPR[pr] = append(byPR[pr], efficiencyCert{m[2], s, ended})
						}
					}
					refused = false
					ended, start = 0, 0
					continue
				}
				for _, marker := range markers {
					if strings.Contains(line, marker) {
						refused = true
					}
				}
			}
		}
		at := mtime
		if legacyAt != nil {
			at = *legacyAt
		}
		if lo <= at && at < hi {
			count += len(undated)
			legacy += len(undated)
			for _, refusal := range undated {
				if refusal {
					busy++
				} else {
					byPR[pr] = append(byPR[pr], efficiencyCert{m[2], at, at})
				}
			}
		}
	}
	return byPR, NewMap("cert_busy_refusals", busy, "cert_attempts", count), legacy
}

// efficiencyLocalQueueMetrics sums lease queue waits for matching agents.
func efficiencyLocalQueueMetrics(sources [][]any, identity *regexp.Regexp, lo, hi float64) *Map {
	counts := NewMap("started", 0.0, "cancelled", 0.0)
	for _, rows := range sources {
		seen := map[string]bool{}
		for _, r := range rows {
			row := evidenceAsMap(r)
			event := Idx(row, "event")
			es, isStr := event.(string)
			if !isStr || !counts.Has(es) || !efficiencyLocalFullMatch(identity, evidenceStr(row.GetOr("agent", ""))) {
				continue
			}
			t := Idx(row, "time")
			if !(evidenceCompare(lo, t) <= 0 && evidenceCompare(t, hi) < 0) {
				continue
			}
			key := evidenceTuple(Idx(row, "id"), t, event)
			if !seen[key] {
				counts.Set(es, evidenceFloat(counts.Get(es))+evidenceDiv(row.GetOr("wait", 0), 3600))
				seen[key] = true
			}
		}
	}
	out := NewMap("lease_queue_hours", evidenceSum(counts.Values()))
	for _, k := range counts.Keys() {
		out.Set("lease_queue_hours_"+k, counts.Get(k))
	}
	return out
}

func efficiencyLocalFullMatch(re *regexp.Regexp, s string) bool {
	return evidenceFull(re.String(), s) != nil
}

// efficiencyLocalRunner is patchable (agent-coord history).
var efficiencyLocalRunner = Run

// efficiencyLocalNow is patchable (time.time()).
var efficiencyLocalNow = UnixNow

// efficiencyLocalLeases reads lease queue history from agent-coord and any
// configured exports.
func efficiencyLocalLeases(project *Project, lo, hi float64) (*Map, []string) {
	names := map[string]bool{project.Name: true, filepath.Base(project.Checkout): true}
	var escaped []string
	for n := range names {
		escaped = append(escaped, regexp.QuoteMeta(n))
	}
	sort.Strings(escaped)
	identity := evidenceRegex(PyStr(project.Get("efficiency", "lease_agent_pattern", strings.Join(escaped, "|"))))
	extra := evidenceIter(project.Get("efficiency", "lease_history_files", []any{}))
	var sources [][]any
	var notes []string
	exc := Try(func() {
		seconds := int(efficiencyLocalNow()-lo) + 2
		if seconds < 1 {
			seconds = 1
		}
		raw := efficiencyLocalRunner([]string{"agent-coord", "history", "--since", strconv.Itoa(seconds) + "s", "--json"},
			RunOpts{Check: true, Capture: true, Timeout: 90}).Stdout
		sources = append(sources, efficiencyLocalJSONLines(evidenceSplitLinesKeep(raw)))
	}, "OSError", "ValueError", "SubprocessError")
	if exc != nil {
		notes = append(notes, "Local agent-coord history unavailable.")
	}
	for i, path := range extra {
		if Try(func() {
			sources = append(sources, efficiencyLocalJSONLines(evidenceFileLines(expandUser(PyStr(path)), false)))
		}, "OSError", "ValueError") != nil {
			notes = append(notes, "Configured lease history export "+strconv.Itoa(i+1)+" unavailable.")
		}
	}
	notes = append(notes, "Lease histories read: "+strconv.Itoa(len(sources))+"/"+strconv.Itoa(1+len(extra))+"; retained, matching agent names only.")
	if len(sources) == 0 {
		return NewMap(), notes
	}
	return efficiencyLocalQueueMetrics(sources, identity, lo, hi), notes
}

// efficiencyLocalPollKind classifies model-attached waiting tool calls.
func efficiencyLocalPollKind(tool string, args *Map) any {
	if tool == "read_bash" || (tool == "read_agent" && Truthy(args.Get("wait"))) {
		return tool
	}
	if tool != "bash" || PyEqual(args.Get("mode"), "async") {
		return nil
	}
	command := evidenceStr(args.GetOr("command", ""))
	for _, p := range [][2]string{
		{"bash.sleep", `\bsleep\s+[\d.]`},
		{"bash.gh_watch", `\bgh\s+(?:run\s+watch|pr\s+checks\b[^\n]*--watch)`},
		{"bash.pr_coord_events", `\bpr-coord\s+[^\n;|]*\bevents\b`},
	} {
		if evidenceSearch(p[1], command) != nil {
			return p[0]
		}
	}
	return nil
}

// efficiencyLocalSession is one session event file.
type efficiencyLocalSession struct {
	ID, Path string
}

// efficiencyLocalSessionMetrics measures polling, blocking questions and
// supervisor idle gaps from Copilot session events.
func efficiencyLocalSessionMetrics(paths []efficiencyLocalSession, supervisors map[string]bool, lo, hi, idleSeconds float64) *Map {
	metrics := NewMap("blocking_question_hours", 0.0, "polling_hours", 0.0)
	for _, tool := range []string{"read_bash", "read_agent", "bash.sleep", "bash.gh_watch", "bash.pr_coord_events"} {
		metrics.Set("polling_hours."+tool, 0.0)
	}
	if len(supervisors) > 0 {
		for _, who := range []string{"owner", "notification"} {
			metrics.Set("supervisor_idle_hours_"+who, 0.0)
			metrics.Set("supervisor_idle_gaps_"+who, 0)
		}
	}
	addF := func(k string, v float64) { metrics.Set(k, evidenceFloat(metrics.GetOr(k, 0.0))+v) }
	hours := func(start, end float64) float64 {
		if end > hi {
			end = hi
		}
		if start < lo {
			start = lo
		}
		d := end - start
		if d < 0 {
			return 0
		}
		return d / 3600
	}
	kinds := map[string]bool{"tool.execution_start": true, "tool.execution_complete": true, "assistant.message": true,
		"assistant.turn_start": true, "user.message": true, "system.notification": true}
	for _, s := range paths {
		type activeCall struct {
			at       float64
			category string
		}
		active := map[string]activeCall{}
		final := 0.0
		var resumeAt float64
		var resumeWho string
		hasResume := false
		supervisor := supervisors[s.ID]
		for _, e := range efficiencyLocalJSONLines(evidenceFileLines(s.Path, false)) {
			event := evidenceAsMap(e)
			kind, _ := Idx(event, "type").(string)
			if !kinds[kind] {
				continue
			}
			at := efficiencyGithubStamp(Idx(event, "timestamp"))
			data := evidenceAsMap(event.GetOr("data", NewMap()))
			switch kind {
			case "tool.execution_start":
				tool := strings.TrimPrefix(IdxStr(data, "toolName"), "functions.")
				args := data.Get("arguments")
				if !Truthy(args) {
					args = NewMap()
				}
				var category any
				if tool == "ask_user" {
					category = "question"
				} else {
					category = efficiencyLocalPollKind(tool, evidenceAsMap(args))
				}
				if category != nil {
					active[evidenceHashKey(Idx(data, "toolCallId"))] = activeCall{at, category.(string)}
				}
			case "tool.execution_complete":
				k := evidenceHashKey(Idx(data, "toolCallId"))
				if item, ok := active[k]; ok {
					delete(active, k)
					duration := hours(item.at, at)
					if item.category == "question" {
						addF("blocking_question_hours", duration)
					} else if duration != 0 {
						addF("polling_hours", duration)
						addF("polling_hours."+item.category, duration)
					}
				}
			}
			if !supervisor {
				continue
			}
			switch {
			case kind == "assistant.message" && !Truthy(data.Get("toolRequests")):
				final, hasResume = at, false
			case kind == "system.notification" || kind == "user.message":
				notification := data.Get("kind")
				if m, ok := notification.(*Map); ok {
					notification = m.Get("type")
				}
				if kind == "system.notification" && (PyEqual(notification, "instruction_discovered") || PyEqual(notification, "instruction_updated")) {
					continue
				}
				// Agent and scheduled follow-ups are not owner messages.
				source := data.Get("source")
				who := "notification"
				if kind == "user.message" && (source == nil || PyEqual(source, "user")) && !Truthy(data.Get("agentTaskId")) {
					who = "owner"
				}
				if final != 0 {
					resumeAt, resumeWho, hasResume = at, who, true
				}
			case kind == "assistant.turn_start" && final != 0:
				if hasResume {
					if resumeAt-final >= idleSeconds && lo <= resumeAt && resumeAt < hi {
						addF("supervisor_idle_hours_"+resumeWho, (resumeAt-final)/3600)
						metrics.Set("supervisor_idle_gaps_"+resumeWho, evidenceAdd(metrics.GetOr("supervisor_idle_gaps_"+resumeWho, 0.0), 1))
					}
				}
				final, hasResume = 0, false
			}
		}
	}
	return metrics
}

// efficiencyLocalSQLite is patchable: it runs a read-only query on a SQLite
// database and returns the rows (raises "sqlite3.Error" on failure).
var efficiencyLocalSQLite = func(db, query string) []any {
	if !IsFile(db) {
		panic(&PyErr{Type: "sqlite3.Error", Msg: "unable to open database file"})
	}
	var out string
	exc := Try(func() {
		out = Run([]string{"sqlite3", "-readonly", "-json", db, query}, RunOpts{DevNull: true, Capture: true, Check: true, Timeout: 60}).Stdout
	}, "OSError", "SubprocessError")
	if exc != nil {
		panic(&PyErr{Type: "sqlite3.Error", Msg: exc.Msg})
	}
	if strings.TrimSpace(out) == "" {
		return []any{}
	}
	rows, err := JSONLoadsString(out)
	if err != nil {
		panic(&PyErr{Type: "sqlite3.Error", Msg: err.Error()})
	}
	return evidenceIter(rows)
}

// efficiencyLocalSessions measures local Copilot sessions for the project.
func efficiencyLocalSessions(project *Project, lo, hi float64, supervisors []string) (*Map, []string) {
	home := expandUser(PyStr(project.Get("efficiency", "copilot_dir", "~/.copilot")))
	supervisorIDs := map[string]bool{}
	for _, s := range evidenceIter(project.Get("efficiency", "supervisor_sessions", []any{})) {
		supervisorIDs[PyStr(s)] = true
	}
	for _, s := range supervisors {
		supervisorIDs[s] = true
	}
	aliases := map[string]bool{strings.ToLower(project.Repo): true}
	for _, a := range evidenceIter(project.Get("efficiency", "repository_aliases", []any{})) {
		aliases[strings.ToLower(evidenceStr(a))] = true
	}
	var notes []string
	metrics := NewMap()
	exc := Try(func() {
		day := evidenceSlice(efficiencyGithubIso(hi), 0, 10)
		rows := efficiencyLocalSQLite(filepath.Join(Resolve(home), "session-store.db"),
			"SELECT id, repository, cwd FROM sessions WHERE substr(created_at,1,10) <= '"+day+"'")
		var paths []efficiencyLocalSession
		for _, r := range rows {
			row := evidenceAsMap(r)
			id, repo, cwd := row.Get("id"), row.Get("repository"), row.Get("cwd")
			sid, ok := id.(string)
			if !ok {
				panic(TypeError("expected string or bytes-like object, got '" + pyTypeName(id) + "'"))
			}
			if evidenceFull(`[0-9a-fA-F-]{36}`, sid) == nil {
				continue
			}
			repoText := ""
			if Truthy(repo) {
				repoText = strings.ToLower(evidenceStr(repo))
			}
			if supervisorIDs[sid] || aliases[repoText] || PyEqual(cwd, project.Checkout) {
				path := filepath.Join(home, "session-state", sid, "events.jsonl")
				if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() && evidenceMtime(fi) >= lo {
					paths = append(paths, efficiencyLocalSession{sid, path})
				}
			}
		}
		available := map[string]bool{}
		for _, p := range paths {
			if supervisorIDs[p.ID] {
				available[p.ID] = true
			}
		}
		if len(paths) > 0 {
			idle := evidenceFloat(project.Get("efficiency", "idle_gap_minutes", 30)) * 60
			metrics = efficiencyLocalSessionMetrics(paths, available, lo, hi, idle)
		}
		notes = append(notes, "Local Copilot event files: "+strconv.Itoa(len(paths))+"; supervisor files: "+strconv.Itoa(len(available))+".")
	}, "OSError", "ValueError", "sqlite3.Error", "KeyError", "TypeError")
	if exc != nil {
		metrics = NewMap()
		notes = append(notes, "Local Copilot session evidence unavailable.")
	}
	idle := false
	for _, k := range metrics.Keys() {
		if strings.HasPrefix(k, "supervisor_idle_") {
			idle = true
		}
	}
	if !idle {
		notes = append(notes, "Supervisor idle gaps unavailable without supervisor session evidence.")
	}
	return metrics, notes
}
