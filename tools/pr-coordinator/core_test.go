package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPythonJSONEncoding(t *testing.T) {
	m := NewMap("b", 1, "a", []any{1.0, 0.1, 1e16, 1e-5, 123456789.125, nil, true}, "s", "é\n\"x\"\U0001F600")
	if got, want := JSONCompact(m), `{"b": 1, "a": [1.0, 0.1, 1e+16, 1e-05, 123456789.125, null, true], "s": "`+"\\u00e9\\n\\\"x\\\"\\ud83d\\ude00\"}"; got != want {
		t.Fatalf("compact:\n%s\n%s", got, want)
	}
	if got, want := JSONIndent(NewMap("a", []any{}, "b", NewMap(), "c", []any{1}), 1), "{\n \"a\": [],\n \"b\": {},\n \"c\": [\n  1\n ]\n}"; got != want {
		t.Fatalf("indent:\n%s\n%s", got, want)
	}
	if got := JSONDumps(NewMap("z", 1, "a", 2), DumpOpts{Indent: -1, SortKeys: true}); got != `{"a": 2, "z": 1}` {
		t.Fatal(got)
	}
	if got := JSONDumps([]any{1, NewMap("k", "v")}, DumpOpts{Indent: -1, Separators: [2]string{",", ":"}}); got != `[1,{"k":"v"}]` {
		t.Fatal(got)
	}
	for f, want := range map[float64]string{1: "1.0", 1e15: "1000000000000000.0", 1.5e-4: "0.00015", 2.5e300: "2.5e+300", -0.5: "-0.5", math.Inf(1): "inf"} {
		if got := PyFloatRepr(f); got != want {
			t.Errorf("repr(%v) = %s, want %s", f, got, want)
		}
	}
	v, err := JSONLoadsString(`{"z": 1, "a": 1.0, "n": null}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := JSONCompact(v); got != `{"z": 1, "a": 1.0, "n": null}` {
		t.Fatal(got)
	}
	if PyRepr(NewMap("a", []any{"x'y", nil})) != `{'a': ["x'y", None]}` {
		t.Fatal(PyRepr(NewMap("a", []any{"x'y", nil})))
	}
}

func TestRetryFingerprintMatchesPython(t *testing.T) {
	// json.dumps(["cert", {"pr": 7, "head": "a", "target": "generic"}], sort_keys=True, default=str)
	r := NewRetry(t.TempDir(), "cert", NewMap("pr", 7, "head", "a", "target", "generic", "wt", "/x/\u00e9"))
	if r.Key != "bfd3e737ca0ac0627acfed700d22966d994f3dc90bb4b0415a2a9e58fcae4caa" {
		t.Fatal(r.Key)
	}
	got := JSONDumps([]any{"cert", NewMap("pr", 7, "head", "a", "target", "generic")}, DumpOpts{Indent: -1, SortKeys: true, DefaultStr: true})
	if got != `["cert", {"head": "a", "pr": 7, "target": "generic"}]` {
		t.Fatal(got)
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
	if _, err := NewProject("../gadgets", ProjectOpts{}); err == nil || !strings.Contains(err.Msg, "invalid project name") {
		t.Fatal(err)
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
	c.Command("ask", "agent question", "--pr", "#5", "--machine", "worker", "--default", "continue elsewhere",
		"--blocks", "publishing the release")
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
	c.Command("pr", "5", "review", "--machine", "B")
	c.Command("log", "hello", "world")
	c.Command("headline", "landing")
	c.Command("agent", "impl-1", "working", "--pr", "#5", "--machine", "a-host")
	state := c.ReadJSON(c.DataPath("state.json")).(*Map)
	if Idx(state, "headline") != "landing" || IdxInt(state, "prs", 0, "number") != 5 {
		t.Fatal(JSONCompact(state))
	}
	machines := IdxList(state, "machines")
	if IdxStr(machines, 0, "name") != "B" || IdxStr(machines, 1, "name") != "a" || IdxStr(machines, 1, "status") != "busy" {
		t.Fatal(JSONCompact(machines))
	}
	bad := c.Try("bogus")
	if bad.Code != 2 || !strings.Contains(bad.Stderr, "pr-coord: error: argument command: invalid choice: 'bogus'") {
		t.Fatal(bad)
	}
	missing := c.Try("answer")
	if missing.Code != 2 || missing.Stderr != "usage: pr-coord answer [-h] id [answer ...]\npr-coord answer: error: the following arguments are required: id\n" {
		t.Fatalf("%q", missing.Stderr)
	}
	resume := c.Try("agent", "x", "working", "--owner-resume")
	if resume.Code != 2 || !strings.Contains(resume.Stderr, "--owner-resume requires agent supervisor heartbeat") {
		t.Fatal(resume)
	}
}

func TestPythonStdlibHelpers(t *testing.T) {
	if HTMLEscape(`<a href="x">'&'</a>`) != "&lt;a href=&quot;x&quot;&gt;&#x27;&amp;&#x27;&lt;/a&gt;" {
		t.Fatal(HTMLEscape(`<a href="x">'&'</a>`))
	}
	if URLEncode([2]any{"q", "a b/c"}, [2]any{"n", 2}) != "q=a+b%2Fc&n=2" {
		t.Fatal(URLEncode([2]any{"q", "a b/c"}, [2]any{"n", 2}))
	}
	if ShlexJoin([]string{"a", "b c", "it's", ""}) != `a 'b c' 'it'"'"'s' ''` {
		t.Fatal(ShlexJoin([]string{"a", "b c", "it's", ""}))
	}
	if PyRound(0.125, 2) != 0.12 || PyRound(2.675, 2) != 2.67 || PyRoundInt(2.5) != 2 {
		t.Fatal("round")
	}
	if got := Quantiles([]float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 10); PyRepr(ToAny(got)) != "[1.1, 2.2, 3.3, 4.4, 5.5, 6.6, 7.7, 8.8, 9.9]" {
		t.Fatal(got)
	}
	if Thousands(1234567) != "1,234,567" {
		t.Fatal(Thousands(1234567))
	}
}
