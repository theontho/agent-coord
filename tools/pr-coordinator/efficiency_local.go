package prcoord

// Read local efficiency evidence without uploading session or log
// contents. The Copilot session index is read with the sqlite3
// command-line tool (read-only, JSON output).

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	efficiencyStreamWorkers = 8
	efficiencyStreamBufSize = 64 * 1024
)

// indexNewline returns the index of the first '\n' or '\r' in b in a single pass, or -1.
func indexNewline(b []byte) int {
	const (
		loMask = 0x0101010101010101
		hiMask = 0x8080808080808080
		lfWord = 0x0a0a0a0a0a0a0a0a
		crWord = 0x0d0d0d0d0d0d0d0d
	)
	i := 0
	for ; i+8 <= len(b); i += 8 {
		w := binary.LittleEndian.Uint64(b[i:])
		xLF := w ^ lfWord
		xCR := w ^ crWord
		hit := (((xLF - loMask) &^ xLF) | ((xCR - loMask) &^ xCR)) & hiMask
		if hit != 0 {
			return i + bits.TrailingZeros64(hit)>>3
		}
	}
	for ; i < len(b); i++ {
		if b[i] == '\n' || b[i] == '\r' {
			return i
		}
	}
	return -1
}

// universalLineReader streams lines from an io.Reader with universal newlines
// (\r\n, \r, \n) using a reusable chunk buffer, with no maximum line length.
type universalLineReader struct {
	buf   []byte
	spill []byte
}

var universalLineReaderPool = sync.Pool{
	New: func() any {
		return &universalLineReader{buf: make([]byte, efficiencyStreamBufSize)}
	},
}

func getUniversalLineReader() *universalLineReader {
	r := universalLineReaderPool.Get().(*universalLineReader)
	r.spill = r.spill[:0]
	return r
}

func putUniversalLineReader(r *universalLineReader) {
	if cap(r.spill) > 4*efficiencyStreamBufSize {
		r.spill = nil
	} else {
		r.spill = r.spill[:0]
	}
	universalLineReaderPool.Put(r)
}

var errStopLineScan = errors.New("stop line scan")

// forEachLineContext reads r and invokes fn(line, complete) for every line,
// stopping between reads when ctx is cancelled. complete is true when
// terminated by \n, \r\n, or \r, and false for a final unterminated line at
// EOF. line is only valid during the callback.
func (u *universalLineReader) forEachLineContext(ctx context.Context, r io.Reader, fn func(line []byte, complete bool) error) error {
	u.spill = u.spill[:0]
	skipLF := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := r.Read(u.buf)
		if n > 0 {
			chunk := u.buf[:n]
			i := 0
			if skipLF {
				skipLF = false
				if chunk[0] == '\n' {
					i = 1
				}
			}
			for i < len(chunk) {
				rel := indexNewline(chunk[i:])
				if rel < 0 {
					u.spill = append(u.spill, chunk[i:]...)
					break
				}
				end := i + rel
				var line []byte
				if len(u.spill) > 0 {
					u.spill = append(u.spill, chunk[i:end]...)
					line = u.spill
				} else {
					line = chunk[i:end]
				}
				term := chunk[end]
				cbErr := fn(line, true)
				if cap(u.spill) > 4*efficiencyStreamBufSize {
					u.spill = nil
				} else {
					u.spill = u.spill[:0]
				}
				if cbErr != nil {
					if errors.Is(cbErr, errStopLineScan) {
						return nil
					}
					return cbErr
				}
				i = end + 1
				if term == '\r' {
					if i < len(chunk) {
						if chunk[i] == '\n' {
							i++
						}
					} else {
						skipLF = true
					}
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				if len(u.spill) > 0 {
					cbErr := fn(u.spill, false)
					if cap(u.spill) > 4*efficiencyStreamBufSize {
						u.spill = nil
					} else {
						u.spill = u.spill[:0]
					}
					if cbErr != nil && !errors.Is(cbErr, errStopLineScan) {
						return cbErr
					}
				}
				return nil
			}
			return err
		}
	}
}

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

