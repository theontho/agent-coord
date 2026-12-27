package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Records here are JSON objects decoded into map[string]any: numbers are
// float64, so "is an integer" means "an integral number".

// numOr is m[key] as a number, else def.
func numOr(m map[string]any, key string, def float64) float64 {
	if f, ok := num(m[key]); ok {
		return f
	}
	return def
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return g(x)
	}
	return fmt.Sprint(v)
}

func has(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

// historyFiles lists the history and its rotated files, oldest first.
func historyFiles(path string) []string {
	if path == "" {
		path = HistoryFile
	}
	var out []string
	for n := HistoryKeep; n >= 1; n-- {
		for _, ext := range []string{".zst", ".gz", ""} {
			cand := fmt.Sprintf("%s.%d%s", path, n, ext)
			if _, err := os.Stat(cand); err == nil {
				out = append(out, cand)
				break
			}
		}
	}
	if _, err := os.Stat(path); err == nil {
		out = append(out, path)
	}
	return out
}

type historyReadCloser struct {
	io.Reader
	closers []func() error
}

func (h *historyReadCloser) Close() error {
	var firstErr error
	for _, fn := range h.closers {
		if err := fn(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func openHistoryFile(name string) (io.ReadCloser, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasSuffix(name, ".zst"), strings.HasSuffix(name, ".zstd"):
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			f.Close()
			return nil, err
		}
		return &historyReadCloser{
			Reader:  dec,
			closers: []func() error{func() error { dec.Close(); return nil }, f.Close},
		}, nil
	case strings.HasSuffix(name, ".gz"):
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &historyReadCloser{
			Reader:  gz,
			closers: []func() error{gz.Close, f.Close},
		}, nil
	default:
		return f, nil
	}
}

// readHistoryNoMtime returns the events at or after since without filesystem
// mtime pruning, for replaying copied or clock-skewed history files.
func readHistoryNoMtime(since float64, path string) []map[string]any {
	var events []map[string]any
	eachHistoryFilteredWithMtime(since, path, nil, nil, false, func(e map[string]any) { events = append(events, e) })
	return events
}

// readHistory returns the events at or after since, oldest first.
func readHistory(since float64, path string) []map[string]any {
	var events []map[string]any
	eachHistory(since, path, func(e map[string]any) { events = append(events, e) })
	return events
}

// eachHistory calls fn with each event at or after since, oldest first,
// reading one line at a time: the service rebuilds what it learned from the
// whole history without holding it in memory. Lines that do not parse are
// skipped.
func eachHistory(since float64, path string, fn func(map[string]any)) {
	eachHistoryFiltered(since, path, nil, fn)
}

const (
	seekJSONLMinSize = 128 * 1024
	seekJSONLWindow  = 4096
	seekJSONLMargin  = 60.0
	seekProbeMaxLine = 64 * 1024
)

var (
	timeKeyJSON  = []byte(`"time":`)
	tKeyJSON     = []byte(`"t":`)
	idKeyJSON    = []byte(`"id":`)
	labelKeyJSON = []byte(`"label":`)
)

// skipJSONWhitespace advances i past JSON whitespace (' ', '\t', '\r', '\n').
func skipJSONWhitespace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// skipJSONString advances i (starting at the opening '"') past the closing '"'
// of a JSON string literal. Returns end index after closing '"' (or -1 if
// invalid/unterminated) and whether any backslash escape appeared.
func skipJSONString(b []byte, i int) (end int, hadEscape bool) {
	if i >= len(b) || b[i] != '"' {
		return -1, false
	}
	i++
	for i < len(b) {
		c := b[i]
		if c == '"' {
			return i + 1, hadEscape
		}
		if c == '\\' {
			hadEscape = true
			i += 2
			continue
		}
		if c < 0x20 {
			return -1, hadEscape
		}
		i++
	}
	return -1, hadEscape
}

// skipJSONValue advances i past one JSON value (string, object, array, or
// primitive), returning the end index or -1 on malformed input.
func skipJSONValue(b []byte, i int) int {
	if i >= len(b) {
		return -1
	}
	switch b[i] {
	case '"':
		end, _ := skipJSONString(b, i)
		return end
	case '{', '[':
		depth := 1
		i++
		for i < len(b) {
			switch b[i] {
			case '"':
				end, _ := skipJSONString(b, i)
				if end < 0 {
					return -1
				}
				i = end
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
			i++
		}
		return -1
	default:
		start := i
		for i < len(b) {
			switch b[i] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				if i == start {
					return -1
				}
				return i
			}
			i++
		}
		if i == start {
			return -1
		}
		return i
	}
}

// findTopLevelJSONValue locates a unique top-level object member whose
// unescaped key matches key (formatted as `"name":`) and returns its raw value
// slice. Returns ok=false if the line is not a single complete JSON object, any
// top-level key contains escapes, or the key is missing or duplicated.
func findTopLevelJSONValue(line, key []byte) ([]byte, bool) {
	if len(key) < 3 || key[0] != '"' || key[len(key)-1] != ':' || key[len(key)-2] != '"' {
		return nil, false
	}
	targetKey := key[1 : len(key)-2]
	i := skipJSONWhitespace(line, 0)
	if i >= len(line) || line[i] != '{' {
		return nil, false
	}
	i = skipJSONWhitespace(line, i+1)
	if i >= len(line) {
		return nil, false
	}
	if line[i] == '}' {
		return nil, false
	}
	found := false
	var foundVal []byte
	for {
		i = skipJSONWhitespace(line, i)
		if i >= len(line) || line[i] != '"' {
			return nil, false
		}
		keyEnd, hadEscape := skipJSONString(line, i)
		if keyEnd < 0 || hadEscape {
			return nil, false
		}
		memberKey := line[i+1 : keyEnd-1]
		i = skipJSONWhitespace(line, keyEnd)
		if i >= len(line) || line[i] != ':' {
			return nil, false
		}
		i = skipJSONWhitespace(line, i+1)
		valEnd := skipJSONValue(line, i)
		if valEnd < 0 {
			return nil, false
		}
		if bytes.Equal(memberKey, targetKey) {
			if found {
				return nil, false
			}
			found = true
			foundVal = line[i:valEnd]
		}
		i = skipJSONWhitespace(line, valEnd)
		if i >= len(line) {
			return nil, false
		}
		if line[i] == ',' {
			i++
			continue
		}
		if line[i] == '}' {
			i = skipJSONWhitespace(line, i+1)
			if i != len(line) {
				return nil, false
			}
			break
		}
		return nil, false
	}
	return foundVal, found
}

// extractJSONFloat extracts a top-level numeric field for key (e.g. `"time":`
// or `"t":`) from a raw JSON object line with zero allocations in the common
// case. Returns ok=false on any unusual formatting, escaped/duplicate key, or
// unparseable value so callers safely fall back to full json.Unmarshal (or
// offset 0 during seek).
func extractJSONFloat(line, key []byte) (float64, bool) {
	rest, ok := findTopLevelJSONValue(line, key)
	if !ok || len(rest) == 0 {
		return 0, false
	}
	i := 0
	neg := false
	if rest[i] == '-' {
		neg = true
		i++
	}
	if i >= len(rest) || rest[i] < '0' || rest[i] > '9' {
		return 0, false
	}
	if rest[i] == '0' && i+1 < len(rest) && rest[i+1] >= '0' && rest[i+1] <= '9' {
		return 0, false
	}
	var intPart uint64
	digits := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		intPart = intPart*10 + uint64(rest[i]-'0')
		digits++
		i++
	}
	var fracPart uint64
	fracDiv := 1.0
	hasExp := false
	if i < len(rest) && rest[i] == '.' {
		i++
		if i >= len(rest) || rest[i] < '0' || rest[i] > '9' {
			return 0, false
		}
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			if digits < 15 {
				fracPart = fracPart*10 + uint64(rest[i]-'0')
				fracDiv *= 10
			}
			digits++
			i++
		}
	}
	if i < len(rest) && (rest[i] == 'e' || rest[i] == 'E') {
		hasExp = true
		i++
		if i < len(rest) && (rest[i] == '+' || rest[i] == '-') {
			i++
		}
		if i >= len(rest) || rest[i] < '0' || rest[i] > '9' {
			return 0, false
		}
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
	}
	if i != len(rest) {
		return 0, false
	}
	if hasExp || digits > 15 {
		v, err := strconv.ParseFloat(string(rest), 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	v := float64(intPart)
	if fracPart > 0 {
		v += float64(fracPart) / fracDiv
	}
	if neg {
		v = -v
	}
	return v, true
}

// extractJSONString extracts an unescaped top-level JSON string value for key
// (e.g. `"id":`) as a raw subslice of line without allocating. Returns ok=false
// if the string contains escape sequences or any unusual formatting so callers
// safely fall back to json.Unmarshal.
func extractJSONString(line, key []byte) ([]byte, bool) {
	val, ok := findTopLevelJSONValue(line, key)
	if !ok || len(val) < 2 || val[0] != '"' || val[len(val)-1] != '"' {
		return nil, false
	}
	inner := val[1 : len(val)-1]
	if bytes.IndexByte(inner, '\\') >= 0 {
		return nil, false
	}
	return inner, true
}

// readProbeLineAt reads the first non-empty complete JSONL line starting at or
// after offset. When offset > 0, it first skips past the partial line containing
// offset. Returns hitEOF=true when no complete line starts at/after offset, and
// ok=false on read errors or lines exceeding seekProbeMaxLine.
func readProbeLineAt(f *os.File, offset, size int64, buf []byte) (line []byte, lineEnd int64, ok, hitEOF bool) {
	pos := offset
	if pos > 0 {
		// Advance to the byte immediately after the next '\n'.
		foundNL := false
		for pos < size && pos-offset < seekProbeMaxLine {
			toRead := int64(len(buf))
			if rem := size - pos; rem < toRead {
				toRead = rem
			}
			n, err := f.ReadAt(buf[:toRead], pos)
			if n > 0 {
				if nl := bytes.IndexByte(buf[:n], '\n'); nl >= 0 {
					pos += int64(nl) + 1
					foundNL = true
					break
				}
				pos += int64(n)
			}
			if err != nil {
				if err == io.EOF {
					break
				}
				return nil, 0, false, false
			}
		}
		if !foundNL {
			if pos >= size {
				return nil, 0, false, true
			}
			return nil, 0, false, false
		}
	}
	for pos < size {
		toRead := int64(len(buf))
		if rem := size - pos; rem < toRead {
			toRead = rem
		}
		n, err := f.ReadAt(buf[:toRead], pos)
		if err != nil && err != io.EOF {
			return nil, 0, false, false
		}
		if n == 0 {
			return nil, 0, false, true
		}
		chunk := buf[:n]
		nl := bytes.IndexByte(chunk, '\n')
		if nl >= 0 {
			end := pos + int64(nl) + 1
			trimmed := bytes.TrimSpace(chunk[:nl])
			if len(trimmed) == 0 {
				pos = end
				continue
			}
			return trimmed, end, true, false
		}
		if pos+int64(n) >= size {
			trimmed := bytes.TrimSpace(chunk)
			if len(trimmed) == 0 {
				return nil, 0, false, true
			}
			return trimmed, size, true, false
		}
		// Line longer than buffer: bail out cleanly so caller falls back to offset 0.
		return nil, 0, false, false
	}
	return nil, 0, false, true
}

// seekJSONLSince binary-searches an uncompressed seekable JSONL file (> 128 KiB)
// to position f near the earliest line with timestamp >= since-60s (leaving a
// 60s safety margin for slightly out-of-order appends). Automatically falls back
// to offset 0 if any probed line lacks a parseable timestamp or on any I/O issue.
func seekJSONLSince(f *os.File, timeKey []byte, since float64) {
	if f == nil || since <= 0 {
		return
	}
	target := since - seekJSONLMargin
	if target <= 0 {
		return
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= seekJSONLMinSize {
		return
	}
	size := fi.Size()
	lo, hi := int64(0), size
	probeBuf := make([]byte, 8192)
	for hi-lo > seekJSONLWindow {
		mid := lo + (hi-lo)/2
		line, lineEnd, ok, hitEOF := readProbeLineAt(f, mid, size, probeBuf)
		if hitEOF {
			hi = mid
			continue
		}
		if !ok || !json.Valid(line) {
			_, _ = f.Seek(0, io.SeekStart)
			return
		}
		ts, ok := extractJSONFloat(line, timeKey)
		if !ok {
			_, _ = f.Seek(0, io.SeekStart)
			return
		}
		if ts < target {
			lo = lineEnd
		} else {
			hi = mid
		}
	}
	_, _ = f.Seek(lo, io.SeekStart)
}

// eachHistoryFiltered calls fn with each event at or after since whose raw
// JSON line contains at least one substring in wantAny (or all lines when
// wantAny is empty). Rotated files whose mtime is older than since are skipped
// when nowFn tracks wall clock.
func eachHistoryFiltered(since float64, path string, wantAny [][]byte, fn func(map[string]any)) {
	eachHistoryFilteredOpts(since, path, wantAny, nil, fn)
}

// eachHistoryFilteredOpts is eachHistoryFiltered with an optional rawFilter
// predicate run on each trimmed JSON line prior to json.Unmarshal (returning
// false skips the line).
func eachHistoryFilteredOpts(since float64, path string, wantAny [][]byte, rawFilter func([]byte) bool, fn func(map[string]any)) {
	eachHistoryFilteredWithMtime(since, path, wantAny, rawFilter, true, fn)
}

func eachHistoryFilteredNoMtime(since float64, path string, wantAny [][]byte, fn func(map[string]any)) {
	eachHistoryFilteredWithMtime(since, path, wantAny, nil, false, fn)
}

func eachHistoryFilteredWithMtime(since float64, path string, wantAny [][]byte, rawFilter func([]byte) bool, allowMtimeSkip bool, fn func(map[string]any)) {
	activePath := path
	if activePath == "" {
		activePath = HistoryFile
	}
	useMtimeSkip := allowMtimeSkip && since > 0 && math.Abs(nowFn()-float64(time.Now().Unix())) < 300
	var scanBuf []byte
	for _, name := range historyFiles(path) {
		if useMtimeSkip && name != activePath {
			if fi, err := os.Stat(name); err == nil && float64(fi.ModTime().Unix())+60 < since {
				continue
			}
		}
		rc, err := openHistoryFile(name)
		if err != nil {
			continue
		}
		if f, ok := rc.(*os.File); ok && since > 0 {
			seekJSONLSince(f, timeKeyJSON, since)
		}
		if scanBuf == nil {
			scanBuf = make([]byte, 64*1024)
		}
		scanner := bufio.NewScanner(rc)
		scanner.Buffer(scanBuf, 16*1024*1024)
		for scanner.Scan() {
			trimmed := bytes.TrimSpace(scanner.Bytes())
			if len(trimmed) == 0 {
				continue
			}
			if len(wantAny) > 0 {
				want := false
				for _, sub := range wantAny {
					if bytes.Contains(trimmed, sub) {
						want = true
						break
					}
				}
				if !want {
					continue
				}
			}
			if since > 0 {
				if ts, ok := extractJSONFloat(trimmed, timeKeyJSON); ok && ts < since {
					continue
				}
			}
			if rawFilter != nil && !rawFilter(trimmed) {
				continue
			}
			var event map[string]any
			if json.Unmarshal(trimmed, &event) == nil && event != nil && numOr(event, "time", 0) >= since {
				fn(event)
			}
		}
		rc.Close()
	}
}

func isPeakEvent(e map[string]any, prefix string) bool {
	return e["event"] == "ended" && (has(e, "mem_peak") || has(e, "disk_peak") || truthy(e["oom_kill"]) ||
		e["why"] == "memory-cap" || e["why"] == "oom") &&
		!truthy(e["reserve"]) && strings.HasPrefix(str(e["label"]), prefix)
}

// peaks: per label starting with prefix, the measured peaks of its last runs
// (ended leases with a memory sample, newest last), and the sizes the
// learned estimators (sizing.go) suggest from them: --mem from successful
// runs' peaks and memory-kill bumps, --cores from the learned CPU claim
// (5 runs), --disk per mount from measured disk growth.
func peaks(events []map[string]any, prefix string, last int) map[string]map[string]any {
	runs := map[string][]map[string]any{}
	for _, e := range events {
		if isPeakEvent(e, prefix) {
			label := str(e["label"])
			runs[label] = append(runs[label], e)
		}
	}
	return peaksFromRuns(runs, last)
}

// peaksStreaming computes peaks directly from history files without buffering
// non-ended events in memory.
func peaksStreaming(since float64, path, prefix string, last int) map[string]map[string]any {
	runs := map[string][]map[string]any{}
	var rawFilter func([]byte) bool
	if prefix != "" {
		prefixBytes := []byte(prefix)
		rawFilter = func(line []byte) bool {
			if rawLabel, ok := extractJSONString(line, labelKeyJSON); ok && !bytes.HasPrefix(rawLabel, prefixBytes) {
				return false
			}
			return true
		}
	}
	eachHistoryFilteredOpts(since, path, [][]byte{[]byte(`"ended"`)}, rawFilter, func(e map[string]any) {
		if !isPeakEvent(e, prefix) {
			return
		}
		label := str(e["label"])
		r := append(runs[label], e)
		if last > 0 && len(r) >= last*2 {
			r = append([]map[string]any(nil), r[len(r)-last:]...)
		}
		runs[label] = r
	})
	return peaksFromRuns(runs, last)
}

func peaksFromRuns(runs map[string][]map[string]any, last int) map[string]map[string]any {
	out := map[string]map[string]any{}
	for label, ended := range runs {
		ended = lastN(ended, last) // 0 keeps all
		if len(ended) == 0 {
			continue
		}
		var mem, cores, scope []float64
		var memSamples, cpuSamples []sizeSample
		diskSamples := map[string][]sizeSample{}
		ok, bumps := 0, 0
		for _, e := range ended {
			if has(e, "mem_peak") {
				mem = append(mem, numOr(e, "mem_peak", 0))
			}
			if f, has := num(e["cores_peak"]); has {
				cores = append(cores, f)
			}
			if f, has := num(e["mem_peak_scope"]); has {
				scope = append(scope, f)
			}
			if sample, has := endedMemSample(e); has {
				memSamples = append(memSamples, sample)
				if sample.Bump {
					bumps++
				}
			}
			if !endedOK(e) {
				continue
			}
			ok++
			if sample, has := endedCPUSample(e); has {
				cpuSamples = append(cpuSamples, sample)
			}
			for mount, sample := range endedDiskSamples(e) {
				diskSamples[mount] = append(diskSamples[mount], sample)
			}
		}
		lastRun := ended[len(ended)-1]
		row := map[string]any{
			"runs": len(ended), "ok": ok, "mem_samples": len(memSamples), "oom_bumps": bumps,
			"mem_asked_last": lastRun["mem"],
			"last_time":      lastRun["time"],
		}
		if len(mem) > 0 {
			row["mem_peak_max"], row["mem_peak_last"] = maxOf(mem), mem[len(mem)-1]
		}
		if est, ok := estimateSize(memSamples, PeakSizingMargin); ok {
			row["suggest_mem"], row["confidence_factor"] = est.Value, round(est.Factor, 3)
		}
		if len(cores) > 0 {
			row["cores_peak_max"] = maxOf(cores)
		}
		if claim, ok := cpuEstimate(cpuSamples, CPULearnRuns); ok {
			row["suggest_cores"] = math.Ceil(claim*2) / 2
		}
		if len(scope) > 0 {
			row["mem_peak_scope_max"] = maxOf(scope)
		}
		if len(diskSamples) > 0 {
			disk := map[string]any{}
			for mount, samples := range diskSamples {
				if est, ok := estimateSize(samples, PeakSizingMargin); ok {
					disk[mount] = est.Value
				}
			}
			row["suggest_disk"] = disk
		}
		out[label] = row
	}
	return out
}

// recordMemSample is the memory sample a job record teaches (as
// endedMemSample for history events): its sampled peak after a successful
// run, a bump after a memory kill.
func recordMemSample(r map[string]any) (sizeSample, bool) {
	if truthy(r["rs"]) || truthy(r["hold"]) {
		return sizeSample{}, false
	}
	at := numOr(r, "t", 0)
	mu := numOr(r, "mu", 0)
	x, hasX := num(r["x"])
	sigkill := numOr(r, "sg", 0) == 9 || (hasX && x == 137)
	failed := truthy(r["sg"]) || (hasX && x != 0) || truthy(r["why"])
	if size, killed := memoryKill(str(r["why"]), numOr(r, "ok", 0), sigkill, failed, mu, numOr(r, "m", 0)); killed {
		return sizeSample{V: oomBump(size), T: at, Bump: true}, true
	}
	if hasX && x == 0 && !truthy(r["why"]) && has(r, "mu") {
		return sizeSample{V: mu, T: at}, true
	}
	return sizeSample{}, false
}

func maxOf(values []float64) float64 {
	best := math.Inf(-1)
	for _, v := range values {
		best = math.Max(best, v)
	}
	return best
}

func sum(values []float64) float64 {
	total := 0.0
	for _, v := range values {
		total += v
	}
	return total
}

// readJobs returns job records that ended at or after since, oldest file first.
func readJobs(since float64, dir string) []map[string]any {
	if dir == "" {
		dir = filepath.Join(filepath.Dir(StateFile), "jobs")
	}
	month := time.Unix(int64(math.Max(since, 0)), 0).UTC().Format("2006-01")
	paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	sort.Strings(paths)
	var records []map[string]any
	var scanBuf []byte
	for _, path := range paths {
		name := strings.SplitN(filepath.Base(path), ".", 2)[0]
		if !monthPattern.MatchString(name) || name < month {
			continue
		}
		if scanBuf == nil {
			scanBuf = make([]byte, 64*1024)
		}
		records = append(records, readJobFileBuf(path, since, scanBuf)...)
	}
	return records
}

func readJobFileBuf(path string, since float64, scanBuf []byte) []map[string]any {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil
		}
		defer gz.Close()
		r = gz
	} else if since > 0 {
		seekJSONLSince(f, tKeyJSON, since)
	}
	var records []map[string]any
	scanner := bufio.NewScanner(r)
	scanner.Buffer(scanBuf, 16*1024*1024)
	for scanner.Scan() {
		trimmed := bytes.TrimSpace(scanner.Bytes())
		if len(trimmed) == 0 {
			continue
		}
		if since > 0 {
			if ts, ok := extractJSONFloat(trimmed, tKeyJSON); ok && ts < since {
				continue
			}
		}
		var record map[string]any
		if json.Unmarshal(trimmed, &record) != nil || record == nil {
			continue
		}
		if numOr(record, "t", 0) >= since {
			records = append(records, record)
		}
	}
	return records
}

// orderedTotals sums values per key, remembering first-seen order so
// max-by-value picks the first of equal totals.
type orderedTotals struct {
	keys   []string
	values map[string]float64
}

func newTotals() *orderedTotals { return &orderedTotals{values: map[string]float64{}} }

func (o *orderedTotals) add(key string, v float64) {
	if _, ok := o.values[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.values[key] += v
}

func (o *orderedTotals) filterAtLeast(min float64) *orderedTotals {
	out := newTotals()
	for _, k := range o.keys {
		if o.values[k] >= min {
			out.add(k, o.values[k])
		}
	}
	return out
}

func (o *orderedTotals) argmax() string {
	best, bestKey := math.Inf(-1), ""
	for _, k := range o.keys {
		if o.values[k] > best {
			best, bestKey = o.values[k], k
		}
	}
	return bestKey
}

// jobsFromHistory rebuilds job records from history events (leases that
// ended before job telemetry, or with it off): no cgroup counters, but wait
// reasons, requested sizes, exit codes and the sampled peaks.
func jobsFromHistory(events []map[string]any) []map[string]any {
	type mark struct {
		t    float64
		kind string
	}
	kinds := map[string][]mark{}
	for _, e := range events {
		if e["event"] == "waiting" && truthy(e["id"]) {
			id := str(e["id"])
			kinds[id] = append(kinds[id], mark{numOr(e, "time", 0), waitKind(str(e["kind"]))})
		}
	}
	var records []map[string]any
	for _, e := range events {
		if e["event"] != "ended" || !has(e, "id") {
			continue
		}
		get := func(key string, def any) any {
			if v, ok := e[key]; ok {
				return v
			}
			return def
		}
		rec := map[string]any{"v": 0, "id": e["id"], "t": get("time", 0.0), "as": get("agent", ""),
			"lb": get("label", ""), "c": get("cores", 0.0), "m": get("mem", 0.0),
			"w": get("wait", 0.0), "r": get("run", 0.0)}
		for _, kv := range [][2]string{{"io", "io"}, {"reserve", "rs"}, {"held", "hold"}} {
			if truthy(e[kv[0]]) {
				rec[kv[1]] = 1
			}
		}
		if truthy(e["exclusive"]) {
			rec["ex"] = e["exclusive"]
		}
		if truthy(e["locks"]) {
			rec["lk"] = e["locks"]
		}
		if code, ok := e["code"]; ok {
			rec["x"] = code
			if truthy(e["signal"]) {
				rec["sg"] = e["signal"]
			} else if c, ok := num(code); ok && isInt(code) {
				if _, crash := CrashSignals[int(c)-128]; crash {
					rec["sg"] = int(c) - 128
				}
			}
		}
		for _, kv := range [][2]string{
			{"mem_peak", "mu"}, {"mem_peak_scope", "mp"}, {"cores_peak", "cps"},
			{"energy_wh", "ew"}, {"watts_avg", "wa"}, {"cost_usd", "cost"}, {"currency", "cur"},
			{"gpu_pct_avg", "gu"}, {"gpu_pct_peak", "gx"},
			{"io_read_bytes", "rb"}, {"io_write_bytes", "wb"},
		} {
			if v, ok := e[kv[0]]; ok {
				rec[kv[1]] = v
			}
		}
		if v, ok := num(e["peak_vram_mib"]); ok && v > 0 {
			rec["gm"] = v * float64(MiB)
		}
		t, _ := num(rec["t"])
		r, _ := num(rec["r"])
		w, _ := num(rec["w"])
		start := t - r - w
		var spans []mark
		for _, m := range kinds[str(e["id"])] {
			if start-1 <= m.t && m.t <= t-r+1 {
				spans = append(spans, m)
			}
		}
		if len(spans) > 0 && w > 0 {
			granted := t - r
			marks := append([]mark{{start, "line"}}, spans...)
			marks = append(marks, mark{granted, ""})
			total := newTotals()
			for i := 0; i+1 < len(marks); i++ {
				total.add(marks[i].kind, math.Max(0, marks[i+1].t-marks[i].t))
			}
			if total = total.filterAtLeast(0.05); len(total.keys) > 0 {
				rec["wk"] = total.argmax()
			}
		} else if w >= 1 {
			rec["wk"] = "line"
		}
		records = append(records, rec)
	}
	return records
}

func quantile(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	return sorted[int(math.Max(0, math.Ceil(q*float64(len(sorted)))-1))]
}

func roundUp(value, step float64) float64 {
	return math.Ceil(value/step-1e-9) * step
}

// optional is a nullable number in a report row (JSON null).
func optional(v float64, ok bool) any {
	if !ok {
		return nil
	}
	return v
}

// summarizeJobs: per group (label, as or repo): counts, waits, run times,
// reserved vs used cores and memory, OOM kills and crash signals, CPU
// efficiency and a suggested --cores/--mem. Sorted by total queue wait.
func summarizeJobs(records []map[string]any, by string) []map[string]any {
	key := map[string]string{"label": "lb", "as": "as", "repo": "repo"}[by]
	if key == "" {
		key = "lb"
	}
	var order []string
	groups := map[string][]map[string]any{}
	for _, r := range records {
		name := "?"
		if truthy(r[key]) {
			name = str(r[key])
		}
		if _, ok := groups[name]; !ok {
			order = append(order, name)
		}
		groups[name] = append(groups[name], r)
	}
	peakOf := func(r map[string]any) float64 {
		if v, ok := num(r["cp"]); ok {
			return v
		}
		return numOr(r, "cps", 0)
	}
	var rows []map[string]any
	for _, name := range order {
		rs := groups[name]
		n := float64(len(rs))
		var measured []map[string]any
		var peakCores, avgCores, memPeaks, reqCores, reqMem, runs, waits []float64
		for _, r := range rs {
			// Reserved leases hold capacity for others: their use says nothing.
			if (has(r, "cp") || has(r, "cps")) && !truthy(r["rs"]) {
				measured = append(measured, r)
				peakCores = append(peakCores, peakOf(r))
			}
			if v, ok := num(r["ca"]); ok {
				avgCores = append(avgCores, v)
			}
			if v, ok := num(r["mu"]); ok && has(r, "mu") && !truthy(r["rs"]) {
				memPeaks = append(memPeaks, v)
			}
			reqCores = append(reqCores, numOr(r, "c", 0))
			reqMem = append(reqMem, numOr(r, "m", 0))
			runs = append(runs, numOr(r, "r", 0))
			waits = append(waits, numOr(r, "w", 0))
		}
		kinds := newTotals()
		for _, r := range rs {
			if wq, ok := r["wq"].(map[string]any); ok && len(wq) > 0 {
				keys := make([]string, 0, len(wq))
				for k := range wq {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					v, _ := num(wq[k])
					kinds.add(k, v)
				}
			} else if truthy(r["wk"]) {
				kinds.add(str(r["wk"]), numOr(r, "w", 0))
			}
		}
		oom, killed, failed := 0.0, 0, 0
		signals := map[string]any{}
		reservedCoreSeconds, usedCoreSeconds := 0.0, 0.0
		for _, r := range rs {
			oom += numOr(r, "ok", 0)
			x, hasX := num(r["x"])
			if truthy(r["ok"]) || (hasX && x == 137 && !has(r, "ok")) {
				killed++
			}
			if truthy(r["sg"]) {
				sg, _ := num(r["sg"])
				label, ok := CrashSignals[int(sg)]
				if !ok {
					label = str(r["sg"])
				}
				count, _ := num(signals[label])
				signals[label] = int(count) + 1
			}
			if r["x"] != nil && !(hasX && x == 0) {
				failed++
			}
			if ca, ok := num(r["ca"]); ok {
				reservedCoreSeconds += numOr(r, "c", 0) * numOr(r, "r", 0)
				usedCoreSeconds += ca * numOr(r, "r", 0)
			}
		}
		var efficiency any
		if reservedCoreSeconds > 0 {
			efficiency = round(usedCoreSeconds/reservedCoreSeconds, 2)
		} else if len(measured) > 0 {
			asked := 0.0
			for _, r := range measured {
				asked += numOr(r, "c", 0)
			}
			efficiency = round(sum(peakCores)/math.Max(asked, 1e-9), 2)
		}
		byReason := map[string]any{}
		for _, k := range kinds.keys {
			byReason[k] = round(kinds.values[k], 1)
		}
		row := map[string]any{
			"group": name, "jobs": len(rs), "wait_total_s": round(sum(waits), 1),
			"wait_avg_s": round(sum(waits)/n, 1), "wait_p90_s": round(quantile(waits, 0.9), 1),
			"wait_by_reason_s": byReason,
			"run_avg_s":        round(sum(runs)/n, 1), "run_total_s": round(sum(runs), 1),
			"cores_req_avg":  round(sum(reqCores)/n, 2),
			"cores_used_avg": optional(round(sum(avgCores)/float64(len(avgCores)), 2), len(avgCores) > 0),
			"cores_peak_avg": optional(round(sum(peakCores)/float64(len(peakCores)), 2), len(peakCores) > 0),
			"cores_peak_p90": optional(round(quantile(peakCores, 0.9), 2), len(peakCores) > 0),
			"mem_req_avg":    int64(sum(reqMem) / n),
			"mem_peak_p95":   optional(quantile(memPeaks, 0.95), len(memPeaks) > 0),
			"mem_peak_max":   optional(maxOf(memPeaks), len(memPeaks) > 0),
			"oom_kills":      oom, "killed": killed, "signals": signals,
			"failed":        failed,
			"efficiency":    efficiency,
			"measured_runs": len(measured),
		}
		var okPeaks, okCaps []float64
		for _, r := range measured {
			if x, ok := num(r["x"]); ok && x == 0 {
				okPeaks = append(okPeaks, peakOf(r))
				okCaps = append(okCaps, numOr(r, "c", 0))
			}
		}
		if len(okPeaks) >= 3 {
			cores := math.Max(CPULearnFloor, roundUp(quantile(okPeaks, 0.9)*(1+CPULearnMargin), 0.5))
			// A job at its cap may want more, but its runs cannot show it.
			row["suggest_cores"] = math.Min(cores, maxOf(okCaps))
		}
		// --mem from the learned estimator (sizing.go): successful runs'
		// peaks and memory-kill bumps, oldest first.
		var memSamples []sizeSample
		var unusedByteSeconds, reservedByteSeconds float64
		for _, r := range rs {
			if sample, ok := recordMemSample(r); ok {
				memSamples = append(memSamples, sample)
			}
			if mu, ok := num(r["mu"]); ok && !truthy(r["rs"]) {
				size, run := numOr(r, "m", 0), numOr(r, "r", 0)
				reservedByteSeconds += size * run
				unusedByteSeconds += math.Max(0, size-mu) * run
			}
		}
		if est, ok := estimateSize(memSamples, PeakSizingMargin); ok {
			row["suggest_mem"] = int64(est.Value)
		}
		// Memory reserved but never used: (requested - sampled peak) x run time.
		if reservedByteSeconds > 0 {
			row["mem_unused_gib_h"] = round(unusedByteSeconds/float64(GiB)/3600, 2)
			row["mem_unused_frac"] = round(unusedByteSeconds/reservedByteSeconds, 2)
		}
		// Power, energy, cost, GPU/VRAM, and I/O telemetry totals (omitted when absent).
		var totalWh, totalCost, wattsSum, gpuSum, ioRead, ioWrite float64
		var wattsN, gpuN int
		var vramMax float64
		currency := ""
		for _, r := range rs {
			if v, ok := num(r["ew"]); ok && v > 0 {
				totalWh += v
			}
			if v, ok := num(r["wa"]); ok && v > 0 {
				wattsSum += v
				wattsN++
			}
			if v, ok := num(r["cost"]); ok && v > 0 {
				totalCost += v
				if currency == "" {
					currency = str(r["cur"])
				}
			}
			if v, ok := num(r["gm"]); ok && v > vramMax {
				vramMax = v
			}
			if v, ok := num(r["gu"]); ok && v > 0 {
				gpuSum += v
				gpuN++
			}
			if v, ok := num(r["rb"]); ok && v > 0 {
				ioRead += v
			}
			if v, ok := num(r["wb"]); ok && v > 0 {
				ioWrite += v
			}
		}
		if totalWh > 0 {
			row["energy_wh_total"] = round(totalWh, 3)
		}
		if wattsN > 0 {
			row["watts_avg"] = round(wattsSum/float64(wattsN), 1)
		}
		if totalCost > 0 {
			rounded := round(totalCost, 4)
			row["cost_total"] = rounded
			row["power_cost_total"] = rounded
			if currency != "" {
				row["currency"] = currency
			}
		}
		if vramMax > 0 {
			row["vram_peak_max"] = int64(vramMax)
		}
		if gpuN > 0 {
			row["gpu_pct_avg"] = round(gpuSum/float64(gpuN), 1)
		}
		if ioRead > 0 {
			row["io_read_total"] = int64(ioRead)
		}
		if ioWrite > 0 {
			row["io_write_total"] = int64(ioWrite)
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		wi, wj := rows[i]["wait_total_s"].(float64), rows[j]["wait_total_s"].(float64)
		if wi != wj {
			return wi > wj
		}
		return rows[i]["run_total_s"].(float64) > rows[j]["run_total_s"].(float64)
	})
	return rows
}

// minutes is "" for nil, else seconds as "N.Nm".
func minutes(v any) string {
	f, ok := num(v)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%.1fm", f/60)
}

// commas formats v rounded to a whole number with thousands separators (1,234).
func commas(v float64) string {
	s := strconv.FormatFloat(math.Abs(v), 'f', 0, 64)
	var b strings.Builder
	if v < 0 && s != "0" {
		b.WriteByte('-')
	}
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func rssOverLimit(peak, limit float64) string {
	return fmt.Sprintf("peak %s MiB RSS > %s MiB", commas(peak/float64(MiB)), commas(limit/float64(MiB)))
}
