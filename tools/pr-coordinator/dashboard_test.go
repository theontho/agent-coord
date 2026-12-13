package main

// Dashboard tests: the two ProjectCLI dashboard tests of test_coordinator.py,
// and an HTTP test that serves a populated data directory and records every
// response so ./parity.sh compares the pages of both implementations (and,
// when the Python reference is present, compares them directly).

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// agentsPorted reports whether a cross-group dependency is implemented
// (its temporary stub raises RuntimeError("not ported")).
func agentsPorted(probe func()) bool {
	err := Try(probe, "Exception")
	return err == nil || err.Msg != "not ported"
}

// agentsRequireDashboardDeps skips when the main page's dependencies are
// still stubs.
func agentsRequireDashboardDeps(t *testing.T) {
	t.Helper()
	if !agentsPorted(func() { azureBudgetStatus(P, time.Time{}) }) {
		t.Skip("needs azure_budget")
	}
	if !agentsPorted(func() { lifecycleModelStamp("2026-01-01T00:00:00Z") }) {
		t.Skip("needs lifecycle_model")
	}
}

func TestDashboardKeepsQuestionLineBreaks(t *testing.T) {
	root := t.TempDir()
	WithProject(t, DefaultConfig(filepath.Join(root, "checkout"), root), filepath.Join(root, "state"))
	agentsRequireDashboardDeps(t)
	Save(dashboardQuestions(), Must(`[
		{"id": 1, "question": "Intro\n- #1 <go>\n- #2 hold", "default": "hold",
		 "asked": "2026-11-24T10:00:00Z", "blocks": "<release>"},
		{"id": 2, "question": "Done?\nyes", "answer": "ok\nthanks"}]`))
	Patch(t, &dashboardTime, func() float64 { return 1795518000 })
	html := dashboardPage()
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
	if !agentsPorted(func() { lifecycleModelReviewRounds(nil, regexp.MustCompile("x")) }) ||
		!agentsPorted(func() { lifecycleModelWeeklyReviews(nil, 0) }) {
		t.Skip("needs lifecycle_model (review_rounds, weekly_reviews)")
	}
	c := NewFixture(t)
	review := func(head, login, state string) *Map {
		var submitted any = "2026-11-24T10:00:00Z"
		if state == "PENDING" {
			submitted = nil
		}
		return NewMap("__typename", "PullRequestReview", "commit", NewMap("oid", head),
			"author", NewMap("login", login), "state", state, "submittedAt", submitted)
	}
	const bot = "copilot-pull-request-reviewer[bot]"
	timeline := []any{
		review("a", bot, "COMMENTED"),
		review("b", bot, "COMMENTED"),
		review("a", bot, "COMMENTED"),
		review("c", "human-copilot-fan", "COMMENTED"),
		review("c", bot, "PENDING"),
	}
	pattern := regexp.MustCompile(`^(?:copilot-pull-request-reviewer\[bot\])$`)
	os.MkdirAll(c.Data, 0o755)
	c.FakeGh("")
	collect := func(closed bool) []any {
		count := lifecycleModelReviewRounds(timeline, pattern)
		rows := []any{NewMap("pr", 26, "rounds", count, "merged", nil)}
		if closed {
			rows = append(rows, NewMap("pr", 28, "rounds", count, "merged", 1000000))
		}
		c.WriteJSON(c.DataPath("lifecycle.json"), NewMap("review_rounds", rows))
		c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "event-collect", "--once")
		return IdxList(c.ReadJSON(c.DataPath("events_journal.json")), "events")
	}
	if got := collect(false); len(got) != 0 {
		t.Fatal(got)
	}
	timeline = append(timeline, review("c", bot, "COMMENTED"))
	entries := collect(true)
	if len(entries) != 1 || !strings.Contains(IdxStr(entries[0], "message"), "PR #26 has 3 Copilot review rounds") {
		t.Fatal(entries)
	}
	timeline = append(timeline, review("d", bot, "COMMENTED"))
	AssertEqualJSON(t, collect(false), entries)
	weekly := lifecycleModelWeeklyReviews([]any{
		NewMap("merged", 1000000, "rounds", lifecycleModelReviewRounds(timeline, pattern)),
		NewMap("merged", 999999, "rounds", 0),
		NewMap("merged", 100000, "rounds", 9),
		NewMap("merged", nil, "rounds", 9),
	}, 1000000)
	panel := dashboardReviewPanel(NewMap(
		"weekly_reviews", weekly,
		"review_rounds", []any{NewMap("pr", 26, "rounds", 4, "merged", nil)},
	))
	for _, want := range []string{"p90 4 rounds; 1/2 (50%)", "PR #26</a>: 4 Copilot review rounds"} {
		if !strings.Contains(panel, want) {
			t.Errorf("missing %q in %s", want, panel)
		}
	}
}

