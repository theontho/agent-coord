package prcoord

// PR-backlog coordinator dashboard: serves the coordinator's pages,
// state.json and an answerable question queue.

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	maxDashboardAnswerBytes    = 20000
	dashboardReadHeaderTimeout = 10 * time.Second
	dashboardReadTimeout       = 30 * time.Second
	dashboardWriteTimeout      = 60 * time.Second
	dashboardIdleTimeout       = 120 * time.Second
	dashboardGzipMinBytes      = 256
	dashboardMaxCacheEntries   = 64
)

// ---- Response cache, singleflight, ETag & gzip ----

type dashFileStat struct {
	exists  bool
	modNano int64
	size    int64
}

func statDashFile(path string) dashFileStat {
	fi, err := os.Stat(path)
	if err != nil {
		return dashFileStat{}
	}
	return dashFileStat{
		exists:  true,
		modNano: fi.ModTime().UnixNano(),
		size:    fi.Size(),
	}
}

type dashboardCachedEntry struct {
	body             string
	etag             string
	hasTimeSensitive bool
	hasAzure         bool
	minuteBucket     int64
	dayBucket        int64

	gzipOnce sync.Once
	gzipBody []byte
}

var dashboardGzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		return w
	},
}

func newDashboardCachedEntry(body string, hasTimeSensitive, hasAzure bool, minuteBucket, dayBucket int64) *dashboardCachedEntry {
	sum := sha256.Sum256([]byte(body))
	return &dashboardCachedEntry{
		body:             body,
		etag:             `"` + hex.EncodeToString(sum[:8]) + `"`,
		hasTimeSensitive: hasTimeSensitive,
		hasAzure:         hasAzure,
		minuteBucket:     minuteBucket,
		dayBucket:        dayBucket,
	}
}

func (e *dashboardCachedEntry) gzipBytes() []byte {
	e.gzipOnce.Do(func() {
		var buf bytes.Buffer
		buf.Grow(len(e.body) / 4)
		gw := dashboardGzipWriterPool.Get().(*gzip.Writer)
		gw.Reset(&buf)
		_, err := io.WriteString(gw, e.body)
		cerr := gw.Close()
		dashboardGzipWriterPool.Put(gw)
		if err == nil && cerr == nil {
			e.gzipBody = buf.Bytes()
		}
	})
	return e.gzipBody
}

type dashboardFlight struct {
	done  chan struct{}
	entry *dashboardCachedEntry
	err   error
}

type dashboardCache struct {
	mu       sync.Mutex
	entries  map[string]*dashboardCachedEntry
	inflight map[string]*dashboardFlight
}

var (
	dashRespCache = &dashboardCache{
		entries:  make(map[string]*dashboardCachedEntry),
		inflight: make(map[string]*dashboardFlight),
	}
	dashboardCacheGen atomic.Uint64
)

func dashboardInvalidateCache() {
	dashboardCacheGen.Add(1)
}

// getOrRender looks up cacheKey in the response cache; on miss (or time-bucket
// expiry for time-sensitive pages), deduplicates concurrent renders via
// singleflight so only one goroutine parses disk files and renders HTML/JSON.
func (c *dashboardCache) getOrRender(
	cacheKey string,
	minuteBucket, dayBucket int64,
	render func() (body string, hasTimeSensitive, hasAzure bool, err error),
) (*dashboardCachedEntry, error) {
	c.mu.Lock()
	if e, ok := c.entries[cacheKey]; ok {
		if (!e.hasTimeSensitive || e.minuteBucket == minuteBucket) &&
			(!e.hasAzure || e.dayBucket == dayBucket) {
			c.mu.Unlock()
			return e, nil
		}
	}
	sfKey := cacheKey + "|" + strconv.FormatInt(minuteBucket, 10) + "|" + strconv.FormatInt(dayBucket, 10)
	if f, ok := c.inflight[sfKey]; ok {
		c.mu.Unlock()
		<-f.done
		return f.entry, f.err
	}
	f := &dashboardFlight{done: make(chan struct{})}
	c.inflight[sfKey] = f
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.inflight, sfKey)
		c.mu.Unlock()
		close(f.done)
	}()

	body, hasTime, hasAz, err := render()
	if err != nil {
		f.err = err
		return nil, err
	}
	entry := newDashboardCachedEntry(body, hasTime, hasAz, minuteBucket, dayBucket)
	f.entry = entry

	c.mu.Lock()
	if len(c.entries) >= dashboardMaxCacheEntries {
		clear(c.entries)
	}
	c.entries[cacheKey] = entry
	c.mu.Unlock()
	return entry, nil
}

