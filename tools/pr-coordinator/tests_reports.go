package prcoord

// Bounded, read-only collection of hosted and local pytest evidence. The
// scanners sent to hosts are Python and PowerShell scripts; only the
// controller side is Go.

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const testsReportsDoc = "Bounded, read-only collection of hosted and local pytest evidence."

func init() { registerCommand("reports", testsReportsMain) }

func testsReportsPath() string     { return filepath.Join(P.Data, "tests_inventory_reports.json") }
func testsReportsCacheDir() string { return filepath.Join(P.Data, "tests_inventory_reports") }

const (
	maxJUnitXML  = 16 * 1024 * 1024
	hostedSource = "GitHub Actions"
)

// environmentFailureRe matches environment (not product) failure text.
var environmentFailureRe = regexp.MustCompile(`(?i)no space left on device|disk quota exceeded|connection (?:reset|refused|timed out)|` +
	`temporary failure in name resolution|runner (?:lost|disconnected)|` +
	`resource temporarily unavailable|no matching distribution found|` +
	`failed to (?:install|download) (?:locked|dependency|dependencies)|` +
	`(?:command not found|dependency unavailable)`)

// ---- records ----

// junitCase is one test case outcome. In JSON it is the array
// [file, name, outcome, seconds, environment failure, fingerprint].
type junitCase struct {
	File, Name string
	Outcome    string // pass, fail or skip
	Seconds    float64
	// Infra marks a failure whose text names an environment problem.
	Infra bool
	// Fingerprint identifies a failure's normalized last message line.
	Fingerprint string
}

const junitJSONHex = "0123456789abcdef"

