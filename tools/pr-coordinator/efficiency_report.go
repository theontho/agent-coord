package main

// Publish weekly system-efficiency evidence for a configured PR project.

import (
	"flag"
	"fmt"
	"html"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const efficiencyReportDoc = "Publish weekly system-efficiency evidence for a configured PR project."

func init() { registerCommand("report", efficiencyReportMain) }

const (
	efficiencyReportDay    = 86400
	efficiencyReportWeek   = 7 * efficiencyReportDay
	efficiencyReportSchema = 1
)

// efficiencyReportLabels names the standard metrics, in report order.
var efficiencyReportLabels = NewMap(
	"merged_prs", "Merged PRs",
	"review_rounds_p50", "Copilot review rounds per merged PR (p50)",
	"review_rounds_p90", "Copilot review rounds per merged PR (p90)",
	"review_prs_at_least_4", "Merged PRs with ≥4 Copilot rounds",
	"pushes_after_ready", "Observed pushes after first ready",
	"superseded_hosted_runs", "Superseded hosted runs",
	"superseded_certifications", "Superseded certifications",
	"cert_attempts", "Certification log attempts",
	"cert_busy_refusals", "Certification busy/no-host refusals",
	"lease_queue_hours", "Lease queue hours",
	"lease_queue_hours_started", "Lease queue hours (started)",
	"lease_queue_hours_cancelled", "Lease queue hours (cancelled)",
	"rerun_only_passes", "Rerun-only passes on merged heads",
	"supervisor_idle_gaps_owner", "Supervisor idle gaps ended by owner",
	"supervisor_idle_hours_owner", "Supervisor idle hours ended by owner",
	"supervisor_idle_gaps_notification", "Supervisor idle gaps ended by notification",
	"supervisor_idle_hours_notification", "Supervisor idle hours ended by notification",
	"polling_hours", "Model-attached polling hours",
	"blocking_question_hours", "Blocking question hours",
)

const efficiencyReportSessionField = `(?:polling_hours(?:\.[a-z_]+(?:\.[a-z_]+)?)?|blocking_question_hours|` +
	`supervisor_idle_(?:gaps|hours)_(?:owner|notification))`

// efficiencyReportBounds is the UTC Monday 00:00 of an ISO week.
func efficiencyReportBounds(value string) int {
	if evidenceFull(`[0-9]{4}-W[0-9]{2}`, value) == nil {
		panic(ValueError("week must use YYYY-Www (ISO week)"))
	}
	parts := strings.SplitN(value, "-W", 2)
	year, week := parseInt(parts[0]), parseInt(parts[1])
	if year < 1 || year > 9999 {
		panic(ValueError(fmt.Sprintf("Year is out of range: %d", year)))
	}
	jan4 := time.Date(year, 1, 4, 0, 0, 0, 0, time.UTC)
	firstWeekday := int(time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC).Weekday()+6)%7 + 1
	if week < 1 || week > 52 {
		leap := year%4 == 0 && (year%100 != 0 || year%400 == 0)
		if !(week == 53 && (firstWeekday == 4 || (firstWeekday == 3 && leap))) {
			panic(ValueError(fmt.Sprintf("Invalid week: %d", week)))
		}
	}
	monday := jan4.AddDate(0, 0, -(int(jan4.Weekday())+6)%7+(week-1)*7)
	return int(monday.Unix())
}

// efficiencyReportWeekOf is the ISO week (YYYY-Www) of a timestamp.
func efficiencyReportWeekOf(value int) string {
	year, week := time.Unix(int64(value), 0).UTC().ISOWeek()
	return fmt.Sprintf("%04d-W%02d", year, week)
}

// efficiencyReportNumeric is a finite, nonnegative int or float.
func efficiencyReportNumeric(value any) bool {
	switch x := value.(type) {
	case int:
		return x >= 0
	case float64:
		return !math.IsInf(x, 0) && !math.IsNaN(x) && x >= 0
	}
	return false
}