func appendStatKey(b *strings.Builder, st dashFileStat) {
	if !st.exists {
		b.WriteString("|0")
		return
	}
	b.WriteString("|1:")
	b.WriteString(strconv.FormatInt(st.modNano, 16))
	b.WriteByte(':')
	b.WriteString(strconv.FormatInt(st.size, 16))
}

func dashboardConfigSig() uint64 {
	h := fnv.New64a()
	writeStr := func(s string) {
		_, _ = io.WriteString(h, s)
		_, _ = h.Write([]byte{0})
	}
	writeStr(P.Web)
	if P.Cfg != nil {
		if P.Cfg.Dashboard.ShowAgentQuestions {
			writeStr("aq=1")
		} else {
			writeStr("aq=0")
		}
		writeStr(strconv.FormatFloat(P.Cfg.Dashboard.RunnerLimit, 'g', -1, 64))
		writeStr(P.Cfg.Labels.Priority)
		writeStr(P.Cfg.AzureBudget.Subscription)
		writeStr(strconv.FormatFloat(P.Cfg.AzureBudget.MonthlyCreditUSD, 'g', -1, 64))
		writeStr(strconv.FormatFloat(P.Cfg.AzureBudget.ExpectedBurnUSDPerDay, 'g', -1, 64))
		for _, host := range P.Cfg.Hosts {
			writeStr(host.Key)
			writeStr(host.Display)
		}
	}
	return h.Sum64()
}

func dashboardMainCacheKey(readOnly bool) string {
	var b strings.Builder
	b.Grow(192)
	b.WriteString("/|")
	if readOnly {
		b.WriteByte('R')
	} else {
		b.WriteByte('W')
	}
	b.WriteByte('|')
	b.WriteString(P.Data)
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(dashboardCacheGen.Load(), 16))
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(dashboardConfigSig(), 16))
	appendStatKey(&b, statDashFile(statePath()))
	appendStatKey(&b, statDashFile(questionsPath(false)))
	if P.Cfg.Dashboard.ShowAgentQuestions {
		appendStatKey(&b, statDashFile(questionsPath(true)))
	}
	appendStatKey(&b, statDashFile(filepath.Join(P.Data, "lifecycle.json")))
	appendStatKey(&b, statDashFile(filepath.Join(P.Data, "triage.jsonl")))
	appendStatKey(&b, statDashFile(filepath.Join(P.Data, "train.json")))
	appendStatKey(&b, statDashFile(eventsJournalPath()))
	if P.Cfg.AzureBudget.Subscription != "" {
		appendStatKey(&b, statDashFile(azureBudgetPath(P)))
	}
	return b.String()
}

func dashboardGetMainPageEntry(readOnly bool) (*dashboardCachedEntry, error) {
	now := app.Clock.Now()
	key := dashboardMainCacheKey(readOnly)
	return dashRespCache.getOrRender(key, now.Unix()/60, now.UTC().Unix()/86400, func() (string, bool, bool, error) {
		return dashboardRenderMainPageUncached(readOnly)
	})
}

