package main

// Bounded, read-only collection of hosted and local pytest evidence
//. The scanners sent to hosts stay the original Python and
// PowerShell text; only the controller side is Go.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const testsReportsDoc = "Bounded, read-only collection of hosted and local pytest evidence."

func init() { registerCommand("reports", testsReportsMain) }

func testsReportsReports() string     { return filepath.Join(P.Data, "tests_inventory_reports.json") }
func testsReportsReportCache() string { return filepath.Join(P.Data, "tests_inventory_reports") }
func testsReportsWindow() float64     { return evidenceFloat(P.Get("tests", "report_days", 14)) }

const testsReportsMaxXML = 16 * 1024 * 1024

func testsReportsMaxHostedRunsPerStage() int {
	n, _ := AsInt(P.Get("tests", "max_hosted_runs_per_stage", 54))
	if n < 2 {
		return 2
	}
	return n
}

func testsReportsMaxLocalPerHost() any { return P.Get("tests", "max_local_reports_per_host", 240) }
func testsReportsHosted() *Map         { return evidenceAsMap(P.Get("tests", "hosted_workflows", NewMap())) }
func testsReportsTestArtifact() string {
	return Str(P.Get("tests", "artifact_pattern", `tests(?:-(.*))?`))
}

func testsReportsXMLFiles() []any {
	return evidenceIter(P.Get("tests", "artifact_xml_names", []any{"pytest.xml"}))
}

func testsReportsClassPattern() string {
	return Str(P.Get("tests", "junit_class_pattern", `((?:tests\.)?(?:[\w-]+\.)*test_[\w-]+)(?:\.(.+))?`))
}

func testsReportsFilePattern() string {
	return Str(P.Get("tests", "junit_file_pattern", `tests/[\w./-]+\.py`))
}

func testsReportsPathPrefix() string { return Str(P.Get("tests", "junit_path_prefix", "tests/")) }

// testsReportsEnv matches environment (not product) failure text.
const testsReportsEnv = `(?i)no space left on device|disk quota exceeded|connection (?:reset|refused|timed out)|` +
	`temporary failure in name resolution|runner (?:lost|disconnected)|` +
	`resource temporarily unavailable|no matching distribution found|` +
	`failed to (?:install|download) (?:locked|dependency|dependencies)|` +
	`(?:command not found|dependency unavailable)`

// ---- minimal ElementTree ----

// evidenceElement is an xml.etree Element: tag, attributes, text before
// the first child, and children.
type evidenceElement struct {
	Tag      string
	Attrs    map[string]string
	Text     *string
	Children []*evidenceElement
}

func (e *evidenceElement) Get(name string) (string, bool) {
	v, ok := e.Attrs[name]
	return v, ok
}

// Iter yields e and its descendants with the given tag (document order).
func (e *evidenceElement) Iter(tag string, fn func(*evidenceElement)) {
	if e.Tag == tag {
		fn(e)
	}
	for _, c := range e.Children {
		c.Iter(tag, fn)
	}
}

func evidenceXMLName(n xml.Name) string {
	if n.Space != "" {
		return "{" + n.Space + "}" + n.Local
	}
	return n.Local
}

