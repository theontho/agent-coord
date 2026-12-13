package main

// Summarize immutable run attempts and JUnit observations without inventing
// outcomes.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func testsMetricsAnnotations() string { return filepath.Join(P.Data, "tests_inventory_annotations") }

const testsMetricsInfra = `(?i)lost (?:communication|connection)|runner (?:has |is )?(?:lost|disconnected|unavailable)|` +
	`failed to acquire runner|failed to start the runner|job was abandoned|` +
	`job .* exceeded (?:the )?maximum execution time|the operation was canceled due to a timeout|` +
	`upstream package mirror unreachable|fetching artifact metadata failed|` +
	`github actions service (?:is |was )?(?:unavailable|degraded)`

func testsMetricsGates() []any {
	return evidenceIter(P.Get("landing", "aggregate_checks", []any{"required"}))
}

func testsMetricsSuiteFiles() []any { return evidenceIter(P.Get("tests", "suite_workflows", []any{})) }
func testsMetricsBuckets() *Map     { return evidenceAsMap(P.Get("tests", "areas", NewMap())) }

// testsMetricsRepoGit runs git in the checkout (patchable).
var testsMetricsRepoGit = func(args ...string) string {
	return Run(append([]string{"git"}, args...), RunOpts{Cwd: testsInventoryRoot(), Check: true, Capture: true}).Stdout
}

// testsMetricsArea is the configured product area of a test file.
func testsMetricsArea(file string) string {
	name := evidencePathName(file)
	buckets := testsMetricsBuckets()
	for _, key := range buckets.Keys() {
		if evidenceSearch(Str(buckets.Get(key)), name) != nil {
			return key
		}
	}
	return "Other functionality"
}

// testsMetricsSourceChange returns, per test file, the last change on HEAD
// to a directly imported product module; no guess for external tools.
func testsMetricsSourceChange(files []string) map[string]string {
	root := testsInventoryRoot()
	modules := map[string]string{}
	var importRoots []string
	for _, r := range evidenceIter(P.Get("tests", "python_import_roots", []any{"src", "."})) {
		importRoots = append(importRoots, evidenceJoin(root, Str(r)))
	}
	var sourceRoots []string
	for _, r := range evidenceIter(P.Get("tests", "source_roots", []any{"src", "scripts"})) {
		sourceRoots = append(sourceRoots, Str(r))
	}
	for _, r := range sourceRoots {
		for _, source := range evidenceGlob(evidenceJoin(root, r), "**/*.py") {
			for _, parent := range importRoots {
				rel, ok := evidenceRelative(source, parent)
				if !ok {
					continue
				}
				parts := evidencePathParts(rel)
				if n := len(parts); n > 0 {
					last := parts[n-1]
					if i := strings.LastIndex(last, "."); i > 0 && i < len(last)-1 {
						parts[n-1] = last[:i]
					}
				}
				name := strings.TrimSuffix(strings.Join(parts, "."), ".__init__")
				relRoot, _ := evidenceRelative(source, root)
				modules[name] = relRoot
				break
			}
		}
	}
	dependencies := map[string]map[string]bool{}
	for _, file := range files {
		data, err := os.ReadFile(evidenceJoin(root, file))
		if err != nil {
			continue
		}
		imported, ok := evidencePythonImports(data)
		if !ok {
			continue
		}
		deps := map[string]bool{}
		for _, k := range imported {
			if m, ok := modules[k]; ok {
				deps[m] = true
			}
		}
		dependencies[file] = deps
	}
	wanted := map[string]bool{}
	for _, deps := range dependencies {
		for d := range deps {
			wanted[d] = true
		}
	}
	recent := map[string]string{}
	if len(wanted) > 0 {
		sha := strings.TrimSpace(testsMetricsRepoGit("rev-parse", "HEAD"))
		path := filepath.Join(testsInventoryHere(), "tests_inventory_git.json")
		saved, _ := testsInventoryLoad(path, NewMap()).(*Map)
		changes, _ := saved.GetOr("changes", NewMap()).(*Map)
		covered := saved.Get("head") == sha
		for w := range wanted {
			if !changes.Has(w) {
				covered = false
			}
		}
		if covered {
			for _, k := range changes.Keys() {
				recent[k] = Str(changes.Get(k))
			}
		} else {
			date := ""
			for _, line := range splitLines(testsMetricsRepoGit(append([]string{"log", "--format=@%as", "--name-only", "HEAD", "--"}, sourceRoots...)...)) {
				if strings.HasPrefix(line, "@") {
					date = line[1:]
				} else if _, seen := recent[line]; wanted[line] && !seen {
					recent[line] = date
				}
			}
			keys := make([]string, 0, len(wanted))
			for w := range wanted {
				keys = append(keys, w)
			}
			sort.Strings(keys)
			out := NewMap()
			for _, k := range keys {
				out.Set(k, recent[k])
			}
			testsInventorySave(path, NewMap("head", sha, "changes", out))
		}
	}
	result := map[string]string{}
	for file, deps := range dependencies {
		best := ""
		for d := range deps {
			if recent[d] > best {
				best = recent[d]
			}
		}
		result[file] = best
	}
	return result
}

// evidenceJoin is Path(a) / b (absolute b replaces a; "." is dropped).
func evidenceJoin(a, b string) string {
	if filepath.IsAbs(b) || strings.HasPrefix(b, "/") {
		return filepath.Clean(b)
	}
	return filepath.Join(a, b)
}

// evidenceRelative is path relative to base, slash-separated, when path is
// base or inside it.
func evidenceRelative(path, base string) (string, bool) {
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return filepath.ToSlash(rel), true
}

// ---- Python import scanner (ast.Import / ast.ImportFrom level 0) ----