func dashboardStateJSONCacheKey() string {
	var b strings.Builder
	b.Grow(128)
	b.WriteString("/state.json|")
	b.WriteString(P.Data)
	b.WriteByte('|')
	if P.Cfg.Dashboard.ShowAgentQuestions {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(dashboardCacheGen.Load(), 16))
	appendStatKey(&b, statDashFile(statePath()))
	appendStatKey(&b, statDashFile(questionsPath(false)))
	if P.Cfg.Dashboard.ShowAgentQuestions {
		appendStatKey(&b, statDashFile(questionsPath(true)))
	}
	return b.String()
}

func dashboardGetStateJSONEntry() (*dashboardCachedEntry, error) {
	key := dashboardStateJSONCacheKey()
	return dashRespCache.getOrRender(key, 0, 0, func() (string, bool, bool, error) {
		body, err := dashboardStateJSONUncached()
		return body, false, false, err
	})
}

func dashboardEfficiencyCacheKey() string {
	var b strings.Builder
	b.Grow(128)
	b.WriteString("/efficiency|")
	b.WriteString(P.Data)
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(dashboardCacheGen.Load(), 16))
	effDir := filepath.Join(P.Data, "efficiency")
	appendStatKey(&b, statDashFile(effDir))
	if files, err := globPaths(effDir, "????-W??.json"); err == nil {
		for _, f := range files {
			b.WriteByte('|')
			b.WriteString(filepath.Base(f))
			appendStatKey(&b, statDashFile(f))
		}
	}
	return b.String()
}

func dashboardGetEfficiencyEntry() (*dashboardCachedEntry, error) {
	key := dashboardEfficiencyCacheKey()
	return dashRespCache.getOrRender(key, 0, 0, func() (string, bool, bool, error) {
		body, err := efficiencyReportDashboardPage(P.Data)
		return body, false, false, err
	})
}

func dashboardGetLifecycleEntry() (*dashboardCachedEntry, error) {
	var b strings.Builder
	b.Grow(128)
	b.WriteString("/lifecycle|")
	b.WriteString(P.Data)
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(dashboardCacheGen.Load(), 16))
	appendStatKey(&b, statDashFile(filepath.Join(P.Data, "lifecycle.json")))
	appendStatKey(&b, statDashFile(filepath.Join(P.Data, "lifecycle-cache.json")))
	appendStatKey(&b, statDashFile(filepath.Join(P.Data, "lifecycle-coord-history.json")))
	return dashRespCache.getOrRender(b.String(), 0, 0, func() (string, bool, bool, error) {
		return lifecyclePagePage(), false, false, nil
	})
}

func dashboardGetTestsEntry() (*dashboardCachedEntry, error) {
	var b strings.Builder
	b.Grow(128)
	b.WriteString("/tests|")
	b.WriteString(P.Data)
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(dashboardCacheGen.Load(), 16))
	appendStatKey(&b, statDashFile(testsInventoryCache()))
	return dashRespCache.getOrRender(b.String(), 0, 0, func() (string, bool, bool, error) {
		body, err := testsPagePage()
		return body, false, false, err
	})
}

// dashboardAnswerToken guards the answer form against cross-site posts.
var dashboardAnswerToken = func() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}()

func init() { registerCommand("dashboard", dashboardMain) }

// dashboardData is everything the main page shows.
type dashboardData struct {
	State          *state.State
	Questions      []state.Question
	AgentQuestions []state.Question
	Lifecycle      dashboardLifecycle
	Triage         map[int]*TriageRow
	Train          []state.TrainEntry
	Journal        *Journal
}

// dashboardLifecycle is the part of lifecycle.json the dashboard shows.
type dashboardLifecycle struct {
	ReviewRounds  []lcReviewRound `json:"review_rounds"`
	WeeklyReviews *lcWeekly       `json:"weekly_reviews"`
}

