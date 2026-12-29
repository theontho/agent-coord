package prcoord

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestDataFilesKeepFieldOrderAndPlainText(t *testing.T) {
	t.Parallel()
	type record struct {
		B int    `json:"b"`
		A []any  `json:"a"`
		S string `json:"s"`
	}
	raw, err := state.Marshal(record{B: 1, A: []any{1.5, nil, true}, S: "\u00e9\n<x>"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"b":1,"a":[1.5,null,true],"s":"é\n<x>"}`; got != want {
		t.Fatalf("compact:\n%s\n%s", got, want)
	}
	path := filepath.Join(t.TempDir(), "layout.json")
	layout := struct {
		A []int    `json:"a"`
		B struct{} `json:"b"`
		C []int    `json:"c"`
	}{A: []int{}, C: []int{1}}
	if err := state.WriteJSON(path, layout); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(text), "{\n \"a\": [],\n \"b\": {},\n \"c\": [\n  1\n ]\n}"; got != want {
		t.Fatalf("indent:\n%s\n%s", got, want)
	}
	type numbers struct {
		Z int      `json:"z"`
		A float64  `json:"a"`
		N *float64 `json:"n"`
	}
	back, err := state.Marshal(decodeJSON[numbers](t, `{"z": 1, "a": 1.5, "n": null}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(back) != `{"z":1,"a":1.5,"n":null}` {
		t.Fatal(string(back))
	}
}

func TestRetryFingerprintIsStable(t *testing.T) {
	t.Parallel()
	a := NewRetry(t.TempDir(), "cert", map[string]any{"pr": 7, "head": "a", "target": "generic"})
	// sha256 of ["cert",{"head":"a","pr":7,"target":"generic"}]: existing
	// retry records keep matching.
	if a.Key != "18374c9333684f5997330966ed18fe4f6ad45f9cef0096f431dacfe19548d5c6" {
		t.Fatal(a.Key)
	}
	b := NewRetry(t.TempDir(), "cert", map[string]any{"target": "generic", "head": "a", "pr": 7, "nested": map[string]int{"z": 1, "a": 2}})
	c := NewRetry(t.TempDir(), "cert", map[string]any{"target": "generic", "head": "a", "pr": 7, "nested": map[string]int{"a": 2, "z": 1}})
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
	var record RetryRecord
	if err := state.ReadJSON(r.Path, &record); err != nil || len(record["exit-1"]) != 2 {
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
	status := decodeJSON[struct {
		Data string `json:"data"`
	}](t, c.Command("status").Stdout)
	if status.Data != c.Data {
		t.Fatal(status.Data)
	}
	if _, err := NewProject("../gadgets", ProjectOpts{}); err == nil || !strings.Contains(err.Error(), "invalid project name") {
		t.Fatal(err)
	}
}

func TestInvalidConfigurationStopsEveryCommandNamingTheKey(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("\n[hosts.worker]\nshh = \"worker-alias\"\n")
	r := c.Invoke("status")
	if r.Code != 1 || !strings.Contains(r.Stderr, "pr-coord: ") || !strings.Contains(r.Stderr, "unknown configuration keys: hosts.worker.shh") {
		t.Fatalf("%d %q", r.Code, r.Stderr)
	}
	c.WriteConfig(strings.Replace(c.ReadFile(c.Config), "shh = ", "ssh = ", 1))
	c.AppendConfig("\n[certification]\nlocal_command = \"just certify\"\n")
	if r := c.Invoke("status"); r.Code != 1 || !strings.Contains(r.Stderr, "certification.local_command") {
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
	assertJSONEqual(t, readJSONFile[any](t, c.DataPath("state.json")), `{"keep": true}`)
	for _, p := range []string{"locks/hold", "tests_inventory_runs/42-1.json"} {
		if !Exists(c.DataPath(p)) {
			t.Fatal(p)
		}
	}
	if known := readJSONFile[[]string](t, c.DataPath("events_known.json")); !slices.Equal(known, []string{"assigned check"}) {
		t.Fatal(known)
	}
	for _, p := range []string{"train.json", "dashboard.py", "locks/lane.lock"} {
		if Exists(c.DataPath(p)) {
			t.Fatal(p)
		}
	}
}

func TestAgentAndOwnerQuestionsAreIndependent(t *testing.T) {
	c := NewFixture(t)
	c.Command("ask", "--pr", "#5", "--machine", "worker", "--default", "continue elsewhere", "--blocks", "publishing the release", "agent question")
	questions := decodeJSON[[]state.Question](t, c.Command("agent-questions").Stdout)
	if len(questions) != 1 {
		t.Fatalf("%+v", questions)
	}
	question := questions[0]
	if question.Default != "continue elsewhere" || question.Blocks != "publishing the release" ||
		question.Answer != "" || question.Asked == "" {
		t.Fatalf("%+v", question)
	}
	id := question.ID.String()
	c.Command("answer", id, "resolved")
	c.Command("ask", "--owner", "owner question")
	c.Command("answer", "1", "yes")
	firstAnswer := func(path string) string {
		t.Helper()
		rows := readJSONFile[[]state.Question](t, path)
		if len(rows) == 0 {
			t.Fatalf("%s is empty", path)
		}
		return rows[0].Answer
	}
	if firstAnswer(c.DataPath("questions.json")) != "yes" {
		t.Fatal("owner answer")
	}
	if firstAnswer(c.DataPath("agent_questions.json")) != "resolved" {
		t.Fatal("agent answer")
	}
	c.Command("agent-questions", id, "updated")
	if listed := decodeJSON[[]state.Question](t, c.Command("agent-questions").Stdout); len(listed) == 0 || listed[0].Answer != "updated" {
		t.Fatal("updated")
	}
	unknown := c.Invoke("answer", "missing", "no")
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
	saved := readJSONFile[state.State](t, c.DataPath("state.json"))
	if saved.Headline != "landing" || len(saved.PRs) == 0 || saved.PRs[0].Number != 5 {
		t.Fatalf("%+v", saved)
	}
	machines := saved.Machines
	if len(machines) < 2 || machines[0].Name != "B" || machines[1].Name != "a" || machines[1].Status != "busy" {
		t.Fatalf("%+v", machines)
	}
	bad := c.Invoke("bogus")
	if bad.Code != 2 || !strings.Contains(bad.Stderr, `pr-coord: unknown command "bogus"`) {
		t.Fatal(bad)
	}
	missing := c.Invoke("answer")
	if missing.Code != 2 || !strings.HasPrefix(missing.Stderr, "pr-coord answer: missing question ID\nusage: pr-coord answer ID ANSWER...\n") {
		t.Fatalf("%q", missing.Stderr)
	}
	resume := c.Invoke("agent", "--owner-resume", "x", "working")
	if resume.Code != 2 || !strings.Contains(resume.Stderr, "--owner-resume requires agent supervisor heartbeat") {
		t.Fatal(resume)
	}
}

func TestMachineCommandPersistsAcrossRefresh(t *testing.T) {
	c := NewFixture(t)
	c.Command("machine", "--os", "linux", "--task", "testing #9", "box1", "busy")
	c.Command("log", "after machine update")
	saved := readJSONFile[state.State](t, c.DataPath("state.json"))
	if len(saved.Machines) != 1 || saved.Machines[0].Name != "box1" ||
		saved.Machines[0].Status != "busy" || saved.Machines[0].OS != "linux" ||
		saved.Machines[0].Task != "testing #9" {
		t.Fatalf("machines = %+v", saved.Machines)
	}
}

func TestFormattingHelpers(t *testing.T) {
	t.Parallel()
	if got := queryString([2]string{"q", "a b/c"}, [2]string{"n", "2"}); got != "q=a+b%2Fc&n=2" {
		t.Fatal(got)
	}
	if ShlexJoin([]string{"a", "b c", "it's", ""}) != `a 'b c' 'it'"'"'s' ''` {
		t.Fatal(ShlexJoin([]string{"a", "b c", "it's", ""}))
	}
	if roundTo(0.125, 2) != 0.12 || roundTo(2.675, 2) != 2.67 || roundInt(2.5) != 2 {
		t.Fatal("round")
	}
	if Thousands(1234567) != "1,234,567" {
		t.Fatal(Thousands(1234567))
	}
}

func TestStatusHandlesMissingExistingAndCorruptState(t *testing.T) {
	c := NewFixture(t)
	out := decodeJSON[struct {
		State map[string]any `json:"state"`
		Train []any          `json:"train"`
	}](t, c.Command("status").Stdout)
	if len(out.Train) != 0 || out.State["prs"] == nil {
		t.Fatalf("%+v", out)
	}
	c.WriteFile(c.DataPath("state.json"), `{"prs":[{"number":7}],"custom":"keep"}`)
	c.WriteFile(c.DataPath("train.json"), `[{"pr":7,"worktree":"/tmp/wt"}]`)
	out = decodeJSON[struct {
		State map[string]any `json:"state"`
		Train []any          `json:"train"`
	}](t, c.Command("status").Stdout)
	if out.State["custom"] != "keep" || len(out.Train) != 1 {
		t.Fatalf("%+v", out)
	}
	c.WriteFile(c.DataPath("state.json"), `{"prs": [`)
	if r := c.Invoke("status"); r.Code != 1 || !strings.Contains(r.Stderr, "state.json") {
		t.Fatalf("%d %q", r.Code, r.Stderr)
	}
}