// appendJSONStringNoHTML appends s as a JSON string matching encoding/json
// with SetEscapeHTML(false) byte-for-byte across Go versions.
func appendJSONStringNoHTML(dst []byte, s string) []byte {
	origLen := len(dst)
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			if b == '\b' || b == '\f' {
				// Delegate rare control chars whose escape spelling varies across Go releases.
				if raw, err := state.Marshal(s); err == nil {
					return append(dst[:origLen], raw...)
				}
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '"', '\\':
				dst = append(dst, '\\', b)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', junitJSONHex[b>>4], junitJSONHex[b&0x0f])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if raw, err := state.Marshal(s); err == nil {
				return append(dst[:origLen], raw...)
			}
		}
		if r == '\u2028' || r == '\u2029' {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\u202`...)
			dst = append(dst, junitJSONHex[r&0x0f])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

func appendJSONFloat64(dst []byte, f float64) ([]byte, error) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return dst, &json.UnsupportedValueError{Str: strconv.FormatFloat(f, 'g', -1, 64)}
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, nil
}

func appendJUnitCase(dst []byte, c junitCase) ([]byte, error) {
	dst = append(dst, '[')
	dst = appendJSONStringNoHTML(dst, c.File)
	dst = append(dst, ',')
	dst = appendJSONStringNoHTML(dst, c.Name)
	dst = append(dst, ',')
	dst = appendJSONStringNoHTML(dst, c.Outcome)
	dst = append(dst, ',')
	var err error
	dst, err = appendJSONFloat64(dst, c.Seconds)
	if err != nil {
		return nil, err
	}
	if c.Infra {
		dst = append(dst, ",true,"...)
	} else {
		dst = append(dst, ",false,"...)
	}
	dst = appendJSONStringNoHTML(dst, c.Fingerprint)
	return append(dst, ']'), nil
}

func appendJUnitCases(dst []byte, cases []junitCase) ([]byte, error) {
	if cases == nil {
		return append(dst, "null"...), nil
	}
	dst = append(dst, '[')
	var err error
	for i := range cases {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst, err = appendJUnitCase(dst, cases[i])
		if err != nil {
			return nil, err
		}
	}
	return append(dst, ']'), nil
}

type junitCaseSlice []junitCase

func (s junitCaseSlice) MarshalJSON() ([]byte, error) {
	buf := make([]byte, 0, len(s)*96+2)
	return appendJUnitCases(buf, s)
}

func (c junitCase) MarshalJSON() ([]byte, error) {
	buf := make([]byte, 0, len(c.File)+len(c.Name)+len(c.Outcome)+len(c.Fingerprint)+32)
	return appendJUnitCase(buf, c)
}

func (c *junitCase) UnmarshalJSON(b []byte) error {
	if parsed, end, ok := parseOneJUnitCaseFast(b, skipWS(b, 0), nil); ok && skipWS(b, end) == len(b) {
		*c = parsed
		return nil
	}
	return unmarshalJUnitCaseSlow(b, c)
}

func unmarshalJUnitCaseSlow(b []byte, c *junitCase) error {
	var fields []json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	if len(fields) != 6 {
		return fmt.Errorf("test case has %d fields, want 6", len(fields))
	}
	for i, dst := range []any{&c.File, &c.Name, &c.Outcome, &c.Seconds, &c.Infra, &c.Fingerprint} {
		if err := json.Unmarshal(fields[i], dst); err != nil {
			return fmt.Errorf("test case field %d: %w", i, err)
		}
	}
	return nil
}

func skipWS(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// scanSimpleJSONString scans a JSON string starting at b[i] == '"' that has no
// backslash escapes or control characters.
func scanSimpleJSONString(b []byte, i int) (raw []byte, next int, ok bool) {
	n := len(b)
	if i >= n || b[i] != '"' {
		return nil, i, false
	}
	i++
	start := i
	for i < n {
		c := b[i]
		if c == '"' {
			return b[start:i], i + 1, true
		}
		if c == '\\' || c < 0x20 {
			return nil, start - 1, false
		}
		i++
	}
	return nil, start - 1, false
}

func internOutcome(b []byte) string {
	switch string(b) {
	case "pass":
		return "pass"
	case "fail":
		return "fail"
	case "skip":
		return "skip"
	}
	return string(b)
}

// parseOneJUnitCaseFast parses [file, name, outcome, seconds, infra, fp]
// directly from JSON bytes without reflection when strings have no escapes.
func parseOneJUnitCaseFast(b []byte, i int, intern func([]byte) string) (c junitCase, next int, ok bool) {
	n := len(b)
	if i >= n || b[i] != '[' {
		return c, i, false
	}
	i = skipWS(b, i+1)

	fileB, i, ok := scanSimpleJSONString(b, i)
	if !ok {
		return c, i, false
	}
	i = skipWS(b, i)
	if i >= n || b[i] != ',' {
		return c, i, false
	}
	i = skipWS(b, i+1)

	nameB, i, ok := scanSimpleJSONString(b, i)
	if !ok {
		return c, i, false
	}
	i = skipWS(b, i)
	if i >= n || b[i] != ',' {
		return c, i, false
	}
	i = skipWS(b, i+1)

	outcomeB, i, ok := scanSimpleJSONString(b, i)
	if !ok {
		return c, i, false
	}
	i = skipWS(b, i)
	if i >= n || b[i] != ',' {
		return c, i, false
	}
	i = skipWS(b, i+1)

	// Seconds (JSON number)
	numStart := i
	for i < n {
		ch := b[i]
		if (ch >= '0' && ch <= '9') || ch == '.' || ch == '-' || ch == '+' || ch == 'e' || ch == 'E' {
			i++
			continue
		}
		break
	}
	if i == numStart || b[numStart] == '+' || (b[numStart] == '0' && i-numStart > 1 && b[numStart+1] >= '0' && b[numStart+1] <= '9') {
		return c, i, false
	}
	sec, err := strconv.ParseFloat(string(b[numStart:i]), 64)
	if err != nil {
		return c, i, false
	}
	i = skipWS(b, i)
	if i >= n || b[i] != ',' {
		return c, i, false
	}
	i = skipWS(b, i+1)

	// Infra (JSON bool)
	var infra bool
	if i+4 <= n && string(b[i:i+4]) == "true" {
		infra = true
		i += 4
	} else if i+5 <= n && string(b[i:i+5]) == "false" {
		i += 5
	} else {
		return c, i, false
	}
	i = skipWS(b, i)
	if i >= n || b[i] != ',' {
		return c, i, false
	}
	i = skipWS(b, i+1)

	fpB, i, ok := scanSimpleJSONString(b, i)
	if !ok {
		return c, i, false
	}
	i = skipWS(b, i)
	if i >= n || b[i] != ']' {
		return c, i, false
	}
	i++

	if intern != nil {
		c.File = intern(fileB)
		c.Name = intern(nameB)
	} else {
		c.File = string(fileB)
		c.Name = string(nameB)
	}
	c.Outcome = internOutcome(outcomeB)
	c.Seconds = sec
	c.Infra = infra
	if len(fpB) > 0 {
		c.Fingerprint = string(fpB)
	}
	return c, i, true
}

// parseJUnitCasesArray parses a JSON array of junitCase tuples into *dst,
// reusing *dst's backing array and interning repeated file/name strings.
func parseJUnitCasesArray(raw []byte, dst *[]junitCase, intern func([]byte) string) error {
	i := skipWS(raw, 0)
	if i >= len(raw) || bytes.Equal(bytes.TrimSpace(raw[i:]), []byte("null")) {
		return nil
	}
	if raw[i] != '[' {
		return errors.New("expected JSON array for report tests")
	}
	i = skipWS(raw, i+1)
	if i < len(raw) && raw[i] == ']' {
		return nil
	}
	for {
		if c, next, ok := parseOneJUnitCaseFast(raw, i, intern); ok {
			*dst = append(*dst, c)
			i = skipWS(raw, next)
		} else {
			// Fallback to encoding/json for escaped strings or error reporting.
			dec := json.NewDecoder(bytes.NewReader(raw[i:]))
			var elem json.RawMessage
			if err := dec.Decode(&elem); err != nil {
				return err
			}
			var c junitCase
			if err := unmarshalJUnitCaseSlow(elem, &c); err != nil {
				return err
			}
			if intern != nil {
				c.File = intern([]byte(c.File))
				c.Name = intern([]byte(c.Name))
			}
			*dst = append(*dst, c)
			i = skipWS(raw, i+int(dec.InputOffset()))
		}
		if i >= len(raw) {
			return io.ErrUnexpectedEOF
		}
		if raw[i] == ',' {
			i = skipWS(raw, i+1)
			continue
		}
		if raw[i] == ']' {
			return nil
		}
		return fmt.Errorf("unexpected character %q in report tests array", raw[i])
	}
}

// junitReportMeta holds a junitReport's metadata without its Tests slice.
type junitReportMeta struct {
	ID          string
	Run         string
	Source      string
	Stage       string
	Lane        string
	SHA         string
	ObservedSHA string
	PR          int
	At          string
}

// streamReportsFile streams tests_inventory_reports.json one report at a time
// so peak memory stays bounded even for large report files.
func streamReportsFile(path string, onReport func(meta junitReportMeta, cases []junitCase) error) (from, to string, sources []reportSource, err error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", nil, nil
		}
		return "", "", nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(bufio.NewReaderSize(f, 256*1024))
	tok, err := dec.Token()
	if err != nil {
		return "", "", nil, fmt.Errorf("%s: %w", path, err)
	}
	if tok == nil {
		return "", "", nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return "", "", nil, fmt.Errorf("%s: expected JSON object", path)
	}
	internMap := map[string]string{}
	intern := func(b []byte) string {
		if s, ok := internMap[string(b)]; ok {
			return s
		}
		s := string(b)
		internMap[s] = s
		return s
	}
	casesBuf := make([]junitCase, 0, 4096)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", "", nil, fmt.Errorf("%s: %w", path, err)
		}
		key, _ := keyTok.(string)
		switch key {
		case "from":
			if err := dec.Decode(&from); err != nil {
				return "", "", nil, fmt.Errorf("%s: %w", path, err)
			}
		case "to":
			if err := dec.Decode(&to); err != nil {
				return "", "", nil, fmt.Errorf("%s: %w", path, err)
			}
		case "sources":
			if err := dec.Decode(&sources); err != nil {
				return "", "", nil, fmt.Errorf("%s: %w", path, err)
			}
		case "reports":
			rtok, err := dec.Token()
			if err != nil {
				return "", "", nil, fmt.Errorf("%s: %w", path, err)
			}
			if rtok == nil {
				continue
			}
			if d, ok := rtok.(json.Delim); !ok || d != '[' {
				return "", "", nil, fmt.Errorf("%s: expected reports array", path)
			}
			for dec.More() {
				otok, err := dec.Token()
				if err != nil {
					return "", "", nil, fmt.Errorf("%s: %w", path, err)
				}
				if d, ok := otok.(json.Delim); !ok || d != '{' {
					return "", "", nil, fmt.Errorf("%s: expected report object", path)
				}
				var meta junitReportMeta
				var rawTests json.RawMessage
				for dec.More() {
					rkTok, err := dec.Token()
					if err != nil {
						return "", "", nil, fmt.Errorf("%s: %w", path, err)
					}
					rk, _ := rkTok.(string)
					switch rk {
					case "id":
						err = dec.Decode(&meta.ID)
					case "run":
						err = dec.Decode(&meta.Run)
					case "source":
						err = dec.Decode(&meta.Source)
					case "stage":
						err = dec.Decode(&meta.Stage)
					case "lane":
						err = dec.Decode(&meta.Lane)
					case "sha":
						err = dec.Decode(&meta.SHA)
					case "observed_sha":
						err = dec.Decode(&meta.ObservedSHA)
					case "pr":
						err = dec.Decode(&meta.PR)
					case "at":
						err = dec.Decode(&meta.At)
					case "tests":
						err = dec.Decode(&rawTests)
					default:
						var discard json.RawMessage
						err = dec.Decode(&discard)
					}
					if err != nil {
						return "", "", nil, fmt.Errorf("%s: %w", path, err)
					}
				}
				if _, err := dec.Token(); err != nil { // closing '}'
					return "", "", nil, fmt.Errorf("%s: %w", path, err)
				}
				casesBuf = casesBuf[:0]
				if len(rawTests) > 0 {
					if err := parseJUnitCasesArray(rawTests, &casesBuf, intern); err != nil {
						return "", "", nil, fmt.Errorf("%s: %w", path, err)
					}
				}
				if err := onReport(meta, casesBuf); err != nil {
					return "", "", nil, err
				}
			}
			if _, err := dec.Token(); err != nil { // closing ']'
				return "", "", nil, fmt.Errorf("%s: %w", path, err)
			}
		default:
			var discard json.RawMessage
			if err := dec.Decode(&discard); err != nil {
				return "", "", nil, fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return "", "", nil, fmt.Errorf("%s: %w", path, err)
	}
	return from, to, sources, nil
}

// junitReport is one JUnit report: a hosted artifact or a local XML file.
type junitReport struct {
	ID          string      `json:"id"`
	Run         string      `json:"run"`
	Source      string      `json:"source"`
	Stage       string      `json:"stage"`
	Lane        string      `json:"lane"`
	SHA         string      `json:"sha"`
	ObservedSHA string      `json:"observed_sha"`
	PR          int         `json:"pr,omitempty"`
	At          string      `json:"at"`
	Tests       []junitCase `json:"tests"`
}

func appendJUnitReport(dst []byte, r *junitReport) ([]byte, error) {
	dst = append(dst, `{"id":`...)
	dst = appendJSONStringNoHTML(dst, r.ID)
	dst = append(dst, `,"run":`...)
	dst = appendJSONStringNoHTML(dst, r.Run)
	dst = append(dst, `,"source":`...)
	dst = appendJSONStringNoHTML(dst, r.Source)
	dst = append(dst, `,"stage":`...)
	dst = appendJSONStringNoHTML(dst, r.Stage)
	dst = append(dst, `,"lane":`...)
	dst = appendJSONStringNoHTML(dst, r.Lane)
	dst = append(dst, `,"sha":`...)
	dst = appendJSONStringNoHTML(dst, r.SHA)
	dst = append(dst, `,"observed_sha":`...)
	dst = appendJSONStringNoHTML(dst, r.ObservedSHA)
	if r.PR != 0 {
		dst = append(dst, `,"pr":`...)
		dst = strconv.AppendInt(dst, int64(r.PR), 10)
	}
	dst = append(dst, `,"at":`...)
	dst = appendJSONStringNoHTML(dst, r.At)
	dst = append(dst, `,"tests":`...)
	var err error
	dst, err = appendJUnitCases(dst, r.Tests)
	if err != nil {
		return nil, err
	}
	return append(dst, '}'), nil
}

func (r junitReport) MarshalJSON() ([]byte, error) {
	buf := make([]byte, 0, len(r.Tests)*96+256)
	return appendJUnitReport(buf, &r)
}

// certLayer is a certification layer outcome read from a host's logs. In
// JSON it is the array [at, name, seconds or null, state].
type certLayer struct {
	At      float64
	Name    string
	Seconds *float64
	State   string
}

func (l certLayer) MarshalJSON() ([]byte, error) {
	return state.Marshal([]any{l.At, l.Name, l.Seconds, l.State})
}

func (l *certLayer) UnmarshalJSON(b []byte) error {
	var fields []json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	if len(fields) < 3 {
		return fmt.Errorf("certification layer has %d fields, want at least 3", len(fields))
	}
	*l = certLayer{State: "success"}
	dst := []any{&l.At, &l.Name, &l.Seconds, &l.State}
	for i := range min(len(fields), len(dst)) {
		if err := json.Unmarshal(fields[i], dst[i]); err != nil {
			return fmt.Errorf("certification layer field %d: %w", i, err)
		}
	}
	return nil
}

// reportSource summarizes one evidence source: a host scan (Found, Logs,
// Layers, or Error) or the hosted collection (Selected, Errors).
type reportSource struct {
	Source   string         `json:"source"`
	Reports  int            `json:"reports"`
	Error    string         `json:"error,omitempty"`
	Found    *int           `json:"found,omitempty"`
	Logs     *int           `json:"logs,omitempty"`
	Layers   []certLayer    `json:"layers,omitempty"`
	Selected map[string]int `json:"selected,omitempty"`
	Errors   *int           `json:"errors,omitempty"`
}

// summary is a one-line description of the source for the terminal.
func (s reportSource) summary() string {
	parts := []string{fmt.Sprintf("%d reports", s.Reports)}
	if s.Error != "" {
		parts = append(parts, "unavailable: "+s.Error)
	}
	if s.Found != nil {
		parts = append(parts, fmt.Sprintf("%d XML files", *s.Found))
	}
	if s.Logs != nil {
		parts = append(parts, fmt.Sprintf("%d logs, %d layers", *s.Logs, len(s.Layers)))
	}
	if s.Errors != nil {
		parts = append(parts, fmt.Sprintf("%d errors", *s.Errors))
	}
	return s.Source + ": " + strings.Join(parts, ", ")
}

// reportsSnapshot is tests_inventory_reports.json.
type reportsSnapshot struct {
	From    string         `json:"from"`
	To      string         `json:"to"`
	Sources []reportSource `json:"sources"`
	Reports []junitReport  `json:"reports"`
}

func (s reportsSnapshot) MarshalJSON() ([]byte, error) {
	totalCases := 0
	for i := range s.Reports {
		totalCases += len(s.Reports[i].Tests)
	}
	sourcesRaw, err := state.Marshal(s.Sources)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, totalCases*96+len(s.Reports)*256+len(sourcesRaw)+128)
	buf = append(buf, `{"from":`...)
	buf = appendJSONStringNoHTML(buf, s.From)
	buf = append(buf, `,"to":`...)
	buf = appendJSONStringNoHTML(buf, s.To)
	buf = append(buf, `,"sources":`...)
	buf = append(buf, sourcesRaw...)
	buf = append(buf, `,"reports":`...)
	if s.Reports == nil {
		buf = append(buf, "null"...)
	} else {
		buf = append(buf, '[')
		for i := range s.Reports {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf, err = appendJUnitReport(buf, &s.Reports[i])
			if err != nil {
				return nil, err
			}
		}
		buf = append(buf, ']')
	}
	return append(buf, '}'), nil
}

func saveRawJSON(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return state.WriteFileAtomic(path, raw)
}

// readReports reads the reports snapshot (empty when there is none).
func readReports() (reportsSnapshot, error) {
	var r reportsSnapshot
	err := state.ReadJSON(testsReportsPath(), &r)
	if errors.Is(err, fs.ErrNotExist) {
		return reportsSnapshot{}, nil
	}
	return r, err
}

// ---- JUnit XML ----

var (
	xmlDoctypeRe = regexp.MustCompile(`(?i)<!\s*(?:DOCTYPE|ENTITY)`)
	failureIDRe  = regexp.MustCompile(`0x[0-9a-fA-F]+|\b\d{3,}\b`)
)

type xmlTestcase struct {
	Classname string     `xml:"classname,attr"`
	File      string     `xml:"file,attr"`
	Name      string     `xml:"name,attr"`
	Time      string     `xml:"time,attr"`
	Children  []xmlChild `xml:",any"`
}

type xmlChild struct {
	XMLName xml.Name
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// latin1Reader decodes ISO-8859-1 input.
func latin1Reader(r io.Reader) (io.Reader, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	runes := make([]rune, len(raw))
	for i, b := range raw {
		runes[i] = rune(b)
	}
	return strings.NewReader(string(runes)), nil
}

// parseJUnit reads the test cases of a JUnit XML report.
func (tp *testsPolicy) parseJUnit(data []byte) ([]junitCase, error) {
	if len(data) > maxJUnitXML || xmlDoctypeRe.Match(data) {
		return nil, errors.New("oversized XML or unsupported document type")
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(label) {
		case "utf-8", "utf8", "us-ascii", "ascii":
			return input, nil
		case "iso-8859-1", "latin-1", "latin1":
			return latin1Reader(input)
		}
		return nil, fmt.Errorf("unknown encoding: %s", label)
	}
	cases := []junitCase{}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return cases, nil
		}
		if err != nil {
			return nil, fmt.Errorf("invalid JUnit XML: %w", err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "testcase" || start.Name.Space != "" {
			continue
		}
		var tc xmlTestcase
		if err := dec.DecodeElement(&tc, &start); err != nil {
			return nil, fmt.Errorf("invalid JUnit XML: %w", err)
		}
		c, ok, err := tp.junitCase(tc)
		if err != nil {
			return nil, err
		}
		if ok {
			cases = append(cases, c)
		}
	}
}

// junitCase maps a testcase element to a test file and ID; ok is false for
// elements that are not test cases of a test file (e.g. collection errors).
func (tp *testsPolicy) junitCase(tc xmlTestcase) (junitCase, bool, error) {
	rawPath := strings.ReplaceAll(tc.File, `\`, "/")
	var file, testClass string
	if m := tp.junitClass.FindStringSubmatch(tc.Classname); m != nil {
		if len(m) != 3 {
			return junitCase{}, false, errors.New("tests.junit_class_pattern must have two groups: module and class")
		}
		file = strings.ReplaceAll(m[1], ".", "/") + ".py"
		if prefix := tp.cfg.JUnitPathPrefix; !strings.HasPrefix(file, prefix) {
			file = prefix + file
		}
		testClass = m[2]
	} else if tp.junitFile.MatchString(rawPath) {
		file = rawPath
	} else {
		return junitCase{}, false, nil
	}
	var parts []string
	for _, p := range []string{testClass, tc.Name} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return junitCase{}, false, nil
	}
	c := junitCase{File: file, Name: strings.Join(parts, "::"), Outcome: "pass", Seconds: caseSeconds(tc.Time)}
	for _, child := range tc.Children {
		if child.XMLName.Local != "failure" && child.XMLName.Local != "error" {
			continue
		}
		text := child.Message + " " + child.Text
		last := child.Message
		if last == "" {
			lines := strings.Split(strings.TrimSpace(text), "\n")
			last = lines[len(lines)-1]
		}
		if signature := failureIDRe.ReplaceAllLiteralString(strings.TrimSpace(last), "#"); signature != "" {
			sum := sha256.Sum256([]byte(signature))
			c.Fingerprint = hex.EncodeToString(sum[:])[:16]
		}
		c.Outcome, c.Infra = "fail", environmentFailureRe.MatchString(text)
		return c, true, nil
	}
	if slices.ContainsFunc(tc.Children, func(ch xmlChild) bool { return ch.XMLName.Local == "skipped" }) {
		c.Outcome = "skip"
	}
	return c, true, nil
}

// caseSeconds is a case's time attribute rounded to 0.1 ms, or 0 when it is
// missing, invalid or not positive.
func caseSeconds(raw string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsInf(v, 0) || math.IsNaN(v) || v <= 0 {
		return 0
	}
	return roundTo(v, 4)
}

// ---- hosted reports ----

var queueBranchPRRe = regexp.MustCompile(`(?:^|/)pr-(\d+)(?:-|$)`)

// prNumber is the run's single PR, or the merge-queue branch's PR (0 when
// neither is known).
func (r *actionsRun) prNumber() int {
	var numbers []int
	for _, p := range r.PullRequests {
		if !slices.Contains(numbers, p.Number) {
			numbers = append(numbers, p.Number)
		}
	}
	if len(numbers) == 1 {
		return numbers[0]
	}
	if m := queueBranchPRRe.FindStringSubmatch(r.HeadBranch); m != nil && r.Event == "merge_group" {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// hostedStage is the configured stage of a hosted run ("" when its
// workflow and event are not collected).
func (r *actionsRun) hostedStage(cfg *config.Tests) string {
	return cfg.HostedWorkflows[r.workflow()][r.Event]
}

// artifactRecord is a run artifact as the index cache keeps it.
type artifactRecord struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Expired     bool   `json:"expired"`
	SizeInBytes int64  `json:"size_in_bytes"`
	CreatedAt   string `json:"created_at"`
}

// readCached decodes a cache file into v; ok is false when it is absent.
func readCached(path string, v any) (ok bool, err error) {
	err = state.ReadJSON(path, v)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// artifactIndex lists (or reads the cached list of) a run attempt's test
// artifacts.
func (tp *testsPolicy) artifactIndex(ctx context.Context, runID int64, attempt int, fetch bool) ([]artifactRecord, error) {
	path := filepath.Join(testsReportsCacheDir(), fmt.Sprintf("index-%d-%d.json", runID, attempt))
	var index []artifactRecord
	if ok, err := readCached(path, &index); ok || err != nil || !fetch {
		return index, err
	}
	all, err := ghRepoList[artifactRecord](ctx, fmt.Sprintf("actions/runs/%d/artifacts", runID), "artifacts")
	if err != nil {
		return nil, err
	}
	index = []artifactRecord{}
	for _, a := range all {
		if tp.artifact.MatchString(a.Name) {
			index = append(index, a)
		}
	}
	return index, saveCompactJSON(path, index)
}

// hostedReports downloads (or reuses) the JUnit artifacts of a run.
func (tp *testsPolicy) hostedReports(ctx context.Context, run *actionsRun) ([]junitReport, error) {
	cache := testsReportsCacheDir()
	attempt := run.RunAttempt
	artifacts, err := tp.artifactIndex(ctx, run.ID, attempt, true)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	for _, a := range artifacts {
		seen[a.ID] = true
	}
	// Reruns replace artifacts; keep earlier attempts' collected ones.
	for prior := 1; prior < attempt; prior++ {
		earlier, err := tp.artifactIndex(ctx, run.ID, prior, false)
		if err != nil {
			return nil, err
		}
		for _, a := range earlier {
			if !seen[a.ID] && IsFile(filepath.Join(cache, strconv.FormatInt(a.ID, 10)+".json")) {
				seen[a.ID] = true
				artifacts = append(artifacts, a)
			}
		}
	}
	reports := []junitReport{}
	for _, a := range artifacts {
		path := filepath.Join(cache, strconv.FormatInt(a.ID, 10)+".json")
		var tests []junitCase
		ok, err := readCached(path, &tests)
		if err != nil {
			return nil, err
		}
		if !ok {
			if a.Expired || a.SizeInBytes > maxJUnitXML {
				continue
			}
			if tests, err = tp.downloadCases(ctx, a.ID); err != nil {
				return nil, err
			}
			raw, err := junitCaseSlice(tests).MarshalJSON()
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if err := saveRawJSON(path, raw); err != nil {
				return nil, err
			}
		}
		if len(tests) == 0 {
			continue
		}
		m := tp.artifact.FindStringSubmatch(a.Name)
		if m == nil {
			continue
		}
		lane := a.Name
		if len(m) > 1 && m[1] != "" {
			lane = m[1]
		}
		reports = append(reports, junitReport{
			ID: fmt.Sprintf("artifact:%d", a.ID), Run: strconv.FormatInt(run.ID, 10), Source: hostedSource,
			Stage: run.hostedStage(tp.cfg), Lane: lane, SHA: run.HeadSHA, ObservedSHA: run.HeadSHA,
			PR: run.prNumber(), At: a.CreatedAt, Tests: tests,
		})
	}
	return reports, nil
}

// downloadCases downloads an artifact and parses its JUnit files.
func (tp *testsPolicy) downloadCases(ctx context.Context, artifactID int64) ([]junitCase, error) {
	r, err := runCaptureIn(ctx, GhArgv("api", fmt.Sprintf("repos/%s/actions/artifacts/%d/zip", P.Repo, artifactID)),
		CmdOpts{Dir: P.Checkout, Timeout: 60 * time.Second})
	if err == nil {
		err = checkExit(r)
	}
	if err != nil {
		return nil, err
	}
	archive, err := zip.NewReader(strings.NewReader(r.Stdout), int64(len(r.Stdout)))
	if err != nil {
		return nil, fmt.Errorf("artifact %d: %w", artifactID, err)
	}
	cases := []junitCase{}
	for _, f := range archive.File {
		if !slices.Contains(tp.cfg.ArtifactXMLNames, pathName(f.Name)) || f.UncompressedSize64 > maxJUnitXML {
			continue
		}
		data, err := readZipFile(f)
		if err != nil {
			return nil, fmt.Errorf("artifact %d: %w", artifactID, err)
		}
		parsed, err := tp.parseJUnit(data)
		if err != nil {
			return nil, fmt.Errorf("artifact %d %s: %w", artifactID, f.Name, err)
		}
		cases = append(cases, parsed...)
	}
	return cases, nil
}

func readZipFile(f *zip.File) ([]byte, error) {
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// pickRuns selects completed hosted runs per stage, spread over the window
// when there are too many.
func (tp *testsPolicy) pickRuns(runs []actionsRun) []actionsRun {
	var targets []actionsRun
	limit := max(2, tp.cfg.MaxHostedRunsPerStage)
	for _, stage := range []string{"ready", "queue", "nightly"} {
		var items []actionsRun
		for _, r := range runs {
			if r.hostedStage(tp.cfg) != stage || r.Status != "completed" || strings.HasSuffix(strings.ToLower(r.Name), "/ draft") {
				continue
			}
			switch r.Conclusion {
			case "success", "failure", "cancelled", "timed_out":
				items = append(items, r)
			}
		}
		slices.SortStableFunc(items, func(a, b actionsRun) int { return cmp.Compare(a.CreatedAt, b.CreatedAt) })
		if len(items) > limit {
			picked := make([]actionsRun, limit)
			for i := range picked {
				picked[i] = items[i*(len(items)-1)/(limit-1)]
			}
			items = picked
		}
		targets = append(targets, items...)
	}
	return targets
}

// ---- local reports ----

// hostScanStatus is the first line a host scanner prints.
type hostScanStatus struct {
	Found  int         `json:"found"`
	Logs   int         `json:"logs"`
	Layers []certLayer `json:"layers"`
}

// scannedReport is a report line a host scanner prints, as the array
// [mtime, path, sha, lane, pr or null, base64 XML].
type scannedReport struct {
	At         float64
	File, SHA  string
	Lane, Data string
	PR         *int
}

func (s *scannedReport) UnmarshalJSON(b []byte) error {
	var fields []json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	if len(fields) != 6 {
		return fmt.Errorf("report line has %d fields, want 6", len(fields))
	}
	for i, dst := range []any{&s.At, &s.File, &s.SHA, &s.Lane, &s.PR, &s.Data} {
		if err := json.Unmarshal(fields[i], dst); err != nil {
			return fmt.Errorf("report line field %d: %w", i, err)
		}
	}
	return nil
}

// hostScanArgv is the command that scans a host for reports newer than
// after, with the script to send on standard input (POSIX hosts).
func hostScanArgv(host *config.Host, after time.Time) (argv []string, script string) {
	limit := []string{strconv.FormatInt(after.Unix(), 10), strconv.Itoa(P.Cfg.Tests.MaxLocalReportsPerHost), strconv.Itoa(maxJUnitXML)}
	var ssh []string
	if host.SSH != "" {
		ssh = sshArgv(host.SSH)
	}
	opts := *host.JUnit
	if !host.Windows {
		optsJSON, _ := json.Marshal(opts) // a struct of strings always encodes
		argv = append([]string{"python3", "-"}, append(limit, string(optsJSON))...)
		if len(ssh) > 0 {
			argv = append(slices.Clone(ssh), host.ShellPrefix+ShlexJoin(argv))
		}
		return argv, hostScanPosix
	}
	opts.CertXML = cmp.Or(opts.CertXML, "out/certify/*/*/*.xml")
	opts.CertLog = cmp.Or(opts.CertLog, "out/certify/*/*/run.log")
	optsJSON, _ := json.Marshal(opts)
	text := strings.NewReplacer("AFTER", limit[0], "LIMIT", limit[1], "MAXXML", limit[2],
		"OPTIONS", base64.StdEncoding.EncodeToString(optsJSON)).Replace(hostScanWindows)
	units := utf16.Encode([]rune(text))
	raw := make([]byte, 2*len(units))
	for i, u := range units {
		raw[2*i], raw[2*i+1] = byte(u), byte(u>>8)
	}
	return append(ssh, "powershell", "-NoProfile", "-EncodedCommand", base64.StdEncoding.EncodeToString(raw)), ""
}

// scanHost collects one host's retained JUnit reports. A failed scan is
// recorded in the returned source; only cancellation is an error.
func (tp *testsPolicy) scanHost(ctx context.Context, host *config.Host, after time.Time) ([]junitReport, reportSource, error) {
	reports, status, err := tp.scanHostReports(ctx, host, after)
	if ctx.Err() != nil {
		return nil, reportSource{}, ctx.Err()
	}
	if err != nil {
		return nil, reportSource{Source: host.Key, Error: err.Error()}, nil
	}
	return reports, reportSource{Source: host.Key, Reports: len(reports), Found: &status.Found, Logs: &status.Logs, Layers: status.Layers}, nil
}

func (tp *testsPolicy) scanHostReports(ctx context.Context, host *config.Host, after time.Time) ([]junitReport, hostScanStatus, error) {
	var status hostScanStatus
	argv, script := hostScanArgv(host, after)
	r, err := runCaptureIn(ctx, argv, CmdOpts{Input: script, Timeout: 110 * time.Second})
	if err != nil {
		var timeout *TimeoutError
		if errors.As(err, &timeout) {
			return nil, status, errors.New("scan timed out")
		}
		return nil, status, err
	}
	if r.Code != 0 {
		msg := fmt.Sprintf("scan exited with status %d", r.Code)
		if line, _, _ := strings.Cut(strings.TrimSpace(r.Stderr), "\n"); line != "" {
			msg += ": " + line
		}
		return nil, status, errors.New(msg)
	}
	lines := strings.FieldsFunc(r.Stdout, func(c rune) bool { return c == '\n' || c == '\r' })
	if len(lines) == 0 {
		return nil, status, errors.New("scan printed nothing")
	}
	if err := json.Unmarshal([]byte(lines[0]), &status); err != nil {
		return nil, status, fmt.Errorf("scan status: %w", err)
	}
	reports := []junitReport{}
	for _, line := range lines[1:] {
		var s scannedReport
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			return nil, status, fmt.Errorf("scan output: %w", err)
		}
		data, err := base64.StdEncoding.DecodeString(s.Data)
		if err != nil {
			continue
		}
		tests, err := tp.parseJUnit(data)
		if err != nil || len(tests) == 0 {
			continue
		}
		pr := 0
		if s.PR != nil {
			pr = *s.PR
		}
		reports = append(reports, junitReport{
			ID:     fmt.Sprintf("%s:%s:%s", host.Key, s.File, formatMtime(s.At)),
			Run:    fmt.Sprintf("%s:%s:%d", host.Key, parentDir(s.File), int64(math.Floor(s.At/60))),
			Source: host.Key, Stage: "local", Lane: s.Lane, SHA: s.SHA, ObservedSHA: s.SHA, PR: pr,
			At:    isoSeconds(time.Unix(int64(math.Floor(s.At)), 0).UTC()),
			Tests: tests,
		})
	}
	return reports, status, nil
}

// formatMtime writes a scanner's modification time in report IDs (the
// shortest decimal that reads back to the same value).
func formatMtime(at float64) string { return strconv.FormatFloat(at, 'f', -1, 64) }

// ---- refresh ----

// refreshReports collects local and hosted reports into the snapshot.
func refreshReports(ctx context.Context, localOnly bool) error {
	tp, err := newTestsPolicy(P)
	if err != nil {
		return err
	}
	now := app.Clock.Now().UTC()
	after := now.Add(-days(P.Cfg.Tests.ReportDays))
	var prior reportsSnapshot
	if localOnly {
		if prior, err = readReports(); err != nil {
			return err
		}
	}
	var hosts []*config.Host
	for _, h := range P.Cfg.Hosts {
		if h.JUnit.Configured() {
			hosts = append(hosts, h)
		}
	}
	type scan struct {
		reports []junitReport
		source  reportSource
		err     error
	}
	scanCtx, cancelScans := context.WithCancel(ctx)
	var scanWG sync.WaitGroup
	defer func() {
		cancelScans()
		scanWG.Wait()
	}()
	scans := make([]chan scan, len(hosts))
	for i, host := range hosts {
		scans[i] = make(chan scan, 1)
		scanWG.Add(1)
		go func() {
			defer scanWG.Done()
			reports, source, err := tp.scanHost(scanCtx, host, after)
			scans[i] <- scan{reports, source, err}
		}()
	}
	var targets []actionsRun
	if !localOnly {
		runs, err := listWorkflowsRuns(ctx, slices.Sorted(maps.Keys(P.Cfg.Tests.HostedWorkflows)), after, now)
		if err != nil {
			return err
		}
		targets = tp.pickRuns(runs)
	}
	selected := map[string]int{}
	var shown []string
	for _, r := range targets {
		stage := r.hostedStage(tp.cfg)
		if selected[stage] == 0 {
			shown = append(shown, stage)
		}
		selected[stage]++
	}
	counts := make([]string, len(shown))
	for i, stage := range shown {
		counts[i] = fmt.Sprintf("%s %d", stage, selected[stage])
	}
	fmt.Fprintf(app.Stdout, "Selected %d hosted workflows (%s)\n", len(targets), strings.Join(counts, ", "))
	flushStdout()
	hosted := make([][]junitReport, len(targets))
	hostedErrors := make([]error, len(targets))
	if err := parallel(len(targets), 6, func(i int) error {
		hosted[i], hostedErrors[i] = tp.hostedReports(ctx, &targets[i])
		return ctx.Err()
	}); err != nil {
		return err
	}
	snapshot := reportsSnapshot{From: isoSeconds(after), To: isoSeconds(now), Sources: []reportSource{}, Reports: []junitReport{}}
	for _, ch := range scans {
		s := <-ch
		if s.err != nil {
			return s.err
		}
		snapshot.Reports = append(snapshot.Reports, s.reports...)
		snapshot.Sources = append(snapshot.Sources, s.source)
	}
	errs := 0
	for i, reports := range hosted {
		snapshot.Reports = append(snapshot.Reports, reports...)
		if hostedErrors[i] != nil {
			errs++
		}
	}
	for _, r := range prior.Reports {
		if r.Source == hostedSource {
			snapshot.Reports = append(snapshot.Reports, r)
		}
	}
	if localOnly {
		for _, s := range prior.Sources {
			if s.Source == hostedSource {
				snapshot.Sources = append(snapshot.Sources, s)
			}
		}
	} else {
		count := 0
		for _, r := range snapshot.Reports {
			if r.Source == hostedSource {
				count++
			}
		}
		snapshot.Sources = append(snapshot.Sources, reportSource{Source: hostedSource, Reports: count, Selected: selected, Errors: &errs})
	}
	rawSnapshot, err := snapshot.MarshalJSON()
	if err != nil {
		return fmt.Errorf("%s: %w", testsReportsPath(), err)
	}
	if err := saveRawJSON(testsReportsPath(), rawSnapshot); err != nil {
		return err
	}
	fmt.Fprintf(app.Stdout, "%d usable reports; %d hosted errors\n", len(snapshot.Reports), errs)
	for _, s := range snapshot.Sources {
		fmt.Fprintln(app.Stdout, s.summary())
	}
	flushStdout()
	return nil
}

// testsReportsMain is the `reports` command.
func testsReportsMain(args []string) int {
	cl := newCommandLine("reports", "", testsReportsDoc)
	localOnly := cl.Bool("local-only", false, "scan only the local host")
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	if err := refreshReports(ctx, *localOnly); err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

// hostScanPosix is the Python scanner run on POSIX hosts (python3 -).
const hostScanPosix = `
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

// hostScanWindows is the PowerShell scanner run on Windows hosts
// (AFTER, LIMIT, MAXXML and OPTIONS are substituted).
const hostScanWindows = `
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
