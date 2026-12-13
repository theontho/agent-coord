package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coordstate "github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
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
	var wantTriage string
	for _, line := range strings.Split(strings.TrimSpace(triage), "\n") {
		wantTriage += JSONCompact(Must(line)) + "\n"
	}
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

	// The migrated journal and retry record load as their types.
	c.Handle("gh", Reply("", 0))
	if out := c.Run(Opts{Check: true, Timeout: 5 * time.Second}, "events", "--wait").Stdout; out != "IDLE: Worker has had no agent, lease or long run for 45 min\n" {
		t.Fatal(out)
	}
	// The Python-era train queue loads as its entries; a row older than
	// tokens and heads is identified by when it was added.
	train, err := coordstate.LoadTrain(c.DataPath("train.json"))
	if err != nil || len(train) != 2 || train[0].PR != 7 || train[0].Stage != "blocked" ||
		train[0].Ticket() != "3f2a9c0d8e7b4a1c9d0e8f7a6b5c4d3e" || train[1].Head != "" || train[1].Ticket() != "2026-11-29 17:42" {
		t.Fatalf("train %+v: %v", train, err)
	}
	retry := &Retry{Command: "cert", Path: c.DataPath("retries", "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0.json")}
	var limit *RetryLimitError
	if err := retry.Check(); !errors.As(err, &limit) || limit.Kind != "configuration-OSError" {
		t.Fatal(err)
	}
}

func TestMigrateDataStopsOnACorruptOwnedFile(t *testing.T) {
	c := pythonEraFixture(t)
	c.WriteFile(c.DataPath("retries", "broken.json"), `{"half": `)
	r := c.Try("migrate-data")
	if r.Code != 1 || !strings.Contains(r.Stderr, filepath.Join("retries", "broken.json")) {
		t.Fatalf("%+v", r)
	}
	if Exists(c.DataPath(formatFile)) {
		t.Fatal("format recorded despite the failure")
	}
	if r := c.Try("status"); r.Code != 1 {
		t.Fatal("old-format data accepted after a failed migration")
	}
	// Fixing the file and running again finishes the migration.
	c.WriteFile(c.DataPath("retries", "broken.json"), `{"half": 1}`)
	c.Command("migrate-data")
	AssertEqualJSON(t, c.ReadJSON(c.DataPath(formatFile)), Must(`{"version": 1}`))
}

func TestMigrateDataTouchesOnlyFilesPrCoordWrites(t *testing.T) {
	c := pythonEraFixture(t)
	foreign := map[string]string{
		// Archived worktrees, tool caches and third-party test data.
		"archive/wt-1877/1877/gitleaks-cache/repo/go/src/testdata/bar.json": ``,
		"archive/wt-1877/1877/package.json":                                 `{"name": "x",  "version": "1.0"}`,
		"archive/old/state.json":                                            `{"broken": `,
		"cert-worktrees/wt-cert7/tsconfig.json":                             `{ // comments }`,
		"cert-plans-stale/1660-a-b.json":                                    `not json`,
		"efficiency/2026-W48.md":                                            "# report\n",
		"tests_inventory_runs/notes.txt":                                    "operator note\n",
		"ready-admission.json.stale-1796":                                   `{"stale": true}`,
		"locks/lane.holders":                                                `{"x": 1}`,
	}
	for rel, text := range foreign {
		c.WriteFile(c.DataPath(filepath.FromSlash(rel)), text)
	}
	owned := map[string]string{
		"cert-plans/1660-a-b.json":           `{"pr": 1660,  "layers": []}`,
		"tests_inventory_runs/44-1.json":     `[{"id": 1.0}]`,
		"draft-prerequisites-1644.json":      `{"pr": 1644}`,
		"bot-admissions/2445.json":           `{"pr": 2445}`,
		"efficiency/2026-W48.json":           `{"week": "2026-W48"}`,
		"tests_inventory_annotations/1.json": `[]`,
	}
	for rel, text := range owned {
		c.WriteFile(c.DataPath(filepath.FromSlash(rel)), text)
	}

	out := c.Command("migrate-data").Stdout
	for rel, text := range foreign {
		if c.ReadFile(c.DataPath(filepath.FromSlash(rel))) != text {
			t.Errorf("%s changed", rel)
		}
	}
	for rel := range owned {
		text := c.ReadFile(c.DataPath(filepath.FromSlash(rel)))
		if text != JSONIndent(Must(text), 1) {
			t.Errorf("%s not rewritten: %q", rel, text)
		}
	}
	for _, want := range []string{"archive/", "cert-worktrees/", "cert-plans-stale/", "efficiency/2026-W48.md",
		"tests_inventory_runs/notes.txt", "ready-admission.json.stale-1796"} {
		if !strings.Contains(out, want) {
			t.Errorf("skipped entry %s not reported:\n%s", want, out)
		}
	}
	if strings.Contains(out, "locks") {
		t.Errorf("locks reported:\n%s", out)
	}
}

func TestMigrateDataResumesAfterAnInterruptedRun(t *testing.T) {
	c := pythonEraFixture(t)
	// A run that rewrote some files and then stopped leaves the format at 0;
	// running again finishes, and a third run changes nothing.
	if _, err := rewriteJSONFile(c.DataPath("state.json")); err != nil {
		t.Fatal(err)
	}
	if r := c.Try("status"); r.Code != 1 {
		t.Fatal("partly migrated data accepted")
	}
	c.Command("migrate-data")
	before := c.ReadFile(c.DataPath("state.json"))
	if out := c.Command("migrate-data").Stdout; strings.Contains(out, "->") {
		t.Fatal(out)
	}
	if c.ReadFile(c.DataPath("state.json")) != before {
		t.Fatal("rewritten twice")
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