// evidencePythonImports lists the names ast.walk would collect from Import
// nodes (alias names) and level-0 ImportFrom nodes (module and
// module.alias) anywhere in the file. ok is false when the source is
// detectably invalid (Python's ast.parse raises SyntaxError and the file is
// skipped): undecodable UTF-8 without a coding cookie, NUL bytes,
// unterminated strings, unbalanced brackets, a trailing line continuation
// or characters Python never accepts outside strings ($ ? `). Other syntax
// errors are not detected, so such files still contribute their imports.
func evidencePythonImports(data []byte) (names []string, ok bool) {
	if strings.IndexByte(string(data), 0) >= 0 {
		return nil, false
	}
	src := string(data)
	src = strings.TrimPrefix(src, "\ufeff")
	if !utf8.ValidString(src) {
		if !evidenceLatinCookie(src) {
			return nil, false
		}
		runes := make([]rune, len(data))
		for i, b := range data {
			runes[i] = rune(b)
		}
		src = string(runes)
	}
	toks, ok := evidenceTokenize(src)
	if !ok {
		return nil, false
	}
	// Split into statements: logical lines, ';' and ':' at bracket depth 0.
	start := true
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind == tokNewline || (t.kind == tokOp && (t.text == ";" || t.text == ":") && t.depth == 0) {
			start = true
			continue
		}
		if !start {
			continue
		}
		start = false
		if t.kind != tokName {
			continue
		}
		// Python 3.15 lazy imports (PEP 810): `lazy import x`, `lazy from x import y`.
		if t.text == "lazy" && i+1 < len(toks) && toks[i+1].kind == tokName && (toks[i+1].text == "import" || toks[i+1].text == "from") {
			i++
			t = toks[i]
		}
		switch t.text {
		case "import":
			i = evidenceParseImport(toks, i+1, &names)
		case "from":
			i = evidenceParseFrom(toks, i+1, &names)
		}
	}
	return names, true
}

func evidenceLatinCookie(src string) bool {
	lines := strings.SplitN(src, "\n", 3)
	if len(lines) > 2 {
		lines = lines[:2]
	}
	for _, line := range lines {
		m := evidenceSearch(`^[ \t\f]*#.*?coding[:=][ \t]*([-\w.]+)`, line)
		if m != nil {
			enc := strings.ToLower(strings.ReplaceAll(m[1], "_", "-"))
			return enc != "utf-8" && enc != "utf8"
		}
	}
	return false
}

const (
	tokName = iota
	tokOp
	tokOther
	tokNewline
)

type evidenceToken struct {
	kind  int
	text  string
	depth int
}

func evidenceIsIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_ID_Start, r)
}

func evidenceIsIdentPart(r rune) bool {
	return evidenceIsIdentStart(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) ||
		unicode.Is(unicode.Nd, r) || unicode.Is(unicode.Pc, r) || unicode.Is(unicode.Other_ID_Continue, r)
}

func evidenceStringPrefix(s string) bool {
	switch strings.ToLower(s) {
	case "r", "u", "b", "f", "t", "br", "rb", "fr", "rf", "tr", "rt":
		return true
	}
	return false
}

// evidenceTokenize produces names, operators and logical NEWLINE tokens,
// skipping comments and string literals (f-string replacement fields are
// scanned for nested strings but contribute no tokens).
func evidenceTokenize(src string) ([]evidenceToken, bool) {
	toks, fail := evidenceTokenizeAt(src)
	return toks, fail < 0
}

// evidenceTokenizeAt returns the tokens, or the rune offset of the first
// detected syntax error (-1 when none).
func evidenceTokenizeAt(src string) ([]evidenceToken, int) {
	var toks []evidenceToken
	var brackets []rune
	rs := []rune(src)
	n := len(rs)
	pairs := map[rune]rune{')': '(', ']': '[', '}': '{'}
	for i := 0; i < n; {
		c := rs[i]
		switch {
		case c == '#':
			for i < n && rs[i] != '\n' && rs[i] != '\r' {
				i++
			}
		case c == '\\':
			j := i + 1
			if j < n && rs[j] == '\r' {
				j++
			}
			if j < n && rs[j] == '\n' {
				i = j + 1
				if i >= n {
					return nil, i
				}
				continue
			}
			if j < n && rs[j-1] == '\r' {
				i = j
				continue
			}
			return nil, i
		case c == '\n' || c == '\r':
			if len(brackets) == 0 && len(toks) > 0 && toks[len(toks)-1].kind != tokNewline {
				toks = append(toks, evidenceToken{kind: tokNewline})
			}
			i++
		case c == ' ' || c == '\t' || c == '\f':
			i++
		case c == '"' || c == '\'':
			end, ok := evidenceSkipString(rs, i, "")
			if !ok {
				return nil, i
			}
			toks = append(toks, evidenceToken{kind: tokOther, text: "str", depth: len(brackets)})
			i = end
		case evidenceIsIdentStart(c):
			j := i
			for j < n && evidenceIsIdentPart(rs[j]) {
				j++
			}
			word := string(rs[i:j])
			if j < n && (rs[j] == '"' || rs[j] == '\'') && evidenceStringPrefix(word) {
				end, ok := evidenceSkipString(rs, j, strings.ToLower(word))
				if !ok {
					return nil, i
				}
				toks = append(toks, evidenceToken{kind: tokOther, text: "str", depth: len(brackets)})
				i = end
				continue
			}
			toks = append(toks, evidenceToken{kind: tokName, text: word, depth: len(brackets)})
			i = j
		case unicode.IsDigit(c) || (c == '.' && i+1 < n && unicode.IsDigit(rs[i+1])):
			j := i
			for j < n && (evidenceIsIdentPart(rs[j]) || rs[j] == '.' ||
				((rs[j] == '+' || rs[j] == '-') && (rs[j-1] == 'e' || rs[j-1] == 'E') && !strings.ContainsAny(string(rs[i:j]), "xX"))) {
				j++
			}
			toks = append(toks, evidenceToken{kind: tokOther, text: "num", depth: len(brackets)})
			i = j
		case c == '(' || c == '[' || c == '{':
			toks = append(toks, evidenceToken{kind: tokOp, text: string(c), depth: len(brackets)})
			brackets = append(brackets, c)
			i++
		case c == ')' || c == ']' || c == '}':
			if len(brackets) == 0 || brackets[len(brackets)-1] != pairs[c] {
				return nil, i
			}
			brackets = brackets[:len(brackets)-1]
			toks = append(toks, evidenceToken{kind: tokOp, text: string(c), depth: len(brackets)})
			i++
		case c == '$' || c == '?' || c == '`':
			return nil, i
		case c == '.' && i+2 < n && rs[i+1] == '.' && rs[i+2] == '.':
			toks = append(toks, evidenceToken{kind: tokOp, text: "...", depth: len(brackets)})
			i += 3
		case c == ':' && i+1 < n && rs[i+1] == '=':
			toks = append(toks, evidenceToken{kind: tokOp, text: ":=", depth: len(brackets)})
			i += 2
		default:
			toks = append(toks, evidenceToken{kind: tokOp, text: string(c), depth: len(brackets)})
			i++
		}
	}
	if len(brackets) != 0 {
		return nil, n
	}
	toks = append(toks, evidenceToken{kind: tokNewline})
	return toks, -1
}

