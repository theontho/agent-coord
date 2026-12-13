package main

// Offline, self-contained CI inventory for the coordinator dashboard
// (tests_page.py).

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
)

// testsPageEsc is html.escape(str(value)).
func testsPageEsc(v any) string { return HTMLEscape(PyStr(v)) }

// testsPageShow is f"{value:,.2f}" without trailing zeros, or "—".
func testsPageShow(v any) string {
	if v == nil {
		return "—"
	}
	s := evidenceFormatGrouped(evidenceFloat(v), 2)
	return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}

// evidenceFormatGrouped is f"{x:,.Nf}".
func evidenceFormatGrouped(x float64, prec int) string {
	if math.IsNaN(x) {
		return "nan"
	}
	if math.IsInf(x, 1) {
		return "inf"
	}
	if math.IsInf(x, -1) {
		return "-inf"
	}
	s := strconv.FormatFloat(x, 'f', prec, 64)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	intPart, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if prec > 0 {
		return sign + b.String() + "." + frac
	}
	return sign + b.String()
}

// evidenceComma is f"{n:,}".
func evidenceComma(v any) string {
	switch x := v.(type) {
	case int:
		return Thousands(x)
	case bool:
		if x {
			return "1"
		}
		return "0"
	case float64:
		r := PyFloatRepr(x)
		if strings.ContainsAny(r, "en") {
			return r
		}
		intPart, frac, _ := strings.Cut(r, ".")
		n, _ := strconv.Atoi(intPart)
		g := Thousands(n)
		if intPart == "-0" {
			g = "-0"
		}
		return g + "." + frac
	}
	panic(ValueError("Cannot specify ',' with 's'."))
}

// testsPageTable renders an accessible scrolling table.
func testsPageTable(title string, headers []string, rows [][]string) string {
	if len(rows) == 0 {
		return `<p class="empty">No observations in this snapshot.</p>`
	}
	var header, body strings.Builder
	for _, h := range headers {
		header.WriteString(`<th scope="col">` + testsPageEsc(h) + `</th>`)
	}
	for _, row := range rows {
		body.WriteString(`<tr><th scope="row">` + row[0] + `</th>`)
		for _, cell := range row[1:] {
			body.WriteString("<td>" + cell + "</td>")
		}
		body.WriteString("</tr>")
	}
	return `<div class="scroll" tabindex="0" role="region" aria-label="` + testsPageEsc(title) + `"><table><thead><tr>` +
		header.String() + `</tr></thead><tbody>` + body.String() + `</tbody></table></div>`
}

// testsPageStageOverview lists stages with the workflows that run in each.
func testsPageStageOverview(spec *Map) string {
	var lines strings.Builder
	highlights := evidenceAsMap(P.Get("tests", "stage_highlights", NewMap()))
	stages := testsPolicyStages()
	details := testsPolicyDetails()
	for _, key := range stages.Keys() {
		if key == "other" {
			continue
		}
		title, desc := Idx(stages, key, 0), Idx(stages, key, 1)
		var workflows strings.Builder
		for _, file := range testsPolicyStageWorkflows(spec, key) {
			jobs := []string{}
			for _, j := range evidenceIter(Idx(spec, file, "jobs")) {
				jobs = append(jobs, evidenceStr(j))
			}
			workflows.WriteString(`<li><strong>` + testsPageEsc(Idx(spec, file, "name")) + `</strong> <span class="muted">· ` +
				testsPageEsc(strings.Join(jobs, ", ")) + `</span></li>`)
		}
		detail := ""
		if workflows.Len() > 0 {
			detail = `<ul class="workflow-list">` + workflows.String() + `</ul>`
		}
		lines.WriteString(`<details class="stage"><summary><strong>` + testsPageEsc(title) + `</strong><span>` + testsPageEsc(desc) + `</span>` +
			`<span class="muted stage-lanes">` + testsPageEsc(highlights.GetOr(key, "")) + `</span></summary>` +
			`<div class="inset"><p>` + testsPageEsc(details.GetOr(key, desc)) + `</p>` + detail + `</div></details>`)
	}
	return lines.String()
}

var testsPageCheckColumns = []string{"Check / what it does", "Wall min", "Runner min", "Runs/day", "Runner h", "Pass", "Fail", "Cancelled", "Skipped", "Signal"}

var testsPageJobSignals = [][2]string{{"real", "likely real"}, {"flaky", "flaky"}, {"infra", "infra"}, {"summary", "summary"}, {"unknown", "unclassified"}}

