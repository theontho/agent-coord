package main

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"time"
)

// parseJSONFiltered parses a JSON object from data while skipping any object
// member for which keep(depth, key) returns false. Skipped values (such as
// multi-megabyte prompt/tool-result content strings and arrays) are scanned at
// raw byte speed without decoding or allocating Go strings, slices, or maps.
func parseJSONFiltered(data []byte, keep func(depth int, key []byte) bool) (map[string]any, bool) {
	s := jsonFilterScanner{b: data, keep: keep}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] != '{' {
		return nil, false
	}
	obj, ok := s.parseObject(0)
	if !ok {
		return nil, false
	}
	return obj, true
}

const maxFilterJSONDepth = 64

type jsonFilterScanner struct {
	b      []byte
	i      int
	keep   func(depth int, key []byte) bool
	failed bool
}

// scanJSONObject scans a top-level JSON object using typed callbacks without
// allocating intermediate map[string]any or boxing values.
func scanJSONObject(data []byte, onField func(key []byte, s *jsonFilterScanner) bool) bool {
	s := jsonFilterScanner{b: data}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] != '{' {
		return false
	}
	return s.scanObject(0, onField) && !s.failed
}

// scanObject parses a JSON object at s.b[s.i] == '{', calling onField(key, s)
// for each member. If onField returns false, the member's value is skipped at
// raw byte speed. If onField consumes a value and encounters invalid JSON, it
// sets s.failed = true (via the read* helpers).
func (s *jsonFilterScanner) scanObject(depth int, onField func(key []byte, s *jsonFilterScanner) bool) bool {
	if depth > maxFilterJSONDepth || s.i >= len(s.b) || s.b[s.i] != '{' {
		s.failed = true
		return false
	}
	s.i++
	s.skipWS()
	if s.i < len(s.b) && s.b[s.i] == '}' {
		s.i++
		return true
	}
	for {
		s.skipWS()
		keyStart := s.i
		rawKey, escaped, ok := s.scanString()
		if !ok {
			s.failed = true
			return false
		}
		var keyBytes []byte
		if escaped {
			var decoded string
			if err := json.Unmarshal(s.b[keyStart:s.i], &decoded); err != nil {
				s.failed = true
				return false
			}
			keyBytes = []byte(decoded)
		} else {
			keyBytes = rawKey
		}
		s.skipWS()
		if s.i >= len(s.b) || s.b[s.i] != ':' {
			s.failed = true
			return false
		}
		s.i++
		s.skipWS()
		if !onField(keyBytes, s) {
			if !s.skipValue(depth + 1) {
				s.failed = true
				return false
			}
		} else if s.failed {
			return false
		}
		s.skipWS()
		if s.i >= len(s.b) {
			s.failed = true
			return false
		}
		if s.b[s.i] == ',' {
			s.i++
			continue
		}
		if s.b[s.i] == '}' {
			s.i++
			return true
		}
		s.failed = true
		return false
	}
}

// scanSubObject scans a nested JSON object if the next token is '{'; otherwise
// skips the value (e.g. null) cleanly without failing. Returns true if an
// object was present and scanned.
func (s *jsonFilterScanner) scanSubObject(depth int, onField func(key []byte, s *jsonFilterScanner) bool) bool {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return false
	}
	if s.b[s.i] != '{' {
		if !s.skipValue(depth) {
			s.failed = true
		}
		return false
	}
	return s.scanObject(depth, onField)
}

// readStringBytes reads a JSON string value without allocating a Go string when
// unescaped. If the next value is not a string, it skips it and returns isStr=false.
func (s *jsonFilterScanner) readStringBytes() (raw []byte, escaped bool, isStr bool) {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return nil, false, false
	}
	if s.b[s.i] != '"' {
		if !s.skipValue(0) {
			s.failed = true
		}
		return nil, false, false
	}
	start := s.i
	r, esc, ok := s.scanString()
	if !ok {
		s.failed = true
		return nil, false, false
	}
	if esc {
		// Return full quoted slice in raw when escaped so caller can unmarshal if needed.
		return s.b[start:s.i], true, true
	}
	return r, false, true
}

