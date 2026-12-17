package prcoord

// Current CI routing, with short descriptions for dashboard readers.

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
)

// testsStage is a pipeline stage and its dashboard title.
type testsStage struct {
	Key, Title, Description string
}

var testsDefaultStages = []testsStage{
	{"ready", "Ready PR", "Validate the current PR head."},
	{"queue", "Merge queue", "Validate the proposed merge against the current base."},
	{"main", "Push to base", "Checks run after changes reach the base branch."},
	{"nightly", "Nightly backstop", "Run broader checks on a schedule."},
	{"release", "Release", "Validate distributable artifacts and release-critical checks."},
	{"scheduled", "Scheduled", "Recurring checks and maintenance."},
	{"local", "Local certification", "Record evidence from configured hosts."},
	{"other", "Other", "Checks outside the recurring pipeline."},
}

// testsArea is a configured product area with its compiled pattern.
type testsArea struct {
	name string
	re   *regexp.Regexp
}

// testsPolicy is the project's [tests] configuration with its patterns
// compiled.
type testsPolicy struct {
	cfg  *config.Tests
	base string
	// stages are the defaults updated by tests.stage_descriptions.
	stages                  []testsStage
	areas                   []testsArea
	releaseBranch, testFile *regexp.Regexp
	artifact                *regexp.Regexp
	junitClass, junitFile   *regexp.Regexp
}

// newTestsPolicy compiles p's [tests] patterns.
func newTestsPolicy(p *Project) (*testsPolicy, error) {
	t := &p.Cfg.Tests
	tp := &testsPolicy{cfg: t, base: p.Base, stages: slices.Clone(testsDefaultStages)}
	for _, key := range config.Ordered(p.Cfg, t.StageDescriptions, "tests", "stage_descriptions") {
		d := t.StageDescriptions[key]
		stage := testsStage{key, d.Title, d.Description}
		if i := slices.IndexFunc(tp.stages, func(s testsStage) bool { return s.Key == key }); i >= 0 {
			tp.stages[i] = stage
		} else {
			tp.stages = append(tp.stages, stage)
		}
	}
	for _, a := range p.Cfg.TestAreas() {
		re, err := regexp.Compile(a.Pattern)
		if err != nil {
			return nil, fmt.Errorf("tests.areas.%s: %w", a.Name, err)
		}
		tp.areas = append(tp.areas, testsArea{a.Name, re})
	}
	for _, c := range []struct {
		key, pattern string
		dst          **regexp.Regexp
	}{
		{"release_branch_pattern", t.ReleaseBranchPattern, &tp.releaseBranch},
		{"test_file_pattern", t.TestFilePattern, &tp.testFile},
		{"artifact_pattern", t.ArtifactPattern, &tp.artifact},
		{"junit_class_pattern", t.JUnitClassPattern, &tp.junitClass},
		{"junit_file_pattern", t.JUnitFilePattern, &tp.junitFile},
	} {
		re, err := fullPattern(c.pattern)
		if err != nil {
			return nil, fmt.Errorf("tests.%s: %w", c.key, err)
		}
		*c.dst = re
	}
	return tp, nil
}

// fullPattern compiles a pattern that must match a whole string.
func fullPattern(pattern string) (*regexp.Regexp, error) {
	return regexp.Compile(`\A(?:` + pattern + `)\z`)
}

// stageTitle is a stage's title (its key when it is not a known stage).
func (tp *testsPolicy) stageTitle(key string) string {
	for _, s := range tp.stages {
		if s.Key == key {
			return s.Title
		}
	}
	return key
}

// area is the configured product area of a test file.
func (tp *testsPolicy) area(file string) string {
	name := pathName(file)
	for _, a := range tp.areas {
		if a.re.MatchString(name) {
			return a.name
		}
	}
	return "Other functionality"
}

// stage classifies a run into a pipeline stage.
func (tp *testsPolicy) stage(workflow, event, branch string) string {
	if stage, ok := tp.cfg.EventStages[event]; ok {
		return stage
	}
	switch event {
	case "merge_group":
		return "queue"
	case "pull_request", "pull_request_target":
		return "ready"
	}
	if slices.Contains(tp.cfg.ReleaseAlways, workflow) ||
		(slices.Contains(tp.cfg.ReleaseWorkflows, workflow) && event == "workflow_dispatch" && tp.releaseBranch.MatchString(branch)) {
		return "release"
	}
	if event == "schedule" {
		if slices.Contains(tp.cfg.NightlyWorkflows, workflow) {
			return "nightly"
		}
		return "scheduled"
	}
	if event == "push" && branch == tp.base {
		return "main"
	}
	return "other"
}

// workflowPolicy is what the dashboard shows of one workflow file.
type workflowPolicy struct {
	Name     string   `json:"name"`
	Triggers []string `json:"triggers"`
	Jobs     []string `json:"jobs"`
	Cron     []string `json:"cron"`
	Purpose  string   `json:"purpose"`
}

