package main

// Current CI routing, with short descriptions for dashboard readers.

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
)

func evidenceUTF8Valid(s string) bool   { return utf8.ValidString(s) }
func evidenceQuoteMeta(s string) string { return regexp.QuoteMeta(s) }

// testsPolicyNightly is tests.nightly_workflows (a set).
func testsPolicyNightly() []any { return ToAny(P.Cfg.Tests.NightlyWorkflows) }

// testsPolicyRelease is tests.release_workflows (a set).
func testsPolicyRelease() []any { return ToAny(P.Cfg.Tests.ReleaseWorkflows) }

// testsPolicyStages maps stage key -> [title, description], defaults
// updated by tests.stage_descriptions.
func testsPolicyStages() *Map {
	stages := NewMap(
		"ready", []any{"Ready PR", "Validate the current PR head."},
		"queue", []any{"Merge queue", "Validate the proposed merge against the current base."},
		"main", []any{"Push to base", "Checks run after changes reach the base branch."},
		"nightly", []any{"Nightly backstop", "Run broader checks on a schedule."},
		"release", []any{"Release", "Validate distributable artifacts and release-critical checks."},
		"scheduled", []any{"Scheduled", "Recurring checks and maintenance."},
		"local", []any{"Local certification", "Record evidence from configured hosts."},
		"other", []any{"Other", "Checks outside the recurring pipeline."},
	)
	descriptions := P.Cfg.Tests.StageDescriptions
	for _, key := range config.Ordered(P.Cfg, descriptions, "tests", "stage_descriptions") {
		stages.Set(key, ToAny(descriptions[key]))
	}
	return stages
}

// testsPolicyTable is a configured [tests.NAME] table of strings as a *Map.
func testsPolicyTable(m map[string]string, name string) *Map {
	return tableMap(m, config.Ordered(P.Cfg, m, "tests", name))
}

func testsPolicyDetails() *Map { return testsPolicyTable(P.Cfg.Tests.StageDetails, "stage_details") }

func testsPolicyWorkflowPurposeMap() *Map {
	return testsPolicyTable(P.Cfg.Tests.WorkflowPurpose, "workflow_purpose")
}

func testsPolicyJobPurposeMap() *Map {
	return testsPolicyTable(P.Cfg.Tests.JobPurpose, "job_purpose")
}

// testsPolicyWorkflowMap reads the checkout's workflow files.
func testsPolicyWorkflowMap() *Map {
	result := NewMap()
	for _, file := range evidenceGlob(testsInventoryRoot(), P.Cfg.Tests.WorkflowGlob) {
		text := evidenceReadText(file)
		base := filepath.Base(file)
		name := base
		for _, line := range splitLines(text) {
			if strings.HasPrefix(line, "name: ") {
				name = strings.TrimSpace(string([]rune(line)[6:]))
				break
			}
		}
		triggers := testsPolicySection(text, "on")
		jobs := testsPolicySection(text, "jobs")
		result.Set(base, NewMap(
			"name", name,
			"triggers", evidenceFindAll(`(?m)^  ([\w-]+):`, triggers),
			"jobs", evidenceFindAll(`(?m)^  ([\w-]+):`, jobs),
			"cron", evidenceFindAll(`(?m)^\s+- cron: ["']?([^"'\n#]+)`, triggers),
			"purpose", testsPolicyWorkflowPurposeMap().GetOr(evidencePathStem(base), ""),
		))
	}
	return result
}

// evidenceReadText is Path.read_text(): strict UTF-8 with universal newlines.
func evidenceReadText(path string) string {
	text := ReadText(path)
	if !evidenceUTF8Valid(text) {
		panic(&PyErr{Type: "UnicodeDecodeError", Msg: "'utf-8' codec can't decode bytes in " + strconv.Quote(path)})
	}
	return evidenceUniversalNewlines(text)
}

func evidenceUniversalNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// evidenceFindAll is re.findall with one group.
func evidenceFindAll(pattern, s string) []any {
	out := []any{}
	for _, m := range evidenceRegex(pattern).FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

// testsPolicySection returns the indented block under a top-level key.
func testsPolicySection(text, name string) string {
	m := evidenceSearch(`(?m)^`+evidenceQuoteMeta(name)+`:\s*\n((?:[ \t#].*\n|\n)*)`, text)
	if m == nil {
		return ""
	}
	return m[1]
}

// testsPolicyStage classifies a run into a pipeline stage.
func testsPolicyStage(workflow, event, branch string) string {
	if stage, ok := P.Cfg.Tests.EventStages[event]; ok {
		return stage
	}
	if event == "merge_group" {
		return "queue"
	}
	if event == "pull_request" || event == "pull_request_target" {
		return "ready"
	}
	if slices.Contains(P.Cfg.Tests.ReleaseAlways, workflow) ||
		(evidenceContains(testsPolicyRelease(), workflow) && event == "workflow_dispatch" &&
			evidenceFull(P.Cfg.Tests.ReleaseBranchPattern, branch) != nil) {
		return "release"
	}
	if event == "schedule" {
		if evidenceContains(testsPolicyNightly(), workflow) {
			return "nightly"
		}
		return "scheduled"
	}
	if event == "push" && branch == P.Base {
		return "main"
	}
	return "other"
}

// testsPolicyStageWorkflows lists workflow files that run in a stage.
func testsPolicyStageWorkflows(policy *Map, key string) []string {
	release, nightly := testsPolicyRelease(), testsPolicyNightly()
	matches := func(file string, triggers []any) bool {
		switch explicit := P.Cfg.Tests.StageWorkflows[key].(type) {
		case string:
			return strings.Contains(explicit, file)
		case map[string]any:
			_, ok := explicit[file]
			return ok
		case []any:
			return evidenceContains(explicit, file)
		case nil:
		default:
			return false
		}
		eventStages := P.Cfg.Tests.EventStages
		if slices.Contains(slices.Collect(maps.Values(eventStages)), key) {
			for _, trigger := range triggers {
				if t, ok := trigger.(string); ok && eventStages[t] == key {
					return true
				}
			}
			return false
		}
		has := func(t string) bool { return evidenceContains(triggers, t) }
		switch key {
		case "release":
			return evidenceContains(release, file)
		case "ready":
			return has("pull_request") || has("pull_request_target")
		case "queue":
			return has("merge_group")
		case "main":
			return has("push") && !evidenceContains(release, file) && !evidenceContains(nightly, file)
		case "nightly":
			return evidenceContains(nightly, file)
		case "scheduled":
			return has("schedule") && !evidenceContains(nightly, file)
		}
		return key == "other" && has("workflow_dispatch")
	}
	out := []string{}
	for _, file := range policy.Keys() {
		if matches(file, evidenceIter(Idx(policy, file, "triggers"))) {
			out = append(out, file)
		}
	}
	return out
}

// testsPolicyFamily groups shards and matrix legs under one job family.
func testsPolicyFamily(name string) string {
	if name == "required (draft)" {
		return "required"
	}
	if strings.Contains(name, " / ") {
		parts := strings.Split(name, " / ")
		if evidenceFull(`all|native|core(?:-\d+)?|integration|shard-\d+`, parts[len(parts)-1]) != nil {
			return strings.Join(parts[:len(parts)-1], " / ")
		}
	}
	return evidenceRegex(` \([^()]*(?:, |\bx64\b|\barm64\b|\blatest\b)[^()]*\)(\n?)\z`).ReplaceAllString(name, "${1}")
}

// testsPolicyJobPurpose describes a job for dashboard readers.
func testsPolicyJobPurpose(workflow, name string) any {
	parts := strings.Split(name, " / ")
	last := strings.ToLower(parts[len(parts)-1])
	jobPurpose := testsPolicyJobPurposeMap()
	if v, ok := jobPurpose.Lookup(last); ok {
		return v
	}
	for _, key := range []string{"test-ubuntu", "test-windows", "test-macos", "native-arm64"} {
		if strings.Contains(last, key) {
			return "Runs the CLI tests on the named operating system; shards share the workload."
		}
	}
	purpose := testsPolicyWorkflowPurposeMap()
	if last == "gitleaks" {
		return purpose.GetOr("gitleaks", "Scans for leaked secrets.")
	}
	if last == "optional-tools" {
		return purpose.GetOr("optional_tools", "Checks optional tools.")
	}
	return purpose.GetOr(evidencePathStem(workflow), "Runs validation described in the workflow definition.")
}