// testsPageCheckRows renders one row per check family.
func testsPageCheckRows(items []any, spec *Map) [][]string {
	rows := [][]string{}
	sorted := evidenceSortKey(items, func(r any) any {
		return []any{evidenceSub(0, Idx(r, "hours")), Idx(r, "workflow"), Idx(r, "name")}
	})
	for _, r := range sorted {
		row := evidenceAsMap(r)
		out, signals := evidenceAsMap(Idx(row, "outcomes")), evidenceAsMap(Idx(row, "signals"))
		label := evidenceAsMap(spec.GetOr(PyStr(Idx(row, "workflow")), NewMap())).GetOr("name", Idx(row, "workflow"))
		var parts []string
		for _, s := range testsPageJobSignals {
			if Truthy(signals.Get(s[0])) {
				parts = append(parts, PyStr(Idx(signals, s[0]))+" "+s[1])
			}
		}
		signal := strings.Join(parts, " · ")
		if signal == "" && !Truthy(out.Get("failure")) && evidenceCompare(Idx(row, "hours"), 2) >= 0 && evidenceCompare(Idx(row, "allocated"), 5) >= 0 {
			signal = `<span class="amber">Cost, no failures</span>`
		} else if evidenceCompare(signals.GetOr("flaky", 0), 2) >= 0 && evidenceFloat(Idx(signals, "flaky")) > evidenceFloat(evidenceSum(signals.Values()))/2 {
			signal = `<span class="amber">Mostly flaky</span><small>` + testsPageEsc(signal) + `</small>`
		} else {
			if signal == "" {
				signal = "—"
			}
			signal = testsPageEsc(signal)
		}
		if Truthy(out.Get("other")) {
			signal += "<small>" + evidenceComma(Idx(out, "other")) + " other outcome(s)</small>"
		}
		cells := []string{
			testsPageEsc(Idx(row, "name")) + "<small>" + testsPageEsc(label) + " · " + testsPageEsc(Idx(row, "why")) + "</small>",
			testsPageShow(Idx(row, "wall")),
			testsPageShow(Idx(row, "minutes")),
			testsPageShow(Idx(row, "per_day")),
			testsPageShow(Idx(row, "hours")),
		}
		for _, key := range []string{"success", "failure", "cancelled", "skipped"} {
			cells = append(cells, evidenceComma(out.GetOr(key, 0)))
		}
		rows = append(rows, append(cells, signal))
	}
	return rows
}

// testsPageChecks renders the per-stage check tables.
func testsPageChecks(data, spec *Map) string {
	var result strings.Builder
	stages := testsPolicyStages()
	for _, stage := range stages.Keys() {
		label := Idx(stages, stage, 0)
		var rows []any
		for _, row := range evidenceIter(data.GetOr("jobs", []any{})) {
			if PyEqual(Idx(row, "stage"), stage) {
				rows = append(rows, row)
			}
		}
		active := []any{}
		hours := []any{}
		for _, row := range rows {
			active = append(active, Idx(row, "allocated"))
			hours = append(hours, Idx(row, "hours"))
		}
		status := "No measured runs"
		if len(rows) > 0 {
			status = fmt.Sprintf("%s families · %s runner allocations · %s h", Thousands(len(rows)), evidenceComma(evidenceSum(active)), testsPageShow(evidenceSum(hours)))
		}
		result.WriteString(`<details class="group"><summary><strong>` + testsPageEsc(label) + `</strong><span class="muted">` + testsPageEsc(status) + `</span></summary>` +
			testsPageTable(PyStr(label), testsPageCheckColumns, testsPageCheckRows(rows, spec)) + "</details>")
	}
	return result.String()
}