// readString decodes a JSON string value. Non-string values are skipped and
// return "".
func (s *jsonFilterScanner) readString() string {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return ""
	}
	if s.b[s.i] != '"' {
		if !s.skipValue(0) {
			s.failed = true
		}
		return ""
	}
	str, ok := s.decodeString()
	if !ok {
		s.failed = true
		return ""
	}
	return str
}

// readStringInto sets *dst if the JSON string is non-empty and differs from
// *dst, avoiding string allocation when the value matches *dst (e.g. repeated
// sessionId/cwd/model across JSONL lines).
func (s *jsonFilterScanner) readStringInto(dst *string) {
	raw, escaped, isStr := s.readStringBytes()
	if !isStr || len(raw) == 0 {
		return
	}
	if !escaped {
		if len(raw) > 512 {
			raw = raw[:512]
		}
		if len(*dst) == len(raw) && *dst == string(raw) {
			return
		}
		*dst = string(raw)
		return
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		s.failed = true
		return
	}
	if out != "" {
		if len(out) > 512 {
			out = out[:512]
		}
		*dst = out
	}
}

// readStringEquals reports whether the next JSON value is a string equal to want,
// without allocating when unescaped.
func (s *jsonFilterScanner) readStringEquals(want []byte) bool {
	raw, escaped, isStr := s.readStringBytes()
	if !isStr {
		return false
	}
	if !escaped {
		return bytes.Equal(raw, want)
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		s.failed = true
		return false
	}
	return bytes.Equal([]byte(out), want)
}

// readBool reads a JSON boolean value. Non-booleans are skipped and return false.
func (s *jsonFilterScanner) readBool() bool {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return false
	}
	if bytes.HasPrefix(s.b[s.i:], []byte("true")) {
		s.i += 4
		return true
	}
	if bytes.HasPrefix(s.b[s.i:], []byte("false")) {
		s.i += 5
		return false
	}
	if !s.skipValue(0) {
		s.failed = true
	}
	return false
}

// readFloat64 reads a JSON number as float64. Returns (val, isNum). Non-numbers
// are skipped and return (0, false).
func (s *jsonFilterScanner) readFloat64() (float64, bool) {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return 0, false
	}
	c := s.b[s.i]
	if c != '-' && (c < '0' || c > '9') {
		if !s.skipValue(0) {
			s.failed = true
		}
		return 0, false
	}
	start := s.i
	if !s.skipNumber() {
		s.failed = true
		return 0, false
	}
	raw := s.b[start:s.i]
	if len(raw) <= 15 && raw[0] >= '0' && raw[0] <= '9' {
		var n int64
		allDigits := true
		for _, ch := range raw {
			if ch < '0' || ch > '9' {
				allDigits = false
				break
			}
			n = n*10 + int64(ch-'0')
		}
		if allDigits {
			return float64(n), true
		}
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// readInt64 reads a non-negative JSON number clamped to [0, 1e15], matching
// intAt semantics with zero heap allocations.
func (s *jsonFilterScanner) readInt64() int64 {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return 0
	}
	c := s.b[s.i]
	if c != '-' && (c < '0' || c > '9') {
		if !s.skipValue(0) {
			s.failed = true
		}
		return 0
	}
	start := s.i
	if !s.skipNumber() {
		s.failed = true
		return 0
	}
	raw := s.b[start:s.i]
	if raw[0] == '-' {
		return 0
	}
	if len(raw) <= 15 {
		var n int64
		allDigits := true
		for _, ch := range raw {
			if ch < '0' || ch > '9' {
				allDigits = false
				break
			}
			n = n*10 + int64(ch-'0')
		}
		if allDigits {
			if n > 1_000_000_000_000_000 {
				return 1_000_000_000_000_000
			}
			return n
		}
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0
	}
	if f > 1e15 {
		return 1_000_000_000_000_000
	}
	return int64(f)
}