// efficiencyReportImportedSessions reads a week's session aggregates from a
// supplied JSON file ("" means none).
func efficiencyReportImportedSessions(path, week string) *Map {
	if path == "" {
		return NewMap()
	}
	text := ReadText(path)
	if !evidenceUTF8Valid(text) {
		panic(&PyErr{Type: "UnicodeDecodeError", Msg: "'utf-8' codec can't decode bytes in " + strconv.Quote(path)})
	}
	payload, err := JSONLoadsString(text)
	if err != nil {
		panic(err)
	}
	raw := evidenceAsMap(Idx(payload, "weeks")).GetOr(week, NewMap())
	rows, ok := raw.(*Map)
	valid := ok
	if ok {
		for _, key := range rows.Keys() {
			if evidenceFull(efficiencyReportSessionField, key) == nil || !efficiencyReportNumeric(rows.Get(key)) {
				valid = false
			}
		}
	}
	if !valid {
		panic(ValueError("invalid session metrics for " + week))
	}
	return rows
}

// Patchable collectors (mock.patch("efficiency_report.leases") etc.).
var (
	efficiencyReportLeases        = efficiencyLocalLeases
	efficiencyReportSessions      = efficiencyLocalSessions
	efficiencyReportCertification = efficiencyLocalCertification
	efficiencyReportSleep         = func(d time.Duration) { app.Clock.Sleep(d) }
	efficiencyReportNow           = func() int { return int(UnixNow()) }
)

// efficiencyReportInputs gathers one week's metrics and coverage notes.
func efficiencyReportInputs(project *Project, github *GitHub, lo, hi int, override *Map, supervisors []string) (*Map, []string) {
	notes := []string{}
	logdir := filepath.Join(project.Data, "logs")
	markers := []string{}
	for _, m := range evidenceIter(project.Get("certification", "busy_markers", []any{})) {
		markers = append(markers, evidenceStr(m))
	}
	markers = append(markers, "No available certification host", " is held by ")
	certs, local, legacy := efficiencyReportCertification(logdir, float64(lo), float64(hi), markers)
	if !Exists(logdir) {
		notes = append(notes, "Certification logs unavailable.")
		local = NewMap()
	}
	if legacy != 0 {
		notes = append(notes, fmt.Sprintf("%d legacy certification exits dated by their file's last pre-upgrade modification time.", legacy))
	}
	missing := github.MissingAttempts
	gh := github.Collect(lo, hi, certs).Copy()
	if !Exists(logdir) {
		gh.Set("superseded_certifications", nil)
	}
	if github.MissingAttempts > missing {
		notes = append(notes, fmt.Sprintf("%d earlier Actions attempts were missing; rerun-only passes are a lower bound.", github.MissingAttempts-missing))
	}
	queue, queueNotes := efficiencyReportLeases(project, float64(lo), float64(hi))
	copilot, sessionNotes := efficiencyReportSessions(project, float64(lo), float64(hi), supervisors)
	notes = append(notes, queueNotes...)
	notes = append(notes, sessionNotes...)
	if override.Len() > 0 {
		notes = append(notes, "Supplied session metrics override matching local metrics.")
	}
	return gh.Update(local).Update(queue).Update(copilot).Update(override), notes
}

