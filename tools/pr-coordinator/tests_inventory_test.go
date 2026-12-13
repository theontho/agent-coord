package main

// Ports of test_tests_inventory.py (InventoryTest) and the evidence CLI
// tests of test_coordinator.py (ProjectCLI).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// evidenceProject sets P to a project whose checkout is an empty Git
// repository (the Python tests use the default project in a checkout).
func evidenceProject(t *testing.T, toml string) *Project {
	t.Helper()
	checkout := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", checkout).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return WithProject(t, fmt.Sprintf("[paths]\ncheckout = %s\n", jsonQuote(checkout))+toml, "")
}

// evidencePolicy compiles the test project's [tests] configuration.
func evidencePolicy(t *testing.T, toml string) *testsPolicy {
	t.Helper()
	tp, err := newTestsPolicy(evidenceProject(t, toml))
	if err != nil {
		t.Fatal(err)
	}
	return tp
}

// assertJSON compares v's JSON encoding with a JSON literal.
func assertJSON(t *testing.T, v any, want string) {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestStageDistinguishesBasePushFromFeatureBranch(t *testing.T) {
	tp := evidencePolicy(t, "[github]\nbase_branch = \"main\"\n")
	for _, c := range [][4]string{
		{"checks.yml", "push", "main", "main"},
		{"checks.yml", "push", "feature", "other"},
		{"checks.yml", "pull_request", "feature", "ready"},
	} {
		if got := tp.stage(c[0], c[1], c[2]); got != c[3] {
			t.Fatalf("stage%v = %q", c[:3], got)
		}
	}
}

func TestOnlyRealTestcasesEnterPassRate(t *testing.T) {
	tp := evidencePolicy(t, "")
	parsed, err := tp.parseJUnit([]byte(`<testsuites><testsuite>
        <testcase classname="tests.foo.test_native.Example" name="test_a[one]" time="2.5"/>
        <testcase classname="tests.foo.test_native.Example" name="test_a[two]" time="NaN"><skipped/></testcase>
        <testcase classname="tests.test_native" name="test_b" time="1"><error message="No space left on device"/></testcase>
        <testcase classname="" name="tests/test_collection_failure.py"><error message="collection failed"/></testcase>
        </testsuite></testsuites>`))
	if err != nil {
		t.Fatal(err)
	}
	want := []junitCase{
		{File: "tests/foo/test_native.py", Name: "Example::test_a[one]", Outcome: "pass", Seconds: 2.5},
		{File: "tests/foo/test_native.py", Name: "Example::test_a[two]", Outcome: "skip"},
		{File: "tests/test_native.py", Name: "test_b", Outcome: "fail", Seconds: 1, Infra: true, Fingerprint: "2ec76a181ae02be5"},
	}
	if !reflect.DeepEqual(parsed, want) {
		t.Fatalf("%+v", parsed)
	}
	if _, err := tp.parseJUnit([]byte(`<!DOCTYPE docs [<!ENTITY x "bad">]><docs/>`)); err == nil {
		t.Fatal("accepted a DOCTYPE")
	}
}

func TestShardsCountOneAttemptAndUnchangedRecovery(t *testing.T) {
	tp := evidencePolicy(t, "")
	job := func(ident int64, label, state string, minute, end int) actionsJob {
		runner := "runner"
		if state == "skipped" {
			runner = ""
		}
		return actionsJob{ID: ident, Name: "windows / test-windows / " + label, Conclusion: state, RunnerName: runner,
			StartedAt: fmt.Sprintf("2026-11-24T00:%02d:00Z", minute), CompletedAt: fmt.Sprintf("2026-11-24T00:%02d:00Z", end)}
	}
	run := actionsRun{
		ID: 1, Path: ".github/workflows/pr_ci.yml", Event: "merge_group",
		HeadBranch: "gh-readonly-queue/main/pr-1500", HeadSHA: "abc", CreatedAt: "2026-11-24T00:00:00Z",
		Status: "completed", Conclusion: "success", RunAttempt: 2,
		Attempts: map[int][]actionsJob{
			1: {job(10, "all", "failure", 1, 5), job(11, "shard-2", "success", 2, 6)},
			2: {job(12, "all", "success", 20, 24), job(13, "shard-2", "skipped", 20, 20)},
		},
	}
	rows, stats, err := tp.jobsSummary(context.Background(), activitySnapshot{Runs: []actionsRun{run}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Name != jobFamily("windows / test-windows / all") {
		t.Fatalf("%+v", rows)
	}
	row := rows[0]
	assertJSON(t, row.Outcomes, `{"failure": 1, "success": 1}`)
	assertJSON(t, row.Signals, `{"flaky": 1}`)
	assertJSON(t, []any{row.Wall, row.Minutes, row.Hours}, `[4.5, 6, 0.2]`)
	if stats.Records != 1 {
		t.Fatalf("%+v", stats)
	}
}

func TestNightlyMoveRequiresPassHistoryAndOverlap(t *testing.T) {
	tp := evidencePolicy(t, "")
	tests := []*testRow{
		{Premerge: 120, Outcomes: map[string]int{"pass": 50}, Name: "measured overlap"},
		{Premerge: 90, Outcomes: map[string]int{"pass": 20, "fail": 1}, Name: "caught something"},
		{Premerge: 0, Outcomes: map[string]int{"pass": 100}, Name: "no nightly overlap"},
	}
	s := tp.recommendations(nil, testEvidence{Tests: tests})
	if len(s.Move) != 1 || s.Move[0].Name != "measured overlap" || s.MoveHours != 0.033 {
		t.Fatalf("%+v", s)
	}
}

func TestTestcaseClassificationRequiresCorrectOsShaAndPr(t *testing.T) {
	tp := evidencePolicy(t, "")
	file := "tests/test_ci_changes.py"
	report := func(ident int, sha string, tests []junitCase, lane string) junitReport {
		for i := range tests {
			tests[i].File = file
		}
		return junitReport{ID: fmt.Sprint(ident), SHA: sha, PR: 1544, Lane: lane,
			At: fmt.Sprintf("2026-11-24T00:0%d:00Z", ident), Source: "GitHub Actions", Stage: "ready", Tests: tests}
	}
	fail := func(name, fingerprint string, infra bool) junitCase {
		return junitCase{Name: name, Outcome: "fail", Seconds: 1, Infra: infra, Fingerprint: fingerprint}
	}
	pass := func(name string) junitCase { return junitCase{Name: name, Outcome: "pass", Seconds: 2} }
	evidence, err := tp.evidenceSummary(context.Background(), reportsSnapshot{Reports: []junitReport{
		report(1, "before", []junitCase{fail("test_flaky", "message", false), fail("test_fix", "message", false),
			fail("test_wrong_platform", "message", false), fail("test_environment", "disk", true)}, "ubuntu"),
		report(2, "before", []junitCase{pass("test_flaky")}, "ubuntu"),
		report(3, "after", []junitCase{pass("test_fix")}, "ubuntu"),
		report(4, "before", []junitCase{pass("test_wrong_platform")}, "macos"),
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]*testRow{}
	for _, row := range evidence.Tests {
		tests[row.Name] = row
	}
	assertJSON(t, tests["test_flaky"].Signals, `{"flaky": 1}`)
	assertJSON(t, tests["test_fix"].PRIDs, `[1544]`)
	assertJSON(t, tests["test_wrong_platform"].Signals, `{"unknown": 1}`)
	assertJSON(t, tests["test_environment"].Signals, `{"infra": 1}`)
}

// ---- ProjectCLI ----

func TestNearestTestsUsesTheWorktreeAndRelaysSelectorErrors(t *testing.T) {
	c := NewFixture(t)
	missing := c.Try("nearest-tests", "file.py")
	if missing.Code == 0 || !strings.Contains(missing.Stderr, "tests.nearest_command") {
		t.Fatal(missing)
	}
	worktree := filepath.Join(c.Root, "implementer")
	nested := filepath.Join(worktree, "src")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	c.Handle("git", func(inv *Invocation) int {
		if wd, _ := os.Getwd(); !inv.Prefix("rev-parse", "--show-toplevel") || wd != nested {
			t.Errorf("unexpected git %v in %s", inv.Args, wd)
			return 128
		}
		inv.Printf("%s\n", worktree)
		return 0
	})
	c.Handle("selector", func(inv *Invocation) int {
		if inv.Dir != worktree {
			t.Errorf("selector ran in %q", inv.Dir)
		}
		if inv.Has("broken") {
			return 4
		}
		out, _ := json.Marshal(inv.Args[1:])
		inv.Printf("%s\n", out)
		return 0
	})
	c.AppendConfig("\n[tests]\nnearest_command = [\"selector\"]\n")
	for _, tc := range []struct {
		paths []string
		code  int
	}{
		{[]string{"src/with spaces.py", "src/gone.py"}, 0},
		{[]string{"broken"}, 4},
	} {
		run := c.Run(Opts{Cwd: nested}, append([]string{"nearest-tests"}, tc.paths...)...)
		if run.Code != tc.code {
			t.Fatalf("exit %d, want %d: %s", run.Code, tc.code, run.Stderr)
		}
		if tc.code == 0 {
			AssertEqualJSON(t, Must(run.Stdout), ToAny(tc.paths))
		}
	}
}