// testsPageBreakdown renders tier, area or file rollups.
func testsPageBreakdown(data *Map, title, key string) string {
	result := [][]string{}
	for _, r := range evidenceIter(data.GetOr(key, []any{})) {
		row := evidenceAsMap(r)
		out, signals := evidenceAsMap(Idx(row, "outcomes")), evidenceAsMap(Idx(row, "signals"))
		lanes := evidenceAsMap(Idx(row, "lanes"))
		var hosted []string
		for _, lane := range []string{"ubuntu", "macos", "windows", "linux-arm64"} {
			if lanes.Has(lane) {
				hosted = append(hosted, lane+": "+evidenceComma(Idx(lanes, lane)))
			}
		}
		name := testsPageEsc(Idx(row, "name"))
		if key == "files" {
			changed := row.Get("changed")
			if !Truthy(changed) {
				changed = "not mapped"
			}
			name += "<small>" + testsPageEsc(Idx(row, "area")) + " · " + testsPageEsc(Idx(row, "tier")) + " · source " + testsPageEsc(changed) + "</small>"
		} else {
			name += "<small>" + evidenceComma(Idx(row, "files")) + " files in current tree</small>"
		}
		counts := []string{}
		for _, k := range []string{"pass", "fail", "skip"} {
			counts = append(counts, evidenceComma(out.GetOr(k, 0)))
		}
		hostedText := strings.Join(hosted, " · ")
		if hostedText == "" {
			hostedText = "No hosted lane observed"
		}
		result = append(result, []string{
			name,
			evidenceComma(Idx(row, "tests")),
			evidenceComma(Idx(row, "runs")),
			evidenceComma(row.GetOr("reports", 0)),
			strings.Join(counts, " / "),
			testsPageShow(evidenceDiv(Idx(row, "seconds"), 3600)),
			testsPageShow(Idx(row, "median")),
			testsPageEsc(testsPageSignalsText(signals, Idx(row, "prs"))),
			testsPageEsc(hostedText),
		})
		if key == "files" && len(result) == 20 {
			break
		}
	}
	return testsPageTable(title, []string{"Group", "Test IDs", "Case runs", "Reports", "Pass / Fail / Skip", "Case h", "Median s/report", "Failure signal", "Hosted OS observations"}, result)
}

// testsPageSignalsText summarizes per-test failure signals.
func testsPageSignalsText(signals *Map, prs any) string {
	var parts []string
	for _, s := range [][2]string{{"real", "likely real"}, {"persistent", "repeat failure"}, {"flaky", "flaky"}, {"infra", "environment"}, {"unknown", "unclassified"}} {
		if Truthy(signals.Get(s[0])) {
			parts = append(parts, PyStr(Idx(signals, s[0]))+" "+s[1])
		}
	}
	if Truthy(prs) {
		parts = append(parts, PyStr(prs)+" PRs")
	}
	if len(parts) == 0 {
		return "—"
	}
	return strings.Join(parts, " · ")
}

// testsPageCandidateList renders the suggestions.
func testsPageCandidateList(suggestions *Map) string {
	var result []string
	stages := testsPolicyStages()
	expensive := evidenceIter(suggestions.GetOr("expensive", []any{}))
	if len(expensive) > 3 {
		expensive = expensive[:3]
	}
	for _, it := range expensive {
		item := evidenceAsMap(it)
		result = append(result, `<li><strong>Review `+testsPageEsc(Idx(item, "name"))+` (`+testsPageEsc(Idx(stages, PyStr(Idx(item, "stage")), 0))+`).</strong> `+
			testsPageShow(Idx(item, "hours"))+` runner hours in `+evidenceComma(Idx(item, "allocated"))+` measured allocations, no observed failures. Check unique coverage before moving it.</li>`)
	}
	flaky := evidenceIter(suggestions.GetOr("flaky", []any{}))
	if len(flaky) > 2 {
		flaky = flaky[:2]
	}
	for _, it := range flaky {
		item := evidenceAsMap(it)
		signals := evidenceAsMap(Idx(item, "signals"))
		result = append(result, `<li><strong>Fix the noise in `+testsPageEsc(Idx(item, "name"))+` first.</strong> `+evidenceComma(Idx(signals, "flaky"))+` of `+
			evidenceComma(evidenceSum(signals.Values()))+` failed jobs passed again on the same SHA; `+
			testsPageShow(Idx(item, "hours"))+` runner hours across all allocations.</li>`)
	}
	move := evidenceIter(suggestions.GetOr("move", []any{}))
	if len(move) > 0 {
		first := evidenceAsMap(move[0])
		var overlap []string
		for _, o := range evidenceIter(Idx(first, "overlap")) {
			overlap = append(overlap, evidenceStr(o))
		}
		result = append(result, `<li><strong>Try moving `+strconv.Itoa(len(move))+` already-nightly tests out of repeated pre-merge runs.</strong> `+
			`Up to `+testsPageShow(Idx(suggestions, "move_hours"))+` case-hours in this sample, before accounting for parallelism and shared fixtures. `+
			`Largest candidate: <code>`+testsPageEsc(Idx(first, "file"))+`::`+testsPageEsc(Idx(first, "name"))+`</code> `+
			`(`+evidenceComma(Idx(first, "outcomes", "pass"))+` passes; also seen nightly on `+testsPageEsc(strings.Join(overlap, ", "))+`).</li>`)
	}
	if len(result) == 0 {
		return `<p class="empty">Not enough evidence to suggest a change yet.</p>`
	}
	return "<ol>" + strings.Join(result, "") + "</ol>"
}

