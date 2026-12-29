package prcoord

// Offline, self-contained CI inventory for the coordinator dashboard.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

var esc = html.EscapeString

// groupedDecimal is x with thousands separators and the given decimals.
func groupedDecimal(x float64, decimals int) string {
	s := FormatFloat(x, decimals)
	sign := ""
	if rest, ok := strings.CutPrefix(s, "-"); ok {
		sign, s = "-", rest
	}
	whole, frac, _ := strings.Cut(s, ".")
	n, err := strconv.Atoi(whole)
	if err != nil { // not finite, or beyond int
		return sign + s
	}
	if frac != "" {
		frac = "." + frac
	}
	return sign + Thousands(n) + frac
}

// showNumber is x with thousands separators and at most two decimals.
func showNumber(x float64) string {
	s := groupedDecimal(x, 2)
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

// showOptional is showNumber, or "—" for an unknown value.
func showOptional(x *float64) string {
	if x == nil {
		return "—"
	}
	return showNumber(*x)
}

// clip is s[from:to] within its bounds.
func clip(s string, from, to int) string {
	to = min(to, len(s))
	if from >= to {
		return ""
	}
	return s[from:to]
}

// testsPageTable renders an accessible scrolling table; rows hold HTML.
func testsPageTable(title string, headers []string, rows [][]string) string {
	if len(rows) == 0 {
		return `<p class="empty">No observations in this snapshot.</p>`
	}
	var header, body strings.Builder
	for _, h := range headers {
		header.WriteString(`<th scope="col">` + esc(h) + `</th>`)
	}
	for _, row := range rows {
		body.WriteString(`<tr><th scope="row">` + row[0] + `</th>`)
		for _, cell := range row[1:] {
			body.WriteString("<td>" + cell + "</td>")
		}
		body.WriteString("</tr>")
	}
	return `<div class="scroll" tabindex="0" role="region" aria-label="` + esc(title) + `"><table><thead><tr>` +
		header.String() + `</tr></thead><tbody>` + body.String() + `</tbody></table></div>`
}

// testsPage renders one snapshot.
type testsPage struct {
	tp     *testsPolicy
	data   testsSnapshot
	policy map[string]workflowPolicy
}

// stageOverview lists stages with the workflows that run in each.
func (pg *testsPage) stageOverview() string {
	var out strings.Builder
	for _, stage := range pg.tp.stages {
		if stage.Key == "other" {
			continue
		}
		var workflows strings.Builder
		for _, file := range pg.tp.stageWorkflows(pg.policy, stage.Key) {
			w := pg.policy[file]
			workflows.WriteString(`<li><strong>` + esc(w.Name) + `</strong> <span class="muted">· ` +
				esc(strings.Join(w.Jobs, ", ")) + `</span></li>`)
		}
		detail := ""
		if workflows.Len() > 0 {
			detail = `<ul class="workflow-list">` + workflows.String() + `</ul>`
		}
		details, ok := pg.tp.cfg.StageDetails[stage.Key]
		if !ok {
			details = stage.Description
		}
		out.WriteString(`<details class="stage"><summary><strong>` + esc(stage.Title) + `</strong><span>` + esc(stage.Description) + `</span>` +
			`<span class="muted stage-lanes">` + esc(pg.tp.cfg.StageHighlights[stage.Key]) + `</span></summary>` +
			`<div class="inset"><p>` + esc(details) + `</p>` + detail + `</div></details>`)
	}
	return out.String()
}

var testsPageCheckColumns = []string{"Check / what it does", "Wall min", "Runner min", "Runs/day", "Runner h", "Pass", "Fail", "Cancelled", "Skipped", "Signal"}

var testsPageJobSignals = [][2]string{{"real", "likely real"}, {"flaky", "flaky"}, {"infra", "infra"}, {"summary", "summary"}, {"unknown", "unclassified"}}

// checkRows renders one row per check family.
func (pg *testsPage) checkRows(items []checkFamily) [][]string {
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(a, b checkFamily) int {
		return cmp.Or(cmp.Compare(b.Hours, a.Hours), cmp.Compare(a.Workflow, b.Workflow), cmp.Compare(a.Name, b.Name))
	})
	rows := [][]string{}
	for _, row := range sorted {
		label := row.Workflow
		if w, ok := pg.policy[row.Workflow]; ok {
			label = w.Name
		}
		var parts []string
		for _, s := range testsPageJobSignals {
			if n := row.Signals[s[0]]; n != 0 {
				parts = append(parts, fmt.Sprintf("%d %s", n, s[1]))
			}
		}
		signal := strings.Join(parts, " · ")
		switch {
		case signal == "" && row.expensiveNoFailures():
			signal = `<span class="amber">Cost, no failures</span>`
		case row.mostlyFlaky():
			signal = `<span class="amber">Mostly flaky</span><small>` + esc(signal) + `</small>`
		default:
			signal = esc(cmp.Or(signal, "—"))
		}
		if other := row.Outcomes["other"]; other != 0 {
			signal += "<small>" + Thousands(other) + " other outcome(s)</small>"
		}
		cells := []string{
			esc(row.Name) + "<small>" + esc(label) + " · " + esc(row.Why) + "</small>",
			showOptional(row.Wall), showOptional(row.Minutes), showNumber(row.PerDay), showNumber(row.Hours),
		}
		for _, key := range []string{"success", "failure", "cancelled", "skipped"} {
			cells = append(cells, Thousands(row.Outcomes[key]))
		}
		rows = append(rows, append(cells, signal))
	}
	return rows
}