// readTimestamp reads an RFC3339 string or Unix epoch (s or ms) timestamp
// without allocating in the common ISO-8601 and numeric cases.
func (s *jsonFilterScanner) readTimestamp() int64 {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return 0
	}
	switch s.b[s.i] {
	case '"':
		raw, escaped, isStr := s.readStringBytes()
		if !isStr || len(raw) == 0 {
			return 0
		}
		if !escaped {
			if ts, ok := parseISO8601Bytes(raw); ok {
				return ts
			}
			return parseUsageTime(string(raw))
		}
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			s.failed = true
			return 0
		}
		return parseUsageTime(str)
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		f, ok := s.readFloat64()
		if !ok || f <= 0 {
			return 0
		}
		if f > 1e12 {
			return int64(f / 1000)
		}
		return int64(f)
	default:
		if !s.skipValue(0) {
			s.failed = true
		}
		return 0
	}
}

// parseISO8601Bytes parses standard RFC3339 timestamps ("YYYY-MM-DDTHH:MM:SS(.frac)?(Z|[+-]HH:MM)")
// directly from raw bytes with zero allocations.
func parseISO8601Bytes(b []byte) (int64, bool) {
	b = bytes.TrimSpace(b)
	if len(b) < 20 {
		return 0, false
	}
	if b[4] != '-' || b[7] != '-' || (b[10] != 'T' && b[10] != 't' && b[10] != ' ') || b[13] != ':' || b[16] != ':' {
		return 0, false
	}
	d2 := func(i int) (int, bool) {
		c0, c1 := b[i], b[i+1]
		if c0 < '0' || c0 > '9' || c1 < '0' || c1 > '9' {
			return 0, false
		}
		return int(c0-'0')*10 + int(c1-'0'), true
	}
	y1, ok1 := d2(0)
	y2, ok2 := d2(2)
	mon, ok3 := d2(5)
	day, ok4 := d2(8)
	hr, ok5 := d2(11)
	minVal, ok6 := d2(14)
	sec, ok7 := d2(17)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 {
		return 0, false
	}
	if mon < 1 || mon > 12 || day < 1 || day > 31 || hr > 23 || minVal > 59 || sec > 59 {
		return 0, false
	}
	year := y1*100 + y2
	i := 19
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i >= len(b) {
		return 0, false
	}
	var tzOffset int64
	switch b[i] {
	case 'Z', 'z':
		if i+1 != len(b) {
			return 0, false
		}
	case '+', '-':
		if i+6 != len(b) || b[i+3] != ':' {
			return 0, false
		}
		tzh, okH := d2(i + 1)
		tzm, okM := d2(i + 4)
		if !okH || !okM || tzh > 23 || tzm > 59 {
			return 0, false
		}
		tzOffset = int64(tzh*3600 + tzm*60)
		if b[i] == '-' {
			tzOffset = -tzOffset
		}
	default:
		return 0, false
	}
	t := time.Date(year, time.Month(mon), day, hr, minVal, sec, 0, time.UTC)
	// Reject invalid calendar dates like Feb 30 (which time.Date normalizes).
	if t.Year() != year || int(t.Month()) != mon || t.Day() != day {
		return 0, false
	}
	return t.Unix() - tzOffset, true
}

func (s *jsonFilterScanner) skipWS() {
	b := s.b
	i := s.i
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			s.i = i
			return
		}
	}
	s.i = i
}

// scanString scans a JSON string starting at s.b[s.i] == '"' and returns the
// raw slice inside the quotes plus whether any backslash escape was present.
func (s *jsonFilterScanner) scanString() (raw []byte, escaped bool, ok bool) {
	b := s.b
	if s.i >= len(b) || b[s.i] != '"' {
		return nil, false, false
	}
	start := s.i + 1
	i := start
	for {
		p := bytes.IndexByte(b[i:], '"')
		if p < 0 {
			return nil, false, false
		}
		q := i + p
		if q > start && b[q-1] == '\\' {
			// Count consecutive backslashes immediately before b[q].
			bs := 1
			for k := q - 2; k >= start && b[k] == '\\'; k-- {
				bs++
			}
			if bs%2 == 1 {
				escaped = true
				i = q + 1
				continue
			}
		}
		raw = b[start:q]
		if !escaped && bytes.IndexByte(raw, '\\') >= 0 {
			escaped = true
		}
		s.i = q + 1
		return raw, escaped, true
	}
}