// efficiencyReportReportData builds the published report.
func efficiencyReportReportData(project *Project, week string, lo, hi int, metrics *Map, notes []string, previous *Map, priorNotes []string, targets *Map) *Map {
	extra := map[string]bool{}
	for _, m := range []*Map{metrics, previous, targets} {
		for _, k := range m.Keys() {
			extra[k] = true
		}
	}
	sortedExtra := make([]string, 0, len(extra))
	for k := range extra {
		sortedExtra = append(sortedExtra, k)
	}
	sort.Strings(sortedExtra)
	names := NewMap()
	for _, k := range append(efficiencyReportLabels.Keys(), sortedExtra...) {
		names.SetDefault(k, nil)
	}
	rows := NewMap()
	for _, k := range names.Keys() {
		value, prior := metrics.Get(k), previous.Get(k)
		var delta any
		if value != nil && prior != nil {
			delta = evidenceRound(evidenceSub(value, prior), 6)
		}
		rows.Set(k, NewMap("value", value, "previous", prior, "delta", delta, "target_max", targets.Get(k)))
	}
	if notes == nil {
		notes = []string{}
	}
	if priorNotes == nil {
		priorNotes = []string{}
	}
	return NewMap(
		"schema", efficiencyReportSchema,
		"project", project.Name,
		"repository", project.Repo,
		"week", week,
		"start_utc", efficiencyGithubIso(float64(lo)),
		"end_utc_exclusive", efficiencyGithubIso(float64(hi)),
		"partial_week", hi < lo+efficiencyReportWeek,
		"previous_week", efficiencyReportWeekOf(lo-efficiencyReportWeek),
		"metrics", rows,
		"coverage_notes", ToAny(notes),
		"previous_coverage_notes", ToAny(priorNotes),
	)
}

// efficiencyReportFormatValue is f"{value:.3f}" without trailing zeros, or "—".
func efficiencyReportFormatValue(value any) string {
	if value == nil {
		return "—"
	}
	s := FormatFloat(evidenceFloat(value), 3)
	return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}

// efficiencyReportTableRows yields (label, value, previous, delta, target).
func efficiencyReportTableRows(report *Map) [][]string {
	metrics := IdxMap(report, "metrics")
	var out [][]string
	for _, key := range metrics.Keys() {
		row := metrics.Get(key)
		label := Str(efficiencyReportLabels.GetOr(key, "Polling hours: "+strings.TrimPrefix(key, "polling_hours.")))
		cells := []string{label}
		for _, col := range []string{"value", "previous", "delta", "target_max"} {
			cells = append(cells, efficiencyReportFormatValue(Idx(row, col)))
		}
		out = append(out, cells)
	}
	return out
}

// efficiencyReportDashboardPage renders the newest retained report.
func efficiencyReportDashboardPage(data string) string {
	prefix := `<!doctype html><html lang="en"><meta charset="utf-8">` +
		`<title>System efficiency</title><nav><a href="/">PR backlog</a></nav>` +
		"<h1>System efficiency</h1>"
	files := evidenceGlob(filepath.Join(data, "efficiency"), "????-W??.json")
	for i := len(files) - 1; i >= 0; i-- {
		report := evidenceAsMap(Load(files[i], NewMap()))
		if !JSONEqual(report.Get("schema"), efficiencyReportSchema) {
			continue
		}
		var rows strings.Builder
		for _, cells := range efficiencyReportTableRows(report) {
			rows.WriteString("<tr>" + `<th scope="row">` + html.EscapeString(cells[0]) + "</th>")
			for _, cell := range cells[1:] {
				rows.WriteString("<td>" + html.EscapeString(cell) + "</td>")
			}
			rows.WriteString("</tr>")
		}
		partial := ""
		if Truthy(Idx(report, "partial_week")) {
			partial = " (current week is partial)"
		}
		var notes strings.Builder
		for _, note := range evidenceIter(Idx(report, "coverage_notes")) {
			notes.WriteString("<li>" + html.EscapeString(evidenceStr(note)) + "</li>")
		}
		return prefix + "<p>" + html.EscapeString(evidenceStr(Idx(report, "week"))) + " vs. " + html.EscapeString(evidenceStr(Idx(report, "previous_week"))) +
			partial + "</p><table><thead><tr><th scope='col'>Metric</th>" +
			"<th scope='col'>This week</th><th scope='col'>Previous</th>" +
			"<th scope='col'>Change</th><th scope='col'>Max target</th></tr></thead>" +
			"<tbody>" + rows.String() + "</tbody></table><h2>Coverage</h2>" +
			"<p>— means unavailable or no eligible sample.</p><ul>" + notes.String() + "</ul></html>"
	}
	return prefix + "<p>No weekly efficiency report has been published.</p></html>"
}