// parseCertExitLine parses an "EXIT <digits>\s*" line, returning (nonzero, ok).
func parseCertExitLine(line []byte) (nonzero, ok bool) {
	if !bytes.HasPrefix(line, certExitPrefix) {
		return false, false
	}
	rest := line[len(certExitPrefix):]
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		if rest[i] != '0' {
			nonzero = true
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
	return nonzero, true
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

type certFileJob struct {
	path string
	pr   int
	sha  string
}

type certFileResult struct {
	pr       int
	certs    []efficiencyCert
	busy     int
	legacy   int
	attempts int
	err      error
}

func scanCertLogFile(ctx context.Context, reader *universalLineReader, job certFileJob, lo, hi float64, markerBytes [][]byte, hasReplacementMarker bool) certFileResult {
	res := certFileResult{pr: job.pr}
	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}
	fi, err := os.Stat(job.path)
	if err != nil {
		res.err = err
		return res
	}
	mtime := float64(fi.ModTime().UnixNano()) / 1e9
	if mtime < lo {
		return res
	}
	f, err := os.Open(job.path)
	if err != nil {
		res.err = err
		return res
	}
	defer f.Close()

	refused, legacyAt := false, -1.0
	var undated []bool
	ended, start := 0.0, 0.0
	err = reader.forEachLineContext(ctx, f, func(line []byte, _ bool) error {
		if bytes.HasPrefix(line, certStartPrefix) {
			rest := string(line[len(certStartPrefix):])
			if !utf8.ValidString(rest) {
				rest = strings.ToValidUTF8(rest, "\uFFFD")
			}
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return fmt.Errorf("%s: CERT START without a time", job.path)
			}
			var perr error
			if start, perr = parseStamp(fields[0]); perr != nil {
				return fmt.Errorf("%s: %w", job.path, perr)
			}
			if legacyAt < 0 && len(fields) == 2 {
				if legacyAt, perr = strconv.ParseFloat(fields[1], 64); perr != nil {
					return fmt.Errorf("%s: %w", job.path, perr)
				}
			}
		} else if bytes.HasPrefix(line, certEndPrefix) {
			rest := string(line[len(certEndPrefix):])
			if !utf8.ValidString(rest) {
				rest = strings.ToValidUTF8(rest, "\uFFFD")
			}
			var perr error
			if ended, perr = parseStamp(strings.TrimSpace(rest)); perr != nil {
				return fmt.Errorf("%s: %w", job.path, perr)
			}
		} else if nonzero, ok := parseCertExitLine(line); ok {
			refusal := nonzero && refused
			if ended == 0 {
				undated = append(undated, refusal)
			} else if lo <= ended && ended < hi {
				res.attempts++
				if refusal {
					res.busy++
				} else {
					s := start
					if s == 0 {
						s = ended
					}
					res.certs = append(res.certs, efficiencyCert{job.sha, s, ended})
				}
			}
			refused, ended, start = false, 0, 0
		} else if !refused && len(markerBytes) > 0 && certHasMarker(line, markerBytes, hasReplacementMarker) {
			refused = true
		}
		return nil
	})
	if err != nil {
		res.err = err
		return res
	}
	at := mtime
	if legacyAt >= 0 {
		at = legacyAt
	}
	if lo <= at && at < hi {
		res.attempts += len(undated)
		res.legacy += len(undated)
		for _, refusal := range undated {
			if refusal {
				res.busy++
			} else {
				res.certs = append(res.certs, efficiencyCert{job.sha, at, at})
			}
		}
	}
	return res
}

// certificationEvidence counts certification attempts and busy refusals in
// cert-*.log files ending in [lo, hi), and returns each PR's certified
// (sha, start, end) spans and the number of legacy undated exits.
func certificationEvidence(logdir string, lo, hi float64, markers []string) (map[int][]efficiencyCert, metricValues, int, error) {
	return certificationEvidenceContext(context.Background(), logdir, lo, hi, markers)
}