func (s *jsonFilterScanner) decodeString() (string, bool) {
	start := s.i
	raw, escaped, ok := s.scanString()
	if !ok {
		return "", false
	}
	if !escaped {
		return string(raw), true
	}
	var out string
	if err := json.Unmarshal(s.b[start:s.i], &out); err != nil {
		return "", false
	}
	return out, true
}

// skipString skips a JSON string starting at s.b[s.i] == '"' without scanning
// the string contents a second time for internal backslashes.
func (s *jsonFilterScanner) skipString() bool {
	b := s.b
	if s.i >= len(b) || b[s.i] != '"' {
		return false
	}
	start := s.i + 1
	i := start
	for {
		p := bytes.IndexByte(b[i:], '"')
		if p < 0 {
			return false
		}
		q := i + p
		if q > start && b[q-1] == '\\' {
			bs := 1
			for k := q - 2; k >= start && b[k] == '\\'; k-- {
				bs++
			}
			if bs%2 == 1 {
				i = q + 1
				continue
			}
		}
		s.i = q + 1
		return true
	}
}

func (s *jsonFilterScanner) skipValue(depth int) bool {
	if depth > maxFilterJSONDepth {
		return false
	}
	s.skipWS()
	if s.i >= len(s.b) {
		return false
	}
	switch s.b[s.i] {
	case '"':
		return s.skipString()
	case '{':
		s.i++
		s.skipWS()
		if s.i < len(s.b) && s.b[s.i] == '}' {
			s.i++
			return true
		}
		for {
			s.skipWS()
			if !s.skipString() {
				return false
			}
			s.skipWS()
			if s.i >= len(s.b) || s.b[s.i] != ':' {
				return false
			}
			s.i++
			if !s.skipValue(depth + 1) {
				return false
			}
			s.skipWS()
			if s.i >= len(s.b) {
				return false
			}
			if s.b[s.i] == ',' {
				s.i++
				continue
			}
			if s.b[s.i] == '}' {
				s.i++
				return true
			}
			return false
		}
	case '[':
		s.i++
		s.skipWS()
		if s.i < len(s.b) && s.b[s.i] == ']' {
			s.i++
			return true
		}
		for {
			if !s.skipValue(depth + 1) {
				return false
			}
			s.skipWS()
			if s.i >= len(s.b) {
				return false
			}
			if s.b[s.i] == ',' {
				s.i++
				continue
			}
			if s.b[s.i] == ']' {
				s.i++
				return true
			}
			return false
		}
	case 't':
		if bytes.HasPrefix(s.b[s.i:], []byte("true")) {
			s.i += 4
			return true
		}
		return false
	case 'f':
		if bytes.HasPrefix(s.b[s.i:], []byte("false")) {
			s.i += 5
			return true
		}
		return false
	case 'n':
		if bytes.HasPrefix(s.b[s.i:], []byte("null")) {
			s.i += 4
			return true
		}
		return false
	default:
		return s.skipNumber()
	}
}