// testsPageSourceCards renders evidence coverage per source.
func testsPageSourceCards(evidence *Map) string {
	rows := [][]string{}
	stages := testsPolicyStages()
	for _, s := range evidenceIter(evidence.GetOr("sources", []any{})) {
		source := evidenceAsMap(s)
		status := ""
		if Truthy(source.Get("error")) {
			status = "Unavailable: " + PyStr(Idx(source, "error"))
		}
		if source.Has("found") {
			status += evidenceComma(Idx(source, "found")) + " XML files found; " + evidenceComma(Idx(source, "logs")) + " logs (not individual test outcomes)."
		}
		if source.Has("selected") {
			selected := evidenceAsMap(Idx(source, "selected"))
			var parts []string
			for _, k := range selected.Keys() {
				parts = append(parts, PyStr(selected.Get(k))+" "+PyStr(Idx(stages, k, 0)))
			}
			status += strings.Join(parts, ", ")
			status += "; " + PyStr(Idx(source, "errors")) + " artifact collection errors."
		}
		rows = append(rows, []string{testsPageEsc(Idx(source, "source")), evidenceComma(Idx(source, "reports")), testsPageEsc(status)})
	}
	return testsPageTable("Evidence sources", []string{"Source", "Usable reports", "Coverage"}, rows)
}

var (
	testsPageCacheMu      sync.Mutex
	testsPageCacheVersion int64 = -1
	testsPageCacheHTML    string
)

// testsPageRender renders the page for a snapshot version (lru_cache of
// size one keyed by the snapshot mtime).
func testsPageRender(version int64) string {
	testsPageCacheMu.Lock()
	defer testsPageCacheMu.Unlock()
	if version == testsPageCacheVersion {
		return testsPageCacheHTML
	}
	html := testsPageRenderUncached()
	testsPageCacheVersion, testsPageCacheHTML = version, html
	return html
}

