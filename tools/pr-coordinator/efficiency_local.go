package prcoord

// Read local efficiency evidence without uploading session or log
// contents. The Copilot session index is read with the sqlite3
// command-line tool (read-only, JSON output).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// jsonLines decodes JSON lines. A final line without a newline that fails
// to decode is ignored: it may be in the middle of being appended.
func jsonLines[T any](text string) ([]T, error) {
	var out []T
	for len(text) > 0 {
		line, rest, complete := strings.Cut(text, "\n")
		text = rest
		if strings.TrimSpace(line) == "" {
			continue
		}
		var v T
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			if complete {
				return nil, err
			}
			break
		}
		out = append(out, v)
	}
	return out, nil
}

// readText reads a text file with universal newlines; replace decodes
// invalid UTF-8 as U+FFFD, otherwise it is an error.
func readText(path string, replace bool) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text := string(data)
	if !utf8.ValidString(text) {
		if !replace {
			return "", fmt.Errorf("%s: not UTF-8 text", path)
		}
		text = strings.ToValidUTF8(text, "�")
	}
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), nil
}

var (
	certLogRe       = regexp.MustCompile(`\Acert-(\d+)-.+-([0-9a-f]{7,40})\.log\z`)
	certStartPrefix = []byte("CERT START ")
	certEndPrefix   = []byte("CERT END ")
	certExitPrefix  = []byte("EXIT ")
)

// scanUniversalLines is a bufio.SplitFunc splitting on \r\n, \n, or \r.
func scanUniversalLines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			return i + 1, data[:i], nil
		}
		if data[i] == '\r' {
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// parseCertExitCode matches \A(\d+)\s*\z on the bytes following "EXIT " and
// reports whether the exit code is non-zero.
func parseCertExitCode(rest []byte) (nonZero bool, ok bool) {
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		if rest[i] != '0' {
			nonZero = true
		}
		i++
	}
	if i == 0 {
		return false, false
	}
	for ; i < len(rest); i++ {
		switch rest[i] {
		case ' ', '\t', '\r', '\n', '\f', '\v':
		default:
			return false, false
		}
	}
	return nonZero, true
}

func certHasMarker(line []byte, markerBytes [][]byte, hasReplacementMarker bool) bool {
	check := line
	if hasReplacementMarker && !utf8.Valid(line) {
		check = []byte(strings.ToValidUTF8(string(line), "\uFFFD"))
	}
	for _, mb := range markerBytes {
		if bytes.Contains(check, mb) {
			return true
		}
	}
	return false
}