// loadDashboardData reads the data files; missing files are empty.
func loadDashboardData() (*dashboardData, error) {
	d := &dashboardData{}
	var err error
	if d.State, err = loadState(); err != nil {
		return nil, err
	}
	if d.Questions, err = state.LoadQuestions(questionsPath(false)); err != nil {
		return nil, err
	}
	if P.Cfg.Dashboard.ShowAgentQuestions {
		if d.AgentQuestions, err = state.LoadQuestions(questionsPath(true)); err != nil {
			return nil, err
		}
	}
	if err := readOptionalJSON(filepath.Join(P.Data, "lifecycle.json"), &d.Lifecycle); err != nil {
		return nil, err
	}
	if d.Triage, err = loadTriageRows(); err != nil {
		return nil, err
	}
	if d.Train, err = state.LoadTrain(filepath.Join(P.Data, "train.json")); err != nil {
		return nil, err
	}
	if d.Journal, _, err = readJournal(); err != nil {
		return nil, err
	}
	return d, nil
}

// loadTriageRows reads triage.jsonl by PR number. A line that does not
// decode is skipped: a concurrent writer can expose a partial last line.
func loadTriageRows() (map[int]*TriageRow, error) {
	rows := map[int]*TriageRow{}
	data, err := os.ReadFile(filepath.Join(P.Data, "triage.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return rows, nil
	}
	if err != nil {
		return nil, err
	}
	for _, line := range splitLines(string(data)) {
		row := &TriageRow{}
		if json.Unmarshal([]byte(line), row) == nil {
			rows[row.N] = row
		}
	}
	return rows, nil
}

// dashboardSnapshot is /state.json.
type dashboardSnapshot struct {
	State          *state.State      `json:"state"`
	Questions      []state.Question  `json:"questions"`
	AgentQuestions *[]state.Question `json:"agent_questions,omitempty"`
}

func dashboardStateJSON() (string, error) {
	entry, err := dashboardGetStateJSONEntry()
	if err != nil {
		return "", err
	}
	return entry.body, nil
}

// dashboardStateJSONUncached splices validated compact JSON bytes from
// state.json, questions.json, and optional agent_questions.json directly
// without full struct unmarshaling/re-marshaling when files match the standard
// schema, falling back to full typed load/marshal for minimal or legacy shapes.
func dashboardStateJSONUncached() (string, error) {
	readCompact := func(path string, defaultRaw []byte, wantPrefix byte) ([]byte, bool, error) {
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return defaultRaw, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		var buf bytes.Buffer
		buf.Grow(len(raw))
		if err := json.Compact(&buf, raw); err != nil {
			return nil, false, fmt.Errorf("%s: %w", path, err)
		}
		out := buf.Bytes()
		if len(out) == 0 || out[0] != wantPrefix {
			return nil, false, nil
		}
		return out, true, nil
	}

	stBytes, stOK, err := readCompact(statePath(), []byte(`{"prs":[],"machines":[],"log":[]}`), '{')
	if err != nil {
		return "", err
	}
	if stOK && (!bytes.Contains(stBytes, []byte(`"prs":`)) ||
		!bytes.Contains(stBytes, []byte(`"machines":`)) ||
		!bytes.Contains(stBytes, []byte(`"log":`))) {
		stOK = false
	}

	qsBytes, qsOK, err := readCompact(questionsPath(false), []byte(`[]`), '[')
	if err != nil {
		return "", err
	}

	var aqsBytes []byte
	aqsOK := true
	if P.Cfg.Dashboard.ShowAgentQuestions {
		aqsBytes, aqsOK, err = readCompact(questionsPath(true), []byte(`[]`), '[')
		if err != nil {
			return "", err
		}
	}

	if stOK && qsOK && aqsOK {
		total := len(`{"state":,"questions":}`) + len(stBytes) + len(qsBytes)
		if P.Cfg.Dashboard.ShowAgentQuestions {
			total += len(`,"agent_questions":`) + len(aqsBytes)
		}
		out := make([]byte, 0, total)
		out = append(out, `{"state":`...)
		out = append(out, stBytes...)
		out = append(out, `,"questions":`...)
		out = append(out, qsBytes...)
		if P.Cfg.Dashboard.ShowAgentQuestions {
			out = append(out, `,"agent_questions":`...)
			out = append(out, aqsBytes...)
		}
		out = append(out, '}')
		return string(out), nil
	}

	// Fallback to full typed load + marshal for non-standard JSON shapes (e.g. `{}` or `null`).
	s, err := loadState()
	if err != nil {
		return "", err
	}
	qs, err := state.LoadQuestions(questionsPath(false))
	if err != nil {
		return "", err
	}
	snapshot := dashboardSnapshot{State: s, Questions: qs}
	if P.Cfg.Dashboard.ShowAgentQuestions {
		agentQs, err := state.LoadQuestions(questionsPath(true))
		if err != nil {
			return "", err
		}
		snapshot.AgentQuestions = &agentQs
	}
	raw, err := state.Marshal(snapshot)
	return string(raw), err
}

// ---- HTTP ----

func dashboardAcceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		enc, params, _ := strings.Cut(part, ";")
		enc = strings.TrimSpace(enc)
		if !strings.EqualFold(enc, "gzip") {
			continue
		}
		if params == "" {
			return true
		}
		// Reject explicit q=0 / q=0.0.
		rejected := false
		for _, param := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(param, "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q == 0 {
					rejected = true
				}
			}
		}
		if !rejected {
			return true
		}
	}
	return false
}

func dashboardETagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	for _, part := range strings.Split(ifNoneMatch, ",") {
		tag := strings.TrimSpace(part)
		if tag == "*" || tag == etag {
			return true
		}
		if strings.HasPrefix(tag, "W/") && strings.TrimPrefix(tag, "W/") == etag {
			return true
		}
	}
	return false
}

func dashboardSend(w http.ResponseWriter, code int, body, ctype string) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func dashboardSendCached(w http.ResponseWriter, r *http.Request, entry *dashboardCachedEntry, ctype string) {
	if r.Context().Err() != nil {
		return
	}
	h := w.Header()
	h.Set("ETag", entry.etag)
	h.Set("Cache-Control", "no-cache")
	h.Set("Vary", "Accept-Encoding")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")

	if dashboardETagMatches(r.Header.Get("If-None-Match"), entry.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	h.Set("Content-Type", ctype)
	if len(entry.body) >= dashboardGzipMinBytes && dashboardAcceptsGzip(r.Header.Get("Accept-Encoding")) {
		if gz := entry.gzipBytes(); len(gz) > 0 {
			h.Set("Content-Encoding", "gzip")
			h.Set("Content-Length", strconv.Itoa(len(gz)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gz)
			return
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(entry.body)))
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, entry.body)
}

const dashboardHTML = "text/html; charset=utf-8"

func dashboardNotFound(w http.ResponseWriter) {
	dashboardSend(w, http.StatusNotFound, "not found", dashboardHTML)
}

// dashboardPages renders the GET pages by request URI (a query string is
// not a page).
var dashboardPages = map[string]struct {
	render func() (*dashboardCachedEntry, error)
	ctype  string
}{
	"/state.json": {dashboardGetStateJSONEntry, "application/json"},
	"/lifecycle":  {dashboardGetLifecycleEntry, dashboardHTML},
	"/tests":      {dashboardGetTestsEntry, dashboardHTML},
	"/efficiency": {dashboardGetEfficiencyEntry, dashboardHTML},
}

// dashboardHandler serves the pages and the answer form.
type dashboardHandler struct {
	readOnly bool
}

func (h dashboardHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if r.RequestURI == "/" {
			entry, err := dashboardGetMainPageEntry(h.readOnly)
			if err != nil {
				dashboardSend(w, http.StatusInternalServerError, html.EscapeString(err.Error()), dashboardHTML)
				return
			}
			dashboardSendCached(w, r, entry, dashboardHTML)
			return
		}
		page, ok := dashboardPages[r.RequestURI]
		if !ok {
			dashboardNotFound(w)
			return
		}
		entry, err := page.render()
		if err != nil {
			dashboardSend(w, http.StatusInternalServerError, html.EscapeString(err.Error()), dashboardHTML)
			return
		}
		dashboardSendCached(w, r, entry, page.ctype)
	case http.MethodPost:
		if r.RequestURI != "/answer" || h.readOnly {
			dashboardNotFound(w)
			return
		}
		dashboardAnswer(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// dashboardAnswer records the answer form's answer to an open question.
func dashboardAnswer(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength == 0 || r.ContentLength > maxDashboardAnswerBytes {
		dashboardSend(w, http.StatusBadRequest, "invalid answer length", dashboardHTML)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxDashboardAnswerBytes+1))
	if err != nil {
		dashboardSend(w, http.StatusBadRequest, "invalid answer", dashboardHTML)
		return
	}
	if len(body) == 0 || len(body) > maxDashboardAnswerBytes {
		dashboardSend(w, http.StatusBadRequest, "invalid answer length", dashboardHTML)
		return
	}
	if !utf8.Valid(body) {
		dashboardSend(w, http.StatusBadRequest, "invalid answer", dashboardHTML)
		return
	}
	form := parseAnswerForm(string(body))
	if subtle.ConstantTimeCompare([]byte(form["token"]), []byte(dashboardAnswerToken)) != 1 {
		dashboardSend(w, http.StatusForbidden, "invalid answer token", dashboardHTML)
		return
	}
	qid := form["id"]
	answer := strings.TrimFunc(form["answer"], isSpace)
	if answer == "" {
		dashboardSend(w, http.StatusBadRequest, "answer is required", dashboardHTML)
		return
	}
	err = updateQuestions(false, func(qs []state.Question) ([]state.Question, bool) {
		for i := range qs {
			if q := &qs[i]; q.ID.String() == qid && q.Answer == "" {
				q.Answer, q.AnsweredAt = answer, Now()
			}
		}
		return qs, true
	})
	if err != nil {
		dashboardSend(w, http.StatusInternalServerError, html.EscapeString(err.Error()), dashboardHTML)
		return
	}
	dashboardInvalidateCache()
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

// parseAnswerForm decodes a form body: the first non-blank value of each
// field. Unlike url.ParseQuery it keeps semicolons and malformed escapes
// as text, and replaces bytes that are not UTF-8.
func parseAnswerForm(body string) map[string]string {
	form := map[string]string{}
	for _, part := range strings.Split(body, "&") {
		name, value, ok := strings.Cut(part, "=")
		if !ok || value == "" {
			continue
		}
		name = formUnescape(name)
		if _, seen := form[name]; !seen {
			form[name] = formUnescape(value)
		}
	}
	return form
}

// formUnescape decodes "+" and valid %XX escapes.
func formUnescape(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	if !strings.Contains(s, "%") {
		return s
	}
	var raw []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				raw = append(raw, byte(v))
				i += 2
				continue
			}
		}
		raw = append(raw, s[i])
	}
	return decodeReplace(string(raw))
}

func dashboardMain(argv []string) int {
	cl := newCommandLine("dashboard", "", "Serve all coordinator dashboard pages.")
	d := P.Cfg.Dashboard
	bind := cl.String("bind", d.Host, "listen `address`")
	port := cl.Int("port", d.Port, "listen `port` (0 picks a free one)")
	readOnly := cl.Bool("read-only", !d.AllowAnswers, "refuse answers to questions")
	if _, err := cl.Parse(argv); err != nil {
		return cl.Fail(err)
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(*bind, strconv.Itoa(*port)))
	if err != nil {
		return fail(err)
	}
	defer listener.Close()
	fmt.Fprintf(app.Stdout, "Dashboard: http://%s:%d\n", *bind, listener.Addr().(*net.TCPAddr).Port)
	flushStdout()
	server := &http.Server{
		Handler:           dashboardHandler{readOnly: *readOnly},
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: dashboardReadHeaderTimeout,
		ReadTimeout:       dashboardReadTimeout,
		WriteTimeout:      dashboardWriteTimeout,
		IdleTimeout:       dashboardIdleTimeout,
	}
	return fail(server.Serve(listener))
}
