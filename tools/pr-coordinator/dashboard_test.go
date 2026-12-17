package prcoord

// Dashboard tests: rendering, review-round events, and the HTTP handler
// serving a populated and an empty data directory.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestDashboardKeepsQuestionLineBreaks(t *testing.T) {
	root := t.TempDir()
	WithProject(t, DefaultConfig(filepath.Join(root, "checkout"), root), filepath.Join(root, "state"))
	if err := os.WriteFile(questionsPath(false), []byte(`[
		{"id": 1, "question": "Intro\n- #1 <go>\n- #2 hold", "default": "hold",
		 "asked": "2026-11-24T10:00:00Z", "blocks": "<release>"},
		{"id": 2, "question": "Done?\nyes", "answer": "ok\nthanks"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	a := *app
	a.Clock = NewFakeClock(time.Unix(1795518000, 0))
	Patch(t, &app, &a)
	html, err := dashboardMainPage()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<div class=qtext>Intro\n- #1 &lt;go&gt;\n- #2 hold</div>",
		"Open 1h 0m",
		"Blocks: &lt;release&gt;",
		"<div class=qtext>Done?\nyes</div>",
		"white-space:pre-wrap",
		// An answer being typed must survive the periodic refresh.
		"localStorage",
		"document.activeElement",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(html, "http-equiv=refresh") {
		t.Error("page refreshes itself")
	}
}

func TestReviewRoundsIgnoreDuplicateHeadsAndEscalateOnce(t *testing.T) {
	c := NewFixture(t)
	review := func(head, login, state string) ghEvent {
		e := ghEvent{Typename: "PullRequestReview", Commit: &ghCommit{OID: head}, Author: &ghLogin{login}, State: state}
		if state != "PENDING" {
			e.SubmittedAt = "2026-11-24T10:00:00Z"
		}
		return e
	}
	const bot = "copilot-pull-request-reviewer[bot]"
	timeline := []ghEvent{
		review("a", bot, "COMMENTED"),
		review("b", bot, "COMMENTED"),
		review("a", bot, "COMMENTED"),
		review("c", "human-copilot-fan", "COMMENTED"),
		review("c", bot, "PENDING"),
	}
	pattern := regexp.MustCompile(`^(?:copilot-pull-request-reviewer\[bot\])$`)
	os.MkdirAll(c.Data, 0o755)
	c.Handle("gh", Reply("", 0))
	collect := func(closed bool) []Event {
		count := lifecycleModelReviewRounds(timeline, pattern)
		rows := []lcReviewRound{{PR: 26, Rounds: count}}
		if closed {
			rows = append(rows, lcReviewRound{PR: 28, Rounds: count, Merged: ptr(1000000)})
		}
		c.WriteJSON(c.DataPath("lifecycle.json"), dashboardLifecycle{ReviewRounds: rows})
		c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "event-collect", "--once")
		return readJSONFile[Journal](t, c.DataPath("events_journal.json")).Events
	}
	if got := collect(false); len(got) != 0 {
		t.Fatal(got)
	}
	timeline = append(timeline, review("c", bot, "COMMENTED"))
	entries := collect(true)
	if len(entries) != 1 || !strings.Contains(entries[0].Message, "PR #26 has 3 Copilot review rounds") {
		t.Fatal(entries)
	}
	timeline = append(timeline, review("d", bot, "COMMENTED"))
	if got := collect(false); !slices.Equal(got, entries) {
		t.Fatalf("got %v, want %v", got, entries)
	}
	weekly := lifecycleModelWeeklyReviews([]lcReviewRound{
		{Merged: ptr(1000000), Rounds: lifecycleModelReviewRounds(timeline, pattern)},
		{Merged: ptr(999999), Rounds: 0},
		{Merged: ptr(100000), Rounds: 9},
		{Rounds: 9},
	}, 1000000)
	panel := dashboardReviewPanel(dashboardLifecycle{
		WeeklyReviews: &weekly,
		ReviewRounds:  []lcReviewRound{{PR: 26, Rounds: 4}},
	})
	for _, want := range []string{"p90 4 rounds; 1/2 (50%)", "PR #26</a>: 4 Copilot review rounds"} {
		if !strings.Contains(panel, want) {
			t.Errorf("missing %q in %s", want, panel)
		}
	}
}

func TestDashboardReviewPanelFormatsRounds(t *testing.T) {
	WithProject(t, DefaultConfig("/tmp/checkout", "/tmp"), "")
	panel := dashboardReviewPanel(decodeJSON[dashboardLifecycle](t, `{"weekly_reviews": {"prs": 3, "p90": 5, "four_or_more": 2},
		"review_rounds": [{"pr": 26, "rounds": 3, "merged": null}, {"pr": 27, "rounds": 2, "merged": null},
		{"pr": 28, "rounds": 9, "merged": 5}]}`))
	want := "<h2>Copilot review rounds</h2><p>Tracked merges, last 7 days: p90 5 rounds; 2/3 (67%) with 4+ rounds.</p>" +
		"<ul><li><a href='https://github.com/example/gadgets/pull/26'>PR #26</a>: 3 Copilot review rounds</li></ul>"
	if panel != want {
		t.Fatalf("%s", panel)
	}
	if got := dashboardReviewPanel(decodeJSON[dashboardLifecycle](t, `{"weekly_reviews": {"prs": 0, "p90": null, "four_or_more": 0}}`)); !strings.Contains(got, "No tracked merges") {
		t.Fatal(got)
	}
	if dashboardReviewPanel(dashboardLifecycle{}) != "" {
		t.Fatal("panel without weekly reviews")
	}
}

// agentsDashboardData populates a data directory exercising every panel.
func agentsDashboardData(c *Fixture) {
	c.AppendConfig(`
[hosts.mac]
display = "Mac"
[hosts.box]
[dashboard]
show_agent_questions = true
allow_answers = true
runner_limit = 4
`)
	c.WriteFile(c.DataPath("state.json"), `{
 "updated": "2026-01-02 10:00", "headline": "Landing <fast>",
 "prs": [
  {"number": 7, "title": "Fix <x>", "stage": "ready", "machine": "m1", "note": "n & m"},
  {"number": 8, "title": "Draft thing", "stage": "review"},
  {"number": 9, "title": "done", "stage": "merged"},
  {"number": 10, "title": "gone", "stage": "closed"},
  {"number": 11, "title": "c", "stage": "conflict"},
  {"number": 15, "title": "unknown", "stage": "todo"}
 ],
 "graph": {"at": "2026-01-02 09:00",
  "nodes": [
   {"n": 7, "title": "Fix <x> with a title that is longer than forty characters", "queue": "QUEUED", "labels": ["priority"]},
   {"n": 8, "title": "b", "draft": true},
   {"n": 11, "title": "c", "merge": "DIRTY"},
   {"n": 12, "title": "d", "holder": true},
   {"n": 13, "title": "free", "labels": []},
   {"n": 6, "title": "e"}
  ],
  "conflicts": [{"a": 11, "b": 8, "files": ["x.go", "y.go"]}, {"a": 6, "b": 11, "files": []}],
  "waits": [{"from": 8, "to": 7}, {"from": 13, "to": 12}]},
 "runners": {"at": "2026-01-02 09:30", "running": {"linux": 3, "macos": 1}, "waiting": {"linux": 2, "windows": 1.5},
  "by_kind": {"unit": 2, "e2e": 3, "lint": 2}, "oldest_wait_min": {"linux": 5}},
 "runner_history": [["10:00", 1, 2], ["10:05", 3, 1.5], ["10:10", 0, 0]],
 "machines": [{"name": "Mac", "os": "macOS", "status": "busy", "task": "cert #7"},
  {"name": "box", "os": "linux", "status": "idle"}, {"name": "other"}],
 "hosts": {"mac": {"reachable": true, "summary": "2 leases",
   "leases": [{"state": "held", "label": "cert", "cores": 4, "mem": "6G", "minutes": 12, "id": "x", "unit": "u1",
     "restarting": true, "warnings": ["slow <disk>"]}, {"state": "queued", "label": "build", "cores": 2, "minutes": 3}]},
  "box": {"reachable": false}},
 "hosts_at": "2026-01-02 09:59",
 "certs": [
  {"pr": 7, "target": "linux", "sha": "abc", "status": "queued", "host": "mac", "at": "2026-01-01 10:00"},
  {"pr": 8, "target": "mac", "status": "running", "host": "mac", "at": "2026-01-01 09:00"},
  {"pr": 9, "target": "win", "status": "pass", "at": "2026-01-02"},
  {"pr": 11, "target": "x", "status": "running", "host": null},
  {"pr": 12, "target": "y", "status": "weird", "at": "2026-01-02"}
 ],
 "agents": [
  {"name": "b", "status": "working", "pr": "#7", "task": "t", "machine": "m", "at": "2026-01-02"},
  {"name": "a", "status": "done", "at": "2026-01-01"}, {"name": "c", "status": "done", "at": "2026-01-03"},
  {"name": "d", "status": "blocked"}, {"name": "e", "status": "waiting"}, {"name": "f", "status": "odd"}
 ],
 "runs": [{"host": "h", "label": "l", "cmd": "go test", "status": "ok", "started": "2026-01-02"}],
 "log": [["10:00", "started <x>"], ["10:01", "done"]]
}`)
	c.WriteFile(c.DataPath("questions.json"), `[
 {"id": 1, "question": "Q <1>\nline", "pr": "#7", "asked": "2020-01-01T00:00:00Z", "blocks": "<x>", "default": "hold"},
 {"id": 2, "question": "done?", "answer": "yes"},
 {"id": "3", "question": "no asked"},
 {"id": 4, "question": "bad date", "asked": "not a date"}
]`)
	c.WriteFile(c.DataPath("agent_questions.json"), `[{"agent": "impl", "pr": "#8", "question": "how?", "asked": "2021-06-01T12:00:00+02:00"}, {"answer": "x"}]`)
	c.WriteFile(c.DataPath("lifecycle.json"), `{"generated": 1765500000, "prs": [], "review_rounds": [{"pr": 7, "rounds": 3, "merged": null}, {"pr": 8, "rounds": 1, "merged": null}],
 "weekly_reviews": {"prs": 3, "p90": 4, "four_or_more": 1}}`)
	c.WriteFile(c.DataPath("triage.jsonl"), `{"n": 7, "title": "Fix", "queue": "QUEUED", "merge": "CLEAN", "unresolved": 2, "issues": [3, 4], "stack": {"number": 1, "position": 1, "size": 2}}
{"n": 8, "draft": true, "merge": "BLOCKED", "stack": {"unknown": true}}
{"n": 11, "merge": "DIRTY"}
{"n": 14, "title": "from triage"}
`)
	c.WriteFile(c.DataPath("train.json"), `[{"pr": 14, "stage": "waiting-capacity", "note": "Waiting for spare readiness capacity"},
 {"pr": 9, "stage": "waiting-capacity"}, {"pr": 7, "stage": "other"}, {"pr": 16, "stage": "waiting-capacity"}]`)
	c.WriteFile(c.DataPath("events_journal.json"), `{"events": [{"id": "owner-resume:1", "at": "t1", "message": "m <1>"},
 {"id": "x", "at": "t2", "message": "m2"}], "consumers": {"agent-b": {"cursor": 1, "last_consumed": "t"}},
 "supervisor": {"last_heartbeat": "hb"}, "legacy_seen": []}`)
}

type agentsServer struct{ url string }

// agentsStartDashboard serves the dashboard of the fixture's project
// in-process (as `dashboard` with extra flags would) and returns its URL.
func agentsStartDashboard(c *Fixture, extra ...string) *agentsServer {
	t := c.T
	t.Helper()
	p, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Prepare(); err != nil {
		t.Fatal(err)
	}
	Patch(t, &P, p)
	Patch(t, &app, &App{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Environ: c.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord"})
	readOnly := !p.Cfg.Dashboard.AllowAnswers
	for _, arg := range extra {
		if arg == "--read-only" {
			readOnly = true
		}
	}
	server := httptest.NewServer(dashboardHandler{readOnly: readOnly})
	t.Cleanup(server.Close)
	return &agentsServer{url: server.URL}
}

type agentsResponse struct {
	status   int
	ctype    string
	location string
	body     string
}

var agentsNoRedirect = &http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (s *agentsServer) do(t *testing.T, method, path, body string, length int) agentsResponse {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, s.url+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if length >= 0 {
		req.ContentLength = int64(length)
	}
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := agentsNoRedirect.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return agentsResponse{resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Location"), string(data)}
}

var (
	agentsTokenRe = regexp.MustCompile(`name=token value='([A-Za-z0-9_-]+)'`)
)

func TestDashboardServesPagesFromSnapshots(t *testing.T) {
	c := NewFixture(t)
	agentsDashboardData(c)
	root := t.TempDir()
	WithProject(t, DefaultConfig(filepath.Join(root, "checkout"), root), "")
	server := agentsStartDashboard(c)
	get := func(path string) agentsResponse {
		r := server.do(t, "GET", path, "", -1)
		return r
	}
	page := get("/")
	if page.status != 200 || page.ctype != "text/html; charset=utf-8" {
		t.Fatalf("%+v", page)
	}
	for _, want := range []string{
		"Updated 2026-01-02 10:00 — Landing &lt;fast&gt;",
		"Waiting for readiness admission (2)", "Waiting for spare readiness capacity",
		"https://github.com/example/gadgets/pull/'+o+'", // __REPO_WEB__ replaced
		"stack #1 (1/2), clean, queue: queued, 2 open threads, 3 Copilot rounds",
		"stack membership unknown, blocked, 1 Copilot rounds",
		"<li><b>agent-b</b>: last consumed t · 1 pending</li><li><b>supervisor</b>: last consumed never · 2 pending</li>",
		"Owner-resume incidents: 1", "p90 4 rounds; 1/3 (33%)",
		"Questions for the coordinator (1)", "Age unknown", "Default if unanswered: hold",
		"<form method=post action=/answer>",
		"conflict: 1 · ready: 1 · review: 1 · todo: 1 · waiting-capacity: 2",
		"<line x1=0 x2=480", "4 runner limit",
	} {
		if !strings.Contains(page.body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page.body, "__REPO_WEB__") {
		t.Error("placeholder left in page")
	}
	snapshot := get("/state.json")
	if snapshot.status != 200 || snapshot.ctype != "application/json" || !strings.HasPrefix(snapshot.body, `{"state":{"updated":`) ||
		!strings.Contains(snapshot.body, `"agent_questions":[`) {
		t.Fatalf("%+v", snapshot)
	}
	for _, path := range []string{"/missing", "/?x=1", "/state.json?"} {
		if r := get(path); r.status != 404 || r.body != "not found" || r.ctype != "text/html; charset=utf-8" {
			t.Fatalf("%s: %+v", path, r)
		}
	}
	for _, path := range []string{"/lifecycle", "/tests", "/efficiency"} {
		if r := get(path); r.status != 200 {
			t.Errorf("%s: %d", path, r.status)
		}
	}
	if r := server.do(t, "PUT", "/", "", -1); r.status != http.StatusMethodNotAllowed {
		t.Fatalf("%+v", r)
	}

	m := agentsTokenRe.FindStringSubmatch(page.body)
	if m == nil {
		t.Fatal("no answer token in the page")
	}
	token := m[1]
	post := func(body string, length int) agentsResponse {
		r := server.do(t, "POST", "/answer", body, length)
		return r
	}
	for _, tc := range []struct {
		body   string
		length int
		status int
		text   string
	}{
		{"id=1&answer=go&token=wrong", -1, 403, "invalid answer token"},
		{"", 0, 400, "invalid answer length"},
		{strings.Repeat("a", 20001), -1, 400, "invalid answer length"},
		{"id=1&answer=+%20+&token=" + token, -1, 400, "answer is required"},
		{"id=1&token=" + token + "&answer=%ff", -1, 303, ""},
	} {
		r := post(tc.body, tc.length)
		if r.status != tc.status || r.body != tc.text {
			t.Fatalf("%q: %+v", tc.body, r)
		}
	}
	if r := server.do(t, "POST", "/other", "x=1", -1); r.status != 404 {
		t.Fatalf("%+v", r)
	}
	r := post("token="+token+"&id=3&answer=Ship+it+%3Cnow%3E;+ok&id=9", -1)
	if r.status != 303 || r.location != "/" {
		t.Fatalf("%+v", r)
	}
	questions := readJSONFile[[]state.Question](t, c.DataPath("questions.json"))
	if got := questions[0].Answer; got != "\ufffd" {
		t.Fatalf("%q", got)
	}
	if got := questions[2].Answer; got != "Ship it <now>; ok" {
		t.Fatalf("%q", got)
	}
	if questions[2].AnsweredAt == "" {
		t.Fatal("no answered_at")
	}
	after := get("/")
	if !strings.Contains(after.body, "&rarr; <i class=qtext>Ship it &lt;now&gt;; ok</i>") {
		t.Fatal("answer not shown")
	}

	readOnly := agentsStartDashboard(c, "--read-only")
	if r := readOnly.do(t, "POST", "/answer", "id=4&answer=x&token="+token, -1); r.status != 404 {
		t.Fatalf("%+v", r)
	}
	if body := readOnly.do(t, "GET", "/", "", -1).body; strings.Contains(body, "<form") || strings.Contains(body, "name=token") {
		t.Fatal("read-only page offers answers")
	}
}

func TestDashboardServesAnEmptyDataDirectory(t *testing.T) {
	c := NewFixture(t)
	root := t.TempDir()
	WithProject(t, DefaultConfig(filepath.Join(root, "checkout"), root), "")
	os.MkdirAll(c.Data, 0o700)
	server := agentsStartDashboard(c)
	page := server.do(t, "GET", "/", "", -1)
	for _, want := range []string{"<p>No graph yet.</p>", "<p>No runner data yet.</p>", "<p>No open questions.</p>",
		"<p>No certification running.</p>", "Last supervisor heartbeat: never · Owner-resume incidents: 0"} {
		if !strings.Contains(page.body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	snapshot := server.do(t, "GET", "/state.json", "", -1)
	if snapshot.body != `{"state":{"prs":[],"machines":[],"log":[]},"questions":[]}` {
		t.Fatal(snapshot.body)
	}
	// Read-only by default: answers are refused.
	if r := server.do(t, "POST", "/answer", "id=1&answer=x&token=y", -1); r.status != 404 {
		t.Fatalf("%+v", r)
	}
}

func TestDashboardStateJSONSkipsUnrelatedFilesAndAcceptsChunkedAnswer(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("\n[dashboard]\nallow_answers = true\n")
	if err := os.MkdirAll(c.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	c.WriteFile(c.DataPath("state.json"), `{"updated":"2026-01-02 10:00","prs":[],"machines":[],"log":[]}`)
	c.WriteFile(c.DataPath("questions.json"), `[{"id":1,"question":"Ship it?"}]`)
	// Corrupt unrelated files that /state.json must not read.
	c.WriteFile(c.DataPath("lifecycle.json"), `{corrupt`)
	c.WriteFile(c.DataPath("train.json"), `{corrupt`)
	c.WriteFile(c.DataPath("events_journal.json"), `{corrupt`)

	server := agentsStartDashboard(c)
	snap := server.do(t, "GET", "/state.json", "", -1)
	if snap.status != 200 || !strings.Contains(snap.body, `"updated":"2026-01-02 10:00"`) {
		t.Fatalf("unexpected /state.json: %+v", snap)
	}

	// Chunked POST (ContentLength = -1) with valid token succeeds.
	chunkedReq, err := http.NewRequest("POST", server.url+"/answer", io.NopCloser(strings.NewReader("id=1&answer=chunked+ok&token="+dashboardAnswerToken)))
	if err != nil {
		t.Fatal(err)
	}
	chunkedReq.ContentLength = -1
	chunkedReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := agentsNoRedirect.Do(chunkedReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("chunked POST status = %d, want 303", resp.StatusCode)
	}
	qs := readJSONFile[[]state.Question](t, c.DataPath("questions.json"))
	if len(qs) != 1 || qs[0].Answer != "chunked ok" {
		t.Fatalf("questions = %+v", qs)
	}

	// Oversized chunked POST is rejected cleanly with 400.
	bigReq, err := http.NewRequest("POST", server.url+"/answer", io.NopCloser(strings.NewReader(strings.Repeat("x", maxDashboardAnswerBytes+5))))
	if err != nil {
		t.Fatal(err)
	}
	bigReq.ContentLength = -1
	resp2, err := agentsNoRedirect.Do(bigReq)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest || string(body2) != "invalid answer length" {
		t.Fatalf("oversized chunked POST: status=%d body=%q", resp2.StatusCode, string(body2))
	}
}
