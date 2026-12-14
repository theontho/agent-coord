package main

import (
	"bytes"
	"encoding/json"
	"strconv"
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
	b    []byte
	i    int
	keep func(depth int, key []byte) bool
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

func (s *jsonFilterScanner) skipString() bool {
	_, _, ok := s.scanString()
	return ok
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