// evidenceSkipString returns the index after the string literal starting
// at the quote rs[i]; prefix decides raw and f-string handling.
func evidenceSkipString(rs []rune, i int, prefix string) (int, bool) {
	n := len(rs)
	q := rs[i]
	raw := strings.Contains(prefix, "r")
	fmtStr := strings.Contains(prefix, "f") || strings.Contains(prefix, "t")
	triple := i+2 < n && rs[i+1] == q && rs[i+2] == q
	j := i + 1
	if triple {
		j = i + 3
	}
	for j < n {
		c := rs[j]
		switch {
		case c == '\\':
			if fmtStr && !raw && j+2 < n && rs[j+1] == 'N' && rs[j+2] == '{' {
				for j < n && rs[j] != '}' && rs[j] != q {
					j++
				}
				continue
			}
			if fmtStr && raw && j+1 < n && (rs[j+1] == '{' || rs[j+1] == '}') {
				j++
				continue
			}
			if j+2 < n && rs[j+1] == '\r' && rs[j+2] == '\n' {
				j += 3
				continue
			}
			j += 2
			continue
		case !triple && (c == '\n' || c == '\r'):
			return 0, false
		case c == q:
			if !triple {
				return j + 1, true
			}
			if j+2 < n && rs[j+1] == q && rs[j+2] == q {
				return j + 3, true
			}
		case fmtStr && c == '{':
			if j+1 < n && rs[j+1] == '{' {
				j += 2
				continue
			}
			end, ok := evidenceSkipField(rs, j+1, q, triple, raw)
			if !ok {
				return 0, false
			}
			j = end
			continue
		}
		j++
	}
	return 0, false
}

// evidenceSkipField skips an f-string replacement field up to its closing
// brace, following nested brackets, strings and comments (PEP 701) and the
// format spec after a top-level ':' (which may hold nested fields).
func evidenceSkipField(rs []rune, j int, q rune, triple, raw bool) (int, bool) {
	depth := 0
	n := len(rs)
	for j < n {
		c := rs[j]
		switch {
		case c == '"' || c == '\'':
			k := j - 1
			for k >= 0 && evidenceIsIdentPart(rs[k]) {
				k--
			}
			end, ok := evidenceSkipString(rs, j, strings.ToLower(string(rs[k+1:j])))
			if !ok {
				return 0, false
			}
			j = end
			continue
		case c == '#':
			for j < n && rs[j] != '\n' {
				j++
			}
			continue
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']':
			depth--
		case c == '}':
			if depth == 0 {
				return j + 1, true
			}
			depth--
		case c == '!' && depth == 0 && j+1 < n && rs[j+1] != '=':
			j++
			continue
		case c == ':' && depth == 0:
			return evidenceSkipSpec(rs, j+1, q, triple, raw)
		}
		j++
	}
	return 0, false
}

// evidenceSkipSpec skips a format spec up to the field's closing brace.
func evidenceSkipSpec(rs []rune, j int, q rune, triple, raw bool) (int, bool) {
	n := len(rs)
	for j < n {
		c := rs[j]
		switch {
		case c == '}':
			return j + 1, true
		case c == '{':
			end, ok := evidenceSkipField(rs, j+1, q, triple, raw)
			if !ok {
				return 0, false
			}
			j = end
			continue
		case c == '\\' && !raw:
			j += 2
			continue
		case c == q && !triple:
			return 0, false
		case !triple && (c == '\n' || c == '\r'):
			return 0, false
		}
		j++
	}
	return 0, false
}

// evidenceDotted reads NAME ('.' NAME)* starting at toks[i].
func evidenceDotted(toks []evidenceToken, i int) (string, int) {
	if i >= len(toks) || toks[i].kind != tokName {
		return "", i
	}
	parts := []string{toks[i].text}
	i++
	for i+1 < len(toks) && toks[i].kind == tokOp && toks[i].text == "." && toks[i+1].kind == tokName {
		parts = append(parts, toks[i+1].text)
		i += 2
	}
	return strings.Join(parts, "."), i
}

// evidenceParseImport handles `import a.b as c, d`; returns the index of
// the last consumed token.
func evidenceParseImport(toks []evidenceToken, i int, names *[]string) int {
	for {
		name, j := evidenceDotted(toks, i)
		if name == "" {
			return i - 1
		}
		*names = append(*names, name)
		i = j
		if i+1 < len(toks) && toks[i].kind == tokName && toks[i].text == "as" {
			i += 2
		}
		if i < len(toks) && toks[i].kind == tokOp && toks[i].text == "," {
			i++
			continue
		}
		return i - 1
	}
}

// evidenceParseFrom handles `from [.]*module import names`.
func evidenceParseFrom(toks []evidenceToken, i int, names *[]string) int {
	level := 0
	for i < len(toks) && toks[i].kind == tokOp && (toks[i].text == "." || toks[i].text == "...") {
		level += len(toks[i].text)
		i++
	}
	module, j := evidenceDotted(toks, i)
	i = j
	if i >= len(toks) || toks[i].kind != tokName || toks[i].text != "import" {
		return i - 1
	}
	i++
	paren := i < len(toks) && toks[i].kind == tokOp && toks[i].text == "("
	if paren {
		i++
	}
	var aliases []string
	for i < len(toks) {
		t := toks[i]
		if t.kind == tokOp && t.text == "*" {
			aliases = append(aliases, "*")
			i++
		} else if t.kind == tokName {
			aliases = append(aliases, t.text)
			i++
			if i+1 < len(toks) && toks[i].kind == tokName && toks[i].text == "as" {
				i += 2
			}
		} else {
			break
		}
		if i < len(toks) && toks[i].kind == tokOp && toks[i].text == "," {
			i++
			continue
		}
		break
	}
	if paren && i < len(toks) && toks[i].kind == tokOp && toks[i].text == ")" {
		i++
	}
	if level == 0 && module != "" {
		*names = append(*names, module)
		for _, a := range aliases {
			*names = append(*names, module+"."+a)
		}
	}
	return i - 1
}

// ---- jobs ----

// testsMetricsDtFields is a job's (start, end) runner span, if known.
func testsMetricsDtFields(job *Map) (float64, float64, bool) {
	if !Truthy(Idx(job, "runner_name")) || !Truthy(Idx(job, "started_at")) || !Truthy(Idx(job, "completed_at")) {
		return 0, 0, false
	}
	start := evidenceTimestamp(testsInventoryParse(IdxStr(job, "started_at")))
	end := evidenceTimestamp(testsInventoryParse(IdxStr(job, "completed_at")))
	if end >= start {
		return start, end, true
	}
	return 0, 0, false
}