func certificationEvidenceContext(ctx context.Context, logdir string, lo, hi float64, markers []string) (map[int][]efficiencyCert, metricValues, int, error) {
	byPR := map[int][]efficiencyCert{}
	busy, legacy, attempts := 0, 0, 0
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	paths, err := globPaths(logdir, "cert-*.log")
	if err != nil {
		return nil, nil, 0, err
	}
	jobs := make([]certFileJob, 0, len(paths))
	for _, path := range paths {
		m := certLogRe.FindStringSubmatch(filepath.Base(path))
		if m == nil {
			continue
		}
		pr, _ := strconv.Atoi(m[1])
		jobs = append(jobs, certFileJob{path: path, pr: pr, sha: m[2]})
	}
	if len(jobs) == 0 {
		return byPR, metricValues{"cert_busy_refusals": num(0), "cert_attempts": num(0)}, 0, nil
	}
	markerBytes := make([][]byte, len(markers))
	hasReplacementMarker := false
	for i, mk := range markers {
		markerBytes[i] = []byte(mk)
		if strings.ContainsRune(mk, utf8.RuneError) {
			hasReplacementMarker = true
		}
	}

	results := make([]certFileResult, len(jobs))
	if len(jobs) == 1 {
		reader := getUniversalLineReader()
		results[0] = scanCertLogFile(ctx, reader, jobs[0], lo, hi, markerBytes, hasReplacementMarker)
		putUniversalLineReader(reader)
	} else {
		workers := min(len(jobs), efficiencyStreamWorkers)
		var nextIdx atomic.Int64
		var stop atomic.Bool
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				reader := getUniversalLineReader()
				defer putUniversalLineReader(reader)
				for {
					if stop.Load() || ctx.Err() != nil {
						return
					}
					i := int(nextIdx.Add(1) - 1)
					if i >= len(jobs) {
						return
					}
					results[i] = scanCertLogFile(ctx, reader, jobs[i], lo, hi, markerBytes, hasReplacementMarker)
					if results[i].err != nil {
						stop.Store(true)
						return
					}
				}
			})
		}
		wg.Wait()
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	for i := range results {
		if results[i].err != nil {
			return nil, nil, 0, results[i].err
		}
	}
	for i := range results {
		r := &results[i]
		busy += r.busy
		legacy += r.legacy
		attempts += r.attempts
		if len(r.certs) > 0 {
			byPR[r.pr] = append(byPR[r.pr], r.certs...)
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

// toolRequestsPresent decodes a JSON array (or null) without copying element
// payloads, recording only whether it is non-empty.
type toolRequestsPresent bool

func (t *toolRequestsPresent) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		*t = false
		return nil
	}
	if len(b) < 2 || b[0] != '[' || b[len(b)-1] != ']' {
		return errors.New("toolRequests must be an array")
	}
	for _, c := range b[1 : len(b)-1] {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			*t = true
			return nil
		}
	}
	*t = false
	return nil
}

