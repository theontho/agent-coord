package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// copyFixture copies fixtures/NAME into dir.
func copyFixture(t *testing.T, name, dir string) {
	t.Helper()
	src := filepath.Join(toolDir(), "fixtures", name)
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		dest := filepath.Join(dir, rel)
		if d.IsDir() {
			return os.MkdirAll(dest, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// pythonEraFixture is a fixture whose data directory holds files written by
// the Python implementation (format 0, no format.json).
func pythonEraFixture(t *testing.T) *Fixture {
	c := NewFixture(t)
	if err := os.Remove(c.DataPath(formatFile)); err != nil {
		t.Fatal(err)
	}
	copyFixture(t, "python-era", c.Data)
	return c
}

func TestPythonEraDataIsRefusedUntilMigrated(t *testing.T) {
	c := pythonEraFixture(t)
	before := c.ReadFile(c.DataPath("state.json"))
	r := c.Try("status")
	if r.Code != 1 || !strings.Contains(r.Stderr, "holds data in format 0; run `pr-coord --project gadgets migrate-data` once") {
		t.Fatalf("%+v", r)
	}
	if c.ReadFile(c.DataPath("state.json")) != before || Exists(c.DataPath(formatFile)) {
		t.Fatal("a refused command changed the data")
	}
}

func TestMigrateDataRewritesPythonEraFilesOnce(t *testing.T) {
	c := pythonEraFixture(t)
	original := map[string]any{}
	jsonFiles := []string{"state.json", "questions.json", "agent_questions.json", "events_journal.json",
		"events_seen.json", "train.json", "retries/0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0.json"}
	for _, name := range jsonFiles {
		original[name] = c.ReadJSON(c.DataPath(name))
	}
	triage := c.ReadFile(c.DataPath("triage.jsonl"))

	out := c.Command("migrate-data").Stdout
	if !strings.Contains(out, "format 0 -> 1: rewrite Python-era JSON files with encoding/json\n") ||
		!strings.HasSuffix(out, "is at data format 1\n") {
		t.Fatal(out)
	}
	AssertEqualJSON(t, c.ReadJSON(c.DataPath(formatFile)), Must(`{"version": 1}`))
	for _, name := range jsonFiles {
		text := c.ReadFile(c.DataPath(name))
		v := Must(text)
		AssertEqualJSON(t, v, original[name])
		if text != JSONIndent(v, 1) {
			t.Errorf("%s is not in the Go layout:\n%s", name, text)
		}
	}
	// Python escaped non-ASCII text and wrote 1.0 for floats; Go writes UTF-8 and 1.
	state := c.ReadFile(c.DataPath("state.json"))
	if !strings.Contains(state, `"Fix <parser> édge case"`) || !strings.Contains(state, `"load": [`) ||
		strings.Contains(state, `\u00e9`) {
		t.Fatal(state)
	}
	wantTriage := "{\"pr\":7,\"state\":\"ready\",\"blockers\":[],\"score\":1}\n" +
		"{\"pr\":9,\"state\":\"review\",\"blockers\":[\"changes requested\"],\"score\":0.5}\n"
	if got := c.ReadFile(c.DataPath("triage.jsonl")); got != wantTriage {
		t.Fatalf("triage.jsonl was %q, now %q", triage, got)
	}
	if c.ReadFile(c.DataPath("notes.txt")) != "not JSON; left alone\n" {
		t.Fatal("a non-JSON file changed")
	}

	// A second run applies nothing and leaves the files as they are.
	again := c.Command("migrate-data").Stdout
	if strings.Contains(again, "->") || c.ReadFile(c.DataPath("state.json")) != state {
		t.Fatal(again)
	}

	// The migrated Python-era state loads: status and the dashboard read it.
	c.Command("status")
	c.Command("pr", "--note", "train", "7", "landing")
	migrated := c.ReadJSON(c.DataPath("state.json")).(*Map)
	if IdxStr(migrated, "prs", 0, "stage") != "landing" || IdxStr(migrated, "prs", 0, "title") != "Fix <parser> édge case" ||
		IdxStr(migrated, "agents", 0, "name") != "impl-1" {
		t.Fatal(JSONCompact(migrated))
	}
}

func TestMigrateDataStopsOnACorruptFile(t *testing.T) {
	c := pythonEraFixture(t)
	c.WriteFile(c.DataPath("broken.json"), `{"half": `)
	r := c.Try("migrate-data")
	if r.Code != 1 || !strings.Contains(r.Stderr, "broken.json") {
		t.Fatalf("%+v", r)
	}
	if Exists(c.DataPath(formatFile)) {
		t.Fatal("format recorded despite the failure")
	}
}

func TestNewDataDirectoryStartsAtTheCurrentFormat(t *testing.T) {
	c := NewFixture(t)
	if err := os.RemoveAll(c.Data); err != nil {
		t.Fatal(err)
	}
	c.Command("status")
	AssertEqualJSON(t, c.ReadJSON(c.DataPath(formatFile)), Must(`{"version": 1}`))
	c.WriteFile(c.DataPath(formatFile), `{"version": 99}`)
	if r := c.Try("status"); r.Code != 1 || !strings.Contains(r.Stderr, "newer than this pr-coord") {
		t.Fatalf("%+v", r)
	}
}