// testsMetricsAnnotation returns cached (or, with refresh, fetched) failure
// annotation messages for a job.
func testsMetricsAnnotation(job *Map, refresh bool) []any {
	url, _ := job.Get("check_run_url").(string)
	ident := url[strings.LastIndex(url, "/")+1:]
	if !evidenceIsDigits(ident) {
		return []any{}
	}
	path := filepath.Join(testsMetricsAnnotations(), ident+".json")
	items := testsInventoryLoad(path, nil)
	if items == nil && refresh {
		var fetched []any
		exc := Try(func() {
			fetched = []any{}
			for _, a := range testsInventoryAPI("check-runs/"+ident+"/annotations", "__array__") {
				m := evidenceAsMap(a)
				if JSONEqual(m.Get("annotation_level"), "failure") {
					msg := m.Get("message")
					if !Truthy(msg) {
						msg = ""
					}
					fetched = append(fetched, msg)
				}
			}
			testsInventorySave(path, fetched)
		}, "RuntimeError", "SubprocessError")
		if exc != nil {
			return []any{}
		}
		items = fetched
	}
	if !Truthy(items) {
		return []any{}
	}
	return evidenceIter(items)
}

// testsMetricsBucket folds a conclusion into an outcome bucket.
func testsMetricsBucket(outcome any) string {
	s, _ := outcome.(string)
	switch s {
	case "success", "cancelled", "skipped":
		return s
	case "failure", "timed_out", "startup_failure", "action_required", "stale":
		return "failure"
	}
	return "other"
}

type testsMetricsGroup struct {
	stage, workflow, name string
	runs                  [][]*Map // jobs per run attempt
}

// testsMetricsJobsSummary rolls job attempts up into check families.
func testsMetricsJobsSummary(activity *Map, fetchAnnotations bool) ([]any, *Map) {
	var observations []*Map
	categorized := map[string]*testsMetricsGroup{}
	var catOrder []string
	add := func(key, workflow, name string, jobs []*Map) {
		k := evidenceTuple(key, workflow, name)
		g, ok := categorized[k]
		if !ok {
			g = &testsMetricsGroup{stage: key, workflow: workflow, name: name}
			categorized[k] = g
			catOrder = append(catOrder, k)
		}
		g.runs = append(g.runs, jobs)
	}
	statuses := newEvidenceCounter()
	for _, r := range evidenceIter(activity.GetOr("runs", []any{})) {
		run := evidenceAsMap(r)
		workflow := evidencePathName(strings.SplitN(IdxStr(run, "path"), "@", 2)[0])
		branch, _ := run.Get("head_branch").(string)
		key := testsPolicyStage(workflow, Str(Idx(run, "event")), branch)
		statuses.Add("records", 1)
		if !JSONEqual(Idx(run, "status"), "completed") {
			statuses.Add("pending", 1)
		}
		if JSONEqual(Idx(run, "conclusion"), "skipped") {
			add(key, workflow, "Whole workflow skipped", nil)
			statuses.Add("workflow_skips", 1)
		} else if JSONEqual(Idx(run, "status"), "completed") && !Truthy(run.Get("attempts")) {
			statuses.Add("missing", 1)
		}
		attempts := evidenceAsMap(run.GetOr("attempts", NewMap()))
		for _, attempt := range attempts.Keys() {
			grouped := NewMap()
			for _, j := range evidenceIter(attempts.Get(attempt)) {
				job := evidenceAsMap(j)
				row := job.Copy().UpdateKV(
					"run", Idx(run, "id"),
					"at", Idx(run, "created_at"),
					"attempt", parseInt(attempt),
					"sha", Idx(run, "head_sha"),
					"pr", testsReportsPrNumber(run),
					"stage", key,
					"workflow", workflow,
				)
				observations = append(observations, row)
				fam := testsPolicyFamily(IdxStr(job, "name"))
				list, _ := grouped.Get(fam).([]*Map)
				grouped.Set(fam, append(list, row))
			}
			for _, name := range grouped.Keys() {
				add(key, workflow, name, grouped.Get(name).([]*Map))
			}
		}
	}

	var failed []*Map
	for _, j := range observations {
		if testsMetricsBucket(Idx(j, "conclusion")) == "failure" {
			failed = append(failed, j)
		}
	}
	notes := make([][]any, len(failed))
	evidenceParallel(len(failed), 3, func(i int) { notes[i] = testsMetricsAnnotation(failed[i], fetchAnnotations) })
	annotations := map[string][]any{}
	for i, j := range failed {
		annotations[evidenceHashKey(Idx(j, "id"))] = notes[i]
	}

	byName := map[string][]*Map{}
	byPR := map[string][]*Map{}
	for _, job := range observations {
		byName[evidenceTuple(Idx(job, "workflow"), Idx(job, "stage"), Idx(job, "name"), Idx(job, "sha"))] = append(
			byName[evidenceTuple(Idx(job, "workflow"), Idx(job, "stage"), Idx(job, "name"), Idx(job, "sha"))], job)
		if Idx(job, "pr") != nil && JSONEqual(Idx(job, "stage"), "ready") {
			k := evidenceTuple(Idx(job, "workflow"), Idx(job, "stage"), Idx(job, "name"), Idx(job, "pr"))
			byPR[k] = append(byPR[k], job)
		}
	}
	order := func(job *Map) any {
		first := Idx(job, "started_at")
		if !Truthy(first) {
			first = Idx(job, "at")
		}
		return []any{first, Idx(job, "attempt"), Idx(job, "id")}
	}
	infraRe, envRe := evidenceRegex(testsMetricsInfra), evidenceRegex(testsReportsEnv)
	gates := testsMetricsGates()
	classify := func(job *Map) string {
		jobNotes := annotations[evidenceHashKey(Idx(job, "id"))]
		switch Idx(job, "conclusion") {
		case "timed_out", "startup_failure", "stale":
			return "infra"
		}
		for _, n := range jobNotes {
			s := evidenceStr(n)
			if infraRe.MatchString(s) || envRe.MatchString(s) {
				return "infra"
			}
		}
		if evidenceContains(gates, Idx(job, "name")) {
			return "summary"
		}
		var later []*Map
		for _, j := range byName[evidenceTuple(Idx(job, "workflow"), Idx(job, "stage"), Idx(job, "name"), Idx(job, "sha"))] {
			if evidenceCompare(order(j), order(job)) > 0 {
				later = append(later, j)
			}
		}
		for _, j := range later {
			if JSONEqual(Idx(j, "conclusion"), "success") {
				return "flaky"
			}
		}
		signature := map[string]bool{}
		for _, n := range jobNotes {
			s := evidenceStr(n)
			if evidenceFull(`Process completed with exit code \d+\.`, s) == nil {
				signature[s] = true
			}
		}
		if len(signature) > 0 {
			for _, j := range later {
				for _, n := range annotations[evidenceHashKey(Idx(j, "id"))] {
					if s, ok := n.(string); ok && signature[s] {
						return "real"
					}
				}
			}
		}
		if JSONEqual(Idx(job, "stage"), "ready") && Idx(job, "pr") != nil {
			for _, j := range byPR[evidenceTuple(Idx(job, "workflow"), Idx(job, "stage"), Idx(job, "name"), Idx(job, "pr"))] {
				if evidenceCompare(order(j), order(job)) > 0 && JSONEqual(Idx(j, "conclusion"), "success") && !JSONEqual(Idx(j, "sha"), Idx(job, "sha")) {
					return "real"
				}
			}
		}
		return "unknown"
	}
	classifications := map[string]string{}
	for _, j := range failed {
		classifications[evidenceHashKey(Idx(j, "id"))] = classify(j)
	}
	sort.SliceStable(catOrder, func(a, b int) bool {
		ga, gb := categorized[catOrder[a]], categorized[catOrder[b]]
		return evidenceCompare([]any{ga.stage, ga.workflow, ga.name}, []any{gb.stage, gb.workflow, gb.name}) < 0
	})
	days := testsInventoryDaysFloat()
	rows := []any{}
	for _, k := range catOrder {
		g := categorized[k]
		outcomes, signals := newEvidenceCounter(), newEvidenceCounter()
		var wall, runner []float64
		for _, jobs := range g.runs {
			states := map[string]bool{}
			for _, j := range jobs {
				states[testsMetricsBucket(Idx(j, "conclusion"))] = true
			}
			if len(states) == 0 {
				states["skipped"] = true
			}
			for _, state := range []string{"failure", "cancelled", "success", "other", "skipped"} {
				if states[state] {
					outcomes.Add(state, 1)
					break
				}
			}
			var spans [][2]float64
			for _, j := range jobs {
				if a, b, ok := testsMetricsDtFields(j); ok {
					spans = append(spans, [2]float64{a, b})
				}
			}
			if len(spans) > 0 {
				lo, hi := spans[0][0], spans[0][1]
				var durations []float64
				for _, s := range spans {
					if s[0] < lo {
						lo = s[0]
					}
					if s[1] > hi {
						hi = s[1]
					}
					durations = append(durations, s[1]-s[0])
				}
				wall = append(wall, (hi-lo)/60)
				runner = append(runner, evidenceFloat(evidenceSumFloats(durations))/60)
			}
			for _, j := range jobs {
				if c, ok := classifications[evidenceHashKey(Idx(j, "id"))]; ok {
					signals.Add(c, 1)
				}
			}
		}
		var why any
		if g.name == "Whole workflow skipped" {
			why = "The run was skipped without allocating a runner; individual job outcomes were not requested."
		} else {
			why = testsPolicyJobPurpose(g.workflow, g.name)
		}
		var wallV, minutesV any
		if len(wall) > 0 {
			wallV = evidenceRound(evidenceMedian(ToAny(wall)), 2)
		}
		if len(runner) > 0 {
			minutesV = evidenceRound(evidenceMedian(ToAny(runner)), 2)
		}
		rows = append(rows, NewMap(
			"stage", g.stage,
			"workflow", g.workflow,
			"name", g.name,
			"why", why,
			"outcomes", outcomes.Map(),
			"signals", signals.Map(),
			"attempts", len(g.runs),
			"allocated", len(runner),
			"wall", wallV,
			"minutes", minutesV,
			"hours", evidenceRound(evidenceDiv(evidenceSumFloats(runner), 60), 2),
			"per_day", roundTo(float64(len(runner))/days, 2),
		))
	}
	return rows, statuses.Map()
}