// certificationEvidence counts certification attempts and busy refusals in
// cert-*.log files ending in [lo, hi), and returns each PR's certified
// (sha, start, end) spans and the number of legacy undated exits.
func certificationEvidence(logdir string, lo, hi float64, markers []string) (map[int][]efficiencyCert, metricValues, int, error) {
	byPR := map[int][]efficiencyCert{}
	busy, legacy, attempts := 0, 0, 0
	paths, err := globPaths(logdir, "cert-*.log")
	if err != nil {
		return nil, nil, 0, err
	}
	markerBytes := make([][]byte, len(markers))
	hasReplacementMarker := false
	for i, mk := range markers {
		markerBytes[i] = []byte(mk)
		if strings.ContainsRune(mk, utf8.RuneError) {
			hasReplacementMarker = true
		}
	}
	scanBuf := make([]byte, 64*1024)
	for _, path := range paths {
		m := certLogRe.FindStringSubmatch(filepath.Base(path))
		if m == nil {
			continue
		}
		fi, err := os.Stat(path)
		if err != nil {
			return nil, nil, 0, err
		}
		mtime := float64(fi.ModTime().UnixNano()) / 1e9
		if mtime < lo {
			continue
		}
		pr, _ := strconv.Atoi(m[1])
		f, err := os.Open(path)
		if err != nil {
			return nil, nil, 0, err
		}
		refused, legacyAt := false, -1.0
		var undated []bool
		ended, start := 0.0, 0.0
		sc := bufio.NewScanner(f)
		sc.Buffer(scanBuf, 16*1024*1024)
		sc.Split(scanUniversalLines)
		for sc.Scan() {
			line := sc.Bytes()
			switch {
			case bytes.HasPrefix(line, certStartPrefix):
				rest := string(line[len(certStartPrefix):])
				if !utf8.ValidString(rest) {
					rest = strings.ToValidUTF8(rest, "\uFFFD")
				}
				fields := strings.Fields(rest)
				if len(fields) == 0 {
					f.Close()
					return nil, nil, 0, fmt.Errorf("%s: CERT START without a time", path)
				}
				if start, err = parseStamp(fields[0]); err != nil {
					f.Close()
					return nil, nil, 0, fmt.Errorf("%s: %w", path, err)
				}
				if legacyAt < 0 && len(fields) == 2 {
					if legacyAt, err = strconv.ParseFloat(fields[1], 64); err != nil {
						f.Close()
						return nil, nil, 0, fmt.Errorf("%s: %w", path, err)
					}
				}
			case bytes.HasPrefix(line, certEndPrefix):
				rest := strings.TrimSpace(string(line[len(certEndPrefix):]))
				if !utf8.ValidString(rest) {
					rest = strings.ToValidUTF8(rest, "\uFFFD")
				}
				if ended, err = parseStamp(rest); err != nil {
					f.Close()
					return nil, nil, 0, fmt.Errorf("%s: %w", path, err)
				}
			case bytes.HasPrefix(line, certExitPrefix):
				nonZero, ok := parseCertExitCode(line[len(certExitPrefix):])
				if !ok {
					if !refused && len(markerBytes) > 0 && certHasMarker(line, markerBytes, hasReplacementMarker) {
						refused = true
					}
					continue
				}
				refusal := nonZero && refused
				if ended == 0 {
					undated = append(undated, refusal)
				} else if lo <= ended && ended < hi {
					attempts++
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
				refused, ended, start = false, 0, 0
			case !refused && len(markerBytes) > 0:
				if certHasMarker(line, markerBytes, hasReplacementMarker) {
					refused = true
				}
			}
		}
		scanErr := sc.Err()
		f.Close()
		if scanErr != nil {
			return nil, nil, 0, scanErr
		}
		at := mtime
		if legacyAt >= 0 {
			at = legacyAt
		}
		if lo <= at && at < hi {
			attempts += len(undated)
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
	return byPR, metricValues{"cert_busy_refusals": num(float64(busy)), "cert_attempts": num(float64(attempts))}, legacy, nil
}

// leaseEvent is a line of agent-coord's lease history.
type leaseEvent struct {
	Event string          `json:"event"`
	Agent string          `json:"agent"`
	Time  float64         `json:"time"`
	ID    json.RawMessage `json:"id"`
	Wait  float64         `json:"wait"`
}

// leaseQueueMetrics sums lease queue waits of matching agents.
func leaseQueueMetrics(sources [][]leaseEvent, identity *regexp.Regexp, lo, hi float64) metricValues {
	hours := map[string]float64{"started": 0, "cancelled": 0}
	for _, rows := range sources {
		type key struct {
			id, event string
			time      float64
		}
		seen := map[key]bool{}
		for _, row := range rows {
			if _, ok := hours[row.Event]; !ok || !identity.MatchString(row.Agent) || row.Time < lo || row.Time >= hi {
				continue
			}
			if k := (key{string(row.ID), row.Event, row.Time}); !seen[k] {
				seen[k] = true
				hours[row.Event] += row.Wait / 3600
			}
		}
	}
	return metricValues{
		"lease_queue_hours":           num(hours["started"] + hours["cancelled"]),
		"lease_queue_hours_started":   num(hours["started"]),
		"lease_queue_hours_cancelled": num(hours["cancelled"]),
	}
}

// leaseEvidence reads lease queue history from agent-coord and any
// configured exports.
func leaseEvidence(ctx context.Context, project *Project, lo, hi float64) (metricValues, []string, error) {
	pattern := project.Cfg.Efficiency.LeaseAgentPattern
	if pattern == "" {
		names := []string{regexp.QuoteMeta(project.Name), regexp.QuoteMeta(filepath.Base(project.Checkout))}
		pattern = strings.Join(slices.Compact(slices.Sorted(slices.Values(names))), "|")
	}
	identity, err := fullPattern(pattern)
	if err != nil {
		return nil, nil, fmt.Errorf("efficiency.lease_agent_pattern: %w", err)
	}
	extra := project.Cfg.Efficiency.LeaseHistoryFiles
	var sources [][]leaseEvent
	var notes []string
	since := max(1, int(UnixNow()-lo)+2)
	r, err := runCapture(ctx, []string{"agent-coord", "history", "--since", strconv.Itoa(since) + "s", "--json"}, 90*time.Second)
	if err == nil {
		err = checkExit(r)
	}
	var rows []leaseEvent
	if err == nil {
		rows, err = jsonLines[leaseEvent](r.Stdout)
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil {
		notes = append(notes, "Local agent-coord history unavailable.")
	} else {
		sources = append(sources, rows)
	}
	for i, path := range extra {
		text, err := readText(expandUser(path), false)
		if err == nil {
			rows, err = jsonLines[leaseEvent](text)
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("Configured lease history export %d unavailable.", i+1))
			continue
		}
		sources = append(sources, rows)
	}
	notes = append(notes, fmt.Sprintf("Lease histories read: %d/%d; retained, matching agent names only.", len(sources), 1+len(extra)))
	if len(sources) == 0 {
		return metricValues{}, notes, nil
	}
	return leaseQueueMetrics(sources, identity, lo, hi), notes, nil
}

var pollCommands = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"bash.sleep", regexp.MustCompile(`\bsleep\s+[\d.]`)},
	{"bash.gh_watch", regexp.MustCompile(`\bgh\s+(?:run\s+watch|pr\s+checks\b[^\n]*--watch)`)},
	{"bash.pr_coord_events", regexp.MustCompile(`\bpr-coord\s+[^\n;|]*\bevents\b`)},
}

// toolArguments are the tool call arguments the session metrics read.
type toolArguments struct {
	Wait          looseInt `json:"wait"`
	Mode, Command string
}

// pollKind classifies a model-attached waiting tool call ("" for none).
func pollKind(tool string, args toolArguments) string {
	if tool == "read_bash" || (tool == "read_agent" && args.Wait.N != 0) {
		return tool
	}
	if tool != "bash" || args.Mode == "async" {
		return ""
	}
	for _, p := range pollCommands {
		if p.re.MatchString(args.Command) {
			return p.kind
		}
	}
	return ""
}

// sessionEvent is a line of a Copilot session's events.jsonl.
type sessionEvent struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Data      struct {
		ToolName     string            `json:"toolName"`
		ToolCallID   string            `json:"toolCallId"`
		Arguments    *toolArguments    `json:"arguments"`
		ToolRequests []json.RawMessage `json:"toolRequests"`
		Kind         json.RawMessage   `json:"kind"` // a string or {"type": ...}
		Source       *string           `json:"source"`
		AgentTaskID  string            `json:"agentTaskId"`
	} `json:"data"`
}

