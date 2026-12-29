package prcoord

// Publish weekly system-efficiency evidence for a configured PR project.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const efficiencyReportDoc = "Publish weekly system-efficiency evidence for a configured PR project."

func init() { registerCommand("report", efficiencyReportMain) }

const (
	efficiencyReportDay    = 86400
	efficiencyReportWeek   = 7 * efficiencyReportDay
	efficiencyReportSchema = 1
)

// efficiencyLabels names the standard metrics, in report order.
var efficiencyLabels = [][2]string{
	{"merged_prs", "Merged PRs"},
	{"review_rounds_p50", "Copilot review rounds per merged PR (p50)"},
	{"review_rounds_p90", "Copilot review rounds per merged PR (p90)"},
	{"review_prs_at_least_4", "Merged PRs with ≥4 Copilot rounds"},
	{"pushes_after_ready", "Observed pushes after first ready"},
	{"superseded_hosted_runs", "Superseded hosted runs"},
	{"superseded_certifications", "Superseded certifications"},
	{"cert_attempts", "Certification log attempts"},
	{"cert_busy_refusals", "Certification busy/no-host refusals"},
	{"lease_queue_hours", "Lease queue hours"},
	{"lease_queue_hours_started", "Lease queue hours (started)"},
	{"lease_queue_hours_cancelled", "Lease queue hours (cancelled)"},
	{"rerun_only_passes", "Rerun-only passes on merged heads"},
	{"supervisor_idle_gaps_owner", "Supervisor idle gaps ended by owner"},
	{"supervisor_idle_hours_owner", "Supervisor idle hours ended by owner"},
	{"supervisor_idle_gaps_notification", "Supervisor idle gaps ended by notification"},
	{"supervisor_idle_hours_notification", "Supervisor idle hours ended by notification"},
	{"polling_hours", "Model-attached polling hours"},
	{"blocking_question_hours", "Blocking question hours"},
}

func efficiencyLabel(key string) (string, bool) {
	for _, l := range efficiencyLabels {
		if l[0] == key {
			return l[1], true
		}
	}
	return "", false
}

var (
	sessionFieldRe = regexp.MustCompile(`\A(?:polling_hours(?:\.[a-z_]+(?:\.[a-z_]+)?)?|blocking_question_hours|` +
		`supervisor_idle_(?:gaps|hours)_(?:owner|notification))\z`)
	isoWeekRe = regexp.MustCompile(`\A([0-9]{4})-W([0-9]{2})\z`)
)

// ---- report model ----

// metricRow is one metric of a report.
type metricRow struct {
	Value     *float64 `json:"value"`
	Previous  *float64 `json:"previous"`
	Delta     *float64 `json:"delta"`
	TargetMax *float64 `json:"target_max"`
}

// metricRows are a report's metrics in report order (a JSON object).
type metricRows struct {
	Keys []string
	Rows map[string]metricRow
}

func (m metricRows) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range m.Keys {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(k)
		row, err := json.Marshal(m.Rows[k])
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(row)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (m *metricRows) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("metrics must be an object")
	}
	*m = metricRows{Rows: map[string]metricRow{}}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := tok.(string)
		var row metricRow
		if err := dec.Decode(&row); err != nil {
			return err
		}
		m.Keys = append(m.Keys, key)
		m.Rows[key] = row
	}
	return nil
}

// efficiencyReport is a published YYYY-Www.json report.
type efficiencyReport struct {
	Schema                int        `json:"schema"`
	Project               string     `json:"project"`
	Repository            string     `json:"repository"`
	Week                  string     `json:"week"`
	StartUTC              string     `json:"start_utc"`
	EndUTCExclusive       string     `json:"end_utc_exclusive"`
	PartialWeek           bool       `json:"partial_week"`
	PreviousWeek          string     `json:"previous_week"`
	Metrics               metricRows `json:"metrics"`
	CoverageNotes         []string   `json:"coverage_notes"`
	PreviousCoverageNotes []string   `json:"previous_coverage_notes"`
}

// ---- weeks ----