// evidenceStr asserts a string (re.search on others raises TypeError).
func evidenceStr(v any) string {
	s, ok := v.(string)
	if !ok {
		panic(TypeError("expected string or bytes-like object, got '" + typeName(v) + "'"))
	}
	return s
}

// testsMetricsTestTiers runs tests.tiers_command with the sorted file list.
func testsMetricsTestTiers(files []string) *Map {
	command := P.Command("tests", "tiers_command", nil, nil)
	if len(command) == 0 {
		return NewMap()
	}
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	input := JSONCompact(ToAny(sorted))
	result := Run(command, RunOpts{Input: &input, Cwd: testsInventoryRoot(), Capture: true, Timeout: 180, Check: true})
	v, err := JSONLoadsString(result.Stdout)
	if err != nil {
		panic(err)
	}
	return evidenceAsMap(v)
}

type testsMetricsObs struct {
	report *Map
	c      []any
}

// testsMetricsEvidenceSummary classifies per-test JUnit observations.
func testsMetricsEvidenceSummary(reportData *Map, runs []any) *Map {
	latest := map[string]*evidenceSet{}
	window := func(sha any) *evidenceSet {
		k := evidenceHashKey(sha)
		if latest[k] == nil {
			latest[k] = &evidenceSet{}
		}
		return latest[k]
	}
	for _, r := range runs {
		run := evidenceAsMap(r)
		if JSONEqual(Idx(run, "event"), "pull_request") {
			if pr := testsReportsPrNumber(run); pr != nil {
				window(Idx(run, "head_sha")).Add(pr)
			}
		}
	}
	reports := evidenceIter(reportData.GetOr("reports", []any{}))
	for _, r := range reports {
		report := evidenceAsMap(r)
		if JSONEqual(Idx(report, "stage"), "ready") && Idx(report, "pr") != nil {
			window(Idx(report, "sha")).Add(Idx(report, "pr"))
		}
	}
	indexed := map[string][]testsMetricsObs{}
	var indexOrder []string
	indexKeys := map[string][2]any{}
	for _, r := range reports {
		report := evidenceAsMap(r)
		candidates := window(Idx(report, "sha"))
		if JSONEqual(Idx(report, "stage"), "local") && candidates.Len() == 1 {
			report.Set("pr", candidates.items[0])
		}
		for _, c := range evidenceIter(Idx(report, "tests")) {
			k := evidenceTuple(Idx(c, 0), Idx(c, 1))
			if _, ok := indexed[k]; !ok {
				indexOrder = append(indexOrder, k)
				indexKeys[k] = [2]any{Idx(c, 0), Idx(c, 1)}
			}
			indexed[k] = append(indexed[k], testsMetricsObs{report, evidenceIter(c)})
		}
	}

	pattern := Str(P.Get("tests", "test_file_pattern", `tests/(?:[^/]+/)*test_[^/]+\.py`))
	var roots []string
	for _, r := range evidenceIter(P.Get("tests", "test_roots", []any{"tests"})) {
		roots = append(roots, Str(r))
	}
	trackedSet := map[string]bool{}
	for _, file := range splitLines(testsMetricsRepoGit(append([]string{"ls-files"}, roots...)...)) {
		if evidenceFull(pattern, file) != nil {
			trackedSet[file] = true
		}
	}
	tracked := make([]string, 0, len(trackedSet))
	for f := range trackedSet {
		tracked = append(tracked, f)
	}
	sort.Strings(tracked)
	tierInput := map[string]bool{}
	for _, f := range tracked {
		tierInput[f] = true
	}
	for _, k := range indexOrder {
		tierInput[Str(indexKeys[k][0])] = true
	}
	tierFiles := make([]string, 0, len(tierInput))
	for f := range tierInput {
		tierFiles = append(tierFiles, f)
	}
	tiers := testsMetricsTestTiers(tierFiles)
	testTier := func(file any) any {
		return evidenceAsMap(tiers.GetOr(Str(file), NewMap())).GetOr("tier", "unclassified")
	}
	changes := testsMetricsSourceChange(tracked)
	changed := func(file any) string { return changes[Str(file)] }

	type entries struct {
		keys  []string
		names map[string]any
		items map[string][]*Map
	}
	newEntries := func() *entries { return &entries{names: map[string]any{}, items: map[string][]*Map{}} }
	addEntry := func(e *entries, key any, row *Map) {
		k := evidenceHashKey(key)
		if _, ok := e.items[k]; !ok {
			e.keys = append(e.keys, k)
			e.names[k] = key
		}
		e.items[k] = append(e.items[k], row)
	}
	fileEntries, areaEntries, tierEntries := newEntries(), newEntries(), newEntries()

	rollup := func(items []*Map) *Map {
		outcomes, signals, lanes := newEvidenceCounter(), newEvidenceCounter(), newEvidenceCounter()
		durations := NewMap()
		prs := &evidenceSet{}
		for _, item := range items {
			for _, field := range []struct {
				c *evidenceCounter
				k string
			}{{outcomes, "outcomes"}, {signals, "signals"}, {lanes, "lanes"}} {
				m := evidenceAsMap(item.Get(field.k))
				for _, key := range m.Keys() {
					n, _ := AsInt(m.Get(key))
					field.c.Add(key, n)
				}
			}
			ids, times := item.Get("_report_ids").([]any), item.Get("_times").([]any)
			for i, id := range ids {
				k := Str(id)
				durations.Set(k, evidenceAdd(durations.GetOr(k, 0.0), times[i]))
			}
			for _, pr := range item.Get("_prs").(*evidenceSet).items {
				prs.Add(pr)
			}
		}
		var median any = 0
		if durations.Len() > 0 {
			median = evidenceRound(evidenceMedian(durations.Values()), 3)
		}
		premerge := make([]any, len(items))
		for i, item := range items {
			premerge[i] = item.Get("premerge")
		}
		return NewMap(
			"tests", len(items),
			"runs", outcomes.Total(),
			"reports", durations.Len(),
			"outcomes", outcomes.Map(),
			"signals", signals.Map(),
			"prs", prs.Len(),
			"lanes", lanes.Map(),
			"seconds", evidenceRound(evidenceSum(durations.Values()), 2),
			"median", median,
			"premerge", evidenceRound(evidenceSum(premerge), 2),
		)
	}

	for _, key := range indexOrder {
		file, name := indexKeys[key][0], indexKeys[key][1]
		observations := indexed[key]
		sort.SliceStable(observations, func(a, b int) bool {
			ra, rb := observations[a].report, observations[b].report
			return evidenceCompare([]any{Idx(ra, "at"), Idx(ra, "id")}, []any{Idx(rb, "at"), Idx(rb, "id")}) < 0
		})
		signals, outcomes, lanes := newEvidenceCounter(), newEvidenceCounter(), newEvidenceCounter()
		prs := &evidenceSet{}
		nightly := &evidenceSet{}
		premergeLanes := NewMap()
		times := []any{}
		for i, obs := range observations {
			report, c := obs.report, obs.c
			if len(c) != 6 {
				panic(ValueError("not enough values to unpack (expected 4, got " + strconv.Itoa(len(c)-2) + ")"))
			}
			result, elapsed, infra, fingerprint := c[2], c[3], c[4], c[5]
			outcomes.Add(result, 1)
			times = append(times, elapsed)
			var laneKey any = Idx(report, "lane")
			if !JSONEqual(Idx(report, "stage"), "local") {
				laneKey = Idx(report, "lane")
			} else {
				laneKey = Str(Idx(report, "source")) + " · " + Str(Idx(report, "lane"))
			}
			laneStr := evidenceJSONKey(laneKey)
			stage := Idx(report, "stage")
			if !JSONEqual(result, "skip") {
				lanes.Add(laneKey, 1)
			}
			if JSONEqual(result, "pass") && JSONEqual(stage, "nightly") {
				nightly.Add(laneStr)
			}
			if JSONEqual(result, "pass") && (JSONEqual(stage, "ready") || JSONEqual(stage, "queue")) {
				premergeLanes.Set(laneStr, evidenceAdd(premergeLanes.GetOr(laneStr, 0.0), elapsed))
			}
			if !JSONEqual(result, "fail") {
				continue
			}
			if Truthy(infra) {
				signals.Add("infra", 1)
				continue
			}
			match := []any{Idx(report, "source"), Idx(report, "lane"), Idx(report, "stage")}
			var later, sameSHA []testsMetricsObs
			for _, o := range observations[i+1:] {
				r := o.report
				if JSONEqual([]any{Idx(r, "source"), Idx(r, "lane"), Idx(r, "stage")}, match) && !JSONEqual(Idx(r, "id"), Idx(report, "id")) {
					later = append(later, o)
				}
			}
			for _, o := range later {
				if Truthy(Idx(report, "sha")) && JSONEqual(Idx(o.report, "sha"), Idx(report, "sha")) {
					sameSHA = append(sameSHA, o)
				}
			}
			flaky := false
			for _, o := range sameSHA {
				if JSONEqual(o.c[2], "pass") {
					flaky = true
				}
			}
			fixed := false
			if !flaky && Idx(report, "pr") != nil && (JSONEqual(stage, "ready") || JSONEqual(stage, "local")) && Truthy(Idx(report, "sha")) {
				for _, o := range later {
					r := o.report
					if JSONEqual(Idx(r, "pr"), Idx(report, "pr")) && Truthy(Idx(r, "sha")) && !JSONEqual(Idx(r, "sha"), Idx(report, "sha")) && JSONEqual(o.c[2], "pass") {
						fixed = true
						break
					}
				}
			}
			persistent := false
			if !flaky && !fixed && Truthy(fingerprint) {
				for _, o := range sameSHA {
					if JSONEqual(o.c[2], "fail") && JSONEqual(o.c[5], fingerprint) && !Truthy(o.c[4]) {
						persistent = true
						break
					}
				}
			}
			switch {
			case flaky:
				signals.Add("flaky", 1)
			case fixed:
				prs.Add(Idx(report, "pr"))
				signals.Add("real", 1)
			case persistent:
				signals.Add("persistent", 1)
			default:
				signals.Add("unknown", 1)
			}
		}
		// The dict display evaluates "premerge" first; its defaultdict lookups
		// add every nightly lane to premerge_lanes before "overlap" intersects.
		premerge := []any{}
		for _, k := range nightly.items {
			ks := k.(string)
			premergeLanes.SetDefault(ks, 0.0)
			premerge = append(premerge, premergeLanes.Get(ks))
		}
		var overlap []any
		for _, k := range nightly.items {
			if premergeLanes.Has(k.(string)) {
				overlap = append(overlap, k)
			}
		}
		reportIDs := make([]any, len(observations))
		for i, o := range observations {
			reportIDs[i] = Idx(o.report, "id")
		}
		area := testsMetricsArea(Str(file))
		row := NewMap(
			"file", file,
			"name", name,
			"area", area,
			"changed", changed(file),
			"outcomes", outcomes.Map(),
			"signals", signals.Map(),
			"runs", len(observations),
			"seconds", evidenceRound(evidenceSum(times), 2),
			"median", evidenceRound(evidenceMedian(times), 3),
			"prs", prs.Len(),
			"pr_ids", evidenceSortKey(prs.items, func(v any) any { return v }),
			"_prs", prs,
			"lanes", lanes.Map(),
			"_times", times,
			"_report_ids", reportIDs,
			"premerge", evidenceRound(evidenceSum(premerge), 2),
			"overlap", evidenceSortKey(overlap, func(v any) any { return v }),
		)
		addEntry(fileEntries, file, row)
		addEntry(areaEntries, area, row)
		addEntry(tierEntries, testTier(file), row)
	}

	sourceFiles := func(kind string, name any) int {
		count := 0
		for _, file := range tracked {
			var label any
			if kind == "area" {
				label = testsMetricsArea(file)
			} else {
				label = testTier(file)
			}
			if JSONEqual(label, name) {
				count++
			}
		}
		return count
	}
	files := []any{}
	for _, k := range fileEntries.keys {
		file := fileEntries.names[k]
		files = append(files, NewMap(
			"name", file,
			"area", testsMetricsArea(Str(file)),
			"tier", testTier(file),
			"changed", changed(file),
			"portable", evidenceAsMap(tiers.GetOr(Str(file), NewMap())).GetOr("portable", false),
		).Update(rollup(fileEntries.items[k])))
	}
	var allItems []*Map
	for _, k := range fileEntries.keys {
		allItems = append(allItems, fileEntries.items[k]...)
	}
	tests := []any{}
	for _, item := range allItems {
		public := NewMap()
		for _, k := range item.Keys() {
			if !strings.HasPrefix(k, "_") {
				public.Set(k, item.Get(k))
			}
		}
		tests = append(tests, public)
	}
	neg := func(v any) any { return evidenceSub(0, v) }
	files = evidenceSortKey(files, func(v any) any { return neg(Idx(v, "seconds")) })
	tests = evidenceSortKey(tests, func(v any) any { return []any{neg(Idx(v, "seconds")), Idx(v, "file"), Idx(v, "name")} })
	groups := func(e *entries, kind string) []any {
		keys := append([]string(nil), e.keys...)
		sort.SliceStable(keys, func(a, b int) bool { return evidenceCompare(e.names[keys[a]], e.names[keys[b]]) < 0 })
		out := []any{}
		for _, k := range keys {
			out = append(out, NewMap("name", e.names[k], "files", sourceFiles(kind, e.names[k])).Update(rollup(e.items[k])))
		}
		return out
	}
	return NewMap(
		"sources", reportData.GetOr("sources", []any{}),
		"from", reportData.Get("from"),
		"to", reportData.Get("to"),
		"tests", tests,
		"files", files,
		"tracked_files", len(tracked),
		"totals", rollup(allItems),
		"areas", groups(areaEntries, "area"),
		"tiers", groups(tierEntries, "tier"),
	)
}

