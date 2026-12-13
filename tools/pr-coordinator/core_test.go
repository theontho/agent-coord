package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONEncodingKeepsKeyOrder(t *testing.T) {
	m := NewMap("b", 1, "a", []any{1.5, nil, true}, "s", "\u00e9\n<x>")
	if got, want := JSONCompact(m), `{"b":1,"a":[1.5,null,true],"s":"é\n<x>"}`; got != want {
		t.Fatalf("compact:\n%s\n%s", got, want)
	}
	if got, want := JSONIndent(NewMap("a", []any{}, "b", NewMap(), "c", []any{1}), 1), "{\n \"a\": [],\n \"b\": {},\n \"c\": [\n  1\n ]\n}"; got != want {
		t.Fatalf("indent:\n%s\n%s", got, want)
	}
	v, err := JSONLoadsString(`{"z": 1, "a": 1.5, "n": null}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := JSONCompact(v); got != `{"z":1,"a":1.5,"n":null}` {
		t.Fatal(got)
	}
	if got := Repr(NewMap("a", []any{"x'y", nil})); got != `{"a":["x'y",null]}` {
		t.Fatal(got)
	}
}

func TestRetryFingerprintIsStable(t *testing.T) {
	a := NewRetry(t.TempDir(), "cert", map[string]any{"pr": 7, "head": "a", "target": "generic"})
	// sha256 of ["cert",{"head":"a","pr":7,"target":"generic"}]: existing
	// retry records keep matching.
	if a.Key != "18374c9333684f5997330966ed18fe4f6ad45f9cef0096f431dacfe19548d5c6" {
		t.Fatal(a.Key)
	}
	b := NewRetry(t.TempDir(), "cert", map[string]any{"target": "generic", "head": "a", "pr": 7, "nested": NewMap("z", 1, "a", 2)})
	c := NewRetry(t.TempDir(), "cert", map[string]any{"target": "generic", "head": "a", "pr": 7, "nested": NewMap("a", 2, "z", 1)})
	if b.Key != c.Key || b.Key == a.Key {
		t.Fatal(b.Key, c.Key)
	}
	if d := NewRetry(t.TempDir(), "cert", map[string]any{"pr": 8, "head": "a", "target": "generic"}); d.Key == a.Key {
		t.Fatal("different inputs share a key")
	}
}

func TestRetryRefusesTheThirdIdenticalAttempt(t *testing.T) {
	data := t.TempDir()
	if err := os.Mkdir(filepath.Join(data, "locks"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := NewRetry(data, "cert", map[string]any{"pr": 7, "head": "a", "worktree": "/w"})
	for i := range 2 {
		if err := r.Check(); err != nil {
			t.Fatal(err)
		}
		log, err := r.Record("exit-1", "failed")
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(log)
		if text := string(raw); !strings.Contains(text, `cert {"head":"a","pr":7}`) || !strings.Contains(text, "exit-1: failed") {
			t.Fatalf("attempt %d: %s", i, text)
		}
	}
	err := r.Check()
	var limit *RetryLimitError
	if !errors.As(err, &limit) || limit.Kind != "exit-1" || len(limit.Logs) != 2 ||
		!strings.Contains(err.Error(), "cert: third identical attempt refused (exit-1)") {
		t.Fatal(err)
	}
	if logs, err := r.Previous("exit-1"); err != nil || len(logs) != 2 {
		t.Fatal(logs, err)
	}
	if third, _ := r.Record("exit-1", "again"); third != limit.Logs[1] {
		t.Fatal("a third log was kept", third)
	}
	if e := Try(r.MustCheck, "RetryLimit"); e == nil {
		t.Fatal("MustCheck did not raise RetryLimit")
	}
	var record RetryRecord
	if err := readJSON(r.Path, &record); err != nil || len(record["exit-1"]) != 2 {
		t.Fatal(record, err)
	}
}

func TestConfigSelectionAndDataOverride(t *testing.T) {
	c := NewFixture(t)
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, Required: true, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.BaseRef() != "origin/trunk" {
		t.Fatal(p.BaseRef())
	}
	if len(p.Authors) != 2 || !p.Authors["owner"] || !p.Authors["example-bot"] {
		t.Fatal(p.Authors)
	}
	if !p.GeneratedFull("generated.txt") || p.GeneratedFull("other/generated.txt") {
		t.Fatal("generated pattern")
	}
	if filepath.Dir(p.Worktree(3, "train")) != c.Root {
		t.Fatal(p.Worktree(3, "train"))
	}
	status := c.Command("status")
	if got := Idx(Must(status.Stdout), "data"); got != c.Data {
		t.Fatal(got)
	}
	if _, err := NewProject("../gadgets", ProjectOpts{}); err == nil || !strings.Contains(err.Error(), "invalid project name") {
		t.Fatal(err)
	}
}

func TestInvalidConfigurationStopsEveryCommandNamingTheKey(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("\n[hosts.worker]\nshh = \"worker-alias\"\n")
	r := c.Try("status")
	if r.Code != 1 || !strings.Contains(r.Stderr, "pr-coord: ") || !strings.Contains(r.Stderr, "unknown configuration keys: hosts.worker.shh") {
		t.Fatalf("%d %q", r.Code, r.Stderr)
	}
	c.WriteConfig(strings.Replace(c.ReadFile(c.Config), "shh = ", "ssh = ", 1))
	c.AppendConfig("\n[certification]\nlocal_command = \"just certify\"\n")
	if r := c.Try("status"); r.Code != 1 || !strings.Contains(r.Stderr, "certification.local_command") {
		t.Fatalf("%d %q", r.Code, r.Stderr)
	}
}

func TestMigrationPreservesExistingStateAndDoesNotImportScriptsOrLocks(t *testing.T) {
	c := NewFixture(t)
	old := filepath.Join(c.Root, "old")
	for path, contents := range map[string]string{
		"state.json":                     `{"old": true}`,
		"questions.json":                 "[]",
		"dashboard.py":                   "not data",
		"events_known.txt":               "assigned check\n",
		"tests_inventory_runs/42-1.json": "[]",
		"locks/lane.lock":                "",
		"locks/hold":                     "",
	} {
		c.WriteFile(filepath.Join(old, path), contents)
	}
	if err := os.Symlink(c.Config, filepath.Join(old, "train.json")); err != nil {
		t.Fatal(err)
	}
	c.WriteFile(c.DataPath("state.json"), `{"keep": true}`)
	c.Command("migrate", "--from", old)
	c.Command("migrate", "--from", old)
	AssertEqualJSON(t, c.ReadJSON(c.DataPath("state.json")), Must(`{"keep": true}`))
	for _, p := range []string{"locks/hold", "tests_inventory_runs/42-1.json"} {
		if !Exists(c.DataPath(p)) {
			t.Fatal(p)
		}
	}
	AssertEqualJSON(t, c.ReadJSON(c.DataPath("events_known.json")), Must(`["assigned check"]`))
	for _, p := range []string{"train.json", "dashboard.py", "locks/lane.lock"} {
		if Exists(c.DataPath(p)) {
			t.Fatal(p)
		}
	}
}

func TestAgentAndOwnerQuestionsAreIndependent(t *testing.T) {
	c := NewFixture(t)
	c.Command("ask", "--pr", "#5", "--machine", "worker", "--default", "continue elsewhere", "--blocks", "publishing the release", "agent question")
	question := IdxMap(Must(c.Command("agent-questions").Stdout), 0)
	if question.Get("default") != "continue elsewhere" || question.Get("blocks") != "publishing the release" ||
		Truthy(question.Get("answer")) || !Truthy(question.Get("asked")) {
		t.Fatal(JSONCompact(question))
	}
	id := question.Str("id")
	c.Command("answer", id, "resolved")
	c.Command("ask", "--owner", "owner question")
	c.Command("answer", "1", "yes")
	if IdxStr(c.ReadJSON(c.DataPath("questions.json")), 0, "answer") != "yes" {
		t.Fatal("owner answer")
	}
	if IdxStr(c.ReadJSON(c.DataPath("agent_questions.json")), 0, "answer") != "resolved" {
		t.Fatal("agent answer")
	}
	c.Command("agent-questions", id, "updated")
	if IdxStr(Must(c.Command("agent-questions").Stdout), 0, "answer") != "updated" {
		t.Fatal("updated")
	}
	unknown := c.Try("answer", "missing", "no")
	if unknown.Code == 0 || !strings.Contains(unknown.Stderr, "unknown question missing") {
		t.Fatal(unknown)
	}
}

func TestStateCommandsAndUsageErrors(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("[hosts.b]\ndisplay = \"B\"\n[hosts.a]\nssh = \"a-host\"\n")
	c.Command("pr", "--machine", "B", "5", "review")
	c.Command("log", "hello", "world")
	c.Command("headline", "landing")
	c.Command("agent", "--pr", "#5", "--machine", "a-host", "impl-1", "working")
	state := c.ReadJSON(c.DataPath("state.json")).(*Map)
	if Idx(state, "headline") != "landing" || IdxInt(state, "prs", 0, "number") != 5 {
		t.Fatal(JSONCompact(state))
	}
	machines := IdxList(state, "machines")
	if IdxStr(machines, 0, "name") != "B" || IdxStr(machines, 1, "name") != "a" || IdxStr(machines, 1, "status") != "busy" {
		t.Fatal(JSONCompact(machines))
	}
	bad := c.Try("bogus")
	if bad.Code != 2 || !strings.Contains(bad.Stderr, `pr-coord: unknown command "bogus"`) {
		t.Fatal(bad)
	}
	missing := c.Try("answer")
	if missing.Code != 2 || !strings.HasPrefix(missing.Stderr, "pr-coord answer: missing question ID\nusage: pr-coord answer ID ANSWER...\n") {
		t.Fatalf("%q", missing.Stderr)
	}
	resume := c.Try("agent", "--owner-resume", "x", "working")
	if resume.Code != 2 || !strings.Contains(resume.Stderr, "--owner-resume requires agent supervisor heartbeat") {
		t.Fatal(resume)
	}
}

func TestFormattingHelpers(t *testing.T) {
	if queryString([2]any{"q", "a b/c"}, [2]any{"n", 2}) != "q=a+b%2Fc&n=2" {
		t.Fatal(queryString([2]any{"q", "a b/c"}, [2]any{"n", 2}))
	}
	if ShlexJoin([]string{"a", "b c", "it's", ""}) != `a 'b c' 'it'"'"'s' ''` {
		t.Fatal(ShlexJoin([]string{"a", "b c", "it's", ""}))
	}
	if roundTo(0.125, 2) != 0.12 || roundTo(2.675, 2) != 2.67 || roundInt(2.5) != 2 {
		t.Fatal("round")
	}
	if got := Quantiles([]float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 10); Repr(ToAny(got)) != "[1.1,2.2,3.3,4.4,5.5,6.6,7.7,8.8,9.9]" {
		t.Fatal(got)
	}
	if Thousands(1234567) != "1,234,567" {
		t.Fatal(Thousands(1234567))
	}
}