// evidenceParseXML is ET.fromstring; malformed input raises ParseError.
func evidenceParseXML(data []byte) *evidenceElement {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(label) {
		case "utf-8", "utf8", "us-ascii", "ascii":
			return input, nil
		case "iso-8859-1", "latin-1", "latin1":
			raw, err := io.ReadAll(input)
			if err != nil {
				return nil, err
			}
			runes := make([]rune, len(raw))
			for i, b := range raw {
				runes[i] = rune(b)
			}
			return strings.NewReader(string(runes)), nil
		}
		return nil, fmt.Errorf("unknown encoding: %s", label)
	}
	var root *evidenceElement
	var stack []*evidenceElement
	fail := func(msg string) {
		panic(&PyErr{Type: "ParseError", Msg: msg})
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(err.Error())
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if root != nil && len(stack) == 0 {
				fail("junk after document element")
			}
			el := &evidenceElement{Tag: evidenceXMLName(t.Name), Attrs: map[string]string{}}
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
					continue
				}
				el.Attrs[evidenceXMLName(a.Name)] = a.Value
			}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, el)
			} else {
				root = el
			}
			stack = append(stack, el)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) == 0 {
				if root != nil && strings.TrimSpace(string(t)) != "" {
					fail("junk after document element")
				}
				continue
			}
			cur := stack[len(stack)-1]
			if len(cur.Children) == 0 {
				s := string(t)
				if cur.Text != nil {
					s = *cur.Text + s
				}
				cur.Text = &s
			}
		}
	}
	if root == nil {
		fail("no element found")
	}
	if len(stack) != 0 {
		fail("no element found")
	}
	return root
}