// checks renders the per-stage check tables.
func (pg *testsPage) checks() string {
	var out strings.Builder
	for _, stage := range pg.tp.stages {
		var rows []checkFamily
		allocated, hours := 0, 0.0
		for _, row := range pg.data.Jobs {
			if row.Stage == stage.Key {
				rows = append(rows, row)
				allocated += row.Allocated
				hours += row.Hours
			}
		}
		status := "No measured runs"
		if len(rows) > 0 {
			status = fmt.Sprintf("%s families · %s runner allocations · %s h", Thousands(len(rows)), Thousands(allocated), showNumber(hours))
		}
		out.WriteString(`<details class="group"><summary><strong>` + esc(stage.Title) + `</strong><span class="muted">` + esc(status) + `</span></summary>` +
			testsPageTable(stage.Title, testsPageCheckColumns, pg.checkRows(rows)) + "</details>")
	}
	return out.String()
}

// breakdownRow renders a tier, area or file rollup; name is HTML.
func breakdownRow(name string, r rollup) []string {
	var hosted []string
	for _, lane := range []string{"ubuntu", "macos", "windows", "linux-arm64"} {
		if n, ok := r.Lanes[lane]; ok {
			hosted = append(hosted, lane+": "+Thousands(n))
		}
	}
	counts := []string{Thousands(r.Outcomes["pass"]), Thousands(r.Outcomes["fail"]), Thousands(r.Outcomes["skip"])}
	return []string{
		name, Thousands(r.Tests), Thousands(r.Runs), Thousands(r.Reports), strings.Join(counts, " / "),
		showNumber(r.Seconds / 3600), showNumber(r.Median), esc(signalsText(r.Signals, r.PRs)),
		esc(cmp.Or(strings.Join(hosted, " · "), "No hosted lane observed")),
	}
}

var testsPageBreakdownColumns = []string{"Group", "Test IDs", "Case runs", "Reports", "Pass / Fail / Skip", "Case h", "Median s/report", "Failure signal", "Hosted OS observations"}

// groupBreakdown renders tier or area rollups.
func groupBreakdown(title string, groups []groupRow) string {
	rows := [][]string{}
	for _, g := range groups {
		rows = append(rows, breakdownRow(esc(g.Name)+"<small>"+Thousands(g.Files)+" files in current tree</small>", g.rollup))
	}
	return testsPageTable(title, testsPageBreakdownColumns, rows)
}

// fileBreakdown renders the 20 test files with the most case time.
func fileBreakdown(title string, files []fileRow) string {
	rows := [][]string{}
	for _, f := range files[:min(20, len(files))] {
		name := esc(f.Name) + "<small>" + esc(f.Area) + " · " + esc(f.Tier) + " · source " + esc(cmp.Or(f.Changed, "not mapped")) + "</small>"
		rows = append(rows, breakdownRow(name, f.rollup))
	}
	return testsPageTable(title, testsPageBreakdownColumns, rows)
}

// signalsText summarizes per-test failure signals.
func signalsText(signals map[string]int, prs int) string {
	var parts []string
	for _, s := range [][2]string{{"real", "likely real"}, {"persistent", "repeat failure"}, {"flaky", "flaky"}, {"infra", "environment"}, {"unknown", "unclassified"}} {
		if n := signals[s[0]]; n != 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, s[1]))
		}
	}
	if prs != 0 {
		parts = append(parts, fmt.Sprintf("%d PRs", prs))
	}
	return cmp.Or(strings.Join(parts, " · "), "—")
}