// notificationKind is the event's kind (or its kind's type).
func (e *sessionEvent) notificationKind() string {
	var kind string
	if json.Unmarshal(e.Data.Kind, &kind) != nil {
		var obj struct{ Type string }
		_ = json.Unmarshal(e.Data.Kind, &obj)
		kind = obj.Type
	}
	return kind
}

// efficiencyLocalSession is one session's event file.
type efficiencyLocalSession struct {
	ID, Path string
}

var sessionEventKinds = map[string]bool{"tool.execution_start": true, "tool.execution_complete": true, "assistant.message": true,
	"assistant.turn_start": true, "user.message": true, "system.notification": true}

var (
	evTypeWordBytes = []byte("type")
)

func skipJSONString(b []byte, i int) int {
	i++ // skip opening '"'
	for i < len(b) {
		if b[i] == '"' {
			return i + 1
		}
		if b[i] == '\\' {
			i += 2
			continue
		}
		i++
	}
	return i
}

func skipJSONWS(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

func skipJSONValue(b []byte, i int) int {
	n := len(b)
	if i >= n {
		return i
	}
	switch b[i] {
	case '"':
		return skipJSONString(b, i)
	case '{', '[':
		depth := 1
		i++
		for i < n && depth > 0 {
			switch b[i] {
			case '"':
				i = skipJSONString(b, i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			i++
		}
		return i
	default:
		for i < n && b[i] != ',' && b[i] != '}' && b[i] != ' ' && b[i] != '\t' && b[i] != '\n' && b[i] != '\r' {
			i++
		}
		return i
	}
}

// classifySessionEventLine validates raw as JSON and extracts the final
// top-level "type" value without heap allocation when possible. When
// needDecode is true (non-object JSON, escaped or case-variant "type" key,
// or escaped/non-string "type" value), the caller must decode with encoding/json.
func classifySessionEventLine(trimmed []byte) (tracked, valid, needDecode bool) {
	if !json.Valid(trimmed) {
		return false, false, false
	}
	if trimmed[0] != '{' {
		return false, true, true
	}
	n := len(trimmed)
	i := skipJSONWS(trimmed, 1)
	var lastType []byte
	for i < n {
		if trimmed[i] == '}' {
			return sessionEventKinds[string(lastType)], true, false
		}
		if trimmed[i] == ',' {
			i = skipJSONWS(trimmed, i+1)
			continue
		}
		if trimmed[i] != '"' {
			return false, true, true
		}
		kStart := i + 1
		kEnd := skipJSONString(trimmed, i)
		key := trimmed[kStart : kEnd-1]
		if bytes.IndexByte(key, '\\') >= 0 {
			return false, true, true
		}
		i = skipJSONWS(trimmed, kEnd)
		if i >= n || trimmed[i] != ':' {
			return false, true, true
		}
		i = skipJSONWS(trimmed, i+1)
		if bytes.EqualFold(key, evTypeWordBytes) {
			if !bytes.Equal(key, evTypeWordBytes) {
				return false, true, true
			}
			if i >= n || trimmed[i] != '"' {
				return false, true, true
			}
			vStart := i + 1
			vEnd := skipJSONString(trimmed, i)
			val := trimmed[vStart : vEnd-1]
			if bytes.IndexByte(val, '\\') >= 0 {
				return false, true, true
			}
			lastType = val
			i = skipJSONWS(trimmed, vEnd)
			continue
		}
		i = skipJSONWS(trimmed, skipJSONValue(trimmed, i))
	}
	return false, true, true
}

var errStopSessionStream = errors.New("stop session stream")

// streamUTF8UniversalLines streams path line-by-line handling \n, \r\n, and
// bare \r without a per-line size cap, validating UTF-8 on every line.
func streamUTF8UniversalLines(path string, fn func(line []byte, complete bool) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 256*1024)
	var longBuf []byte
	deliver := func(raw []byte, endedWithLF bool) error {
		if !utf8.Valid(raw) {
			return fmt.Errorf("%s: not UTF-8 text", path)
		}
		if bytes.IndexByte(raw, '\r') < 0 {
			return fn(raw, endedWithLF)
		}
		for len(raw) > 0 {
			cr := bytes.IndexByte(raw, '\r')
			if cr < 0 {
				return fn(raw, endedWithLF)
			}
			// If \r is the last byte and endedWithLF is true, it was \r\n.
			if cr == len(raw)-1 && endedWithLF {
				return fn(raw[:cr], true)
			}
			if err := fn(raw[:cr], true); err != nil {
				return err
			}
			raw = raw[cr+1:]
		}
		return nil
	}
	for {
		frag, err := br.ReadSlice('\n')
		if err == nil {
			var line []byte
			if len(longBuf) > 0 {
				longBuf = append(longBuf, frag[:len(frag)-1]...)
				line = longBuf
				longBuf = longBuf[:0]
			} else {
				line = frag[:len(frag)-1]
			}
			if derr := deliver(line, true); derr != nil {
				if errors.Is(derr, errStopSessionStream) {
					return nil
				}
				return derr
			}
			continue
		}
		if err == bufio.ErrBufferFull {
			longBuf = append(longBuf, frag...)
			continue
		}
		if err == io.EOF {
			var line []byte
			if len(longBuf) > 0 {
				longBuf = append(longBuf, frag...)
				line = longBuf
			} else {
				line = frag
			}
			if len(line) > 0 {
				if derr := deliver(line, false); derr != nil && !errors.Is(derr, errStopSessionStream) {
					return derr
				}
			}
			return nil
		}
		return err
	}
}

// sessionMetrics measures polling, blocking questions and supervisor idle
// gaps from Copilot session events.
func sessionMetrics(sessions []efficiencyLocalSession, supervisors map[string]bool, lo, hi, idleSeconds float64) (metricValues, error) {
	hours := map[string]float64{"blocking_question_hours": 0, "polling_hours": 0}
	for _, tool := range []string{"read_bash", "read_agent", "bash.sleep", "bash.gh_watch", "bash.pr_coord_events"} {
		hours["polling_hours."+tool] = 0
	}
	if len(supervisors) > 0 {
		for _, who := range []string{"owner", "notification"} {
			hours["supervisor_idle_hours_"+who], hours["supervisor_idle_gaps_"+who] = 0, 0
		}
	}
	span := func(start, end float64) float64 { return max(min(end, hi)-max(start, lo), 0) / 3600 }
	for _, s := range sessions {
		type call struct {
			at       float64
			category string
		}
		active := map[string]call{}
		final, resumeAt, resumeWho := 0.0, 0.0, ""
		supervisor := supervisors[s.ID]
		err := streamUTF8UniversalLines(s.Path, func(raw []byte, complete bool) error {
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) == 0 {
				return nil
			}
			tracked, valid, needDecode := classifySessionEventLine(trimmed)
			if valid && !needDecode && !tracked {
				return nil
			}
			var e sessionEvent
			if err := json.Unmarshal(trimmed, &e); err != nil {
				if complete {
					return fmt.Errorf("%s: %w", s.Path, err)
				}
				return errStopSessionStream
			}
			if !sessionEventKinds[e.Type] {
				return nil
			}
			at, err := parseStamp(e.Timestamp)
			if err != nil {
				return fmt.Errorf("%s: %w", s.Path, err)
			}
			switch e.Type {
			case "tool.execution_start":
				tool := strings.TrimPrefix(e.Data.ToolName, "functions.")
				category := "question"
				if tool != "ask_user" {
					var args toolArguments
					if e.Data.Arguments != nil {
						args = *e.Data.Arguments
					}
					category = pollKind(tool, args)
				}
				if category != "" {
					active[e.Data.ToolCallID] = call{at, category}
				}
			case "tool.execution_complete":
				if c, ok := active[e.Data.ToolCallID]; ok {
					delete(active, e.Data.ToolCallID)
					d := span(c.at, at)
					if c.category == "question" {
						hours["blocking_question_hours"] += d
					} else if d != 0 {
						hours["polling_hours"] += d
						hours["polling_hours."+c.category] += d
					}
				}
			}
			if !supervisor {
				return nil
			}
			switch {
			case e.Type == "assistant.message" && len(e.Data.ToolRequests) == 0:
				final, resumeWho = at, ""
			case e.Type == "system.notification" || e.Type == "user.message":
				kind := e.notificationKind()
				if e.Type == "system.notification" && (kind == "instruction_discovered" || kind == "instruction_updated") {
					return nil
				}
				// Agent and scheduled follow-ups are not owner messages.
				who := "notification"
				if e.Type == "user.message" && (e.Data.Source == nil || *e.Data.Source == "user") && e.Data.AgentTaskID == "" {
					who = "owner"
				}
				if final != 0 {
					resumeAt, resumeWho = at, who
				}
			case e.Type == "assistant.turn_start" && final != 0:
				if resumeWho != "" && resumeAt-final >= idleSeconds && lo <= resumeAt && resumeAt < hi {
					hours["supervisor_idle_hours_"+resumeWho] += (resumeAt - final) / 3600
					hours["supervisor_idle_gaps_"+resumeWho]++
				}
				final, resumeWho = 0, ""
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	metrics := metricValues{}
	for k, v := range hours {
		metrics[k] = num(v)
	}
	return metrics, nil
}

var sessionIDRe = regexp.MustCompile(`\A[0-9a-fA-F-]{36}\z`)

// copilotSessions lists the project's Copilot session event files modified
// since lo, from the session index.
func copilotSessions(ctx context.Context, project *Project, home string, hi, lo float64, supervisors map[string]bool) ([]efficiencyLocalSession, error) {
	db := filepath.Join(Resolve(home), "session-store.db")
	if !IsFile(db) {
		return nil, errors.New("no Copilot session index")
	}
	day := isoUTC(hi)[:10]
	r, err := runCaptureIn(ctx, []string{"sqlite3", "-readonly", "-json", db,
		"SELECT id, repository, cwd FROM sessions WHERE substr(created_at,1,10) <= '" + day + "'"}, CmdOpts{Timeout: 60 * time.Second})
	if err == nil {
		err = checkExit(r)
	}
	if err != nil {
		return nil, err
	}
	var rows []struct{ ID, Repository, Cwd *string }
	if strings.TrimSpace(r.Stdout) != "" {
		if err := json.Unmarshal([]byte(r.Stdout), &rows); err != nil {
			return nil, err
		}
	}
	aliases := map[string]bool{strings.ToLower(project.Repo): true}
	for _, a := range project.Cfg.Efficiency.RepositoryAliases {
		aliases[strings.ToLower(a)] = true
	}
	var sessions []efficiencyLocalSession
	for _, row := range rows {
		if row.ID == nil || !sessionIDRe.MatchString(*row.ID) {
			continue
		}
		id := *row.ID
		repo, cwd := "", ""
		if row.Repository != nil {
			repo = strings.ToLower(*row.Repository)
		}
		if row.Cwd != nil {
			cwd = *row.Cwd
		}
		if !supervisors[id] && !aliases[repo] && cwd != project.Checkout {
			continue
		}
		path := filepath.Join(home, "session-state", id, "events.jsonl")
		if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() && float64(fi.ModTime().UnixNano())/1e9 >= lo {
			sessions = append(sessions, efficiencyLocalSession{id, path})
		}
	}
	return sessions, nil
}

// sessionEvidence measures the project's local Copilot sessions.
func sessionEvidence(ctx context.Context, project *Project, lo, hi float64, extraSupervisors []string) (metricValues, []string, error) {
	eff := &project.Cfg.Efficiency
	supervisors := map[string]bool{}
	for _, s := range append(slices.Clone(eff.SupervisorSessions), extraSupervisors...) {
		supervisors[s] = true
	}
	var notes []string
	metrics := metricValues{}
	sessions, err := copilotSessions(ctx, project, expandUser(eff.CopilotDir), hi, lo, supervisors)
	available := map[string]bool{}
	if err == nil {
		for _, s := range sessions {
			if supervisors[s.ID] {
				available[s.ID] = true
			}
		}
		if len(sessions) > 0 {
			metrics, err = sessionMetrics(sessions, available, lo, hi, eff.IdleGapMinutes*60)
		}
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil {
		metrics = metricValues{}
		notes = append(notes, "Local Copilot session evidence unavailable.")
	} else {
		notes = append(notes, fmt.Sprintf("Local Copilot event files: %d; supervisor files: %d.", len(sessions), len(available)))
	}
	if _, ok := metrics["supervisor_idle_hours_owner"]; !ok {
		notes = append(notes, "Supervisor idle gaps unavailable without supervisor session evidence.")
	}
	return metrics, notes, nil
}