// evidenceSet is an insertion-ordered set with Python equality.
type evidenceSet struct {
	items []any
	keys  map[string]bool
}

func (s *evidenceSet) Add(v any) {
	if s.keys == nil {
		s.keys = map[string]bool{}
	}
	k := evidenceHashKey(v)
	if !s.keys[k] {
		s.keys[k] = true
		s.items = append(s.items, v)
	}
}

func (s *evidenceSet) Len() int { return len(s.items) }

// PyJSON keeps the set out of JSON (it never reaches output).
func (s *evidenceSet) MarshalJSON() ([]byte, error) { return json.Marshal(s.items) }

// testsMetricsRecommendations suggests expensive, flaky and movable checks.
func testsMetricsRecommendations(rows []any, evidence *Map) *Map {
	release, nightly := testsPolicyRelease(), testsPolicyNightly()
	neg := func(v any) any { return evidenceSub(0, v) }
	var expensive, flaky, move []any
	for _, r := range rows {
		row := evidenceAsMap(r)
		name := IdxStr(row, "name")
		if evidenceCompare(Idx(row, "hours"), 2) >= 0 && evidenceCompare(Idx(row, "allocated"), 5) >= 0 &&
			!Truthy(evidenceAsMap(Idx(row, "outcomes")).Get("failure")) &&
			!JSONEqual(Idx(row, "stage"), "release") && !JSONEqual(Idx(row, "stage"), "nightly") &&
			!evidenceContains(release, Idx(row, "workflow")) &&
			!(evidenceContains(nightly, Idx(row, "workflow")) && JSONEqual(Idx(row, "stage"), "main")) &&
			!strings.HasPrefix(name, "install /") && !strings.HasPrefix(name, "install-lab /") {
			expensive = append(expensive, row)
		}
		signals := evidenceAsMap(Idx(row, "signals"))
		if evidenceCompare(signals.GetOr("flaky", 0), 2) >= 0 &&
			evidenceFloat(Idx(signals, "flaky")) > evidenceFloat(evidenceSum(signals.Values()))/2 {
			flaky = append(flaky, row)
		}
	}
	for _, t := range evidenceIter(Idx(evidence, "tests")) {
		test := evidenceAsMap(t)
		outcomes := evidenceAsMap(Idx(test, "outcomes"))
		if Truthy(Idx(test, "premerge")) && evidenceCompare(outcomes.GetOr("pass", 0), 15) >= 0 && !Truthy(outcomes.Get("fail")) {
			move = append(move, test)
		}
	}
	expensive = evidenceSortKey(expensive, func(v any) any { return neg(Idx(v, "hours")) })
	flaky = evidenceSortKey(flaky, func(v any) any { return neg(Idx(v, "signals", "flaky")) })
	move = evidenceSortKey(move, func(v any) any { return neg(Idx(v, "premerge")) })
	if len(move) > 20 {
		move = move[:20]
	}
	premerge := make([]any, len(move))
	for i, t := range move {
		premerge[i] = Idx(t, "premerge")
	}
	head := func(l []any, n int) []any {
		if len(l) > n {
			l = l[:n]
		}
		if l == nil {
			return []any{}
		}
		return l
	}
	return NewMap(
		"expensive", head(expensive, 5),
		"flaky", head(flaky, 5),
		"move", head(move, 20),
		"move_hours", roundTo(evidenceDiv(evidenceSum(premerge), 3600), 3),
	)
}