func (s *jsonFilterScanner) skipNumber() bool {
	start := s.i
	b := s.b
	i := start
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i >= len(b) {
		return false
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	s.i = i
	return i > start
}

func (s *jsonFilterScanner) parseObject(depth int) (map[string]any, bool) {
	if depth > maxFilterJSONDepth || s.i >= len(s.b) || s.b[s.i] != '{' {
		return nil, false
	}
	s.i++
	s.skipWS()
	obj := make(map[string]any, 8)
	if s.i < len(s.b) && s.b[s.i] == '}' {
		s.i++
		return obj, true
	}
	for {
		s.skipWS()
		keyStart := s.i
		rawKey, escaped, ok := s.scanString()
		if !ok {
			return nil, false
		}
		var keyBytes []byte
		if escaped {
			var decoded string
			if err := json.Unmarshal(s.b[keyStart:s.i], &decoded); err != nil {
				return nil, false
			}
			keyBytes = []byte(decoded)
		} else {
			keyBytes = rawKey
		}
		s.skipWS()
		if s.i >= len(s.b) || s.b[s.i] != ':' {
			return nil, false
		}
		s.i++
		if s.keep != nil && !s.keep(depth, keyBytes) {
			if !s.skipValue(depth + 1) {
				return nil, false
			}
		} else {
			val, ok := s.parseValue(depth + 1)
			if !ok {
				return nil, false
			}
			obj[string(keyBytes)] = val
		}
		s.skipWS()
		if s.i >= len(s.b) {
			return nil, false
		}
		if s.b[s.i] == ',' {
			s.i++
			continue
		}
		if s.b[s.i] == '}' {
			s.i++
			return obj, true
		}
		return nil, false
	}
}

func (s *jsonFilterScanner) parseArray(depth int) ([]any, bool) {
	if depth > maxFilterJSONDepth || s.i >= len(s.b) || s.b[s.i] != '[' {
		return nil, false
	}
	s.i++
	s.skipWS()
	var arr []any
	if s.i < len(s.b) && s.b[s.i] == ']' {
		s.i++
		return arr, true
	}
	for {
		val, ok := s.parseValue(depth + 1)
		if !ok {
			return nil, false
		}
		arr = append(arr, val)
		s.skipWS()
		if s.i >= len(s.b) {
			return nil, false
		}
		if s.b[s.i] == ',' {
			s.i++
			continue
		}
		if s.b[s.i] == ']' {
			s.i++
			return arr, true
		}
		return nil, false
	}
}

func (s *jsonFilterScanner) parseValue(depth int) (any, bool) {
	s.skipWS()
	if s.i >= len(s.b) {
		return nil, false
	}
	switch s.b[s.i] {
	case '"':
		return s.decodeString()
	case '{':
		return s.parseObject(depth)
	case '[':
		return s.parseArray(depth)
	case 't':
		if bytes.HasPrefix(s.b[s.i:], []byte("true")) {
			s.i += 4
			return true, true
		}
		return nil, false
	case 'f':
		if bytes.HasPrefix(s.b[s.i:], []byte("false")) {
			s.i += 5
			return false, true
		}
		return nil, false
	case 'n':
		if bytes.HasPrefix(s.b[s.i:], []byte("null")) {
			s.i += 4
			return nil, true
		}
		return nil, false
	default:
		start := s.i
		if !s.skipNumber() {
			return nil, false
		}
		raw := s.b[start:s.i]
		// Fast path for non-negative integers up to 15 digits (all token counts).
		if len(raw) <= 15 && raw[0] >= '0' && raw[0] <= '9' {
			var n int64
			allDigits := true
			for _, c := range raw {
				if c < '0' || c > '9' {
					allDigits = false
					break
				}
				n = n*10 + int64(c-'0')
			}
			if allDigits {
				return float64(n), true
			}
		}
		f, err := strconv.ParseFloat(string(raw), 64)
		if err != nil {
			return nil, false
		}
		return f, true
	}
}

// prefixType extracts the string value of a leading `{"type":"..."` field in
// O(1) without scanning the rest of the line.
func prefixType(line []byte) ([]byte, bool) {
	const pfx = `{"type":"`
	if !bytes.HasPrefix(line, []byte(pfx)) {
		return nil, false
	}
	rest := line[len(pfx):]
	end := bytes.IndexByte(rest, '"')
	if end <= 0 || end > 64 {
		return nil, false
	}
	return rest[:end], true
}

// codexPrefixType extracts the top-level "type" value from Codex rollout lines
// of the shape `{"timestamp":"...","type":"..."` in O(1).
func codexPrefixType(line []byte) ([]byte, bool) {
	const pfx = `{"timestamp":"`
	if !bytes.HasPrefix(line, []byte(pfx)) {
		return nil, false
	}
	rest := line[len(pfx):]
	q := bytes.IndexByte(rest, '"')
	if q < 0 || q > 64 {
		return nil, false
	}
	rest = rest[q+1:]
	const tp = `,"type":"`
	if !bytes.HasPrefix(rest, []byte(tp)) {
		return nil, false
	}
	rest = rest[len(tp):]
	end := bytes.IndexByte(rest, '"')
	if end <= 0 || end > 64 {
		return nil, false
	}
	return rest[:end], true
}
