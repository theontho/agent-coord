package state

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Extra holds what a JSON object's Go type would not write back by itself,
// so a read-modify-write keeps what other writers (or older versions) put
// there: the keys the type does not model, and the spelling of modelled
// keys that held an empty value (null, "", 0, false, [] or {}), which an
// omitempty field would otherwise drop. They are written after the
// modelled keys, sorted by name; an empty key is written only while its
// field is still empty.
type Extra map[string]json.RawMessage

type structFields struct {
	exact map[string]int
	fold  map[string]int
}

var fieldsCache sync.Map // reflect.Type -> *structFields

// structFieldMap returns the JSON object keys a struct type models, mapped
// to their field indices.
func structFieldMap(t reflect.Type) *structFields {
	if v, ok := fieldsCache.Load(t); ok {
		return v.(*structFields)
	}
	sf := &structFields{
		exact: map[string]int{},
		fold:  map[string]int{},
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = f.Name
		}
		sf.exact[name] = i
		lower := strings.ToLower(name)
		if _, exists := sf.fold[lower]; !exists {
			sf.fold[lower] = i
		}
	}
	fieldsCache.Store(t, sf)
	return sf
}

// decodeKeep decodes data into v (a pointer to a struct) and keeps the
// keys v does not model in extra, parsing the JSON object once.
func decodeKeep(data []byte, v any, extra *Extra) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		*extra = nil
		return nil
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &all); err != nil {
		return err
	}
	rv := reflect.ValueOf(v).Elem()
	sf := structFieldMap(rv.Type())
	*extra = nil
	for k, raw := range all {
		idx, ok := sf.exact[k]
		if !ok {
			idx, ok = sf.fold[strings.ToLower(k)]
		}
		if ok {
			if err := json.Unmarshal(raw, rv.Field(idx).Addr().Interface()); err != nil {
				return err
			}
			if isEmpty(raw) {
				if *extra == nil {
					*extra = Extra{}
				}
				(*extra)[k] = raw
			}
			continue
		}
		if *extra == nil {
			*extra = Extra{}
		}
		(*extra)[k] = raw
	}
	return nil
}

// isEmpty reports whether raw is an empty JSON value.
func isEmpty(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	switch len(b) {
	case 1:
		return b[0] == '0'
	case 2:
		return (b[0] == '"' && b[1] == '"') || (b[0] == '[' && b[1] == ']') || (b[0] == '{' && b[1] == '}')
	case 4:
		return string(b) == "null"
	case 5:
		return string(b) == "false"
	}
	return false
}

// topLevelKeysPresent marks which keys in extra already appear at top level
// of the compact JSON object b produced by Marshal.
func topLevelKeysPresent(b []byte, extra Extra) map[string]bool {
	var written map[string]bool
	i, n := 0, len(b)
	for i < n && b[i] != '{' {
		i++
	}
	if i >= n {
		return nil
	}
	i++ // skip '{'
	for i < n {
		for i < n && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r' || b[i] == ',') {
			i++
		}
		if i >= n || b[i] == '}' {
			break
		}
		if b[i] != '"' {
			break
		}
		start := i
		i++
		escaped := false
		for i < n && b[i] != '"' {
			if b[i] == '\\' {
				escaped = true
				i += 2
				continue
			}
			i++
		}
		if i >= n {
			break
		}
		end := i + 1
		i = end
		var key string
		if !escaped {
			keyBytes := b[start+1 : end-1]
			if _, ok := extra[string(keyBytes)]; ok {
				if written == nil {
					written = map[string]bool{}
				}
				written[string(keyBytes)] = true
			}
		} else {
			if json.Unmarshal(b[start:end], &key) == nil {
				if _, ok := extra[key]; ok {
					if written == nil {
						written = map[string]bool{}
					}
					written[key] = true
				}
			}
		}
		// Skip ':' and value.
		for i < n && b[i] != ':' {
			i++
		}
		i++
		i = skipJSONValue(b, i)
	}
	return written
}

// skipJSONValue advances past one JSON value starting at or after i.
func skipJSONValue(b []byte, i int) int {
	n := len(b)
	for i < n && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	if i >= n {
		return n
	}
	switch b[i] {
	case '"':
		i++
		for i < n && b[i] != '"' {
			if b[i] == '\\' {
				i += 2
				continue
			}
			i++
		}
		if i < n {
			i++
		}
		return i
	case '{', '[':
		depth := 1
		i++
		for i < n && depth > 0 {
			switch b[i] {
			case '"':
				i++
				for i < n && b[i] != '"' {
					if b[i] == '\\' {
						i += 2
						continue
					}
					i++
				}
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			i++
		}
		return i
	default:
		for i < n && b[i] != ',' && b[i] != '}' && b[i] != ']' && b[i] != ' ' && b[i] != '\t' && b[i] != '\n' && b[i] != '\r' {
			i++
		}
		return i
	}
}

// encodeKeep encodes v (a struct) followed by the keys in extra that it
// did not write.
func encodeKeep(v any, extra Extra) ([]byte, error) {
	b, err := Marshal(v)
	if err != nil || len(extra) == 0 {
		return b, err
	}
	written := topLevelKeysPresent(b, extra)
	out := bytes.NewBuffer(b[:len(b)-1]) // drop the closing brace
	first := len(b) == 2
	for _, k := range slices.Sorted(maps.Keys(extra)) {
		if written[k] {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(appendJSONString(nil, k))
		out.WriteByte(':')
		out.Write(extra[k])
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// appendJSONString appends s as a JSON string without HTML escaping.
func appendJSONString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c >= 0x80 {
			raw, _ := Marshal(s)
			return append(dst, raw...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"')
}

// appendJSONFloat appends f matching encoding/json's formatting.
func appendJSONFloat(dst []byte, f float64) []byte {
	if !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) && math.Abs(f) < 1e15 {
		if f == 0 {
			return append(dst, '0')
		}
		return strconv.AppendInt(dst, int64(f), 10)
	}
	raw, _ := json.Marshal(f)
	return append(dst, raw...)
}

// Marshal is json.Marshal without HTML escaping: the data files are read
// by people and tools, never embedded in HTML.
func Marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