// candidates renders the suggestions.
func (pg *testsPage) candidates() string {
	s := pg.data.Suggestions
	var out []string
	for _, item := range s.Expensive[:min(3, len(s.Expensive))] {
		out = append(out, `<li><strong>Review `+esc(item.Name)+` (`+esc(pg.tp.stageTitle(item.Stage))+`).</strong> `+
			showNumber(item.Hours)+` runner hours in `+Thousands(item.Allocated)+` measured allocations, no observed failures. Check unique coverage before moving it.</li>`)
	}
	for _, item := range s.Flaky[:min(2, len(s.Flaky))] {
		out = append(out, `<li><strong>Fix the noise in `+esc(item.Name)+` first.</strong> `+Thousands(item.Signals["flaky"])+` of `+
			Thousands(total(item.Signals))+` failed jobs passed again on the same SHA; `+
			showNumber(item.Hours)+` runner hours across all allocations.</li>`)
	}
	if len(s.Move) > 0 {
		first := s.Move[0]
		out = append(out, `<li><strong>Try moving `+strconv.Itoa(len(s.Move))+` already-nightly tests out of repeated pre-merge runs.</strong> `+
			`Up to `+showNumber(s.MoveHours)+` case-hours in this sample, before accounting for parallelism and shared fixtures. `+
			`Largest candidate: <code>`+esc(first.File)+`::`+esc(first.Name)+`</code> `+
			`(`+Thousands(first.Outcomes["pass"])+` passes; also seen nightly on `+esc(strings.Join(first.Overlap, ", "))+`).</li>`)
	}
	if len(out) == 0 {
		return `<p class="empty">Not enough evidence to suggest a change yet.</p>`
	}
	return "<ol>" + strings.Join(out, "") + "</ol>"
}

// sourceCards renders the evidence coverage per source.
func (pg *testsPage) sourceCards() string {
	rows := [][]string{}
	for _, source := range pg.data.Evidence.Sources {
		status := ""
		if source.Error != "" {
			status = "Unavailable: " + source.Error
		}
		if source.Found != nil {
			logs := 0
			if source.Logs != nil {
				logs = *source.Logs
			}
			status += Thousands(*source.Found) + " XML files found; " + Thousands(logs) + " logs (not individual test outcomes)."
		}
		if source.Errors != nil {
			var parts []string
			keys := slices.SortedFunc(maps.Keys(source.Selected), func(a, b string) int {
				return cmp.Or(cmp.Compare(pg.stageIndex(a), pg.stageIndex(b)), cmp.Compare(a, b))
			})
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%d %s", source.Selected[k], pg.tp.stageTitle(k)))
			}
			status += strings.Join(parts, ", ") + fmt.Sprintf("; %d artifact collection errors.", *source.Errors)
		}
		rows = append(rows, []string{esc(source.Source), Thousands(source.Reports), esc(status)})
	}
	return testsPageTable("Evidence sources", []string{"Source", "Usable reports", "Coverage"}, rows)
}

// stageIndex orders stages as the page lists them (unknown ones last).
func (pg *testsPage) stageIndex(key string) int {
	if i := slices.IndexFunc(pg.tp.stages, func(s testsStage) bool { return s.Key == key }); i >= 0 {
		return i
	}
	return len(pg.tp.stages)
}

type testsPageFileStamp struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Mtime  int64  `json:"mtime"`
	Size   int64  `json:"size"`
}

func testsPageStat(path string) testsPageFileStamp {
	fi, err := os.Stat(path)
	if err != nil {
		return testsPageFileStamp{Path: path}
	}
	return testsPageFileStamp{Path: path, Exists: true, Mtime: fi.ModTime().UnixNano(), Size: fi.Size()}
}

func testsPageCacheKeyForProject() (string, bool) {
	wfFiles, err := globPaths(P.Checkout, P.Cfg.Tests.WorkflowGlob)
	if err != nil {
		return "", false
	}
	slices.Sort(wfFiles)
	wfs := make([]testsPageFileStamp, len(wfFiles))
	for i, f := range wfFiles {
		wfs[i] = testsPageStat(f)
	}
	raw, err := json.Marshal(struct {
		Repo      string               `json:"repo"`
		Web       string               `json:"web"`
		Data      string               `json:"data"`
		Checkout  string               `json:"checkout"`
		Base      string               `json:"base"`
		Tests     any                  `json:"tests"`
		Inventory testsPageFileStamp   `json:"inventory"`
		Workflows []testsPageFileStamp `json:"workflows"`
	}{
		Repo:      P.Repo,
		Web:       P.Web,
		Data:      P.Data,
		Checkout:  P.Checkout,
		Base:      P.Base,
		Tests:     P.Cfg.Tests,
		Inventory: testsPageStat(testsInventoryCache()),
		Workflows: wfs,
	})
	if err != nil {
		return "", false
	}
	return string(raw), true
}