func TestDashboardReviewPanelFormatsRounds(t *testing.T) {
	WithProject(t, DefaultConfig("/tmp/checkout", "/tmp"), "")
	panel := dashboardReviewPanel(Must(`{"weekly_reviews": {"prs": 3, "p90": 5, "four_or_more": 2},
		"review_rounds": [{"pr": 26, "rounds": 3, "merged": null}, {"pr": 27, "rounds": 2, "merged": null},
		{"pr": 28, "rounds": 9, "merged": 5}]}`))
	want := "<h2>Copilot review rounds</h2><p>Tracked merges, last 7 days: p90 5 rounds; 2/3 (67%) with 4+ rounds.</p>" +
		"<ul><li><a href='https://github.com/example/gadgets/pull/26'>PR #26</a>: 3 Copilot review rounds</li></ul>"
	if panel != want {
		t.Fatalf("%s", panel)
	}
	if got := dashboardReviewPanel(Must(`{"weekly_reviews": {"prs": 0, "p90": null, "four_or_more": 0}}`)); !strings.Contains(got, "No tracked merges") {
		t.Fatal(got)
	}
	if dashboardReviewPanel(NewMap()) != "" {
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
 "runs": [{"host": "h", "label": "l", "cmd": ["go", "test"], "status": "ok", "started": "2026-01-02"}],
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

type agentsServer struct {
	url  string
	cmd  *exec.Cmd
	done chan struct{}
}

// agentsStartDashboard starts `dashboard --port 0` with the given argv
// prefix and returns its base URL from the "Dashboard: URL" line.
func agentsStartDashboard(c *Fixture, prefix []string, extra ...string) *agentsServer {
	t := c.T
	t.Helper()
	argv := append(append([]string{}, prefix...), "--project", c.Project, "--config", c.Config, "--data-dir", c.Data,
		"dashboard", "--port", "0")
	argv = append(argv, extra...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = c.Root, c.Env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &agentsServer{cmd: cmd, done: make(chan struct{})}
	lines := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		lines <- line
		io.Copy(io.Discard, stdout)
	}()
	go func() { cmd.Wait(); close(s.done) }()
	t.Cleanup(func() {
		cmd.Process.Signal(sigTERM)
		select {
		case <-s.done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
		}
	})
	select {
	case line := <-lines:
		url, ok := strings.CutPrefix(strings.TrimSpace(line), "Dashboard: ")
		if !ok {
			t.Fatalf("unexpected first line %q", line)
		}
		s.url = url
	case <-s.done:
		t.Fatal("dashboard exited before serving")
	case <-time.After(120 * time.Second):
		// Python's HTTPServer.server_bind resolves the bind address with
		// socket.getfqdn, which can take tens of seconds on macOS CI.
		t.Fatal("dashboard did not start")
	}
	return s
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
	agentsAgeRe   = regexp.MustCompile(`Open (\d+h )?\d+m`)
)

func agentsNormalizePage(body string) string {
	body = agentsTokenRe.ReplaceAllString(body, "name=token value='<TOKEN>'")
	return agentsAgeRe.ReplaceAllString(body, "Open <AGE>")
}

// record writes the response into the parity transcript.
func (r agentsResponse) record(c *Fixture, method, path string) {
	text := fmt.Sprintf("content-type: %s\nlocation: %s\n%s", r.ctype, r.location, agentsNormalizePage(r.body))
	c.transcript([]string{"HTTP", method, path}, Result{Code: r.status, Stdout: text})
}

func TestDashboardServesPagesFromSnapshots(t *testing.T) {
	c := NewFixture(t)
	agentsDashboardData(c)
	root := t.TempDir()
	WithProject(t, DefaultConfig(filepath.Join(root, "checkout"), root), "")
	agentsRequireDashboardDeps(t)
	server := agentsStartDashboard(c, implArgv(t))
	get := func(path string) agentsResponse {
		r := server.do(t, "GET", path, "", -1)
		r.record(c, "GET", path)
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
	state := get("/state.json")
	if state.status != 200 || state.ctype != "application/json" || !strings.HasPrefix(state.body, `{"state": {"updated": `) ||
		!strings.Contains(state.body, `"agent_questions": [`) {
		t.Fatalf("%+v", state)
	}
	for _, path := range []string{"/missing", "/?x=1", "/state.json?"} {
		if r := get(path); r.status != 404 || r.body != "not found" || r.ctype != "text/html; charset=utf-8" {
			t.Fatalf("%s: %+v", path, r)
		}
	}
	for _, route := range []struct {
		path  string
		probe func()
	}{
		{"/lifecycle", func() { lifecyclePagePage() }},
		{"/tests", func() { testsPagePage() }},
		{"/efficiency", func() { efficiencyReportDashboardPage(P.Data) }},
	} {
		if agentsPorted(route.probe) {
			if r := get(route.path); r.status != 200 {
				t.Errorf("%s: %d", route.path, r.status)
			}
		}
	}
	if r := server.do(t, "PUT", "/", "", -1); r.status != 501 || !strings.Contains(r.body, "Unsupported method ('PUT')") {
		t.Fatalf("%+v", r)
	} else {
		// The error page's markup varies across Python versions (3.12 vs 3.14+);
		// record only the status line and content type.
		r.body = ""
		r.record(c, "PUT", "/")
	}

	// Pages match the Python reference served from the same snapshots.
	if os.Getenv("PR_COORD_IMPL") != "python" {
		if _, err := os.Stat(filepath.Join(toolDir(), "pr-coord")); err == nil {
			if _, err := exec.LookPath("python3"); err == nil {
				reference := agentsStartDashboard(c, []string{"python3", filepath.Join(toolDir(), "pr-coord")})
				for _, path := range []string{"/", "/state.json", "/missing"} {
					got := server.do(t, "GET", path, "", -1)
					want := reference.do(t, "GET", path, "", -1)
					got.body, want.body = agentsNormalizePage(got.body), agentsNormalizePage(want.body)
					if got != want {
						agentsDiff(t, path, want.body, got.body)
					}
				}
			}
		}
	}

	m := agentsTokenRe.FindStringSubmatch(page.body)
	if m == nil {
		t.Fatal("no answer token in the page")
	}
	token := m[1]
	post := func(body string, length int) agentsResponse {
		r := server.do(t, "POST", "/answer", body, length)
		r.record(c, "POST", "/answer")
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
	questions := c.ReadJSON(c.DataPath("questions.json")).([]any)
	if got := IdxStr(questions[0], "answer"); got != "\ufffd" {
		t.Fatalf("%q", got)
	}
	if got := IdxStr(questions[2], "answer"); got != "Ship it <now>; ok" {
		t.Fatalf("%q", got)
	}
	if _, ok := questions[2].(*Map).Lookup("answered_at"); !ok {
		t.Fatal("no answered_at")
	}
	after := get("/")
	if !strings.Contains(after.body, "&rarr; <i class=qtext>Ship it &lt;now&gt;; ok</i>") {
		t.Fatal("answer not shown")
	}

	readOnly := agentsStartDashboard(c, implArgv(t), "--read-only")
	if r := readOnly.do(t, "POST", "/answer", "id=4&answer=x&token="+token, -1); r.status != 404 {
		t.Fatalf("%+v", r)
	}
	if body := readOnly.do(t, "GET", "/", "", -1).body; strings.Contains(body, "<form") || strings.Contains(body, "name=token") {
		t.Fatal("read-only page offers answers")
	}
}

func agentsDiff(t *testing.T, path, want, got string) {
	t.Helper()
	i := 0
	for i < len(want) && i < len(got) && want[i] == got[i] {
		i++
	}
	lo := max(0, i-200)
	t.Errorf("%s differs from Python at byte %d:\npython: %q\ngo:     %q", path, i,
		want[lo:min(len(want), i+200)], got[lo:min(len(got), i+200)])
}

func TestDashboardServesAnEmptyDataDirectory(t *testing.T) {
	c := NewFixture(t)
	root := t.TempDir()
	WithProject(t, DefaultConfig(filepath.Join(root, "checkout"), root), "")
	agentsRequireDashboardDeps(t)
	os.MkdirAll(c.Data, 0o700)
	server := agentsStartDashboard(c, implArgv(t))
	page := server.do(t, "GET", "/", "", -1)
	page.record(c, "GET", "/")
	for _, want := range []string{"<p>No graph yet.</p>", "<p>No runner data yet.</p>", "<p>No open questions.</p>",
		"<p>No certification running.</p>", "Last supervisor heartbeat: never · Owner-resume incidents: 0"} {
		if !strings.Contains(page.body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	state := server.do(t, "GET", "/state.json", "", -1)
	state.record(c, "GET", "/state.json")
	if state.body != `{"state": {}, "questions": []}` {
		t.Fatal(state.body)
	}
	// Read-only by default: answers are refused.
	if r := server.do(t, "POST", "/answer", "id=1&answer=x&token=y", -1); r.status != 404 {
		t.Fatalf("%+v", r)
	}
}
