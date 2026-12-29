package prcoord

// Weekly efficiency report: metric definitions, publication and the
// GitHub window reader.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func evidenceFixtures() string { return filepath.Join(toolDir(), "fixtures", "efficiency") }

func evidenceStart(t *testing.T) int {
	t.Helper()
	start, err := efficiencyReportBounds("2026-W48")
	if err != nil {
		t.Fatal(err)
	}
	return start
}

func value(t *testing.T, m metricValues, key string) float64 {
	t.Helper()
	if m[key] == nil {
		t.Fatalf("%s is unavailable", key)
	}
	return *m[key]
}

func TestPostmortemReviewPushAndRerunDefinitions(t *testing.T) {
	start := evidenceStart(t)
	var data struct {
		PRs      map[int]*prTimeline    `json:"prs"`
		Runs     []effRun               `json:"runs"`
		Attempts map[int64][]effAttempt `json:"attempts"`
	}
	if err := state.ReadJSON(filepath.Join(evidenceFixtures(), "github.json"), &data); err != nil {
		t.Fatal(err)
	}
	certs, local, legacy, err := certificationEvidence(evidenceFixtures(), float64(start), float64(start+efficiencyReportWeek),
		[]string{"No available certification host"})
	if err != nil {
		t.Fatal(err)
	}
	// The fixture lists each run's earlier attempts newest first.
	attempt := func(run *effRun, number int) (effAttempt, error) {
		if list, i := data.Attempts[run.ID], run.RunAttempt-1-number; i < len(list) {
			return list[i], nil
		}
		return effAttempt{}, nil
	}
	metrics, err := evaluateEfficiency(data.PRs, data.Runs, attempt, start, start+efficiencyReportWeek, certs)
	if err != nil {
		t.Fatal(err)
	}
	if value(t, metrics, "review_rounds_p50") != 2 || math.Abs(value(t, metrics, "review_rounds_p90")-3.6) > 1e-7 {
		t.Fatal(*metrics["review_rounds_p50"], *metrics["review_rounds_p90"])
	}
	for _, k := range []string{"review_prs_at_least_4", "pushes_after_ready", "rerun_only_passes", "superseded_hosted_runs", "superseded_certifications"} {
		if value(t, metrics, k) != 1 {
			t.Fatalf("%s = %v", k, *metrics[k])
		}
	}
	if value(t, local, "cert_busy_refusals") != 1 || value(t, local, "cert_attempts") != 2 || legacy != 0 {
		t.Fatal(*local["cert_busy_refusals"], *local["cert_attempts"], legacy)
	}
}

func TestLeaseAndSessionEvidenceDoNotCountBackgroundWaitTwice(t *testing.T) {
	start := float64(evidenceStart(t))
	end := start + efficiencyReportWeek
	text, err := readText(filepath.Join(evidenceFixtures(), "leases.jsonl"), false)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := jsonLines[leaseEvent](text)
	if err != nil {
		t.Fatal(err)
	}
	identity, _ := fullPattern(`project(?:-\d+)?`)
	queue := leaseQueueMetrics([][]leaseEvent{rows}, identity, start, end)
	if value(t, queue, "lease_queue_hours") != 1.5 || value(t, queue, "lease_queue_hours_cancelled") != 0.5 {
		t.Fatal(*queue["lease_queue_hours"], *queue["lease_queue_hours_cancelled"])
	}
	metrics, err := sessionMetrics([]efficiencyLocalSession{{"supervisor", filepath.Join(evidenceFixtures(), "sessions.jsonl")}},
		map[string]bool{"supervisor": true}, start, end, 1800)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]float64{"supervisor_idle_hours_owner": 2, "supervisor_idle_hours_notification": 1,
		"blocking_question_hours": 0.5, "polling_hours.bash.gh_watch": 0} {
		if value(t, metrics, k) != want {
			t.Fatalf("%s = %v", k, *metrics[k])
		}
	}
	if math.Abs(value(t, metrics, "polling_hours")-120.0/3600) > 1e-7 {
		t.Fatal(*metrics["polling_hours"])
	}
}

