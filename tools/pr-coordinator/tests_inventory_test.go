package main

// Ports of test_tests_inventory.py (InventoryTest) and the evidence CLI
// tests of test_coordinator.py (ProjectCLI).

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestStageDistinguishesBasePushFromFeatureBranch(t *testing.T) {
	evidenceProject(t, "[github]\nbase_branch = \"main\"\n")
	for _, c := range [][4]string{
		{"checks.yml", "push", "main", "main"},
		{"checks.yml", "push", "feature", "other"},
		{"checks.yml", "pull_request", "feature", "ready"},
	} {
		if got := testsPolicyStage(c[0], c[1], c[2]); got != c[3] {
			t.Fatalf("stage%v = %q", c[:3], got)
		}
	}
}

func TestOnlyRealTestcasesEnterPassRate(t *testing.T) {
	evidenceProject(t, "")
	report := []byte(`<testsuites><testsuite>
        <testcase classname="tests.foo.test_native.Example" name="test_a[one]" time="2.5"/>
        <testcase classname="tests.foo.test_native.Example" name="test_a[two]" time="NaN"><skipped/></testcase>
        <testcase classname="tests.test_native" name="test_b" time="1"><error message="No space left on device"/></testcase>
        <testcase classname="" name="tests/test_collection_failure.py"><error message="collection failed"/></testcase>
        </testsuite></testsuites>`)
	parsed := testsReportsCases(report)
	AssertEqualJSON(t, IdxList(parsed, 0)[:5], Must(`["tests/foo/test_native.py", "Example::test_a[one]", "pass", 2.5, false]`))
	AssertEqualJSON(t, IdxList(parsed, 1)[2:5], Must(`["skip", 0, false]`))
	AssertEqualJSON(t, IdxList(parsed, 2)[2:5], Must(`["fail", 1, true]`))
	if len(parsed) != 3 {
		t.Fatal(JSONCompact(parsed))
	}
	if exc := Raises(func() { testsReportsCases([]byte(`<!DOCTYPE docs [<!ENTITY x "bad">]><docs/>`)) }); exc == nil || !exc.IsA("ValueError") {
		t.Fatal(exc)
	}
}

func TestShardsCountOneAttemptAndUnchangedRecovery(t *testing.T) {
	evidenceProject(t, "")
	job := func(ident int, label, state string, minute, end int) *Map {
		runner := "runner"
		if state == "skipped" {
			runner = ""
		}
		return NewMap("id", ident, "name", "windows / test-windows / "+label, "conclusion", state, "runner_name", runner,
			"started_at", fmt.Sprintf("2026-11-24T00:%02d:00Z", minute), "completed_at", fmt.Sprintf("2026-11-24T00:%02d:00Z", end))
	}
	run := NewMap(
		"id", 1, "path", ".github/workflows/pr_ci.yml", "event", "merge_group",
		"head_branch", "gh-readonly-queue/main/pr-1500", "head_sha", "abc", "created_at", "2026-11-24T00:00:00Z",
		"status", "completed", "conclusion", "success",
		"attempts", NewMap(
			"1", []any{job(10, "all", "failure", 1, 5), job(11, "shard-2", "success", 2, 6)},
			"2", []any{job(12, "all", "success", 20, 24), job(13, "shard-2", "skipped", 20, 20)},
		),
	)
	result, stats := testsMetricsJobsSummary(NewMap("runs", []any{run}), false)
	if len(result) != 1 {
		t.Fatal(JSONCompact(result))
	}
	row := evidenceAsMap(result[0])
	if row.Get("name") != testsPolicyFamily("windows / test-windows / all") {
		t.Fatal(row.Get("name"))
	}
	AssertEqualJSON(t, row.Get("outcomes"), Must(`{"failure": 1, "success": 1}`))
	AssertEqualJSON(t, row.Get("signals"), Must(`{"flaky": 1}`))
	AssertEqualJSON(t, []any{row.Get("wall"), row.Get("minutes"), row.Get("hours")}, Must(`[4.5, 6, 0.2]`))
	if stats.Get("records") != 1 {
		t.Fatal(JSONCompact(stats))
	}
}

func TestNightlyMoveRequiresPassHistoryAndOverlap(t *testing.T) {
	evidenceProject(t, "")
	tests := []any{
		NewMap("premerge", 120, "outcomes", NewMap("pass", 50), "name", "measured overlap"),
		NewMap("premerge", 90, "outcomes", NewMap("pass", 20, "fail", 1), "name", "caught something"),
		NewMap("premerge", 0, "outcomes", NewMap("pass", 100), "name", "no nightly overlap"),
	}
	candidates := testsMetricsRecommendations([]any{}, NewMap("tests", tests))
	var names []any
	for _, test := range IdxList(candidates, "move") {
		names = append(names, Idx(test, "name"))
	}
	AssertEqualJSON(t, names, Must(`["measured overlap"]`))
	if candidates.Get("move_hours") != 0.033 {
		t.Fatal(candidates.Get("move_hours"))
	}
}

