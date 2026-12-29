package prcoord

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
	"slices"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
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
	assertJSONEqual(t, row.Outcomes, `{"failure": 1, "success": 1}`)
	assertJSONEqual(t, row.Signals, `{"flaky": 1}`)
	assertJSONEqual(t, []any{row.Wall, row.Minutes, row.Hours}, `[4.5, 6, 0.2]`)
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
	assertJSONEqual(t, tests["test_flaky"].Signals, `{"flaky": 1}`)
	assertJSONEqual(t, tests["test_fix"].PRIDs, `[1544]`)
	assertJSONEqual(t, tests["test_wrong_platform"].Signals, `{"unknown": 1}`)
	assertJSONEqual(t, tests["test_environment"].Signals, `{"infra": 1}`)
}

// ---- ProjectCLI ----

func TestNearestTestsUsesTheWorktreeAndRelaysSelectorErrors(t *testing.T) {
	c := NewFixture(t)
	missing := c.Invoke("nearest-tests", "file.py")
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
			if got := decodeJSON[[]string](t, run.Stdout); !slices.Equal(got, tc.paths) {
				t.Fatalf("%q, want %q", got, tc.paths)
			}
		}
	}
}

func TestParseJUnitCasesFastAndEscaped(t *testing.T) {
	t.Parallel()
	raw := []byte(`[
		["tests/test_a.py","test_ok","pass",0.125,false,""],
		["tests/test_a.py","test_esc[\"a\nb\"\u0021]","fail",1.5e-2,true,"abc123"],
		["tests/test_b.py","test_skip","skip",0,false,""]
	]`)
	var got []junitCase
	intern := map[string]string{}
	if err := parseJUnitCasesArray(raw, &got, func(b []byte) string {
		if s, ok := intern[string(b)]; ok {
			return s
		}
		s := string(b)
		intern[s] = s
		return s
	}); err != nil {
		t.Fatal(err)
	}
	want := []junitCase{
		{File: "tests/test_a.py", Name: "test_ok", Outcome: "pass", Seconds: 0.125},
		{File: "tests/test_a.py", Name: "test_esc[\"a\nb\"!]", Outcome: "fail", Seconds: 0.015, Infra: true, Fingerprint: "abc123"},
		{File: "tests/test_b.py", Name: "test_skip", Outcome: "skip", Seconds: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	var direct []junitCase
	if err := json.Unmarshal(raw, &direct); err != nil || !reflect.DeepEqual(direct, want) {
		t.Fatalf("direct unmarshal: %v %+v", err, direct)
	}
	var bad []junitCase
	if err := parseJUnitCasesArray([]byte(`[["only",3]]`), &bad, nil); err == nil {
		t.Fatal("accepted invalid tuple length")
	}
}

func TestStreamingTestsSnapshotMatchesDirectAccumulators(t *testing.T) {
	p := evidenceProject(t, "")
	if err := os.WriteFile(filepath.Join(p.Checkout, "tests_dummy.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, gitArgs := range [][]string{
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"add", "tests_dummy.txt"},
		{"commit", "-q", "-m", "init"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", p.Checkout}, gitArgs...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", gitArgs, err, out)
		}
	}
	// Out-of-order reports, duplicate report ID, 0-second skip, local PR attribution
	// from a later ready report, and all failure signals.
	rep := reportsSnapshot{
		From: "2026-12-01T00:00:00Z",
		To:   "2026-12-13T00:00:00Z",
		Sources: []reportSource{
			{Source: "GitHub Actions", Reports: 5},
		},
		Reports: []junitReport{
			{
				ID: "r-local-fail", Source: "worker", Stage: "local", Lane: "linux", SHA: "sha-local-1", At: "2026-12-01T01:00:00Z",
				Tests: []junitCase{{File: "tests/test_x.py", Name: "test_local_fix", Outcome: "fail", Seconds: 1.0, Fingerprint: "fp1"}},
			},
			{
				ID: "r-local-pass", Source: "worker", Stage: "local", Lane: "linux", SHA: "sha-local-2", At: "2026-12-01T02:00:00Z",
				Tests: []junitCase{{File: "tests/test_x.py", Name: "test_local_fix", Outcome: "pass", Seconds: 1.5}},
			},
			{
				ID: "r-ready-1", Source: "GitHub Actions", Stage: "ready", Lane: "ubuntu", SHA: "sha-local-1", PR: 42, At: "2026-12-01T03:00:00Z",
				Tests: []junitCase{
					{File: "tests/test_x.py", Name: "test_persist", Outcome: "fail", Seconds: 0.5, Fingerprint: "fp-same"},
					{File: "tests/test_y.py", Name: "test_zero_skip", Outcome: "skip", Seconds: 0},
				},
			},
			{
				ID: "r-ready-2", Source: "GitHub Actions", Stage: "ready", Lane: "ubuntu", SHA: "sha-local-1", PR: 42, At: "2026-12-01T04:00:00Z",
				Tests: []junitCase{{File: "tests/test_x.py", Name: "test_persist", Outcome: "fail", Seconds: 0.5, Fingerprint: "fp-same"}},
			},
			{
				ID: "r-ready-3", Source: "GitHub Actions", Stage: "ready", Lane: "ubuntu", SHA: "sha-local-2", PR: 42, At: "2026-12-01T05:00:00Z",
				Tests: []junitCase{{File: "tests/test_x.py", Name: "test_zero_skip", Outcome: "pass", Seconds: 2.0}},
			},
		},
	}
	runs := []actionsRun{
		{
			ID: 100, Path: ".github/workflows/checks.yml", Event: "pull_request", Status: "completed",
			Conclusion: "failure", RunAttempt: 1, HeadBranch: "fix", HeadSHA: "sha-a", CreatedAt: "2026-12-01T00:00:00Z",
			PullRequests: []prRef{{Number: 42}},
			Attempts: map[int][]actionsJob{1: {
				{ID: 1001, Name: "linux / unit", Conclusion: "failure", RunnerName: "r1",
					StartedAt: "2026-12-01T00:01:00Z", CompletedAt: "2026-12-01T00:03:00Z"},
			}},
		},
		{
			ID: 101, Path: ".github/workflows/checks.yml", Event: "pull_request", Status: "completed",
			Conclusion: "success", RunAttempt: 1, HeadBranch: "fix", HeadSHA: "sha-b", CreatedAt: "2026-12-01T00:10:00Z",
			PullRequests: []prRef{{Number: 42}},
			Attempts: map[int][]actionsJob{1: {
				{ID: 1002, Name: "linux / unit", Conclusion: "success", RunnerName: "r1",
					StartedAt: "2026-12-01T00:11:00Z", CompletedAt: "2026-12-01T00:13:00Z"},
			}},
		},
	}
	if err := saveCompactJSON(testsReportsPath(), rep); err != nil {
		t.Fatal(err)
	}
	// First test partial mode (run_list + tests_inventory_runs/*.json).
	runList := make([]actionsRun, len(runs))
	for i, r := range runs {
		if err := saveCompactJSON(attemptPath(r.ID, 1), r.Attempts[1]); err != nil {
			t.Fatal(err)
		}
		r.Attempts = nil
		runList[i] = r
	}
	if err := saveCompactJSON(testsInventoryRunList(), activitySnapshot{CollectedAt: "2026-12-13T00:00:00Z", Runs: runList}); err != nil {
		t.Fatal(err)
	}
	snapPartial, err := buildTestsSnapshot(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	// Now test complete activity mode (tests_inventory_activity.json).
	if err := saveCompactJSON(testsInventoryActivity(), activitySnapshot{CollectedAt: "2026-12-13T00:00:00Z", Runs: runs}); err != nil {
		t.Fatal(err)
	}
	snapFull, err := buildTestsSnapshot(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !snapPartial.Partial || snapFull.Partial {
		t.Fatalf("partial flags: %v %v", snapPartial.Partial, snapFull.Partial)
	}
	snapPartial.Partial = false
	if !reflect.DeepEqual(snapPartial, snapFull) {
		t.Fatalf("partial and full snapshots differ:\npartial=%+v\nfull=%+v", snapPartial, snapFull)
	}
	// Check job failure was classified as real (same PR, later different SHA succeeded).
	if len(snapFull.Jobs) != 1 || snapFull.Jobs[0].Signals["real"] != 1 {
		t.Fatalf("unexpected jobs: %+v", snapFull.Jobs)
	}
	// Check local report PR attribution and persistent failure classification.
	byName := map[string]*testRow{}
	for _, row := range snapFull.Evidence.Tests {
		byName[row.File+"::"+row.Name] = row
	}
	if got := byName["tests/test_x.py::test_local_fix"]; got == nil || got.Signals["real"] != 1 || !slices.Equal(got.PRIDs, []int{42}) {
		t.Fatalf("local_fix: %+v", got)
	}
	if got := byName["tests/test_x.py::test_persist"]; got == nil || got.Signals["persistent"] != 1 || got.Signals["unknown"] != 1 {
		t.Fatalf("persist: %+v", got)
	}
	// Check 0-second skipped file still reports 1 report.
	for _, f := range snapFull.Evidence.Files {
		if f.Name == "tests/test_y.py" && f.Reports != 1 {
			t.Fatalf("test_y.py reports = %d, want 1", f.Reports)
		}
	}
}

func TestTestsPageCacheInvalidatesOnProjectSwitchAndWorkflowEdits(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	for _, r := range []string{root1, root2} {
		if err := os.MkdirAll(filepath.Join(r, ".github", "workflows"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wf1 := filepath.Join(root1, ".github", "workflows", "ci.yml")
	if err := os.WriteFile(wf1, []byte("name: First Suite\non:\n  pull_request:\njobs:\n  unit:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wf2 := filepath.Join(root2, ".github", "workflows", "ci.yml")
	if err := os.WriteFile(wf2, []byte("name: Second Suite\non:\n  pull_request:\njobs:\n  lint:\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p1 := &Project{
		Name: "p1", Repo: "org/one", Web: "https://example.com/one",
		Checkout: root1, Data: filepath.Join(root1, "data"), Base: "main",
		Cfg: config.Default(),
	}
	p1.Cfg.Tests.PolicyNote = "note-one"
	p2 := &Project{
		Name: "p2", Repo: "org/two", Web: "https://example.com/two",
		Checkout: root2, Data: filepath.Join(root2, "data"), Base: "main",
		Cfg: config.Default(),
	}
	p2.Cfg.Tests.PolicyNote = "note-two"

	Patch(t, &P, p1)
	page1, err := testsPagePage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page1, "First Suite") || !strings.Contains(page1, "note-one") {
		t.Fatalf("page1 missing project 1 content")
	}

	// Switch projects when neither has tests_inventory.json yet.
	P = p2
	page2, err := testsPagePage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page2, "Second Suite") || !strings.Contains(page2, "note-two") || strings.Contains(page2, "First Suite") {
		t.Fatalf("page2 served stale project 1 cache after project switch")
	}

	// Edit workflow file in p2 without creating tests_inventory.json.
	if err := os.WriteFile(wf2, []byte("name: Second Suite Updated\non:\n  pull_request:\njobs:\n  lint:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	page2Updated, err := testsPagePage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page2Updated, "Second Suite Updated") {
		t.Fatalf("page2Updated did not invalidate on workflow file edit")
	}
}
