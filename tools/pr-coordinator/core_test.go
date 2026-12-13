package main

import (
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
	if got := JSONSorted(NewMap("z", 1, "a", NewMap("y", 2, "b", 3))); got != `{"a":{"b":3,"y":2},"z":1}` {
		t.Fatal(got)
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
	a := NewRetry(t.TempDir(), "cert", NewMap("pr", 7, "head", "a", "target", "generic"))
	b := NewRetry(t.TempDir(), "cert", NewMap("target", "generic", "head", "a", "pr", 7))
	if a.Key != b.Key || len(a.Key) != 64 {
		t.Fatal(a.Key, b.Key)
	}
	if c := NewRetry(t.TempDir(), "cert", NewMap("pr", 8, "head", "a", "target", "generic")); c.Key == a.Key {
		t.Fatal("different inputs share a key")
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