func TestTestcaseClassificationRequiresCorrectOsShaAndPr(t *testing.T) {
	evidenceProject(t, "")
	file := "tests/test_ci_changes.py"
	report := func(ident int, sha string, tests [][]any, lane string) *Map {
		cases := []any{}
		for _, c := range tests {
			cases = append(cases, append([]any{file}, c...))
		}
		return NewMap("id", fmt.Sprint(ident), "sha", sha, "pr", 1544, "lane", lane,
			"at", fmt.Sprintf("2026-11-24T00:0%d:00Z", ident), "source", "GitHub Actions", "stage", "ready", "tests", cases)
	}
	evidence := testsMetricsEvidenceSummary(NewMap("reports", []any{
		report(1, "before", [][]any{
			{"test_flaky", "fail", 1, false, "message"},
			{"test_fix", "fail", 1, false, "message"},
			{"test_wrong_platform", "fail", 1, false, "message"},
			{"test_environment", "fail", 1, true, "disk"},
		}, "ubuntu"),
		report(2, "before", [][]any{{"test_flaky", "pass", 2, false, ""}}, "ubuntu"),
		report(3, "after", [][]any{{"test_fix", "pass", 2, false, ""}}, "ubuntu"),
		report(4, "before", [][]any{{"test_wrong_platform", "pass", 2, false, ""}}, "macos"),
	}), []any{})
	tests := map[string]*Map{}
	for _, row := range IdxList(evidence, "tests") {
		tests[IdxStr(row, "name")] = row.(*Map)
	}
	AssertEqualJSON(t, tests["test_flaky"].Get("signals"), Must(`{"flaky": 1}`))
	AssertEqualJSON(t, tests["test_fix"].Get("pr_ids"), Must(`[1544]`))
	AssertEqualJSON(t, tests["test_wrong_platform"].Get("signals"), Must(`{"unknown": 1}`))
	AssertEqualJSON(t, tests["test_environment"].Get("signals"), Must(`{"infra": 1}`))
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
	c.Git(c.Root, "init", "-q", worktree)
	c.WriteFile(filepath.Join(worktree, "selector.py"), "import json, sys\n"+
		"if 'broken' in sys.argv[1:]: raise SystemExit(4)\n"+
		"print(json.dumps(sys.argv[1:]))\n")
	c.AppendConfig("\n[tests]\nnearest_command = [\"python3\", \"selector.py\"]\n")
	for _, tc := range []struct {
		paths []string
		code  int
	}{
		{[]string{"src/with spaces.py", "src/gone.py"}, 0},
		{[]string{"broken"}, 4},
	} {
		run := c.Exec(Opts{Cwd: nested, Timeout: 5 * time.Second}, c.Argv(append([]string{"nearest-tests"}, tc.paths...)...)...)
		if run.Code != tc.code {
			t.Fatalf("exit %d, want %d: %s", run.Code, tc.code, run.Stderr)
		}
		if tc.code == 0 {
			AssertEqualJSON(t, Must(run.Stdout), ToAny(tc.paths))
		}
	}
}

func TestCollectsConfiguredLocalJunitWithoutNetworkOrTestExecution(t *testing.T) {
	c := NewFixture(t)
	worktree := filepath.Join(c.Root, "rt-pr-7")
	c.WriteFile(filepath.Join(worktree, "custom-reports", "suite.xml"),
		`<testsuite><testcase classname="tests.test_example" name="test_one" time="1"/></testsuite>`)
	c.AppendConfig(fmt.Sprintf("\n[hosts.local.junit]\nrt_worktrees = [%s]\nrt_xml = \"custom-reports/*.xml\"\n", jsonQuote(worktree)))
	c.Command("reports", "--local-only")
	evidence := c.ReadJSON(c.DataPath("tests_inventory_reports.json"))
	reports := IdxList(evidence, "reports")
	if len(reports) != 1 {
		t.Fatal(JSONCompact(evidence))
	}
	report := reports[0]
	AssertEqualJSON(t, []any{Idx(report, "source"), Idx(report, "lane"), Idx(report, "sha")}, Must(`["local", "remote test", ""]`))
	AssertEqualJSON(t, IdxList(report, "tests", 0)[:4], Must(`["tests/test_example.py", "test_one", "pass", 1.0]`))
}
