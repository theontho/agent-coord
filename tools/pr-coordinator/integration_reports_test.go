//go:build integration

package prcoord

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// The POSIX JUnit scanner is a Python script pr-coord runs on each host
// (here the local one), so this needs python3.
func TestCollectsConfiguredLocalJunitWithoutNetworkOrTestExecution(t *testing.T) {
	t.Parallel()
	c := NewIntegrationFixture(t)
	worktree := filepath.Join(c.Root, "rt-pr-7")
	c.WriteFile(filepath.Join(worktree, "custom-reports", "suite.xml"),
		`<testsuite><testcase classname="tests.test_example" name="test_one" time="1"/></testsuite>`)
	c.AppendConfig(fmt.Sprintf("\n[hosts.local.junit]\nrt_worktrees = [%s]\nrt_xml = \"custom-reports/*.xml\"\n", jsonQuote(worktree)))
	c.Command("reports", "--local-only")
	var evidence reportsSnapshot
	if err := state.ReadJSON(c.DataPath("tests_inventory_reports.json"), &evidence); err != nil || len(evidence.Reports) != 1 {
		t.Fatalf("%+v %v", evidence, err)
	}
	report := evidence.Reports[0]
	if report.Source != "local" || report.Lane != "remote test" || report.SHA != "" {
		t.Fatalf("%+v", report)
	}
	if got := report.Tests[0]; got.File != "tests/test_example.py" || got.Name != "test_one" || got.Outcome != "pass" || got.Seconds != 1 {
		t.Fatalf("%+v", got)
	}
}