var (
	workflowKeyRe  = regexp.MustCompile(`(?m)^  ([\w-]+):`)
	workflowCronRe = regexp.MustCompile(`(?m)^\s+- cron: ["']?([^"'\n#]+)`)
)

// workflowPolicies reads the checkout's workflow files, keyed by file name.
func (tp *testsPolicy) workflowPolicies() (map[string]workflowPolicy, error) {
	result := map[string]workflowPolicy{}
	files, err := globPaths(P.Checkout, tp.cfg.WorkflowGlob)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(data) {
			return nil, fmt.Errorf("%s: not UTF-8 text", file)
		}
		text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
		base := filepath.Base(file)
		name := base
		for _, line := range strings.Split(text, "\n") {
			if rest, ok := strings.CutPrefix(line, "name: "); ok {
				name = strings.TrimSpace(rest)
				break
			}
		}
		triggers, jobs := workflowSection(text, "on"), workflowSection(text, "jobs")
		result[base] = workflowPolicy{
			Name:     name,
			Triggers: submatches(workflowKeyRe, triggers),
			Jobs:     submatches(workflowKeyRe, jobs),
			Cron:     submatches(workflowCronRe, triggers),
			Purpose:  tp.cfg.WorkflowPurpose[pathStem(base)],
		}
	}
	return result, nil
}

// submatches lists the first group of every match of re in s.
func submatches(re *regexp.Regexp, s string) []string {
	out := []string{}
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

// workflowSection returns the indented block under a top-level key.
func workflowSection(text, name string) string {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `:\s*\n((?:[ \t#].*\n|\n)*)`)
	if m := re.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

// stageWorkflows lists the workflow files (sorted) that run in a stage.
func (tp *testsPolicy) stageWorkflows(policy map[string]workflowPolicy, key string) []string {
	release, nightly := tp.cfg.ReleaseWorkflows, tp.cfg.NightlyWorkflows
	explicit, hasExplicit := tp.cfg.StageWorkflows[key]
	eventStage := slices.Contains(slices.Collect(maps.Values(tp.cfg.EventStages)), key)
	matches := func(file string, triggers []string) bool {
		if hasExplicit {
			return explicit.Selects(file)
		}
		if eventStage {
			return slices.ContainsFunc(triggers, func(t string) bool { return tp.cfg.EventStages[t] == key })
		}
		has := func(t string) bool { return slices.Contains(triggers, t) }
		switch key {
		case "release":
			return slices.Contains(release, file)
		case "ready":
			return has("pull_request") || has("pull_request_target")
		case "queue":
			return has("merge_group")
		case "main":
			return has("push") && !slices.Contains(release, file) && !slices.Contains(nightly, file)
		case "nightly":
			return slices.Contains(nightly, file)
		case "scheduled":
			return has("schedule") && !slices.Contains(nightly, file)
		}
		return key == "other" && has("workflow_dispatch")
	}
	out := []string{}
	for _, file := range slices.Sorted(maps.Keys(policy)) {
		if matches(file, policy[file].Triggers) {
			out = append(out, file)
		}
	}
	return out
}

var (
	jobShardRe  = regexp.MustCompile(`\A(?:all|native|core(?:-\d+)?|integration|shard-\d+)\z`)
	jobMatrixRe = regexp.MustCompile(` \([^()]*(?:, |\bx64\b|\barm64\b|\blatest\b)[^()]*\)\z`)
)

// jobFamily groups shards and matrix legs under one job family.
func jobFamily(name string) string {
	if name == "required (draft)" {
		return "required"
	}
	parts := strings.Split(name, " / ")
	if len(parts) > 1 && jobShardRe.MatchString(parts[len(parts)-1]) {
		return strings.Join(parts[:len(parts)-1], " / ")
	}
	return jobMatrixRe.ReplaceAllString(name, "")
}

// jobPurpose describes a job for dashboard readers.
func (tp *testsPolicy) jobPurpose(workflow, name string) string {
	parts := strings.Split(name, " / ")
	last := strings.ToLower(parts[len(parts)-1])
	if v, ok := tp.cfg.JobPurpose[last]; ok {
		return v
	}
	for _, key := range []string{"test-ubuntu", "test-windows", "test-macos", "native-arm64"} {
		if strings.Contains(last, key) {
			return "Runs the CLI tests on the named operating system; shards share the workload."
		}
	}
	purpose := func(key, def string) string {
		if v, ok := tp.cfg.WorkflowPurpose[key]; ok {
			return v
		}
		return def
	}
	switch last {
	case "gitleaks":
		return purpose("gitleaks", "Scans for leaked secrets.")
	case "optional-tools":
		return purpose("optional_tools", "Checks optional tools.")
	}
	return purpose(pathStem(workflow), "Runs validation described in the workflow definition.")
}
