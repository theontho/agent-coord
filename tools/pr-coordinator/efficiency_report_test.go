package main

// Port of test_efficiency_report.py (WeeklyReportTest).

import (
	"iter"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func evidenceFixtures() string { return filepath.Join(toolDir(), "fixtures", "efficiency") }

func evidenceStart(t *testing.T) int {
	t.Helper()
	return efficiencyReportBounds("2026-W48")
}

func TestPostmortemReviewPushAndRerunDefinitions(t *testing.T) {
	start := evidenceStart(t)
	data := evidenceAsMap(Load(filepath.Join(evidenceFixtures(), "github.json"), nil))
	certs, local, legacy := efficiencyLocalCertification(evidenceFixtures(), float64(start), float64(start+efficiencyReportWeek),
		[]string{"No available certification host"})
	prs := map[int]*Map{}
	for _, k := range IdxMap(data, "prs").Keys() {
		prs[parseInt(k)] = IdxMap(data, "prs", k)
	}
	attempts := func(run *Map) iter.Seq[any] {
		return func(yield func(any) bool) {
			for _, a := range IdxList(data, "attempts", Str(Idx(run, "id"))) {
				if !yield(a) {
					return
				}
			}
		}
	}
	metrics := efficiencyGithubEvaluate(prs, IdxList(data, "runs"), attempts, start, start+efficiencyReportWeek, certs)
	if !JSONEqual(metrics.Get("review_rounds_p50"), 2) {
		t.Fatal(metrics.Get("review_rounds_p50"))
	}
	if math.Abs(metrics.Float("review_rounds_p90")-3.6) > 1e-7 {
		t.Fatal(metrics.Get("review_rounds_p90"))
	}
	for k, want := range map[string]int{"review_prs_at_least_4": 1, "pushes_after_ready": 1, "rerun_only_passes": 1,
		"superseded_hosted_runs": 1, "superseded_certifications": 1} {
		if !JSONEqual(metrics.Get(k), want) {
			t.Fatalf("%s = %v", k, metrics.Get(k))
		}
	}
	AssertEqualJSON(t, local, Must(`{"cert_busy_refusals": 1, "cert_attempts": 2}`))
	if legacy != 0 {
		t.Fatal(legacy)
	}
}

func TestLeaseAndSessionEvidenceDoNotCountBackgroundWaitTwice(t *testing.T) {
	start := float64(evidenceStart(t))
	end := start + efficiencyReportWeek
	rows := efficiencyLocalJSONLines(evidenceFileLines(filepath.Join(evidenceFixtures(), "leases.jsonl"), false))
	queue := efficiencyLocalQueueMetrics([][]any{rows}, evidenceRegex(`project(?:-\d+)?`), start, end)
	if queue.Get("lease_queue_hours") != 1.5 || queue.Get("lease_queue_hours_cancelled") != 0.5 {
		t.Fatal(JSONCompact(queue))
	}
	metrics := efficiencyLocalSessionMetrics([]efficiencyLocalSession{{"supervisor", filepath.Join(evidenceFixtures(), "sessions.jsonl")}},
		map[string]bool{"supervisor": true}, start, end, 1800)
	for k, want := range map[string]float64{"supervisor_idle_hours_owner": 2, "supervisor_idle_hours_notification": 1,
		"blocking_question_hours": 0.5, "polling_hours.bash.gh_watch": 0} {
		if !JSONEqual(metrics.Get(k), want) {
			t.Fatalf("%s = %v", k, metrics.Get(k))
		}
	}
	if math.Abs(metrics.Float("polling_hours")-120.0/3600) > 1e-7 {
		t.Fatal(metrics.Get("polling_hours"))
	}
}

func TestReportMarksMissingDataAndPartialWeek(t *testing.T) {
	start := evidenceStart(t)
	project, err := NewProject("sample", ProjectOpts{ReadConfig: false})
	if err != nil {
		t.Fatal(err)
	}
	info := efficiencyReportReportData(project, "2026-W48", start, start+120, NewMap("cert_busy_refusals", 0),
		[]string{"No session evidence."}, NewMap("cert_busy_refusals", 3), []string{}, NewMap("cert_busy_refusals", 1))
	if info.Get("partial_week") != true || info.Get("previous_week") != "2026-W47" {
		t.Fatal(JSONCompact(info))
	}
	if !JSONEqual(Idx(info, "metrics", "cert_busy_refusals", "delta"), -3) || Idx(info, "metrics", "blocking_question_hours", "value") != nil {
		t.Fatal(JSONCompact(info))
	}
	text := efficiencyReportMarkdown(info)
	for _, want := range []string{"busy/no-host refusals | 0 | 3 | -3 | 1 |", "Blocking question hours | — |"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in\n%s", want, text)
		}
	}
	if got := efficiencyReportWeekOf(efficiencyReportBounds("2020-W53") + efficiencyReportWeek); got != "2021-W01" {
		t.Fatal(got)
	}
}