// testsMetricsLocalJobs summarizes certification layers from local hosts.
func testsMetricsLocalJobs(reportData *Map) []any {
	days := testsInventoryDaysFloat()
	start := evidenceTimestamp(app.Clock.Now().UTC().Add(-evidenceDays(days)))
	durations := map[string][]float64{}
	outcomes := map[string]*evidenceCounter{}
	names := map[string]any{}
	var order []string
	for _, s := range evidenceIter(reportData.GetOr("sources", []any{})) {
		for _, l := range evidenceIter(evidenceAsMap(s).GetOr("layers", []any{})) {
			layer := evidenceIter(l)
			if len(layer) < 3 {
				panic(ValueError("not enough values to unpack (expected at least 3, got " + strconv.Itoa(len(layer)) + ")"))
			}
			at, name, seconds, details := layer[0], layer[1], layer[2], layer[3:]
			if evidenceCompare(at, start) < 0 {
				continue
			}
			k := evidenceHashKey(name)
			if outcomes[k] == nil {
				outcomes[k] = newEvidenceCounter()
				names[k] = name
				order = append(order, k)
			}
			var state any = "success"
			if len(details) > 0 {
				state = details[0]
			}
			outcomes[k].Add(state, 1)
			if seconds != nil {
				durations[k] = append(durations[k], evidenceDiv(seconds, 60))
			}
		}
	}
	sort.SliceStable(order, func(a, b int) bool { return evidenceCompare(names[order[a]], names[order[b]]) < 0 })
	rows := []any{}
	for _, k := range order {
		counts, times := outcomes[k], durations[k]
		signals := NewMap()
		if counts.Get("failure") != 0 {
			signals.Set("unknown", counts.Get("failure"))
		}
		var wall, hours any = nil, 0
		if len(times) > 0 {
			wall = evidenceRound(evidenceMedian(ToAny(times)), 2)
			hours = evidenceRound(evidenceDiv(evidenceSumFloats(times), 60), 2)
		}
		rows = append(rows, NewMap(
			"stage", "local",
			"workflow", "Certification",
			"name", names[k],
			"why", "Checks the matching PR head on an owned machine. Duration known for "+strconv.Itoa(len(times))+" of "+strconv.Itoa(counts.Total())+" retained outcomes.",
			"outcomes", counts.Map(),
			"signals", signals,
			"allocated", counts.Total(),
			"wall", wall,
			"minutes", wall,
			"hours", hours,
			"per_day", roundTo(float64(counts.Total())/days, 2),
		))
	}
	return rows
}