func TestReportMarksMissingDataAndPartialWeek(t *testing.T) {
	start := evidenceStart(t)
	project, err := NewProject("sample", ProjectOpts{ReadConfig: false})
	if err != nil {
		t.Fatal(err)
	}
	info := efficiencyReportData(project, "2026-W48", start, start+120, metricValues{"cert_busy_refusals": num(0)},
		[]string{"No session evidence."}, metricValues{"cert_busy_refusals": num(3)}, nil, map[string]float64{"cert_busy_refusals": 1})
	if !info.PartialWeek || info.PreviousWeek != "2026-W47" {
		t.Fatalf("%+v", info)
	}
	row := info.Metrics.Rows["cert_busy_refusals"]
	if row.Delta == nil || *row.Delta != -3 || info.Metrics.Rows["blocking_question_hours"].Value != nil {
		t.Fatalf("%+v", info.Metrics)
	}
	text := info.markdown()
	for _, want := range []string{"busy/no-host refusals | 0 | 3 | -3 | 1 |", "Blocking question hours | — |"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in\n%s", want, text)
		}
	}
	w53, err := efficiencyReportBounds("2020-W53")
	if err != nil {
		t.Fatal(err)
	}
	if got := efficiencyReportWeekOf(w53 + efficiencyReportWeek); got != "2021-W01" {
		t.Fatal(got)
	}
	if _, err := efficiencyReportBounds("2021-W53"); err == nil {
		t.Fatal("accepted 2021-W53")
	}
	// Weeks 08 and 09 have leading zeros and must parse in decimal, not octal.
	for _, tc := range []struct {
		week string
		want int
	}{
		{"2026-W08", int(time.Date(2026, 2, 16, 0, 0, 0, 0, time.UTC).Unix())},
		{"2026-W09", int(time.Date(2026, 2, 23, 0, 0, 0, 0, time.UTC).Unix())},
	} {
		got, err := efficiencyReportBounds(tc.week)
		if err != nil {
			t.Fatalf("efficiencyReportBounds(%q): %v", tc.week, err)
		}
		if got != tc.want {
			t.Fatalf("efficiencyReportBounds(%q) = %d, want %d", tc.week, got, tc.want)
		}
		if roundtrip := efficiencyReportWeekOf(got); roundtrip != tc.week {
			t.Fatalf("efficiencyReportWeekOf(%d) = %q, want %q", got, roundtrip, tc.week)
		}
	}
}

func TestApiWindowSplitsAtCapAndReadsRemainingPages(t *testing.T) {
	start := evidenceStart(t)
	project, _ := NewProject("default", ProjectOpts{ReadConfig: false})
	api := &GitHub{Project: project}
	// Responses mirror Actions' 1,000-result search cap and 100-row pages.
	api.API = func(_ context.Context, path string, args ...string) ([]byte, error) {
		u, err := url.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		query := u.Query()
		parts := strings.Split(query.Get("created"), "..")
		b, _ := parseStamp(parts[0])
		e, _ := parseStamp(parts[1])
		page := func(total int, ids ...int) ([]byte, error) {
			rows := make([]map[string]int, len(ids))
			for i, id := range ids {
				rows[i] = map[string]int{"id": id}
			}
			return json.Marshal(map[string]any{"total_count": total, "workflow_runs": rows})
		}
		switch begin, end := int(b), int(e); {
		case begin == start && end == start+3:
			return page(1000)
		case begin == start && end == start+1:
			if query.Get("page") == "" || query.Get("page") == "1" {
				ids := make([]int, 100)
				for i := range ids {
					ids[i] = i
				}
				return page(101, ids...)
			}
			return page(101, 100)
		case begin == start+2 && end == start+3:
			return page(1, 101)
		}
		return nil, fmt.Errorf("unexpected query %v", query)
	}
	rows, err := api.Window(context.Background(), "actions/runs", "workflow_runs", "created", start, start+4, "")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := decodeRows[effRun](rows)
	if err != nil || len(runs) != 102 {
		t.Fatal(len(runs), err)
	}
	for i, run := range runs {
		if run.ID != int64(i) {
			t.Fatalf("row %d is run %d", i, run.ID)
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
		return &GitHub{Project: p, CollectFunc: func(int, int, map[int][]efficiencyCert) (metricValues, error) {
			return metricValues{"superseded_certifications": num(0)}, nil
		}}
	})
	Patch(t, &efficiencyReportLeases, func(context.Context, *Project, float64, float64) (metricValues, []string, error) {
		return metricValues{}, nil, nil
	})
	if err := efficiencyReportPublish(context.Background(), project, "2026-W48",
		efficiencyReportPublishOpts{SessionFile: sessionFile, Now: start + 120}); err != nil {
		t.Fatal(err)
	}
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
	var report efficiencyReport
	if err := state.ReadJSON(retained, &report); err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, report.Metrics.Rows["polling_hours"], `{"value": 2.5, "previous": 4, "delta": -1.5, "target_max": 1}`)
	if report.Metrics.Keys[0] != "merged_prs" {
		t.Fatal(report.Metrics.Keys)
	}
	page, err := efficiencyReportDashboardPage(project.Data)
	if err != nil || !strings.Contains(page, "<td>2.5</td><td>4</td><td>-1.5</td><td>1</td>") {
		t.Fatal(page, err)
	}
}