var (
	testsPageMu       sync.Mutex
	testsPageCacheKey string
	testsPageCached   bool
	testsPageHTML     string
)

// testsPagePage renders the current snapshot, cached until the snapshot,
// project, config, or workflow files change.
func testsPagePage() (string, error) {
	key, cacheable := testsPageCacheKeyForProject()
	testsPageMu.Lock()
	defer testsPageMu.Unlock()
	if cacheable && testsPageCached && key == testsPageCacheKey {
		return testsPageHTML, nil
	}
	page, err := renderTestsPage()
	if err != nil {
		return "", err
	}
	if cacheable {
		testsPageCacheKey, testsPageCached, testsPageHTML = key, true, page
	} else {
		testsPageCacheKey, testsPageCached, testsPageHTML = "", false, ""
	}
	return page, nil
}

var testsPageBeforeData, testsPageAfterData = func() (string, string) {
	before, after, _ := strings.Cut(testsPageTemplate, "@@DATA@@")
	return before, after
}()

func renderTestsPage() (string, error) {
	tp, err := newTestsPolicy(P)
	if err != nil {
		return "", err
	}
	if page, ok, err := renderTestsPageFast(tp); err != nil {
		return "", err
	} else if ok {
		return page, nil
	}
	return renderTestsPageSlow(tp)
}

func renderTestsPageSlow(tp *testsPolicy) (string, error) {
	data, err := readTestsSnapshot()
	if err != nil {
		return "", err
	}
	evidence := data.Evidence
	if evidence.Tests == nil {
		evidence.Tests = []*testRow{}
	}
	if evidence.Files == nil {
		evidence.Files = []fileRow{}
	}
	moveKeys := [][2]string{}
	for _, t := range data.Suggestions.Move {
		moveKeys = append(moveKeys, [2]string{t.File, t.Name})
	}
	selections, err := json.Marshal(struct {
		TestData []*testRow  `json:"testData"`
		AllFiles []fileRow   `json:"allFiles"`
		MoveKeys [][2]string `json:"moveKeys"`
	}{evidence.Tests, evidence.Files, moveKeys}) // HTML-escaped for the script element
	if err != nil {
		return "", err
	}
	return assembleTestsPage(tp, data, len(evidence.Tests), len(evidence.Files), evidence.Files, selections, nil, nil, nil, 0)
}

type snapshotEvidenceSpans struct {
	testsStart, testsEnd int
	testsNull            bool
	testCount            int
	filesStart, filesEnd int
	filesNull            bool
	fileCount            int
	files20End           int
	extraEscBytes        int
}

// skipJSONStringCountEsc validates a JSON string starting at b[i] == '"' and
// counts additional bytes needed for HTML escaping (<, >, &, U+2028, U+2029).
func skipJSONStringCountEsc(b []byte, i int) (next, extra int, ok bool) {
	n := len(b)
	if i >= n || b[i] != '"' {
		return 0, 0, false
	}
	i++
	for i < n {
		c := b[i]
		if c == '"' {
			return i + 1, extra, true
		}
		if c == '\\' {
			i++
			if i >= n {
				return 0, 0, false
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= n {
					return 0, 0, false
				}
				for k := 1; k <= 4; k++ {
					h := b[i+k]
					if !((h >= '0' && h <= '9') || (h >= 'a' && h <= 'f') || (h >= 'A' && h <= 'F')) {
						return 0, 0, false
					}
				}
				i += 5
			default:
				return 0, 0, false
			}
			continue
		}
		if c < 0x20 {
			return 0, 0, false
		}
		if c < 0x80 {
			if c == '<' || c == '>' || c == '&' {
				extra += 5
			}
			i++
			continue
		}
		r, sz := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && sz == 1 {
			return 0, 0, false
		}
		if r == '\u2028' || r == '\u2029' {
			extra += 3
		}
		i += sz
	}
	return 0, 0, false
}

// skipJSONStringFast skips a JSON string starting at b[i] == '"' and returns
// the index immediately after its closing '"'.
func skipJSONStringFast(b []byte, i int) (int, bool) {
	next, _, ok := skipJSONStringCountEsc(b, i)
	return next, ok
}