// efficiencyReportMarkdown renders the report as Markdown.
func efficiencyReportMarkdown(report *Map) string {
	result := []string{
		"# " + Str(Idx(report, "project")) + " system efficiency · " + Str(Idx(report, "week")),
		"",
		"UTC window: " + Str(Idx(report, "start_utc")) + " to " + Str(Idx(report, "end_utc_exclusive")) + " (exclusive).",
		"Comparison: " + Str(Idx(report, "previous_week")) + " (full week).",
	}
	if Truthy(Idx(report, "partial_week")) {
		result = append(result, "This week is in progress; totals are not directly comparable.")
	}
	result = append(result, "", "| Metric | This week | Previous | Change | Max target |", "| --- | ---: | ---: | ---: | ---: |")
	for _, row := range efficiencyReportTableRows(report) {
		result = append(result, "| "+strings.Join(row, " | ")+" |")
	}
	result = append(result, "", "## Coverage", "", "— means unavailable or no eligible sample.")
	for _, note := range evidenceIter(Idx(report, "coverage_notes")) {
		result = append(result, "- "+Str(note))
	}
	for _, note := range evidenceIter(Idx(report, "previous_coverage_notes")) {
		result = append(result, "- Previous week: "+Str(note))
	}
	return strings.Join(result, "\n") + "\n"
}

// efficiencyReportPublishOpts are publish()'s optional arguments. Paths are
// "" when not given; Now is nil for the current time.
type efficiencyReportPublishOpts struct {
	OutputDir, SessionFile string
	OutputSet, SessionSet  bool
	Supervisors            []string
	Now                    *int
}

// efficiencyReportPublish computes and writes one week's report.
func efficiencyReportPublish(project *Project, week string, o efficiencyReportPublishOpts) {
	now := efficiencyReportNow()
	if o.Now != nil {
		now = *o.Now
	}
	lo := efficiencyReportBounds(week)
	hi := now + 1
	if lo+efficiencyReportWeek < hi {
		hi = lo + efficiencyReportWeek
	}
	if hi <= lo {
		panic(ValueError("cannot report a future week"))
	}
	targets := evidenceAsMap(project.Get("efficiency", "targets", NewMap()))
	for _, key := range targets.Keys() {
		if (!efficiencyReportLabels.Has(key) && evidenceFull(efficiencyReportSessionField, key) == nil) || !efficiencyReportNumeric(targets.Get(key)) {
			panic(ValueError("efficiency.targets must use report metric names and nonnegative numbers"))
		}
	}
	sessionFile := ""
	if o.SessionSet {
		sessionFile = expandUser(evidencePathStr(o.SessionFile))
	} else if configured := project.Get("efficiency", "session_metrics_file", nil); Truthy(configured) {
		sessionFile = expandUser(evidencePathStr(Str(configured)))
	}
	directory := filepath.Join(project.Data, "efficiency")
	github := NewGitHub(project)
	if efficiencyReportNewGitHub != nil {
		github = efficiencyReportNewGitHub(project)
	}
	metrics, notes := efficiencyReportInputs(project, github, lo, hi, efficiencyReportImportedSessions(sessionFile, week), o.Supervisors)
	priorWeek := efficiencyReportWeekOf(lo - efficiencyReportWeek)
	cached := evidenceAsMap(Load(filepath.Join(directory, priorWeek+".json"), NewMap()))
	var previous *Map
	var priorNotes []string
	if JSONEqual(cached.Get("schema"), efficiencyReportSchema) && JSONEqual(cached.Get("repository"), project.Repo) &&
		JSONEqual(cached.Get("project"), project.Name) && JSONEqual(cached.Get("week"), priorWeek) &&
		!Truthy(Idx(cached, "partial_week")) && sessionFile == "" && len(o.Supervisors) == 0 {
		previous = NewMap()
		cachedMetrics := IdxMap(cached, "metrics")
		for _, key := range cachedMetrics.Keys() {
			previous.Set(key, Idx(cachedMetrics.Get(key), "value"))
		}
		for _, n := range evidenceIter(Idx(cached, "coverage_notes")) {
			priorNotes = append(priorNotes, evidenceStr(n))
		}
	} else {
		previous, priorNotes = efficiencyReportInputs(project, github, lo-efficiencyReportWeek, lo,
			efficiencyReportImportedSessions(sessionFile, priorWeek), o.Supervisors)
	}
	info := efficiencyReportReportData(project, week, lo, hi, metrics, notes, previous, priorNotes, targets)
	destinations := map[string]bool{filepath.Clean(directory): true}
	if configured := project.Get("efficiency", "repo_report_dir", nil); Truthy(configured) {
		checkout := Resolve(project.Checkout) // e.g. /var -> /private/var on macOS
		dest := Resolve(evidenceJoin(checkout, Str(configured)))
		if _, ok := evidenceRelative(dest, checkout); !ok || dest == checkout {
			panic(ValueError("efficiency.repo_report_dir must be inside the project checkout"))
		}
		destinations[dest] = true
	}
	if o.OutputSet {
		destinations[Resolve(expandUser(evidencePathStr(o.OutputDir)))] = true
	}
	var sorted []string
	for d := range destinations {
		sorted = append(sorted, d)
	}
	sort.Slice(sorted, func(i, j int) bool { return evidencePathLess(sorted[i], sorted[j]) })
	for _, dest := range sorted {
		MkdirMode(dest, 0o700, true, true)
		AtomicText(filepath.Join(dest, week+".md"), efficiencyReportMarkdown(info))
		evidenceCheckFinite(info)
		AtomicText(filepath.Join(dest, week+".json"), JSONIndent(info, 2)+"\n")
		fmt.Fprintln(app.Stdout, filepath.Join(dest, week+".md"))
		flushStdout()
	}
}