func testsPageRenderUncached() string {
	data := evidenceAsMap(testsInventoryLoad(testsInventoryCache(), NewMap()))
	spec, _ := data.Get("policy").(*Map)
	if !Truthy(data.Get("policy")) {
		spec = testsPolicyWorkflowMap()
	}
	evidence := evidenceAsMap(data.GetOr("evidence", NewMap()))
	text := func(v any) string {
		if !Truthy(v) {
			return ""
		}
		return evidenceStr(v)
	}
	at, before, end := text(data.Get("activity_at")), text(evidence.Get("from")), text(evidence.Get("to"))
	stats := evidenceAsMap(data.GetOr("stats", NewMap()))
	tests := evidenceIter(evidence.GetOr("tests", []any{}))
	total := evidenceAsMap(evidence.GetOr("totals", NewMap()))
	suggestions := evidenceAsMap(data.GetOr("suggestions", NewMap()))
	moveKeys := []any{}
	for _, t := range evidenceIter(suggestions.GetOr("move", []any{})) {
		moveKeys = append(moveKeys, []any{Idx(t, "file"), Idx(t, "name")})
	}
	selections := NewMap("testData", tests, "allFiles", evidence.GetOr("files", []any{}), "moveKeys", moveKeys)
	freshness := "No jobs snapshot yet. Run <code>pr-coord tests --refresh</code>."
	if at != "" {
		freshness = `Jobs snapshot <time datetime="` + testsPageEsc(at) + `">` + testsPageEsc(evidenceSlice(at, 0, 10)) + " " + testsPageEsc(evidenceSlice(at, 11, 16)) + ` UTC</time>`
	}
	jobStats := evidenceComma(stats.GetOr("records", 0)) + " workflow records · " + evidenceComma(stats.GetOr("pending", 0)) + " still running · " +
		evidenceComma(stats.GetOr("missing", 0)) + " completed records without available jobs · " + evidenceComma(data.GetOr("job_errors", 0)) + " failed attempt fetches."
	if Truthy(data.Get("partial")) {
		jobStats += " Collection is still partial; costs shown are lower bounds."
	}
	historical := ""
	if Truthy(data.Get("historical_main_os_hours")) {
		historical = `<p class="section-note">Older main-push OS suites account for ` + testsPageShow(Idx(data, "historical_main_os_hours")) + ` ` +
			"recorded runner hours in this window. Use the stage policy above to see when those suites now run.</p>"
	}
	evidenceText := "No pytest reports loaded yet."
	if len(tests) > 0 {
		evidenceText = Thousands(len(tests)) + " distinct test IDs, " + evidenceComma(total.GetOr("runs", 0)) + " observations and " +
			testsPageShow(evidenceDiv(total.GetOr("seconds", 0), 3600)) + " " +
			"case-hours from " + evidenceComma(total.GetOr("reports", 0)) + " reports across " + Thousands(evidenceLen(evidence.GetOr("files", []any{}))) + " files " +
			"(" + evidenceComma(evidence.GetOr("tracked_files", 0)) + " test files in the current tree). " +
			testsPageEsc(evidenceSlice(before, 0, 10)) + " to " + testsPageEsc(evidenceSlice(end, 0, 10)) + " UTC."
	}
	tokens := map[string]string{
		"FRESH":              freshness,
		"POLICY":             "Current rules from checkout <code>" + testsPageEsc(data.GetOr("head", "HEAD")) + "</code>. " + testsPageEsc(P.Get("tests", "policy_note", "")),
		"STAGES":             testsPageStageOverview(spec),
		"JOB_STATS":          jobStats,
		"HISTORICAL_OS_COST": historical,
		"CHECKS":             testsPageChecks(data, spec),
		"EVIDENCE":           evidenceText,
		"SOURCES":            testsPageSourceCards(evidence),
		"TIERS":              testsPageBreakdown(evidence, "Pytest tiers", "tiers"),
		"AREAS":              testsPageBreakdown(evidence, "Pytest areas", "areas"),
		"SLOW":               testsPageBreakdown(evidence, "Slowest test files", "files"),
		"CANDIDATES":         testsPageCandidateList(suggestions),
		"DATA":               strings.ReplaceAll(JSONDumps(selections, DumpOpts{Indent: -1, Separators: [2]string{",", ":"}}), "<", `<`),
	}
	return testsPageSubstitute(strings.ReplaceAll(testsPageTemplate, "__PR_WEB__", P.Web), tokens)
}

// testsPageSubstitute replaces @@NAME@@ tokens (KeyError for unknown ones).
func testsPageSubstitute(template string, tokens map[string]string) string {
	return evidenceRegex(`@@([A-Z_]+)@@`).ReplaceAllStringFunc(template, func(m string) string {
		v, ok := tokens[m[2:len(m)-2]]
		if !ok {
			panic(KeyError(m[2 : len(m)-2]))
		}
		return v
	})
}

// testsPagePage renders the current snapshot (cached by mtime).
func testsPagePage() string {
	var version int64
	if fi, err := os.Stat(testsInventoryCache()); err == nil {
		version = fi.ModTime().UnixNano()
	}
	return testsPageRender(version)
}

