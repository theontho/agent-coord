package main

// Current CI routing, with short descriptions for dashboard readers
// (tests_policy.py).

import (
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

func evidenceUTF8Valid(s string) bool   { return utf8.ValidString(s) }
func evidenceQuoteMeta(s string) string { return regexp.QuoteMeta(s) }

// testsPolicyNightly is tests.nightly_workflows (a set).
func testsPolicyNightly() []any { return evidenceIter(P.Get("tests", "nightly_workflows", []any{})) }

// testsPolicyRelease is tests.release_workflows (a set).
func testsPolicyRelease() []any { return evidenceIter(P.Get("tests", "release_workflows", []any{})) }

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
	stages.Update(evidenceAsMap(P.Get("tests", "stage_descriptions", NewMap())))
	return stages
}

func testsPolicyDetails() *Map { return evidenceAsMap(P.Get("tests", "stage_details", NewMap())) }

func testsPolicyWorkflowPurposeMap() *Map {
	return evidenceAsMap(P.Get("tests", "workflow_purpose", NewMap()))
}

func testsPolicyJobPurposeMap() *Map { return evidenceAsMap(P.Get("tests", "job_purpose", NewMap())) }

// testsPolicyWorkflowMap reads the checkout's workflow files.
func testsPolicyWorkflowMap() *Map {
	result := NewMap()
	for _, file := range evidenceGlob(testsInventoryRoot(), PyStr(P.Get("tests", "workflow_glob", ".github/workflows/*.y*ml"))) {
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
		panic(&PyErr{Type: "UnicodeDecodeError", Msg: "'utf-8' codec can't decode bytes in " + pyStrRepr(path)})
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
	stages := evidenceAsMap(P.Get("tests", "event_stages", NewMap()))
	if v, ok := stages.Lookup(event); ok {
		return PyStr(v)
	}
	if event == "merge_group" {
		return "queue"
	}
	if event == "pull_request" || event == "pull_request_target" {
		return "ready"
	}
	if evidenceContains(evidenceIter(P.Get("tests", "release_always", []any{})), workflow) ||
		(evidenceContains(testsPolicyRelease(), workflow) && event == "workflow_dispatch" &&
			evidenceFull(PyStr(P.Get("tests", "release_branch_pattern", `v\d+\.\d+\.\d+(?:[-+][\w.-]+)?`)), branch) != nil) {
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
		explicit := evidenceAsMap(P.Get("tests", "stage_workflows", NewMap())).Get(key)
		if explicit != nil {
			if s, ok := explicit.(string); ok {
				return strings.Contains(s, file)
			}
			if m, ok := explicit.(*Map); ok {
				return m.Has(file)
			}
			return evidenceContains(evidenceIter(explicit), file)
		}
		eventStages := evidenceAsMap(P.Get("tests", "event_stages", NewMap()))
		if evidenceContains(eventStages.Values(), key) {
			for _, trigger := range triggers {
				if t, ok := trigger.(string); ok && PyEqual(eventStages.Get(t), key) {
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