// efficiencyReportBounds is the UTC Monday 00:00 of an ISO week.
func efficiencyReportBounds(value string) (int, error) {
	m := isoWeekRe.FindStringSubmatch(value)
	if m == nil {
		return 0, errors.New("week must use YYYY-Www (ISO week)")
	}
	year, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, fmt.Errorf("year is out of range: %w", err)
	}
	week, err := strconv.Atoi(m[2])
	if err != nil {
		return 0, fmt.Errorf("invalid week: %w", err)
	}
	if year < 1 {
		return 0, fmt.Errorf("year is out of range: %d", year)
	}
	jan4 := time.Date(year, 1, 4, 0, 0, 0, 0, time.UTC)
	monday := jan4.AddDate(0, 0, -(int(jan4.Weekday())+6)%7+(week-1)*7)
	if y, w := monday.ISOWeek(); week < 1 || y != year || w != week {
		return 0, fmt.Errorf("invalid week: %d", week)
	}
	return int(monday.Unix()), nil
}

// efficiencyReportWeekOf is the ISO week (YYYY-Www) of a timestamp.
func efficiencyReportWeekOf(value int) string {
	year, week := time.Unix(int64(value), 0).UTC().ISOWeek()
	return fmt.Sprintf("%04d-W%02d", year, week)
}

// importedSessions reads a week's session aggregates from a supplied JSON
// file ("" means none).
func importedSessions(path, week string) (metricValues, error) {
	if path == "" {
		return metricValues{}, nil
	}
	var payload struct {
		Weeks map[string]json.RawMessage `json:"weeks"`
	}
	if err := state.ReadJSON(path, &payload); err != nil {
		return nil, err
	}
	if payload.Weeks == nil {
		return nil, fmt.Errorf("%s: no weeks", path)
	}
	out := metricValues{}
	raw, ok := payload.Weeks[week]
	if !ok {
		return out, nil
	}
	var rows map[string]float64
	err := json.Unmarshal(raw, &rows)
	for key, v := range rows {
		if !sessionFieldRe.MatchString(key) || v < 0 {
			err = errors.New("bad field")
		}
		out[key] = num(v)
	}
	if err != nil || rows == nil {
		return nil, fmt.Errorf("invalid session metrics for %s", week)
	}
	return out, nil
}

// Collectors (replaced in tests).
var (
	efficiencyReportLeases        = leaseEvidence
	efficiencyReportSessions      = sessionEvidence
	efficiencyReportNewGitHub     = func(p *Project) *GitHub { return &GitHub{Project: p} }
	efficiencyReportCertification = certificationEvidence
)

// efficiencyInputs gathers one week's metrics and coverage notes.
func efficiencyInputs(ctx context.Context, project *Project, github *GitHub, lo, hi int, override metricValues, supervisors []string) (metricValues, []string, error) {
	logdir := filepath.Join(project.Data, "logs")
	markers := append(slices.Clone(project.Cfg.Certification.BusyMarkers), "No available certification host", " is held by ")

	collectCtx, cancelCollect := context.WithCancel(ctx)
	defer cancelCollect()

	var (
		local        metricValues
		legacy       int
		haveLogs     bool
		certErr      error
		gh           metricValues
		missingDelta int
		ghErr        error

		queue      metricValues
		queueNotes []string
		queueErr   error

		copilot      metricValues
		sessionNotes []string
		sessErr      error
	)

	var wg sync.WaitGroup
	// Branch 1: local certification logs -> GitHub collection (depends on certs).
	wg.Go(func() {
		var certs map[int][]efficiencyCert
		if reflect.ValueOf(efficiencyReportCertification).Pointer() == reflect.ValueOf(certificationEvidence).Pointer() {
			certs, local, legacy, certErr = certificationEvidenceContext(collectCtx, logdir, float64(lo), float64(hi), markers)
		} else {
			certs, local, legacy, certErr = efficiencyReportCertification(logdir, float64(lo), float64(hi), markers)
		}
		if certErr != nil {
			cancelCollect()
			return
		}
		haveLogs = Exists(logdir)
		missing := github.MissingAttempts
		gh, ghErr = github.Collect(collectCtx, lo, hi, certs)
		if ghErr != nil {
			cancelCollect()
			return
		}
		missingDelta = github.MissingAttempts - missing
	})
	// Branch 2: lease queue evidence (independent of certification logs and GitHub).
	wg.Go(func() {
		queue, queueNotes, queueErr = efficiencyReportLeases(collectCtx, project, float64(lo), float64(hi))
		if queueErr != nil {
			cancelCollect()
		}
	})
	// Branch 3: Copilot session evidence (independent of certification logs, GitHub, and leases).
	wg.Go(func() {
		copilot, sessionNotes, sessErr = efficiencyReportSessions(collectCtx, project, float64(lo), float64(hi), supervisors)
		if sessErr != nil {
			cancelCollect()
		}
	})
	wg.Wait()

	if err := firstPoolErr(ctx, certErr, ghErr, queueErr, sessErr); err != nil {
		return nil, nil, err
	}

	notes := []string{}
	if !haveLogs {
		notes = append(notes, "Certification logs unavailable.")
		local = metricValues{}
	}
	if legacy != 0 {
		notes = append(notes, fmt.Sprintf("%d legacy certification exits dated by their file's last pre-upgrade modification time.", legacy))
	}
	metrics := maps.Clone(gh)
	if !haveLogs {
		metrics["superseded_certifications"] = nil
	}
	if missingDelta > 0 {
		notes = append(notes, fmt.Sprintf("%d earlier Actions attempts were missing; rerun-only passes are a lower bound.", missingDelta))
	}
	notes = append(append(notes, queueNotes...), sessionNotes...)
	if len(override) > 0 {
		notes = append(notes, "Supplied session metrics override matching local metrics.")
	}
	for _, m := range []metricValues{local, queue, copilot, override} {
		maps.Copy(metrics, m)
	}
	return metrics, notes, nil
}