// TEMPLATE (tests_page.py), byte-identical.
const testsPageTemplate = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Test inventory · Coordinator</title>
<style>
:root{color-scheme:dark;--bg:#111;--surface:#191919;--line:#353535;--text:#eee;--muted:#b5b5b5;--link:#a8caff;--amber:#f3ca86}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--text);font:14px/1.55 system-ui,sans-serif;font-variant-numeric:tabular-nums}
main{max-width:1400px;margin:auto;padding:22px clamp(16px,4vw,56px) 60px}
a{color:var(--link);text-underline-offset:3px}
:focus-visible{outline:2px solid var(--link);outline-offset:3px}
::selection{background:#304c72;color:#fff}
nav{display:flex;gap:14px;flex-wrap:wrap;margin-bottom:18px;color:var(--muted)}
h1,h2,h3,p{margin:0}h1{font-size:clamp(29px,4vw,39px);line-height:1.15;letter-spacing:-.027em;text-wrap:balance}
h2{font-size:22px;letter-spacing:-.018em;margin-bottom:4px}h3{font-size:16px;margin:18px 0 6px}
p{max-width:76ch}.intro p{margin-top:7px}.fresh,.muted,small{color:var(--muted)}
.fresh{font-size:12px}.anchors{display:flex;gap:8px 18px;flex-wrap:wrap;margin-top:15px;font-size:13px}
section{margin-top:33px;scroll-margin-top:12px}
.section-note{margin:0 0 12px;color:var(--muted)}.section-note + .section-note{margin-top:-6px}
details{border:1px solid var(--line);background:var(--surface);margin:0;border-radius:7px}
details+details{border-top:none;border-top-left-radius:0;border-top-right-radius:0}
details:has(+details){border-bottom-left-radius:0;border-bottom-right-radius:0}
summary{cursor:pointer;padding:9px 14px;line-height:1.5;list-style:none;display:grid;grid-template-columns:17px minmax(155px,auto) 1fr;align-items:baseline;gap:8px}
summary::-webkit-details-marker{display:none}
summary::before{content:"";width:6px;height:6px;border:solid var(--muted);border-width:0 1.5px 1.5px 0;transform:rotate(-45deg);align-self:center;margin-left:3px}
details[open]>summary::before{transform:rotate(45deg) translateY(-2px)}
summary:hover{background:#222}
summary>span{min-width:0}
.stage summary{grid-template-columns:17px 180px minmax(220px,1fr) minmax(160px,.68fr);gap:8px 12px}
.stage-lanes{font-size:12px}.inset{padding:0 20px 15px 43px;color:var(--muted)}
.workflow-list{margin:8px 0 0;padding-left:18px;columns:2;column-gap:30px}.workflow-list li{break-inside:avoid;padding:1px}
.group summary>span{text-align:right}.scroll{overflow:auto;border-top:1px solid var(--line);scrollbar-color:#555 #1b1b1b}
table{width:100%;border-collapse:collapse;font-size:12px}
th,td{padding:7px 10px;text-align:right;border-bottom:1px solid #2c2c2c;white-space:nowrap;vertical-align:top}
th:first-child,td:first-child{text-align:left;white-space:normal;overflow-wrap:anywhere;min-width:190px}
thead th{font-weight:600;color:var(--muted);background:#202020}
tbody th{font-weight:600}tr:last-child>*{border-bottom:0}tbody tr:hover{background:#242424}
td:last-child:not(:first-child){text-align:left}small{display:block;font-size:11.5px;font-weight:normal;white-space:normal}
code{font:12px/1.45 ui-monospace,monospace;overflow-wrap:anywhere}
.method{margin:10px 0 0;background:transparent}
.method>summary,.evidence>summary{grid-template-columns:17px 1fr}
.method p+p{margin-top:8px}.empty{color:var(--muted);padding:12px 15px}
.toolbar{margin:13px 0 9px;display:flex;gap:8px;align-items:end;flex-wrap:wrap}
.toolbar label{display:grid;gap:3px;color:var(--muted);font-size:12px}
.toolbar input,.toolbar select,button{font:inherit;color:var(--text);background:#202020;border:1px solid #454545;border-radius:5px;padding:6px 8px}
button{cursor:pointer}button:disabled{cursor:default;opacity:.55}.paging{display:flex;align-items:center;gap:8px;margin-top:9px}
.test-id{display:block;font-size:12px;max-width:52ch}.amber{color:var(--amber)}
ol{padding-left:22px;margin:8px 0 0;max-width:95ch}li+li{margin-top:6px}
@media(max-width:730px){
  .stage summary{grid-template-columns:13px minmax(0,1fr);gap:2px 10px}
  .stage summary>span{grid-column:2}.workflow-list{columns:1}.group summary{grid-template-columns:13px 1fr;gap:2px 8px}
  .group summary>span{grid-column:2;text-align:left}.inset{padding-left:35px}
}
</style></head><body><main>
<nav aria-label="Coordinator"><a href="/">PR backlog coordinator</a><a href="/lifecycle">PR lifecycle</a><span aria-current="page">Tests</span></nav>
<header class="intro"><h1>Test inventory</h1>
<p>See what runs before a change lands, where the time goes, and which checks have caught problems.</p>
<p class="fresh">@@FRESH@@</p>
<div class="anchors"><a href="#stages">When things run</a><a href="#checks">Checks by stage</a><a href="#pytest">Pytest breakdown</a><a href="#tests">Individual tests</a><a href="#candidates">Candidates to review</a></div>
</header>

<section id="stages"><h2>When things run</h2><p class="section-note">@@POLICY@@</p>@@STAGES@@</section>

<section id="checks"><h2>Checks by stage</h2>
<p class="section-note">The last seven days of hosted jobs and retained local completion logs. Open a stage to see cost, outcomes and failure signals.</p>
<p class="section-note">@@JOB_STATS@@</p>
@@HISTORICAL_OS_COST@@
@@CHECKS@@
<details class="method"><summary>How check cost and failures are counted</summary><div class="inset">
<p>Runs/day counts attempts that acquired a runner; outcomes also count skipped and runner-free attempts. Shards are combined by job family per attempt. Wall time is the first-to-last job span; runner minutes add the individual job durations. These are elapsed runner hours, not billing or queue wait. For outcomes, one failed shard makes the attempt fail; failure signals count the failed jobs, not their family verdicts.</p>
<p>Likely real: the same diagnostic repeated, or the same check passed only after a later head on the PR. Flaky: a later success on the same SHA. Infra: runner, timeout or setup evidence. Summary failures do not count as bugs, and missing evidence stays unclassified. Whole-workflow skips are counted from the Actions status without requesting each skipped job.</p>
<p>Local certification reports only retained outcomes. Local hours cover logs with an exact duration; streamed remote results often give the outcome but no elapsed time.</p>
</div></details></section>

<section id="pytest"><h2>Pytest breakdown</h2><p class="section-note">@@EVIDENCE@@</p>
<details class="evidence"><summary>Evidence coverage by source</summary>@@SOURCES@@</details>
<details class="evidence"><summary>Core and integration tiers</summary>@@TIERS@@</details>
<details class="evidence"><summary>Product areas and observed operating systems</summary>@@AREAS@@</details>
<details class="evidence"><summary>20 test files with the most cumulative test time</summary>@@SLOW@@</details>
<p class="fresh" style="margin-top:8px">These are summed case times, including repeats and fixture time. The group median is per JUnit report, not elapsed suite time. Portable cases normally run on Ubuntu or in generic certification; OS counts show observed executions.</p>
</section>

<section id="tests"><h2>Individual tests</h2>
<p class="section-note">Never failing is a prompt to review a test, not a reason to delete it. A rarely changed feature or platform-specific check can still need that protection.</p>
<div class="toolbar">
<label>View<select id="view"><option value="never">Never failed</option><option value="real">Caught likely bugs</option><option value="flaky">Flaky</option><option value="failed">Any failures</option><option value="move">Nightly move estimate</option><option value="all">All tests</option><option value="files">All test files</option></select></label>
<label>Find a test, file or area<input id="search" type="search" autocomplete="off" placeholder="e.g. alignment"></label>
</div>
<div class="scroll" tabindex="0" role="region" aria-label="Individual pytest results"><table>
<thead><tr><th scope="col">Test / area</th><th scope="col">Runs</th><th scope="col">Pass rate</th><th scope="col">Pass / Fail / Skip</th><th scope="col">Total min</th><th scope="col">Median s</th><th scope="col">Failure evidence</th></tr></thead>
<tbody id="results"></tbody></table></div>
<div class="paging"><button id="prev" type="button">Previous</button><button id="next" type="button">Next</button><span class="muted" id="count" role="status"></span></div>
<details class="method"><summary>What per-test failure evidence means</summary><div class="inset">
<p>Pass rate leaves out skips. A likely bug is a failed test followed by a pass on a different head of the same PR after excluding confirmed same-SHA flakes. It is an association, not proof of which commit fixed it. A matching repeat failure stays visible separately. Local work that rsynced uncommitted changes has no proven SHA and cannot establish a flake or identify a fix.</p>
<p>Hosted JUnit is a bounded sample of configured workflow stages and JUnit reports. Reruns can replace older artifacts; cached tests and runs without a report do not count as passes. Local certification and remote-testing XML contribute when retained. A source date is the most recent change on current main to a directly imported repository module, when it can be mapped; it is not a complete dependency history.</p>
</div></details></section>

<section id="candidates"><h2>Candidates to review</h2>
<p class="section-note">Suggestions only. Keep targeted coverage when the area changes and protect high-risk code and unique platforms.</p>@@CANDIDATES@@</section>
</main>
<script type="application/json" id="evidence-data">@@DATA@@</script>
<script>
const {testData, allFiles, moveKeys} = JSON.parse(document.querySelector('#evidence-data').textContent);
const view = document.querySelector('#view'), search = document.querySelector('#search');
const next = document.querySelector('#next'), prev = document.querySelector('#prev');
const results = document.querySelector('#results'), count = document.querySelector('#count');
const moveSet = new Set(moveKeys.map(key => JSON.stringify(key)));
const nf = new Intl.NumberFormat('en', {maximumFractionDigits: 2});
const labels = {real:'likely real', persistent:'repeat failure', flaky:'flaky', infra:'environment', unknown:'unclassified'};
let pageIndex = 0;
function selected() {
  const query = search.value.trim().toLowerCase();
  let list = view.value === 'files' ? allFiles : testData;
  if (view.value === 'never') list = list.filter(t => t.outcomes.pass && !t.outcomes.fail);
  if (view.value === 'real') list = list.filter(t => t.signals.real).sort((a,b) => b.prs - a.prs || b.signals.real - a.signals.real);
  if (view.value === 'flaky') list = list.filter(t => t.signals.flaky).sort((a,b) => b.signals.flaky - a.signals.flaky || b.seconds - a.seconds);
  if (view.value === 'failed') list = list.filter(t => t.outcomes.fail).sort((a,b) => b.outcomes.fail - a.outcomes.fail);
  if (view.value === 'move') list = list.filter(t => moveSet.has(JSON.stringify([t.file,t.name]))).sort((a,b) => b.premerge - a.premerge);
  return query ? list.filter(t => ` + "`" + `${t.file || ''} ${t.name} ${t.area}` + "`" + `.toLowerCase().includes(query)) : list;
}
function draw() {
  const list = selected(), start = pageIndex * 25;
  results.replaceChildren();
  for (const t of list.slice(start, start + 25)) {
    const tr = document.createElement('tr'), th = document.createElement('th');
    th.scope = 'row';
    const code = document.createElement('code');
    code.className = 'test-id'; code.textContent = t.name; th.append(code);
    const meta = document.createElement('small');
    meta.textContent = [t.file, t.area, ` + "`" + `source ${t.changed || 'not mapped'}` + "`" + `].filter(Boolean).join(' · '); th.append(meta);
    tr.append(th);
    const pass = t.outcomes.pass || 0, fail = t.outcomes.fail || 0, skip = t.outcomes.skip || 0;
    const signal = Object.entries(t.signals).map(([k,v]) => ` + "`" + `${v} ${labels[k]}` + "`" + `);
    if (t.prs) signal.push(` + "`" + `${t.prs} distinct PRs` + "`" + `);
    if (view.value === 'never') signal.push(` + "`" + `Never failed in ${nf.format(pass)} executed runs` + "`" + `);
    if (view.value === 'move') signal.push(` + "`" + `${nf.format(t.premerge/60)} min on ${t.overlap.join(', ')} before merge` + "`" + `);
    for (const value of [nf.format(view.value === 'files' ? t.reports || 0 : t.runs), pass+fail ? ` + "`" + `${nf.format(100*pass/(pass+fail))}%` + "`" + ` : '—',
      [pass,fail,skip].map(n => nf.format(n)).join(' / '), nf.format(t.seconds/60), nf.format(t.median), signal.join(' · ') || '—']) {
      tr.insertCell().textContent = value;
    }
    if (t.pr_ids?.length) {
      const links = document.createElement('small');
      for (const pr of t.pr_ids) {
        const a = document.createElement('a');
        a.href = ` + "`" + `__PR_WEB__/pull/${pr}` + "`" + `;
        a.textContent = ` + "`" + `PR ${pr}` + "`" + `; links.append(a, ' ');
      }
      tr.lastElementChild.append(links);
    }
    results.append(tr);
  }
  if (!list.length) {
    const td = results.insertRow().insertCell();
    td.colSpan = 7; td.className = 'empty';
    td.textContent = !search.value && view.value === 'real'
      ? 'No later PR fix could be linked to a failing test in these reports.'
      : 'No matching observations in this snapshot.';
  }
  count.textContent = list.length ? ` + "`" + `${nf.format(start+1)}–${nf.format(Math.min(start+25,list.length))} of ${nf.format(list.length)}` + "`" + ` : '0 results';
  prev.disabled = pageIndex === 0; next.disabled = start+25 >= list.length;
}
function reset() { pageIndex = 0; draw(); }
view.addEventListener('change', reset); search.addEventListener('input', reset);
next.addEventListener('click', () => {pageIndex++; draw();});
prev.addEventListener('click', () => {pageIndex--; draw();});
draw();
</script></body></html>`