// testsReportsCases parses JUnit XML into [file, name, outcome, seconds,
// environment failure, fingerprint] rows.
func testsReportsCases(data []byte) []any {
	if len(data) > testsReportsMaxXML || evidenceRegex(`(?i)<!\s*(?:DOCTYPE|ENTITY)`).Match(data) {
		panic(ValueError("oversized XML or unsupported document type"))
	}
	classPattern, filePattern, prefix := testsReportsClassPattern(), testsReportsFilePattern(), testsReportsPathPrefix()
	result := []any{}
	evidenceParseXML(data).Iter("testcase", func(c *evidenceElement) {
		klass, _ := c.Get("classname")
		rawPath, _ := c.Get("file")
		rawPath = strings.ReplaceAll(rawPath, `\`, "/")
		var file string
		var testClass any
		if m := evidenceFull(classPattern, klass); m != nil {
			if len(m) != 3 {
				panic(ValueError(fmt.Sprintf("too many values to unpack (expected 2, got %d)", len(m)-1)))
			}
			module := evidenceGroup(m, 1)
			testClass = evidenceGroup(m, 2)
			file = strings.ReplaceAll(Str(module), ".", "/") + ".py"
			if !strings.HasPrefix(file, prefix) {
				file = prefix + file
			}
		} else if evidenceFull(filePattern, rawPath) != nil {
			file = rawPath
		} else {
			return
		}
		var parts []string
		if s, ok := testClass.(string); ok && s != "" {
			parts = append(parts, s)
		}
		if s, ok := c.Get("name"); ok && s != "" {
			parts = append(parts, s)
		}
		name := strings.Join(parts, "::")
		if name == "" {
			return
		}
		var failure *evidenceElement
		for _, child := range c.Children {
			if child.Tag == "failure" || child.Tag == "error" {
				failure = child
				break
			}
		}
		if failure != nil {
			message, _ := failure.Get("message")
			body := ""
			if failure.Text != nil {
				body = *failure.Text
			}
			text := message + " " + body
			last := message
			if last == "" {
				lines := strings.Split(strings.TrimSpace(text), "\n")
				last = lines[len(lines)-1]
			}
			last = strings.TrimSpace(last)
			signature := evidenceRegex(`0x[0-9a-fA-F]+|\b\d{3,}\b`).ReplaceAllLiteralString(last, "#")
			fingerprint := ""
			if signature != "" {
				sum := sha256.Sum256([]byte(signature))
				fingerprint = hex.EncodeToString(sum[:])[:16]
			}
			result = append(result, []any{file, name, "fail", testsReportsSeconds(c), evidenceRegex(testsReportsEnv).MatchString(text), fingerprint})
			return
		}
		outcome := "pass"
		for _, child := range c.Children {
			if child.Tag == "skipped" {
				outcome = "skip"
				break
			}
		}
		result = append(result, []any{file, name, outcome, testsReportsSeconds(c), false, ""})
	})
	return result
}

// testsReportsSeconds is the case time, rounded, or 0.0 when unusable.
func testsReportsSeconds(c *evidenceElement) float64 {
	raw, ok := c.Get("time")
	if !ok {
		raw = "0"
	}
	var value float64
	if Try(func() { value = parseFloat(raw) }, "ValueError") != nil {
		return 0.0
	}
	if !math.IsInf(value, 0) && !math.IsNaN(value) && value > 0 {
		return roundTo(value, 4)
	}
	return 0.0
}

// testsReportsPrNumber is the run's single PR, or the queue branch's PR.
func testsReportsPrNumber(run *Map) any {
	seen := map[string]any{}
	var order []string
	for _, p := range evidenceIter(run.GetOr("pull_requests", []any{})) {
		n := Idx(p, "number")
		k := evidenceHashKey(n)
		if _, ok := seen[k]; !ok {
			order = append(order, k)
			seen[k] = n
		}
	}
	if len(order) == 1 {
		return evidencePyInt(seen[order[0]])
	}
	branch, _ := run.Get("head_branch").(string)
	m := evidenceSearch(`(?:^|/)pr-(\d+)(?:-|$)`, branch)
	if m != nil && JSONEqual(Idx(run, "event"), "merge_group") {
		return parseInt(m[1])
	}
	return nil
}

// evidencePyInt is int(v).
func evidencePyInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case float64:
		return int(x)
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		return parseInt(x)
	}
	panic(TypeError("int() argument must be a string, a bytes-like object or a real number, not '" + typeName(v) + "'"))
}

// testsReportsHostedStage is the configured stage for a hosted run.
func testsReportsHostedStage(run *Map) string {
	path := evidencePathName(strings.SplitN(IdxStr(run, "path"), "@", 2)[0])
	stage := evidenceAsMap(testsReportsHosted().GetOr(path, NewMap())).GetOr(Str(Idx(run, "event")), "")
	return Str(stage)
}

// testsReportsRunner is patchable (subprocess.run for artifacts and hosts).
var testsReportsRunner = Run

// testsReportsHostedReport downloads (or reuses) a run's JUnit artifacts.
func testsReportsHostedReport(run *Map) (reports []any, errText string) {
	rid := Idx(run, "id")
	reports = []any{}
	exc := Try(func() {
		attempt := IdxInt(run, "run_attempt")
		cache := testsReportsReportCache()
		indexPath := filepath.Join(cache, fmt.Sprintf("index-%s-%d.json", Str(rid), attempt))
		artifactPattern := testsReportsTestArtifact()
		index := testsInventoryLoad(indexPath, nil)
		if index == nil {
			list := []any{}
			for _, a := range testsInventoryAPI(fmt.Sprintf("actions/runs/%s/artifacts", Str(rid)), "artifacts") {
				if evidenceFull(artifactPattern, IdxStr(a, "name")) == nil {
					continue
				}
				row := NewMap()
				for _, key := range []string{"id", "name", "expired", "size_in_bytes", "created_at"} {
					row.Set(key, Idx(a, key))
				}
				list = append(list, row)
			}
			index = list
			testsInventorySave(indexPath, index)
		}
		artifacts := NewMap()
		for _, item := range evidenceIter(index) {
			k := evidenceHashKey(Idx(item, "id"))
			artifacts.Set(k, item)
		}
		for prior := 1; prior < attempt; prior++ {
			for _, item := range evidenceIter(testsInventoryLoad(filepath.Join(cache, fmt.Sprintf("index-%s-%d.json", Str(rid), prior)), []any{})) {
				if IsFile(filepath.Join(cache, Str(Idx(item, "id"))+".json")) {
					artifacts.SetDefault(evidenceHashKey(Idx(item, "id")), item)
				}
			}
		}
		for _, a := range artifacts.Values() {
			artifact := evidenceAsMap(a)
			aid := Idx(artifact, "id")
			path := filepath.Join(cache, Str(aid)+".json")
			tests := testsInventoryLoad(path, nil)
			if tests == nil {
				if Truthy(Idx(artifact, "expired")) || evidenceCompare(Idx(artifact, "size_in_bytes"), testsReportsMaxXML) > 0 {
					continue
				}
				zipBytes := testsReportsRunner(GhArgv("api", fmt.Sprintf("%s/actions/artifacts/%s/zip", testsInventoryBase(), Str(aid))),
					RunOpts{Capture: true, Check: true, Timeout: 60, Cwd: testsInventoryRoot()}).Stdout
				archive, err := zip.NewReader(bytes.NewReader([]byte(zipBytes)), int64(len(zipBytes)))
				if err != nil {
					panic(&PyErr{Type: "BadZipFile", Msg: err.Error()})
				}
				collected := []any{}
				names := testsReportsXMLFiles()
				for _, info := range archive.File {
					if evidenceContains(names, evidencePathName(info.Name)) && info.UncompressedSize64 <= testsReportsMaxXML {
						collected = append(collected, testsReportsCases(testsReportsZipRead(info))...)
					}
				}
				tests = collected
				testsInventorySave(path, tests)
			}
			if !Truthy(tests) {
				continue
			}
			lane := evidenceFull(artifactPattern, IdxStr(artifact, "name"))
			if lane == nil {
				continue
			}
			var laneName any = Idx(artifact, "name")
			if g := evidenceGroup(lane, 1); g != nil && g != "" {
				laneName = g
			}
			reports = append(reports, NewMap(
				"id", "artifact:"+Str(aid),
				"run", Str(rid),
				"source", "GitHub Actions",
				"stage", testsReportsHostedStage(run),
				"lane", laneName,
				"observed_sha", Idx(run, "head_sha"),
				"sha", Idx(run, "head_sha"),
				"pr", testsReportsPrNumber(run),
				"at", Idx(artifact, "created_at"),
				"tests", tests,
			))
		}
	}, "OSError", "RuntimeError", "SubprocessError", "ValueError", "ParseError", "BadZipFile")
	if exc != nil {
		return []any{}, fmt.Sprintf("GitHub run %s: %s", Str(rid), exc.Type)
	}
	return reports, ""
}

func testsReportsZipRead(info *zip.File) []byte {
	r, err := info.Open()
	if err != nil {
		panic(&PyErr{Type: "BadZipFile", Msg: err.Error()})
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		if errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) {
			panic(&PyErr{Type: "BadZipFile", Msg: err.Error()})
		}
		panic(&PyErr{Type: "BadZipFile", Msg: err.Error()})
	}
	return data
}

// testsReportsMachine scans one configured host for retained JUnit reports.
func testsReportsMachine(host string, after time.Time) ([]any, *Map) {
	limit := [3]string{strconv.FormatInt(after.Unix(), 10), Str(testsReportsMaxLocalPerHost()), strconv.Itoa(testsReportsMaxXML)}
	ssh := P.SSH(host)
	spec := IdxMap(P.Hosts, host)
	opts := IdxMap(spec, "junit")
	var argv []string
	var script string
	if Truthy(spec.Get("windows")) {
		opts = NewMap("cert_xml", "out/certify/*/*/*.xml", "cert_log", "out/certify/*/*/run.log").Update(opts)
		text := strings.ReplaceAll(testsReportsWindowsScan, "AFTER", limit[0])
		text = strings.ReplaceAll(text, "LIMIT", limit[1])
		text = strings.ReplaceAll(text, "MAXXML", limit[2])
		text = strings.ReplaceAll(text, "OPTIONS", base64.StdEncoding.EncodeToString([]byte(JSONCompact(opts))))
		units := utf16.Encode([]rune(text))
		raw := make([]byte, 2*len(units))
		for i, u := range units {
			raw[2*i] = byte(u)
			raw[2*i+1] = byte(u >> 8)
		}
		argv = append(append([]string{}, ssh...), "powershell", "-NoProfile", "-EncodedCommand", base64.StdEncoding.EncodeToString(raw))
	} else {
		argv = []string{"python3", "-", limit[0], limit[1], limit[2], JSONCompact(opts)}
		if len(ssh) > 0 {
			argv = append(append([]string{}, ssh...), Str(spec.GetOr("shell_prefix", ""))+ShlexJoin(argv))
		}
		script = testsReportsPosixScan
	}
	var reports []any
	var status *Map
	exc := Try(func() {
		action := testsReportsRunner(argv, RunOpts{Input: &script, Capture: true, Timeout: 110, Check: true})
		lines := evidenceBytesSplitLines(action.Stdout)
		if len(lines) == 0 {
			panic(&PyErr{Type: "StopIteration"})
		}
		first, err := JSONLoadsString(lines[0])
		if err != nil {
			panic(err)
		}
		status = evidenceAsMapStar(first)
		reports = []any{}
		for _, line := range lines[1:] {
			decoded, err := JSONLoadsString(line)
			if err != nil {
				panic(err)
			}
			fields, ok := decoded.([]any)
			if !ok {
				panic(TypeError("cannot unpack non-iterable " + typeName(decoded) + " object"))
			}
			if len(fields) != 6 {
				if len(fields) > 6 {
					panic(ValueError("too many values to unpack (expected 6)"))
				}
				panic(ValueError(fmt.Sprintf("not enough values to unpack (expected 6, got %d)", len(fields))))
			}
			at, file, sha, lane, pr, data := fields[0], fields[1], fields[2], fields[3], fields[4], fields[5]
			reportID := fmt.Sprintf("%s:%s:%s", host, Str(file), Str(at))
			var tests []any
			if Try(func() { tests = testsReportsCases(evidenceB64Decode(data)) }, "ValueError", "ParseError") != nil {
				continue
			}
			if len(tests) == 0 {
				continue
			}
			atf := evidenceFloat(at)
			reports = append(reports, NewMap(
				"id", reportID,
				"run", fmt.Sprintf("%s:%s:%d", host, evidencePathParent(Str(file)), int(math.Floor(atf/60))),
				"source", host,
				"stage", "local",
				"lane", lane,
				"sha", sha,
				"observed_sha", sha,
				"pr", pr,
				"at", testsInventoryStamp(FromUnix(math.Floor(atf)).UTC()),
				"tests", tests,
			))
		}
	}, "OSError", "SubprocessError", "StopIteration", "ValueError")
	if exc != nil {
		return []any{}, NewMap("source", host, "reports", 0, "error", exc.Type)
	}
	return reports, NewMap("source", host, "reports", len(reports)).Update(status)
}

// evidenceAsMapStar is {**value}: a dict, else TypeError.
func evidenceAsMapStar(v any) *Map {
	if m, ok := v.(*Map); ok {
		return m
	}
	panic(TypeError(fmt.Sprintf("expected an object, got %s", typeName(v))))
}

// evidenceBytesSplitLines is bytes.splitlines() (\n, \r\n and \r).
func evidenceBytesSplitLines(s string) []string {
	var out []string
	for len(s) > 0 {
		i := strings.IndexAny(s, "\r\n")
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i])
		if s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n' {
			i++
		}
		s = s[i+1:]
	}
	return out
}

// evidenceB64Decode is base64.b64decode(s) (binascii.a2b_base64 in
// non-strict mode: characters outside the alphabet are skipped and data
// after completed padding is ignored).
func evidenceB64Decode(v any) []byte {
	s, ok := v.(string)
	if !ok {
		panic(TypeError("argument should be a bytes-like object or ASCII string, not '" + typeName(v) + "'"))
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var out []byte
	quad, pads, left, count := 0, 0, 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c > 0x7f {
			panic(ValueError("string argument should contain only ASCII characters"))
		}
		if c == '=' {
			pads++
			if quad >= 2 && quad+pads >= 4 {
				return out
			}
			continue
		}
		v := strings.IndexByte(alphabet, c)
		if v < 0 {
			continue
		}
		pads = 0
		count++
		switch quad {
		case 0:
			left, quad = v, 1
		case 1:
			out = append(out, byte(left<<2|v>>4))
			left, quad = v&0xf, 2
		case 2:
			out = append(out, byte(left<<4|v>>2))
			left, quad = v&0x3, 3
		case 3:
			out = append(out, byte(left<<6|v))
			quad = 0
		}
	}
	if quad == 1 {
		panic(ValueError(fmt.Sprintf("Invalid base64-encoded string: number of data characters (%d) cannot be 1 more than a multiple of 4", count)))
	}
	if quad != 0 {
		panic(ValueError("Incorrect padding"))
	}
	return out
}

// testsReportsPickRuns selects completed hosted runs per stage, spread over
// the window when there are too many.
func testsReportsPickRuns(runs []any) []any {
	targets := []any{}
	limit := testsReportsMaxHostedRunsPerStage()
	for _, stage := range []string{"ready", "queue", "nightly"} {
		var items []any
		for _, r := range runs {
			run := evidenceAsMap(r)
			if testsReportsHostedStage(run) != stage || !JSONEqual(Idx(run, "status"), "completed") ||
				strings.HasSuffix(strings.ToLower(IdxStr(run, "name")), "/ draft") {
				continue
			}
			switch Idx(run, "conclusion") {
			case "success", "failure", "cancelled", "timed_out":
				items = append(items, run)
			}
		}
		items = evidenceSortKey(items, func(r any) any { return Idx(r, "created_at") })
		if len(items) > limit {
			picked := make([]any, limit)
			for i := range picked {
				picked[i] = items[i*(len(items)-1)/(limit-1)]
			}
			items = picked
		}
		targets = append(targets, items...)
	}
	return targets
}

// testsReportsRefresh collects local and hosted reports into REPORTS.
func testsReportsRefresh(localOnly bool) {
	now := app.Clock.Now().UTC()
	after := now.Add(-evidenceDays(testsReportsWindow()))
	MkdirMode(testsReportsReportCache(), 0o777, false, true)
	var hosts []string
	for _, name := range P.Hosts.Keys() {
		if Truthy(evidenceAsMap(P.Hosts.Get(name)).Get("junit")) {
			hosts = append(hosts, name)
		}
	}
	prior := NewMap()
	if localOnly {
		prior = evidenceAsMap(testsInventoryLoad(testsReportsReports(), NewMap()))
	}
	type machineResult struct {
		reports []any
		status  *Map
		err     any
	}
	local := make([]chan machineResult, len(hosts))
	for i, host := range hosts {
		local[i] = make(chan machineResult, 1)
		go func(i int, host string) {
			defer func() {
				if r := recover(); r != nil {
					local[i] <- machineResult{err: r}
				}
			}()
			reports, status := testsReportsMachine(host, after)
			local[i] <- machineResult{reports: reports, status: status}
		}(i, host)
	}
	targets := []any{}
	if !localOnly {
		hostedKeys := testsReportsHosted().Keys()
		sort.Strings(hostedKeys)
		targets = testsReportsPickRuns(testsInventoryWorkflowsRuns(hostedKeys, after, now))
	}
	selected := newEvidenceCounter()
	for _, r := range targets {
		selected.Add(testsReportsHostedStage(evidenceAsMap(r)), 1)
	}
	fmt.Fprintf(app.Stdout, "Selected %s hosted workflows\n", selected.Repr())
	flushStdout()
	type hostedResult struct {
		reports []any
		err     string
	}
	hosted := make([]hostedResult, len(targets))
	evidenceParallel(len(targets), 6, func(i int) {
		reports, err := testsReportsHostedReport(evidenceAsMap(targets[i]))
		hosted[i] = hostedResult{reports, err}
	})
	evidence := []any{}
	sources := []any{}
	for _, ch := range local {
		res := <-ch
		if res.err != nil {
			panic(res.err)
		}
		evidence = append(evidence, res.reports...)
		sources = append(sources, res.status)
	}
	for _, h := range hosted {
		evidence = append(evidence, h.reports...)
	}
	for _, report := range evidenceIter(prior.GetOr("reports", []any{})) {
		if JSONEqual(Idx(report, "source"), "GitHub Actions") {
			evidence = append(evidence, report)
		}
	}
	errs := 0
	for _, h := range hosted {
		if h.err != "" {
			errs++
		}
	}
	if localOnly {
		for _, source := range evidenceIter(prior.GetOr("sources", []any{})) {
			if JSONEqual(Idx(source, "source"), "GitHub Actions") {
				sources = append(sources, source)
			}
		}
	} else {
		count := 0
		for _, r := range evidence {
			if JSONEqual(Idx(r, "source"), "GitHub Actions") {
				count++
			}
		}
		sources = append(sources, NewMap("source", "GitHub Actions", "reports", count, "selected", selected.Map(), "errors", errs))
	}
	testsInventorySave(testsReportsReports(), NewMap(
		"from", testsInventoryStamp(after), "to", testsInventoryStamp(now), "sources", sources, "reports", evidence))
	fmt.Fprintf(app.Stdout, "%d usable reports; %d hosted errors\n", len(evidence), errs)
	flushStdout()
	for _, s := range sources {
		source := evidenceAsMap(s)
		shown := NewMap()
		for _, k := range source.Keys() {
			if k == "layers" {
				shown.Set(k, evidenceLen(source.Get(k)))
			} else {
				shown.Set(k, source.Get(k))
			}
		}
		fmt.Fprintln(app.Stdout, Repr(shown))
		flushStdout()
	}
}

// testsReportsMain is the `reports` command.
func testsReportsMain(args []string) int {
	cl := newCommandLine("reports", "", testsReportsDoc)
	localOnly := cl.Bool("local-only", false, "scan only the local host")
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	testsReportsRefresh(*localOnly)
	return 0
}

// Sent to hosts verbatim.
const testsReportsPosixScan = `
import base64, json, os, re, sys
from pathlib import Path
home = Path.home()
after, limit, max_xml = map(int, sys.argv[1:4])
opts = json.loads(sys.argv[4])
import glob
from collections import Counter
def paths(patterns):
    return list(dict.fromkeys(Path(path) for pattern in patterns for path in glob.glob(os.path.expanduser(pattern))))
certs = paths(opts.get("cert_worktrees", []))
others = paths(opts.get("rt_worktrees", []))
reports, logs, layers = [], 0, []
for wt in certs + others:
    out = wt / "out"
    if wt in certs:
        for log in wt.glob(opts.get("cert_log", "out/certify/*/*/run.log")):
            at = log.stat().st_mtime
            if at >= after:
                logs += 1
                with log.open("rb") as stream:
                    stream.seek(max(0, log.stat().st_size - 65536))
                    end = stream.read()
                match = re.search(rb"(?m)^Executed \d+ pytest tests in (\d+)s$", end)
                if match:
                    layers.append([at, log.parent.name, int(match[1]), "success"])
                elif re.search(rb"(?m)^=+.*\d+ (?:failed|errors?).* in [\d.]+s.*=+$", end):
                    layers.append([at, log.parent.name, None, "failure"])
        for log in wt.glob(opts.get("remote_cert_log", "out/certify/*/remote-*/*/run.log")):
            at = log.stat().st_mtime
            if at < after:
                continue
            logs += 1
            with log.open("rb") as stream:
                stream.seek(max(0, log.stat().st_size - 65536))
                end = stream.read()
            match = re.search(rb"(?m)^" + re.escape(opts.get("cert_result_marker", "CERTIFICATION_RESULT").encode()) + rb" (\{[^\r\n]+\})", end)
            if match:
                try:
                    summary = json.loads(match[1])
                except ValueError:
                    continue
                if summary.get("sha_after") == log.parents[2].name and summary.get("state") in {"success", "failure"}:
                    layers.append([at, log.parent.name, None, summary["state"]])
        for file in wt.glob(opts.get("cert_xml", "out/certify/*/*/*.xml")):
            if file.stat().st_mtime >= after:
                reports.append((file.stat().st_mtime, file, file.parent.parent.name, file.parent.name, wt))
    else:
        # Remote tests may include uncommitted changes; don't attribute them to the worktree SHA.
        for file in wt.glob(opts.get("rt_xml", "out/**/*.xml")):
            if file.is_file() and file.stat().st_mtime >= after:
                reports.append((file.stat().st_mtime, file, "", "remote test", wt))
        logs += sum(file.stat().st_mtime >= after for file in wt.glob(opts.get("rt_log", "out/**/*.log")) if file.is_file())
print(json.dumps({"found": len(reports), "logs": logs, "layers": layers}), flush=True)
for at, file, sha, lane, wt in sorted(reports, reverse=True)[:limit]:
    if file.stat().st_size > max_xml:
        continue
    match = re.search(r"(?:^|[-_])(?:pr[-_]?)?(\d{3,})(?:[-_]|$)", wt.name)
    print(json.dumps([at, str(file.relative_to(home) if file.is_relative_to(home) else file), sha, lane, int(match[1]) if match else None,
                      base64.b64encode(file.read_bytes()).decode()]), flush=True)
`

// Sent to hosts verbatim.
const testsReportsWindowsScan = `
$after = [DateTimeOffset]::FromUnixTimeSeconds(AFTER).UtcDateTime
$homeDir = $env:USERPROFILE
$opts = ConvertFrom-Json -InputObject ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('OPTIONS')))
function Expand-Pattern($p) { if ($p.StartsWith('~/')) {return (Join-Path $homeDir ($p.Substring(2)))}; return $p }
$sources = @(foreach ($p in $opts.cert_worktrees) { Get-Item -Path (Expand-Pattern $p) -ErrorAction SilentlyContinue })
$reports = @()
$logs = 0
$layers = @()
foreach ($wt in $sources) {
  if ($null -eq $wt) { continue }
  $certXml = Join-Path $wt.FullName $opts.cert_xml
  $certLog = Join-Path $wt.FullName $opts.cert_log
  $reports += @(Get-ChildItem $certXml -File -ErrorAction SilentlyContinue | Where-Object {$_.LastWriteTimeUtc -ge $after})
  foreach ($log in @(Get-ChildItem $certLog -File -ErrorAction SilentlyContinue | Where-Object {$_.LastWriteTimeUtc -ge $after})) {
    $logs++
    $tail = Get-Content -LiteralPath $log.FullName -Tail 4 | Select-String -Pattern '^Executed \d+ pytest tests in (\d+)s$'
    if ($tail) {
      $layers += ,@(([DateTimeOffset]$log.LastWriteTimeUtc).ToUnixTimeSeconds(), $log.Directory.Name, [int]$tail.Matches[0].Groups[1].Value, 'success')
    }
  }
}
ConvertTo-Json -Compress @{found=$reports.Count;logs=$logs;layers=$layers}
foreach ($file in ($reports | Sort-Object LastWriteTimeUtc -Descending | Select-Object -First LIMIT)) {
  if ($file.Length -gt MAXXML) { continue }
  $rel = $file.FullName
  $pr = $null
  if ($rel -match '(?:^|[-\\])(?:pr[-_]?)?(\d{3,})(?:[-_\\]|$)') { $pr = [int]$Matches[1] }
  ConvertTo-Json -Compress -InputObject @(([DateTimeOffset]$file.LastWriteTimeUtc).ToUnixTimeSeconds(), $rel,
    $file.Directory.Parent.Name, $file.Directory.Name, $pr, [Convert]::ToBase64String([IO.File]::ReadAllBytes($file.FullName)))
}
`

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("tests_inventory_reports.json", "tests_inventory_reports/*.json")