// efficiencyReportData builds the published report.
func efficiencyReportData(project *Project, week string, lo, hi int, metrics metricValues, notes []string,
	previous metricValues, priorNotes []string, targets map[string]float64) efficiencyReport {
	rows := metricRows{Rows: map[string]metricRow{}}
	for _, l := range efficiencyLabels {
		rows.Keys = append(rows.Keys, l[0])
	}
	extra := map[string]bool{}
	for _, keys := range [][]string{slices.Collect(maps.Keys(metrics)), slices.Collect(maps.Keys(previous)), slices.Collect(maps.Keys(targets))} {
		for _, k := range keys {
			if _, ok := efficiencyLabel(k); !ok {
				extra[k] = true
			}
		}
	}
	rows.Keys = append(rows.Keys, slices.Sorted(maps.Keys(extra))...)
	for _, k := range rows.Keys {
		row := metricRow{Value: metrics[k], Previous: previous[k]}
		if row.Value != nil && row.Previous != nil {
			row.Delta = num(roundTo(*row.Value-*row.Previous, 6))
		}
		if t, ok := targets[k]; ok {
			row.TargetMax = num(t)
		}
		rows.Rows[k] = row
	}
	return efficiencyReport{
		Schema: efficiencyReportSchema, Project: project.Name, Repository: project.Repo, Week: week,
		StartUTC: isoUTC(float64(lo)), EndUTCExclusive: isoUTC(float64(hi)),
		PartialWeek: hi < lo+efficiencyReportWeek, PreviousWeek: efficiencyReportWeekOf(lo - efficiencyReportWeek),
		Metrics: rows, CoverageNotes: append([]string{}, notes...), PreviousCoverageNotes: append([]string{}, priorNotes...),
	}
}

// formatMetric is a value with at most three decimals, or "—".
func formatMetric(value *float64) string {
	if value == nil {
		return "—"
	}
	s := FormatFloat(*value, 3)
	return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}

// tableRows lists (label, value, previous, delta, target) per metric.
func (r *efficiencyReport) tableRows() [][]string {
	var out [][]string
	for _, key := range r.Metrics.Keys {
		row := r.Metrics.Rows[key]
		label, ok := efficiencyLabel(key)
		if !ok {
			label = "Polling hours: " + strings.TrimPrefix(key, "polling_hours.")
		}
		out = append(out, []string{label, formatMetric(row.Value), formatMetric(row.Previous), formatMetric(row.Delta), formatMetric(row.TargetMax)})
	}
	return out
}

