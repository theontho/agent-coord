package prcoord

// PR-backlog coordinator dashboard: serves the coordinator's pages,
// state.json and an answerable question queue.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
)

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

func dashboardSend(w http.ResponseWriter, code int, body, ctype string) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	w.WriteHeader(code)
	io.WriteString(w, body)
}

const dashboardHTML = "text/html; charset=utf-8"

func dashboardNotFound(w http.ResponseWriter) {
	dashboardSend(w, http.StatusNotFound, "not found", dashboardHTML)
}

// dashboardPages renders the GET pages by request URI (a query string is
// not a page).
var dashboardPages = map[string]struct {
	render func() (string, error)
	ctype  string
}{
	"/":           {dashboardMainPage, dashboardHTML},
	"/state.json": {dashboardStateJSON, "application/json"},
	"/lifecycle":  {func() (string, error) { return lifecyclePagePage(), nil }, dashboardHTML},
	"/tests":      {testsPagePage, dashboardHTML},
	"/efficiency": {func() (string, error) { return efficiencyReportDashboardPage(P.Data) }, dashboardHTML},
}

// dashboardHandler serves the pages and the answer form.
type dashboardHandler struct {
	readOnly bool
}

func (h dashboardHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if r.RequestURI == "/" {
			body, err := dashboardMainPageWithReadOnly(h.readOnly)
			if err != nil {
				dashboardSend(w, http.StatusInternalServerError, html.EscapeString(err.Error()), dashboardHTML)
				return
			}
			dashboardSend(w, http.StatusOK, body, dashboardHTML)
			return
		}
		page, ok := dashboardPages[r.RequestURI]
		if !ok {
			dashboardNotFound(w)
			return
		}
		body, err := page.render()
		if err != nil {
			dashboardSend(w, http.StatusInternalServerError, html.EscapeString(err.Error()), dashboardHTML)
			return
		}
		dashboardSend(w, http.StatusOK, body, page.ctype)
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