// efficiencyReportNewGitHub is patchable (GitHub(project)).
var efficiencyReportNewGitHub func(*Project) *GitHub

// evidencePathStr is str(Path(s)) ("" becomes ".").
func evidencePathStr(s string) string {
	if s == "" {
		return "."
	}
	return s
}

// evidenceCheckFinite is json.dumps(allow_nan=False)'s check.
func evidenceCheckFinite(v any) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			panic(ValueError("Out of range float values are not JSON compliant: " + Str(x)))
		}
	case []any:
		for _, item := range x {
			evidenceCheckFinite(item)
		}
	case *Map:
		for _, item := range x.Values() {
			evidenceCheckFinite(item)
		}
	}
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
	set := map[string]bool{}
	cl.Visit(func(f *flag.Flag) { set[f.Name] = true })
	supervisors := []string(supervisorSessions)
	if supervisors == nil {
		supervisors = []string{}
	}
	for {
		now := efficiencyReportNow()
		week := *weekFlag
		if week == "" {
			offset := 0
			if *weekly {
				offset = efficiencyReportWeek
			}
			week = efficiencyReportWeekOf(now - offset)
		}
		exc := Try(func() {
			WithLock("efficiency-report.lock", false, "", func() {
				existing := evidenceAsMap(Load(filepath.Join(P.Data, "efficiency", week+".json"), NewMap()))
				if !*weekly || Truthy(existing.GetOr("partial_week", true)) {
					efficiencyReportPublish(P, week, efficiencyReportPublishOpts{
						OutputDir: *outputDir, OutputSet: set["output-dir"],
						SessionFile: *sessionMetrics, SessionSet: set["session-metrics"],
						Supervisors: supervisors, Now: &now,
					})
				}
			})
		}, "OSError", "ValueError", "KeyError", "SubprocessError")
		if exc != nil {
			if !*weekly {
				panic(exc)
			}
			fmt.Fprintf(app.Stderr, "weekly efficiency report: %s\n", exc.Msg)
		}
		if !*weekly {
			return 0
		}
		efficiencyReportSleep(3600 * time.Second)
	}
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("efficiency/*.json")