// efficiencyReportDashboardPage renders the newest retained report.
func efficiencyReportDashboardPage(data string) (string, error) {
	prefix := `<!doctype html><html lang="en"><meta charset="utf-8">` +
		`<title>System efficiency</title><nav><a href="/">PR backlog</a></nav>` +
		"<h1>System efficiency</h1>"
	files, err := globPaths(filepath.Join(data, "efficiency"), "????-W??.json")
	if err != nil {
		return "", err
	}
	for _, file := range slices.Backward(files) {
		var report efficiencyReport
		if err := state.ReadJSON(file, &report); err != nil {
			return "", err
		}
		if report.Schema != efficiencyReportSchema {
			continue
		}
		var rows, notes strings.Builder
		for _, cells := range report.tableRows() {
			rows.WriteString("<tr>" + `<th scope="row">` + html.EscapeString(cells[0]) + "</th>")
			for _, cell := range cells[1:] {
				rows.WriteString("<td>" + html.EscapeString(cell) + "</td>")
			}
			rows.WriteString("</tr>")
		}
		partial := ""
		if report.PartialWeek {
			partial = " (current week is partial)"
		}
		for _, note := range report.CoverageNotes {
			notes.WriteString("<li>" + html.EscapeString(note) + "</li>")
		}
		return prefix + "<p>" + html.EscapeString(report.Week) + " vs. " + html.EscapeString(report.PreviousWeek) +
			partial + "</p><table><thead><tr><th scope='col'>Metric</th>" +
			"<th scope='col'>This week</th><th scope='col'>Previous</th>" +
			"<th scope='col'>Change</th><th scope='col'>Max target</th></tr></thead>" +
			"<tbody>" + rows.String() + "</tbody></table><h2>Coverage</h2>" +
			"<p>— means unavailable or no eligible sample.</p><ul>" + notes.String() + "</ul></html>", nil
	}
	return prefix + "<p>No weekly efficiency report has been published.</p></html>", nil
}

// markdown renders the report as Markdown.
func (r *efficiencyReport) markdown() string {
	out := []string{
		"# " + r.Project + " system efficiency · " + r.Week,
		"",
		"UTC window: " + r.StartUTC + " to " + r.EndUTCExclusive + " (exclusive).",
		"Comparison: " + r.PreviousWeek + " (full week).",
	}
	if r.PartialWeek {
		out = append(out, "This week is in progress; totals are not directly comparable.")
	}
	out = append(out, "", "| Metric | This week | Previous | Change | Max target |", "| --- | ---: | ---: | ---: | ---: |")
	for _, row := range r.tableRows() {
		out = append(out, "| "+strings.Join(row, " | ")+" |")
	}
	out = append(out, "", "## Coverage", "", "— means unavailable or no eligible sample.")
	for _, note := range r.CoverageNotes {
		out = append(out, "- "+note)
	}
	for _, note := range r.PreviousCoverageNotes {
		out = append(out, "- Previous week: "+note)
	}
	return strings.Join(out, "\n") + "\n"
}

// efficiencyReportPublishOpts are the options of one publication.
type efficiencyReportPublishOpts struct {
	OutputDir, SessionFile string // "" when not given
	Supervisors            []string
	Now                    int // Unix seconds
}

