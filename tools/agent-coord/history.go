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
	"sync"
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

const (
	histScanInitBuf = 64 * 1024
	histScanMaxBuf  = 16 * 1024 * 1024
)

var (
	histEndedTag   = []byte(`"ended"`)
	histWaitingTag = []byte(`"waiting"`)

	histZstdDecPool = sync.Pool{
		New: func() any {
			dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil
			}
			return dec
		},
	}
	histGzipPool    = sync.Pool{}
	histScanBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, histScanInitBuf)
			return &buf
		},
	}
	anySmallFloats = [33]any{
		0.0, 1.0, 2.0, 3.0, 4.0, 5.0, 6.0, 7.0, 8.0, 9.0, 10.0,
		11.0, 12.0, 13.0, 14.0, 15.0, 16.0, 17.0, 18.0, 19.0, 20.0,
		21.0, 22.0, 23.0, 24.0, 25.0, 26.0, 27.0, 28.0, 29.0, 30.0,
		31.0, 32.0,
	}
)

type historyReadCloser struct {
	io.Reader
	once    sync.Once
	closers []func() error
}

func (h *historyReadCloser) Close() error {
	var firstErr error
	h.once.Do(func() {
		for _, fn := range h.closers {
			if err := fn(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	})
	return firstErr
}

func openHistoryFile(name string) (io.ReadCloser, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasSuffix(name, ".zst"), strings.HasSuffix(name, ".zstd"):
		dec, _ := histZstdDecPool.Get().(*zstd.Decoder)
		if dec == nil {
			dec, err = zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
			if err != nil {
				f.Close()
				return nil, err
			}
		} else if err = dec.Reset(f); err != nil {
			dec.Close()
			f.Close()
			return nil, err
		}
		return &historyReadCloser{
			Reader: dec,
			closers: []func() error{
				func() error {
					if dec.Reset(nil) == nil {
						histZstdDecPool.Put(dec)
					} else {
						dec.Close()
					}
					return nil
				},
				f.Close,
			},
		}, nil
	case strings.HasSuffix(name, ".gz"):
		gz, _ := histGzipPool.Get().(*gzip.Reader)
		if gz == nil {
			gz, err = gzip.NewReader(f)
		} else {
			err = gz.Reset(f)
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		return &historyReadCloser{
			Reader: gz,
			closers: []func() error{
				func() error {
					err := gz.Close()
					if err == nil {
						histGzipPool.Put(gz)
					}
					return err
				},
				f.Close,
			},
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

func getHistScanBuf() *[]byte {
	return histScanBufPool.Get().(*[]byte)
}

func putHistScanBuf(bufPtr *[]byte) {
	if cap(*bufPtr) == histScanInitBuf {
		*bufPtr = (*bufPtr)[:histScanInitBuf]
		histScanBufPool.Put(bufPtr)
	}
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

func readLastProbeFloat(f *os.File, size int64, timeKey []byte) (float64, bool) {
	var buf [16384]byte
	start := size - int64(len(buf))
	if start < 0 {
		start = 0
	}
	n, _ := f.ReadAt(buf[:], start)
	if n == 0 {
		return 0, false
	}
	chunk := buf[:n]
	end := len(chunk)
	for lines := 0; lines < 32 && end > 0; lines++ {
		for end > 0 && (chunk[end-1] == '\n' || chunk[end-1] == '\r') {
			end--
		}
		if end == 0 {
			break
		}
		nl := bytes.LastIndexByte(chunk[:end], '\n')
		lineStart := nl + 1
		if nl < 0 && start > 0 {
			break
		}
		trimmed := bytes.TrimSpace(chunk[lineStart:end])
		end = nl
		if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
			if v, ok := extractJSONFloat(trimmed, timeKey); ok {
				return v, true
			}
		}
	}
	return 0, false
}

// seekJSONLSince binary-searches an uncompressed seekable JSONL file (> 128 KiB)
// to position f near the earliest line with timestamp >= since-60s (leaving a
// 60s safety margin for slightly out-of-order appends). Automatically falls back
// to offset 0 if any probed line lacks a parseable timestamp, if the file is
// globally reversed, or on any I/O issue.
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
	probeBuf := make([]byte, 8192)
	if firstLine, _, ok, hitEOF := readProbeLineAt(f, 0, size, probeBuf); !hitEOF {
		if !ok || !json.Valid(firstLine) {
			_, _ = f.Seek(0, io.SeekStart)
			return
		}
		firstTS, ok := extractJSONFloat(firstLine, timeKey)
		if !ok || firstTS >= target {
			_, _ = f.Seek(0, io.SeekStart)
			return
		}
		if lastTS, okLast := readLastProbeFloat(f, size, timeKey); okLast && firstTS > lastTS {
			_, _ = f.Seek(0, io.SeekStart)
			return
		}
	}
	lo, hi := int64(0), size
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

func historyFilesSince(since float64, path string, allowMtimeSkip bool) []string {
	activePath := path
	if activePath == "" {
		activePath = HistoryFile
	}
	useMtimeSkip := allowMtimeSkip && since > 0 && math.Abs(nowFn()-float64(time.Now().Unix())) < 300
	files := historyFiles(path)
	if !useMtimeSkip {
		return files
	}
	out := make([]string, 0, len(files))
	for _, name := range files {
		if name != activePath {
			if fi, err := os.Stat(name); err == nil && float64(fi.ModTime().Unix())+60 < since {
				continue
			}
		}
		out = append(out, name)
	}
	return out
}

func eachHistoryFilteredWithMtime(since float64, path string, wantAny [][]byte, rawFilter func([]byte) bool, allowMtimeSkip bool, fn func(map[string]any)) {
	bufPtr := getHistScanBuf()
	defer putHistScanBuf(bufPtr)
	for _, name := range historyFilesSince(since, path, allowMtimeSkip) {
		rc, err := openHistoryFile(name)
		if err != nil {
			continue
		}
		if f, ok := rc.(*os.File); ok && since > 0 {
			seekJSONLSince(f, timeKeyJSON, since)
		}
		scanner := bufio.NewScanner(rc)
		scanner.Buffer(*bufPtr, histScanMaxBuf)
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

// loadMissingHistoryJobs rebuilds job records from history for leases whose ID
// is not already in seen. Phase 1 scans only "ended" events and skips any
// already-seen lease ID via top-level JSON extraction without json.Unmarshal;
// Phase 2 only scans "waiting" events if at least one missing lease had
// wait > 0, and only unmarshals waiting events whose ID is needed.
func loadMissingHistoryJobs(since float64, path string, seen map[string]bool) []map[string]any {
	files := historyFilesSince(since, path, true)
	if len(files) == 0 {
		return nil
	}
	bufPtr := getHistScanBuf()
	defer putHistScanBuf(bufPtr)

	var missingEnded []map[string]any
	var needWaiting map[string]bool
	for _, name := range files {
		rc, err := openHistoryFile(name)
		if err != nil {
			continue
		}
		if f, ok := rc.(*os.File); ok && since > 0 {
			seekJSONLSince(f, timeKeyJSON, since)
		}
		sc := bufio.NewScanner(rc)
		sc.Buffer(*bufPtr, histScanMaxBuf)
		for sc.Scan() {
			trimmed := bytes.TrimSpace(sc.Bytes())
			if len(trimmed) == 0 || trimmed[0] != '{' || !bytes.Contains(trimmed, histEndedTag) {
				continue
			}
			if since > 0 {
				if ts, ok := extractJSONFloat(trimmed, timeKeyJSON); ok && ts < since {
					continue
				}
			}
			if idBytes, ok := extractJSONString(trimmed, idKeyJSON); ok && seen[string(idBytes)] {
				continue
			}
			var event map[string]any
			if json.Unmarshal(trimmed, &event) != nil || event == nil {
				continue
			}
			if event["event"] != "ended" || !has(event, "id") || numOr(event, "time", 0) < since {
				continue
			}
			id := str(event["id"])
			if seen[id] {
				continue
			}
			missingEnded = append(missingEnded, event)
			if numOr(event, "wait", 0) > 0 {
				if needWaiting == nil {
					needWaiting = map[string]bool{}
				}
				needWaiting[id] = true
			}
		}
		rc.Close()
	}
	if len(missingEnded) == 0 {
		return nil
	}
	if len(needWaiting) == 0 {
		return jobsFromHistory(missingEnded)
	}
	var waitingEvents []map[string]any
	for _, name := range files {
		rc, err := openHistoryFile(name)
		if err != nil {
			continue
		}
		if f, ok := rc.(*os.File); ok && since > 0 {
			seekJSONLSince(f, timeKeyJSON, since)
		}
		sc := bufio.NewScanner(rc)
		sc.Buffer(*bufPtr, histScanMaxBuf)
		for sc.Scan() {
			trimmed := bytes.TrimSpace(sc.Bytes())
			if len(trimmed) == 0 || trimmed[0] != '{' || !bytes.Contains(trimmed, histWaitingTag) {
				continue
			}
			if since > 0 {
				if ts, ok := extractJSONFloat(trimmed, timeKeyJSON); ok && ts < since {
					continue
				}
			}
			if idBytes, ok := extractJSONString(trimmed, idKeyJSON); ok && !needWaiting[string(idBytes)] {
				continue
			}
			var event map[string]any
			if json.Unmarshal(trimmed, &event) != nil || event == nil {
				continue
			}
			if event["event"] != "waiting" || numOr(event, "time", 0) < since {
				continue
			}
			if needWaiting[str(event["id"])] {
				waitingEvents = append(waitingEvents, event)
			}
		}
		rc.Close()
	}
	events := make([]map[string]any, 0, len(waitingEvents)+len(missingEnded))
	events = append(events, waitingEvents...)
	events = append(events, missingEnded...)
	return jobsFromHistory(events)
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

// monthlyJSONLFiles returns sorted *.jsonl* paths in dir whose YYYY-MM stem is
// at or after since's UTC month (when since > 0).
func monthlyJSONLFiles(dir string, since float64) []string {
	minMonth := ""
	if since > 0 {
		minMonth = time.Unix(int64(since), 0).UTC().Format("2006-01")
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	sort.Strings(paths)
	var out []string
	for _, p := range paths {
		stem := strings.SplitN(filepath.Base(p), ".", 2)[0]
		if !monthPattern.MatchString(stem) || (minMonth != "" && stem < minMonth) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// readJobs returns job records that ended at or after since, oldest file first.
func readJobs(since float64, dir string) []map[string]any {
	if dir == "" {
		dir = filepath.Join(filepath.Dir(StateFile), "jobs")
	}
	var records []map[string]any
	for _, path := range monthlyJSONLFiles(dir, since) {
		records = append(records, readJobFile(path, since)...)
	}
	return records
}

func internJobKey(b []byte) string {
	switch string(b) {
	case "v":
		return "v"
	case "id":
		return "id"
	case "t":
		return "t"
	case "as":
		return "as"
	case "lb":
		return "lb"
	case "repo":
		return "repo"
	case "c":
		return "c"
	case "m":
		return "m"
	case "io":
		return "io"
	case "rs":
		return "rs"
	case "hold":
		return "hold"
	case "lk":
		return "lk"
	case "hr":
		return "hr"
	case "pr":
		return "pr"
	case "ex":
		return "ex"
	case "at":
		return "at"
	case "xp":
		return "xp"
	case "w":
		return "w"
	case "wk":
		return "wk"
	case "wq":
		return "wq"
	case "r":
		return "r"
	case "x":
		return "x"
	case "sg":
		return "sg"
	case "why":
		return "why"
	case "mu":
		return "mu"
	case "cps":
		return "cps"
	case "dp":
		return "dp"
	case "tb":
		return "tb"
	case "src":
		return "src"
	case "cu":
		return "cu"
	case "cs":
		return "cs"
	case "mp":
		return "mp"
	case "oo":
		return "oo"
	case "ok":
		return "ok"
	case "rb":
		return "rb"
	case "wb":
		return "wb"
	case "ps":
		return "ps"
	case "ca":
		return "ca"
	case "cp":
		return "cp"
	case "gu":
		return "gu"
	case "gx":
		return "gx"
	case "gm":
		return "gm"
	case "ew":
		return "ew"
	case "ewc":
		return "ewc"
	case "ewg":
		return "ewg"
	case "wa":
		return "wa"
	case "cost":
		return "cost"
	case "cur":
		return "cur"
	case "source":
		return "source"
	default:
		return string(b)
	}
}

// parseFlatJobRecord decodes a flat ASCII JSON job object into map[string]any
// with interned keys/values and pre-sized capacity. Returns ok=false on nested
// objects/arrays, escapes, non-ASCII bytes, or syntax anomalies so the caller
// falls back to json.Unmarshal with 100% fidelity.
func parseFlatJobRecord(line []byte, intern map[string]string) (map[string]any, bool) {
	n := len(line)
	if n < 2 || line[0] != '{' || line[n-1] != '}' {
		return nil, false
	}
	i := 1
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i < n && line[i] == '}' {
		for i++; i < n && (line[i] == ' ' || line[i] == '\t'); i++ {
		}
		if i == n {
			return map[string]any{}, true
		}
		return nil, false
	}
	rec := make(map[string]any, 24)
	for {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n || line[i] != '"' {
			return nil, false
		}
		i++
		kStart := i
		for i < n && line[i] != '"' {
			c := line[i]
			if c == '\\' || c < 0x20 || c >= 0x80 {
				return nil, false
			}
			i++
		}
		if i >= n {
			return nil, false
		}
		keyBytes := line[kStart:i]
		i++ // skip '"'
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n || line[i] != ':' {
			return nil, false
		}
		i++
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			return nil, false
		}
		key := internJobKey(keyBytes)
		switch c := line[i]; {
		case c == '"':
			i++
			vStart := i
			for i < n && line[i] != '"' {
				ch := line[i]
				if ch == '\\' || ch < 0x20 || ch >= 0x80 {
					return nil, false
				}
				i++
			}
			if i >= n {
				return nil, false
			}
			vb := line[vStart:i]
			i++
			if len(vb) == 0 {
				rec[key] = ""
			} else if key != "id" && len(vb) <= 64 {
				if s, ok := intern[string(vb)]; ok {
					rec[key] = s
				} else {
					s = string(vb)
					if len(intern) < 512 {
						intern[s] = s
					}
					rec[key] = s
				}
			} else {
				rec[key] = string(vb)
			}
		case c == '-' || (c >= '0' && c <= '9'):
			vStart := i
			neg := false
			if c == '-' {
				neg = true
				i++
				if i >= n || line[i] < '0' || line[i] > '9' {
					return nil, false
				}
			}
			if line[i] == '0' && i+1 < n && line[i+1] >= '0' && line[i+1] <= '9' {
				return nil, false // leading zero invalid in JSON
			}
			var intVal int64
			intOnly := true
			for i < n && line[i] >= '0' && line[i] <= '9' {
				if intVal < 1<<52 {
					intVal = intVal*10 + int64(line[i]-'0')
				} else {
					intOnly = false
				}
				i++
			}
			if i < n && line[i] == '.' {
				intOnly = false
				i++
				fracStart := i
				for i < n && line[i] >= '0' && line[i] <= '9' {
					i++
				}
				if i == fracStart {
					return nil, false
				}
			}
			if i < n && (line[i] == 'e' || line[i] == 'E') {
				return nil, false // fall back to json.Unmarshal
			}
			if intOnly {
				if neg {
					if intVal == 0 {
						return nil, false // preserve -0.0 via json.Unmarshal
					}
					intVal = -intVal
				}
				if intVal >= 0 && intVal < int64(len(anySmallFloats)) {
					rec[key] = anySmallFloats[intVal]
				} else {
					rec[key] = float64(intVal)
				}
			} else {
				fv, err := strconv.ParseFloat(string(line[vStart:i]), 64)
				if err != nil {
					return nil, false
				}
				rec[key] = fv
			}
		case c == 't' && i+4 <= n && string(line[i:i+4]) == "true":
			rec[key] = true
			i += 4
		case c == 'f' && i+5 <= n && string(line[i:i+5]) == "false":
			rec[key] = false
			i += 5
		case c == 'n' && i+4 <= n && string(line[i:i+4]) == "null":
			rec[key] = nil
			i += 4
		default:
			return nil, false
		}
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			return nil, false
		}
		if line[i] == ',' {
			i++
			continue
		}
		if line[i] == '}' {
			i++
			for i < n && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			if i == n {
				return rec, true
			}
			return nil, false
		}
		return nil, false
	}
}

func readJobFile(path string, since float64) []map[string]any {
	rc, err := openHistoryFile(path)
	if err != nil {
		return nil
	}
	defer rc.Close()
	if f, ok := rc.(*os.File); ok && since > 0 {
		seekJSONLSince(f, tKeyJSON, since)
	}
	bufPtr := getHistScanBuf()
	defer putHistScanBuf(bufPtr)
	var records []map[string]any
	intern := make(map[string]string, 64)
	scanner := bufio.NewScanner(rc)
	scanner.Buffer(*bufPtr, histScanMaxBuf)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		if since > 0 {
			if ts, ok := extractJSONFloat(line, tKeyJSON); ok && ts < since {
				continue
			}
		}
		record, ok := parseFlatJobRecord(line, intern)
		if !ok {
			if json.Unmarshal(line, &record) != nil || record == nil {
				continue
			}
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
				avgCores = append(avgCores, math.Max(0, v))
			}
			if v, ok := num(r["mu"]); ok && !truthy(r["rs"]) {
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
				usedCoreSeconds += math.Max(0, ca) * numOr(r, "r", 0)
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
