//go:build integration

package main

import (
	"fmt"
	"path/filepath"
	"testing"
)

// The POSIX JUnit scanner is a Python script pr-coord runs on each host
// (here the local one), so this needs python3.
func TestCollectsConfiguredLocalJunitWithoutNetworkOrTestExecution(t *testing.T) {
	c := NewIntegrationFixture(t)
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