// efficiencyReportPublish computes and writes one week's report.
func efficiencyReportPublish(ctx context.Context, project *Project, week string, o efficiencyReportPublishOpts) error {
	lo, err := efficiencyReportBounds(week)
	if err != nil {
		return err
	}
	hi := min(o.Now+1, lo+efficiencyReportWeek)
	if hi <= lo {
		return errors.New("cannot report a future week")
	}
	eff := &project.Cfg.Efficiency
	for key, v := range eff.Targets {
		if _, ok := efficiencyLabel(key); (!ok && !sessionFieldRe.MatchString(key)) || !(v >= 0) || math.IsInf(v, 0) {
			return errors.New("efficiency.targets must use report metric names and nonnegative numbers")
		}
	}
	sessionFile := cmp.Or(o.SessionFile, eff.SessionMetricsFile)
	if sessionFile != "" {
		sessionFile = expandUser(sessionFile)
	}
	directory := filepath.Join(project.Data, "efficiency")
	github := efficiencyReportNewGitHub(project)
	override, err := importedSessions(sessionFile, week)
	if err != nil {
		return err
	}
	metrics, notes, err := efficiencyInputs(ctx, project, github, lo, hi, override, o.Supervisors)
	if err != nil {
		return err
	}
	priorWeek := efficiencyReportWeekOf(lo - efficiencyReportWeek)
	var cached efficiencyReport
	if err := state.ReadJSON(filepath.Join(directory, priorWeek+".json"), &cached); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var previous metricValues
	var priorNotes []string
	if cached.Schema == efficiencyReportSchema && cached.Repository == project.Repo && cached.Project == project.Name &&
		cached.Week == priorWeek && !cached.PartialWeek && sessionFile == "" && len(o.Supervisors) == 0 {
		previous = metricValues{}
		for k, row := range cached.Metrics.Rows {
			previous[k] = row.Value
		}
		priorNotes = cached.CoverageNotes
	} else {
		priorOverride, err := importedSessions(sessionFile, priorWeek)
		if err != nil {
			return err
		}
		if previous, priorNotes, err = efficiencyInputs(ctx, project, github, lo-efficiencyReportWeek, lo, priorOverride, o.Supervisors); err != nil {
			return err
		}
	}
	report := efficiencyReportData(project, week, lo, hi, metrics, notes, previous, priorNotes, eff.Targets)
	destinations := map[string]bool{filepath.Clean(directory): true}
	if configured := eff.RepoReportDir; configured != "" {
		checkout := Resolve(project.Checkout) // e.g. /var -> /private/var on macOS
		dest := Resolve(joinPath(checkout, configured))
		if rel, ok := relativeInside(dest, checkout); !ok || rel == "" {
			return errors.New("efficiency.repo_report_dir must be inside the project checkout")
		}
		destinations[dest] = true
	}
	if o.OutputDir != "" {
		destinations[Resolve(expandUser(o.OutputDir))] = true
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	for _, dest := range slices.Sorted(maps.Keys(destinations)) {
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return err
		}
		if err := state.WriteFileAtomic(filepath.Join(dest, week+".md"), []byte(report.markdown())); err != nil {
			return err
		}
		if err := state.WriteFileAtomic(filepath.Join(dest, week+".json"), append(raw, '\n')); err != nil {
			return err
		}
		fmt.Fprintln(app.Stdout, filepath.Join(dest, week+".md"))
	}
	flushStdout()
	return nil
}

// efficiencyReportMain is the `report` command.
func efficiencyReportMain(args []string) int {
	cl := newCommandLine("report", "", efficiencyReportDoc)
	weekFlag := cl.String("week", "", "ISO week `YYYY-Www` (default: current UTC week)")
	weekly := cl.Bool("weekly", false, "publish last complete week when due; retry hourly")
	outputDir := cl.String("output-dir", "", "also write a copy here")
	sessionMetrics := cl.String("session-metrics", "", "override local session aggregates from JSON `file`")
	var supervisorSessions stringList
	cl.Var(&supervisorSessions, "supervisor-session", "also classify idle gaps for this local Copilot session `ID` (repeatable)")
	_, err := cl.Parse(args)
	if err == nil && *weekFlag != "" && *weekly {
		err = usagef("--week and --weekly are mutually exclusive")
	}
	if err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	for {
		now := int(UnixNow())
		week := *weekFlag
		if week == "" {
			offset := 0
			if *weekly {
				offset = efficiencyReportWeek
			}
			week = efficiencyReportWeekOf(now - offset)
		}
		err := publishWeek(ctx, week, *weekly, efficiencyReportPublishOpts{
			OutputDir: *outputDir, SessionFile: *sessionMetrics, Supervisors: supervisorSessions, Now: now})
		if err != nil && (!*weekly || ctx.Err() != nil) {
			return commandFailed(ctx, err)
		}
		if err != nil {
			fmt.Fprintf(app.Stderr, "weekly efficiency report: %v\n", err)
		}
		if !*weekly {
			return 0
		}
		if err := sleepContext(ctx, time.Hour); err != nil {
			return commandFailed(ctx, err)
		}
	}
}

// publishWeek publishes a week's report under the report lock; weekly
// skips a week already published complete.
func publishWeek(ctx context.Context, week string, weekly bool, o efficiencyReportPublishOpts) error {
	release, err := lockFile(filepath.Join(P.Data, "locks", "efficiency-report.lock"), false)
	if err != nil {
		return err
	}
	defer release()
	if weekly {
		var existing struct {
			PartialWeek *bool `json:"partial_week"`
		}
		err := state.ReadJSON(filepath.Join(P.Data, "efficiency", week+".json"), &existing)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if existing.PartialWeek != nil && !*existing.PartialWeek {
			return nil
		}
	}
	return efficiencyReportPublish(ctx, P, week, o)
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("efficiency/*.json")