// skipJSONValueFast skips any valid JSON value starting at b[i].
func skipJSONValueFast(b []byte, i int) (int, bool) {
	n := len(b)
	if i >= n {
		return 0, false
	}
	switch b[i] {
	case '"':
		return skipJSONStringFast(b, i)
	case '{', '[':
		depth := 0
		for i < n {
			c := b[i]
			switch c {
			case '"':
				var ok bool
				i, ok = skipJSONStringFast(b, i)
				if !ok {
					return 0, false
				}
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return 0, false
	default:
		start := i
		for i < n {
			c := b[i]
			if c == ',' || c == '}' || c == ']' || c == ' ' || c == '\t' || c == '\n' || c == '\r' {
				break
			}
			i++
		}
		return i, i > start
	}
}

func validateCompactJSONNumber(b []byte, i int) (int, bool) {
	n := len(b)
	if i < n && b[i] == '-' {
		i++
	}
	if i >= n {
		return 0, false
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return 0, false
	}
	if i < n && b[i] == '.' {
		i++
		if i >= n || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < n && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= n || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i, true
}

func validateCompactJSONValue(b []byte, i, depth int) (next, extra int, ok bool) {
	n := len(b)
	if depth > 1024 || i >= n {
		return 0, 0, false
	}
	switch b[i] {
	case '"':
		return skipJSONStringCountEsc(b, i)
	case '{':
		return validateCompactJSONObject(b, i, depth+1)
	case '[':
		i++
		if i >= n {
			return 0, 0, false
		}
		if b[i] == ']' {
			return i + 1, 0, true
		}
		for {
			var ex int
			i, ex, ok = validateCompactJSONValue(b, i, depth+1)
			if !ok {
				return 0, 0, false
			}
			extra += ex
			if i >= n {
				return 0, 0, false
			}
			if b[i] == ',' {
				i++
				continue
			}
			if b[i] == ']' {
				return i + 1, extra, true
			}
			return 0, 0, false
		}
	case 't':
		if i+4 <= n && string(b[i:i+4]) == "true" {
			return i + 4, 0, true
		}
		return 0, 0, false
	case 'f':
		if i+5 <= n && string(b[i:i+5]) == "false" {
			return i + 5, 0, true
		}
		return 0, 0, false
	case 'n':
		if i+4 <= n && string(b[i:i+4]) == "null" {
			return i + 4, 0, true
		}
		return 0, 0, false
	default:
		next, ok = validateCompactJSONNumber(b, i)
		return next, 0, ok
	}
}

func validateCompactJSONObject(b []byte, i, depth int) (next, extra int, ok bool) {
	n := len(b)
	if depth > 1024 || i >= n || b[i] != '{' {
		return 0, 0, false
	}
	i++
	if i >= n {
		return 0, 0, false
	}
	if b[i] == '}' {
		return i + 1, 0, true
	}
	for {
		var ex int
		i, ex, ok = skipJSONStringCountEsc(b, i)
		if !ok {
			return 0, 0, false
		}
		extra += ex
		if i >= n || b[i] != ':' {
			return 0, 0, false
		}
		i++
		i, ex, ok = validateCompactJSONValue(b, i, depth+1)
		if !ok {
			return 0, 0, false
		}
		extra += ex
		if i >= n {
			return 0, 0, false
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			return i + 1, extra, true
		}
		return 0, 0, false
	}
}

// scanCompactJSONObjectArray validates a compact JSON array of JSON objects
// starting at b[i] == '[' against strict RFC 8259 JSON grammar. It rejects
// formatting whitespace outside strings or non-object elements so callers can
// fall back to json.Unmarshal+Marshal for guaranteed byte-for-byte HTML equivalence.
func scanCompactJSONObjectArray(b []byte, i, captureN int) (end, count, nthEnd, extra int, ok bool) {
	n := len(b)
	if i >= n || b[i] != '[' {
		return 0, 0, 0, 0, false
	}
	i++
	if i >= n {
		return 0, 0, 0, 0, false
	}
	if b[i] == ']' {
		return i + 1, 0, i, 0, true
	}
	for {
		var ex int
		i, ex, ok = validateCompactJSONObject(b, i, 1)
		if !ok {
			return 0, 0, 0, 0, false
		}
		count++
		extra += ex
		if captureN > 0 && count == captureN {
			nthEnd = i
		}
		if i >= n {
			return 0, 0, 0, 0, false
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == ']' {
			if captureN > 0 && count < captureN {
				nthEnd = i
			}
			return i + 1, count, nthEnd, extra, true
		}
		return 0, 0, 0, 0, false
	}
}

// extractSnapshotEvidenceSpans locates the raw compact byte spans of
// evidence.tests and evidence.files in one zero-alloc scan.
func extractSnapshotEvidenceSpans(b []byte) (snapshotEvidenceSpans, bool) {
	var sp snapshotEvidenceSpans
	n := len(b)
	i := skipWS(b, 0)
	if i >= n || b[i] != '{' {
		return sp, false
	}
	i = skipWS(b, i+1)
	if i < n && b[i] == '}' {
		return sp, false
	}
	seenEv, seenTests, seenFiles := false, false, false
	for i < n {
		keyEnd, ok := skipJSONStringFast(b, i)
		if !ok {
			return sp, false
		}
		key := b[i+1 : keyEnd-1]
		if bytesIndexByte(key, '\\') >= 0 {
			return sp, false
		}
		i = skipWS(b, keyEnd)
		if i >= n || b[i] != ':' {
			return sp, false
		}
		i = skipWS(b, i+1)
		if string(key) == "evidence" {
			if seenEv || i >= n || b[i] != '{' {
				return sp, false
			}
			seenEv = true
			i = skipWS(b, i+1)
			if i < n && b[i] == '}' {
				i++
			} else {
				for i < n {
					ekEnd, ok := skipJSONStringFast(b, i)
					if !ok {
						return sp, false
					}
					ek := b[i+1 : ekEnd-1]
					if bytesIndexByte(ek, '\\') >= 0 {
						return sp, false
					}
					i = skipWS(b, ekEnd)
					if i >= n || b[i] != ':' {
						return sp, false
					}
					i = skipWS(b, i+1)
					switch string(ek) {
					case "tests":
						if seenTests {
							return sp, false
						}
						seenTests = true
						sp.testsStart = i
						if i+4 <= n && string(b[i:i+4]) == "null" {
							sp.testsNull = true
							i += 4
							sp.testsEnd = i
						} else {
							end, cnt, _, extra, ok := scanCompactJSONObjectArray(b, i, 0)
							if !ok {
								return sp, false
							}
							sp.testsEnd = end
							sp.testCount = cnt
							sp.extraEscBytes += extra
							i = end
						}
					case "files":
						if seenFiles {
							return sp, false
						}
						seenFiles = true
						sp.filesStart = i
						if i+4 <= n && string(b[i:i+4]) == "null" {
							sp.filesNull = true
							i += 4
							sp.filesEnd = i
						} else {
							end, cnt, nthEnd, extra, ok := scanCompactJSONObjectArray(b, i, 20)
							if !ok {
								return sp, false
							}
							sp.filesEnd = end
							sp.fileCount = cnt
							sp.files20End = nthEnd
							sp.extraEscBytes += extra
							i = end
						}
					default:
						next, ok := skipJSONValueFast(b, i)
						if !ok {
							return sp, false
						}
						i = next
					}
					i = skipWS(b, i)
					if i >= n {
						return sp, false
					}
					if b[i] == ',' {
						i = skipWS(b, i+1)
						continue
					}
					if b[i] == '}' {
						i++
						break
					}
					return sp, false
				}
			}
		} else {
			next, ok := skipJSONValueFast(b, i)
			if !ok {
				return sp, false
			}
			i = next
		}
		i = skipWS(b, i)
		if i >= n {
			return sp, false
		}
		if b[i] == ',' {
			i = skipWS(b, i+1)
			continue
		}
		if b[i] == '}' {
			i = skipWS(b, i+1)
			return sp, i == n && seenEv && seenTests && seenFiles
		}
		return sp, false
	}
	return sp, false
}

func bytesIndexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// writeHTMLEscapedJSON writes raw JSON bytes to sb while applying the exact
// HTML-safety escapes that encoding/json.Marshal applies (<, >, &, U+2028, U+2029).
func writeHTMLEscapedJSON(sb *strings.Builder, b []byte) {
	start := 0
	n := len(b)
	for i := 0; i < n; i++ {
		switch b[i] {
		case '<':
			sb.Write(b[start:i])
			sb.WriteString(`\u003c`)
			start = i + 1
		case '>':
			sb.Write(b[start:i])
			sb.WriteString(`\u003e`)
			start = i + 1
		case '&':
			sb.Write(b[start:i])
			sb.WriteString(`\u0026`)
			start = i + 1
		case 0xe2:
			if i+2 < n && b[i+1] == 0x80 && (b[i+2] == 0xa8 || b[i+2] == 0xa9) {
				sb.Write(b[start:i])
				if b[i+2] == 0xa8 {
					sb.WriteString(`\u2028`)
				} else {
					sb.WriteString(`\u2029`)
				}
				i += 2
				start = i + 1
			}
		}
	}
	sb.Write(b[start:])
}

func renderTestsPageFast(tp *testsPolicy) (string, bool, error) {
	raw, err := os.ReadFile(testsInventoryCache())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	sp, ok := extractSnapshotEvidenceSpans(raw)
	if !ok {
		return "", false, nil
	}
	// Replace the two large arrays with [] to unmarshal only small metadata.
	s1Start, s1End := sp.testsStart, sp.testsEnd
	s2Start, s2End := sp.filesStart, sp.filesEnd
	if s2Start < s1Start {
		s1Start, s1End, s2Start, s2End = s2Start, s2End, s1Start, s1End
	}
	metaBuf := make([]byte, 0, s1Start+2+(s2Start-s1End)+2+(len(raw)-s2End))
	metaBuf = append(metaBuf, raw[:s1Start]...)
	metaBuf = append(metaBuf, '[', ']')
	metaBuf = append(metaBuf, raw[s1End:s2Start]...)
	metaBuf = append(metaBuf, '[', ']')
	metaBuf = append(metaBuf, raw[s2End:]...)

	var data testsSnapshot
	if err := json.Unmarshal(metaBuf, &data); err != nil {
		return "", false, nil
	}
	var topFiles []fileRow
	if !sp.filesNull && sp.fileCount > 0 {
		var topRaw []byte
		if sp.fileCount <= 20 {
			topRaw = raw[sp.filesStart:sp.filesEnd]
		} else {
			topRaw = make([]byte, 0, sp.files20End-sp.filesStart+1)
			topRaw = append(topRaw, raw[sp.filesStart:sp.files20End]...)
			topRaw = append(topRaw, ']')
		}
		if err := json.Unmarshal(topRaw, &topFiles); err != nil {
			return "", false, nil
		}
	}
	moveKeys := [][2]string{}
	for _, t := range data.Suggestions.Move {
		moveKeys = append(moveKeys, [2]string{t.File, t.Name})
	}
	moveKeysJSON, err := json.Marshal(moveKeys)
	if err != nil {
		return "", false, err
	}
	rawTests := []byte("[]")
	if !sp.testsNull {
		rawTests = raw[sp.testsStart:sp.testsEnd]
	}
	rawFiles := []byte("[]")
	if !sp.filesNull {
		rawFiles = raw[sp.filesStart:sp.filesEnd]
	}
	page, err := assembleTestsPage(tp, data, sp.testCount, sp.fileCount, topFiles, nil, rawTests, rawFiles, moveKeysJSON, sp.extraEscBytes)
	return page, err == nil, err
}

func assembleTestsPage(tp *testsPolicy, data testsSnapshot, testCount, fileCount int, topFiles []fileRow, prebuiltSelections, rawTests, rawFiles, moveKeysJSON []byte, extraEscBytes int) (string, error) {
	pg := &testsPage{tp: tp, data: data, policy: data.Policy}
	if len(pg.policy) == 0 {
		var err error
		if pg.policy, err = tp.workflowPolicies(); err != nil {
			return "", err
		}
	}
	evidence, stats := data.Evidence, data.Stats
	freshness := "No jobs snapshot yet. Run <code>pr-coord tests --refresh</code>."
	if at := data.ActivityAt; at != "" {
		freshness = `Jobs snapshot <time datetime="` + esc(at) + `">` + esc(clip(at, 0, 10)) + " " + esc(clip(at, 11, 16)) + ` UTC</time>`
	}
	jobStats := Thousands(stats.Records) + " workflow records · " + Thousands(stats.Pending) + " still running · " +
		Thousands(stats.Missing) + " completed records without available jobs · " + Thousands(data.JobErrors) + " failed attempt fetches."
	if data.Partial {
		jobStats += " Collection is still partial; costs shown are lower bounds."
	}
	historical := ""
	if data.HistoricalMainOSHours != 0 {
		historical = `<p class="section-note">Older main-push OS suites account for ` + showNumber(data.HistoricalMainOSHours) + ` ` +
			"recorded runner hours in this window. Use the stage policy above to see when those suites now run.</p>"
	}
	evidenceText := "No pytest reports loaded yet."
	if testCount > 0 {
		totals := evidence.Totals
		evidenceText = Thousands(testCount) + " distinct test IDs, " + Thousands(totals.Runs) + " observations and " +
			showNumber(totals.Seconds/3600) + " " +
			"case-hours from " + Thousands(totals.Reports) + " reports across " + Thousands(fileCount) + " files " +
			"(" + Thousands(evidence.TrackedFiles) + " test files in the current tree). " +
			esc(clip(evidence.From, 0, 10)) + " to " + esc(clip(evidence.To, 0, 10)) + " UTC."
	}
	replacer := strings.NewReplacer(
		"@@FRESH@@", freshness,
		"@@POLICY@@", "Current rules from checkout <code>"+esc(cmp.Or(data.Head, "HEAD"))+"</code>. "+esc(P.Cfg.Tests.PolicyNote),
		"@@STAGES@@", pg.stageOverview(),
		"@@JOB_STATS@@", jobStats,
		"@@HISTORICAL_OS_COST@@", historical,
		"@@CHECKS@@", pg.checks(),
		"@@EVIDENCE@@", evidenceText,
		"@@SOURCES@@", pg.sourceCards(),
		"@@TIERS@@", groupBreakdown("Pytest tiers", evidence.Tiers),
		"@@AREAS@@", groupBreakdown("Pytest areas", evidence.Areas),
		"@@SLOW@@", fileBreakdown("Slowest test files", topFiles),
		"@@CANDIDATES@@", pg.candidates(),
		"__PR_WEB__", P.Web,
	)
	head := replacer.Replace(testsPageBeforeData)
	tail := replacer.Replace(testsPageAfterData)
	var out strings.Builder
	if prebuiltSelections != nil {
		out.Grow(len(head) + len(prebuiltSelections) + len(tail))
		out.WriteString(head)
		out.Write(prebuiltSelections)
		out.WriteString(tail)
		return out.String(), nil
	}
	out.Grow(len(head) + len(rawTests) + len(rawFiles) + len(moveKeysJSON) + extraEscBytes + len(tail) + 64)
	out.WriteString(head)
	out.WriteString(`{"testData":`)
	writeHTMLEscapedJSON(&out, rawTests)
	out.WriteString(`,"allFiles":`)
	writeHTMLEscapedJSON(&out, rawFiles)
	out.WriteString(`,"moveKeys":`)
	out.Write(moveKeysJSON)
	out.WriteByte('}')
	out.WriteString(tail)
	return out.String(), nil
}

// testsPageTemplate is the page; @@NAME@@ tokens and __PR_WEB__ are
// substituted.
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
const moveKey = (f, n) => ` + "`" + `${f}\0${n}` + "`" + `;
const moveMap = new Map();
for (const [f, n] of moveKeys) moveMap.set(moveKey(f, n), true);
const moveList = moveMap.size ? testData.filter(t => moveMap.has(moveKey(t.file, t.name))).sort((a,b) => b.premerge - a.premerge) : [];
const viewCache = {all: testData, files: allFiles, move: moveList};
let hayReady = false;
function ensureHay() {
  if (hayReady) return;
  for (const t of testData) t._q = ` + "`" + `${t.file || ''} ${t.name} ${t.area}` + "`" + `.toLowerCase();
  for (const t of allFiles) t._q = ` + "`" + `${t.file || ''} ${t.name} ${t.area}` + "`" + `.toLowerCase();
  hayReady = true;
}
function baseList(v) {
  if (viewCache[v]) return viewCache[v];
  let list = testData;
  if (v === 'never') list = list.filter(t => t.outcomes.pass && !t.outcomes.fail);
  else if (v === 'real') list = list.filter(t => t.signals.real).sort((a,b) => b.prs - a.prs || b.signals.real - a.signals.real);
  else if (v === 'flaky') list = list.filter(t => t.signals.flaky).sort((a,b) => b.signals.flaky - a.signals.flaky || b.seconds - a.seconds);
  else if (v === 'failed') list = list.filter(t => t.outcomes.fail).sort((a,b) => b.outcomes.fail - a.outcomes.fail);
  viewCache[v] = list;
  return list;
}
const nf = new Intl.NumberFormat('en', {maximumFractionDigits: 2});
const labels = {real:'likely real', persistent:'repeat failure', flaky:'flaky', infra:'environment', unknown:'unclassified'};
let pageIndex = 0, cachedView = '', cachedQuery = '', cachedList = null;
function selected() {
  const v = view.value, query = search.value.trim().toLowerCase();
  if (cachedList !== null && v === cachedView && query === cachedQuery) return cachedList;
  let list = baseList(v);
  if (query) {
    ensureHay();
    list = list.filter(t => t._q.includes(query));
  }
  cachedView = v; cachedQuery = query; cachedList = list;
  return list;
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