func TestApiWindowSplitsAtCapAndReadsRemainingPages(t *testing.T) {
	start := evidenceStart(t)
	project, _ := NewProject("default", ProjectOpts{ReadConfig: false})
	api := NewGitHub(project)
	// Responses mirror Actions' 1,000-result search cap and 100-row pages.
	api.API = func(g *GitHub, path string, args ...string) any {
		u, err := url.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		query := u.Query()
		parts := strings.Split(query.Get("created"), "..")
		begin, end := int(efficiencyGithubStamp(parts[0])), int(efficiencyGithubStamp(parts[1]))
		switch {
		case begin == start && end == start+3:
			return NewMap("total_count", 1000, "workflow_runs", []any{})
		case begin == start && end == start+1:
			var ids []any
			if query.Get("page") == "" || query.Get("page") == "1" {
				for i := 0; i < 100; i++ {
					ids = append(ids, NewMap("id", i))
				}
			} else {
				ids = []any{NewMap("id", 100)}
			}
			return NewMap("total_count", 101, "workflow_runs", ids)
		case begin == start+2 && end == start+3:
			return NewMap("total_count", 1, "workflow_runs", []any{NewMap("id", 101)})
		}
		t.Fatalf("unexpected query %v", query)
		return nil
	}
	rows := api.Window("actions/runs", "workflow_runs", "created", start, start+4, "")
	if len(rows) != 102 {
		t.Fatal(len(rows))
	}
	for i, row := range rows {
		if Idx(row, "id") != i {
			t.Fatal(JSONCompact(rows))
		}
	}
}

func TestPublicationMirrorsFormatsAndImportsCloudAggregates(t *testing.T) {
	start := evidenceStart(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	project, err := NewProject("sample", ProjectOpts{DataDir: filepath.Join(root, "state"), ReadConfig: false})
	if err != nil {
		t.Fatal(err)
	}
	project.Checkout = root
	project.Cfg.Efficiency.RepoReportDir = "out/efficiency"
	project.Cfg.Efficiency.CopilotDir = filepath.Join(root, "absent")
	project.Cfg.Efficiency.Targets = map[string]float64{"polling_hours": 1}
	sessionFile := filepath.Join(root, "session-metrics.json")
	if err := os.WriteFile(sessionFile, []byte(`{"weeks":{"2026-W48":{"polling_hours":2.5},"2026-W47":{"polling_hours":4}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Only external collectors are replaced; publication uses the real filesystem.
	Patch(t, &efficiencyReportNewGitHub, func(p *Project) *GitHub {
		g := NewGitHub(p)
		g.CollectFunc = func(*GitHub, int, int, map[int][]efficiencyCert) *Map {
			return NewMap("superseded_certifications", 0)
		}
		return g
	})
	Patch(t, &efficiencyReportLeases, func(*Project, float64, float64) (*Map, []string) { return NewMap(), []string{} })
	now := start + 120
	efficiencyReportPublish(project, "2026-W48", efficiencyReportPublishOpts{SessionFile: sessionFile, SessionSet: true, Now: &now})
	var retained string
	for _, suffix := range []string{"md", "json"} {
		retained = filepath.Join(project.Data, "efficiency", "2026-W48."+suffix)
		mirror := filepath.Join(root, "out", "efficiency", filepath.Base(retained))
		a, _ := os.ReadFile(retained)
		b, _ := os.ReadFile(mirror)
		if len(a) == 0 || string(a) != string(b) {
			t.Fatalf("%s differs from %s", retained, mirror)
		}
	}
	report := Load(retained, nil)
	AssertEqualJSON(t, Idx(report, "metrics", "polling_hours"), Must(`{"value": 2.5, "previous": 4, "delta": -1.5, "target_max": 1}`))
	if page := efficiencyReportDashboardPage(project.Data); !strings.Contains(page, "<td>2.5</td><td>4</td><td>-1.5</td><td>1</td>") {
		t.Fatal(page)
	}
}