// testsMetricsBuild writes the dashboard snapshot (CACHE).
func testsMetricsBuild(fetchAnnotations bool) *Map {
	activity := testsInventoryReadActivity()
	reports := evidenceAsMap(testsInventoryLoad(testsReportsReports(), NewMap()))
	rows, stats := testsMetricsJobsSummary(activity, fetchAnnotations)
	evidence := testsMetricsEvidenceSummary(reports, evidenceIter(activity.GetOr("runs", []any{})))
	var partial any = activity.GetOr("partial", false)
	if !Truthy(partial) {
		partial = Truthy(activity.Get("errors"))
	}
	nightly := testsPolicyNightly()
	var mainHours []any
	for _, r := range rows {
		if JSONEqual(Idx(r, "stage"), "main") && evidenceContains(nightly, Idx(r, "workflow")) {
			mainHours = append(mainHours, Idx(r, "hours"))
		}
	}
	snapshot := NewMap(
		"policy", testsPolicyWorkflowMap(),
		"head", strings.TrimSpace(testsMetricsRepoGit("rev-parse", "--short", "HEAD")),
		"activity_at", activity.Get("collected_at"),
		"partial", partial,
		"stats", stats,
		"jobs", append(append([]any{}, rows...), testsMetricsLocalJobs(reports)...),
		"job_errors", evidenceLen(activity.GetOr("errors", []any{})),
		"historical_main_os_hours", evidenceRound(evidenceSum(mainHours), 2),
		"evidence", evidence,
		"suggestions", testsMetricsRecommendations(rows, evidence),
	)
	testsInventorySave(testsInventoryCache(), snapshot)
	return snapshot
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("tests_inventory_git.json", "tests_inventory_annotations/*.json")