// sessionEvent is a line of a Copilot session's events.jsonl.
type sessionEvent struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Data      struct {
		ToolName     string              `json:"toolName"`
		ToolCallID   string              `json:"toolCallId"`
		Arguments    *toolArguments      `json:"arguments"`
		ToolRequests toolRequestsPresent `json:"toolRequests"`
		Kind         json.RawMessage     `json:"kind"` // a string or {"type": ...}
		Source       *string             `json:"source"`
		AgentTaskID  string              `json:"agentTaskId"`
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

var (
	sessionEventKinds = map[string]bool{
		"tool.execution_start":    true,
		"tool.execution_complete": true,
		"assistant.message":       true,
		"assistant.turn_start":    true,
		"user.message":            true,
		"system.notification":     true,
	}
	evTypeWordBytes       = []byte("type")
	evTimestampWordBytes  = []byte("timestamp")
	evDataWordBytes       = []byte("data")
	evNullBytes           = []byte("null")
	sessionDataFieldBytes = [][]byte{
		[]byte("toolName"),
		[]byte("toolCallId"),
		[]byte("arguments"),
		[]byte("toolRequests"),
		[]byte("kind"),
		[]byte("source"),
		[]byte("agentTaskId"),
	}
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

func isSessionDataField(key []byte) bool {
	for _, f := range sessionDataFieldBytes {
		if bytes.EqualFold(key, f) {
			return true
		}
	}
	return false
}

// skipValidatedSessionDataObject walks a syntactically valid JSON object for
// sessionEvent.Data, returning needDecode=true if any field decoded into
// sessionEvent.Data is present so encoding/json validates its type.
func skipValidatedSessionDataObject(b []byte, i int) (next int, needDecode bool) {
	n := len(b)
	i = skipJSONWS(b, i+1)
	for i < n {
		if b[i] == '}' {
			return i + 1, false
		}
		if b[i] == ',' {
			i = skipJSONWS(b, i+1)
			continue
		}
		if b[i] != '"' {
			return 0, true
		}
		kStart := i + 1
		kEnd := skipJSONString(b, i)
		key := b[kStart : kEnd-1]
		if bytes.IndexByte(key, '\\') >= 0 || isSessionDataField(key) {
			return 0, true
		}
		i = skipJSONWS(b, kEnd)
		if i >= n || b[i] != ':' {
			return 0, true
		}
		i = skipJSONWS(b, i+1)
		i = skipJSONWS(b, skipJSONValue(b, i))
	}
	return 0, true
}

// classifySessionEventLine validates trimmed as JSON, extracts the final
// top-level "type" value, and checks that top-level "timestamp"/"data" types
// are compatible with sessionEvent without heap allocation. When needDecode is
// true, the caller must decode with encoding/json to classify or validate types.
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
		switch {
		case bytes.EqualFold(key, evTypeWordBytes):
			if !bytes.Equal(key, evTypeWordBytes) || i >= n || trimmed[i] != '"' {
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
		case bytes.EqualFold(key, evTimestampWordBytes):
			if i >= n {
				return false, true, true
			}
			if trimmed[i] == '"' {
				i = skipJSONWS(trimmed, skipJSONString(trimmed, i))
			} else if bytes.HasPrefix(trimmed[i:], evNullBytes) {
				i = skipJSONWS(trimmed, i+len(evNullBytes))
			} else {
				return false, true, true
			}
		case bytes.EqualFold(key, evDataWordBytes):
			if i >= n {
				return false, true, true
			}
			if trimmed[i] == '{' {
				next, need := skipValidatedSessionDataObject(trimmed, i)
				if need {
					return false, true, true
				}
				i = skipJSONWS(trimmed, next)
			} else if bytes.HasPrefix(trimmed[i:], evNullBytes) {
				i = skipJSONWS(trimmed, i+len(evNullBytes))
			} else {
				return false, true, true
			}
		default:
			i = skipJSONWS(trimmed, skipJSONValue(trimmed, i))
		}
	}
	return false, true, true
}

type sessionCounts struct {
	blockingQuestion float64
	pollingTotal     float64
	pollingReadBash  float64
	pollingReadAgent float64
	pollingSleep     float64
	pollingGhWatch   float64
	pollingEvents    float64
	idleHoursOwner   float64
	idleGapsOwner    float64
	idleHoursNotif   float64
	idleGapsNotif    float64
}

func (c *sessionCounts) add(other *sessionCounts) {
	c.blockingQuestion += other.blockingQuestion
	c.pollingTotal += other.pollingTotal
	c.pollingReadBash += other.pollingReadBash
	c.pollingReadAgent += other.pollingReadAgent
	c.pollingSleep += other.pollingSleep
	c.pollingGhWatch += other.pollingGhWatch
	c.pollingEvents += other.pollingEvents
	c.idleHoursOwner += other.idleHoursOwner
	c.idleGapsOwner += other.idleGapsOwner
	c.idleHoursNotif += other.idleHoursNotif
	c.idleGapsNotif += other.idleGapsNotif
}

func scanSessionFile(ctx context.Context, reader *universalLineReader, s efficiencyLocalSession, supervisor bool, lo, hi, idleSeconds float64) (sessionCounts, error) {
	var counts sessionCounts
	if err := ctx.Err(); err != nil {
		return counts, err
	}
	f, err := os.Open(s.Path)
	if err != nil {
		return counts, err
	}
	defer f.Close()

	type call struct {
		at       float64
		category string
	}
	active := map[string]call{}
	final, resumeAt, resumeWho := 0.0, 0.0, ""
	span := func(start, end float64) float64 { return max(min(end, hi)-max(start, lo), 0) / 3600 }
	var ev sessionEvent

	err = reader.forEachLineContext(ctx, f, func(line []byte, complete bool) error {
		if !utf8.Valid(line) {
			return fmt.Errorf("%s: not UTF-8 text", s.Path)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			return nil
		}
		tracked, valid, needDecode := classifySessionEventLine(trimmed)
		if valid && !needDecode && !tracked {
			return nil
		}
		ev = sessionEvent{}
		if uerr := json.Unmarshal(trimmed, &ev); uerr != nil {
			if complete {
				return fmt.Errorf("%s: %w", s.Path, uerr)
			}
			return errStopLineScan
		}
		if !sessionEventKinds[ev.Type] {
			return nil
		}
		at, perr := parseStamp(ev.Timestamp)
		if perr != nil {
			return fmt.Errorf("%s: %w", s.Path, perr)
		}
		switch ev.Type {
		case "tool.execution_start":
			tool := strings.TrimPrefix(ev.Data.ToolName, "functions.")
			category := "question"
			if tool != "ask_user" {
				var args toolArguments
				if ev.Data.Arguments != nil {
					args = *ev.Data.Arguments
				}
				category = pollKind(tool, args)
			}
			if category != "" {
				active[ev.Data.ToolCallID] = call{at, category}
			}
		case "tool.execution_complete":
			if c, ok := active[ev.Data.ToolCallID]; ok {
				delete(active, ev.Data.ToolCallID)
				d := span(c.at, at)
				if c.category == "question" {
					counts.blockingQuestion += d
				} else if d != 0 {
					counts.pollingTotal += d
					switch c.category {
					case "read_bash":
						counts.pollingReadBash += d
					case "read_agent":
						counts.pollingReadAgent += d
					case "bash.sleep":
						counts.pollingSleep += d
					case "bash.gh_watch":
						counts.pollingGhWatch += d
					case "bash.pr_coord_events":
						counts.pollingEvents += d
					}
				}
			}
		}
		if !supervisor {
			return nil
		}
		switch {
		case ev.Type == "assistant.message" && !bool(ev.Data.ToolRequests):
			final, resumeWho = at, ""
		case ev.Type == "system.notification" || ev.Type == "user.message":
			kind := ev.notificationKind()
			if ev.Type == "system.notification" && (kind == "instruction_discovered" || kind == "instruction_updated") {
				return nil
			}
			// Agent and scheduled follow-ups are not owner messages.
			who := "notification"
			if ev.Type == "user.message" && (ev.Data.Source == nil || *ev.Data.Source == "user") && ev.Data.AgentTaskID == "" {
				who = "owner"
			}
			if final != 0 {
				resumeAt, resumeWho = at, who
			}
		case ev.Type == "assistant.turn_start" && final != 0:
			if resumeWho != "" && resumeAt-final >= idleSeconds && lo <= resumeAt && resumeAt < hi {
				if resumeWho == "owner" {
					counts.idleHoursOwner += (resumeAt - final) / 3600
					counts.idleGapsOwner++
				} else {
					counts.idleHoursNotif += (resumeAt - final) / 3600
					counts.idleGapsNotif++
				}
			}
			final, resumeWho = 0, ""
		}
		return nil
	})
	return counts, err
}

// sessionMetrics measures polling, blocking questions and supervisor idle
// gaps from Copilot session events.
func sessionMetrics(sessions []efficiencyLocalSession, supervisors map[string]bool, lo, hi, idleSeconds float64) (metricValues, error) {
	return sessionMetricsContext(context.Background(), sessions, supervisors, lo, hi, idleSeconds)
}

func sessionMetricsContext(ctx context.Context, sessions []efficiencyLocalSession, supervisors map[string]bool, lo, hi, idleSeconds float64) (metricValues, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var total sessionCounts
	if len(sessions) == 1 {
		reader := getUniversalLineReader()
		c, err := scanSessionFile(ctx, reader, sessions[0], supervisors[sessions[0].ID], lo, hi, idleSeconds)
		putUniversalLineReader(reader)
		if err != nil {
			return nil, err
		}
		total = c
	} else if len(sessions) > 1 {
		results := make([]sessionCounts, len(sessions))
		errs := make([]error, len(sessions))
		workers := min(len(sessions), efficiencyStreamWorkers)
		var nextIdx atomic.Int64
		var stop atomic.Bool
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				reader := getUniversalLineReader()
				defer putUniversalLineReader(reader)
				for {
					if stop.Load() || ctx.Err() != nil {
						return
					}
					i := int(nextIdx.Add(1) - 1)
					if i >= len(sessions) {
						return
					}
					s := sessions[i]
					c, err := scanSessionFile(ctx, reader, s, supervisors[s.ID], lo, hi, idleSeconds)
					results[i] = c
					if err != nil {
						errs[i] = err
						stop.Store(true)
						return
					}
				}
			})
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
		for i := range results {
			total.add(&results[i])
		}
	}

	metrics := metricValues{
		"blocking_question_hours":            num(total.blockingQuestion),
		"polling_hours":                      num(total.pollingTotal),
		"polling_hours.read_bash":            num(total.pollingReadBash),
		"polling_hours.read_agent":           num(total.pollingReadAgent),
		"polling_hours.bash.sleep":           num(total.pollingSleep),
		"polling_hours.bash.gh_watch":        num(total.pollingGhWatch),
		"polling_hours.bash.pr_coord_events": num(total.pollingEvents),
	}
	if len(supervisors) > 0 {
		metrics["supervisor_idle_hours_owner"] = num(total.idleHoursOwner)
		metrics["supervisor_idle_gaps_owner"] = num(total.idleGapsOwner)
		metrics["supervisor_idle_hours_notification"] = num(total.idleHoursNotif)
		metrics["supervisor_idle_gaps_notification"] = num(total.idleGapsNotif)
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
			metrics, err = sessionMetricsContext(ctx, sessions, available, lo, hi, eff.IdleGapMinutes*60)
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
