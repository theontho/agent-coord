package main

// Dynamic JSON values: Map is an insertion-ordered object (configuration
// and data files keep their key order), numbers decode as int or float64,
// and encoding uses encoding/json.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
)

// Map is an insertion-ordered string-keyed map (a Python dict). The nil *Map
// behaves as an empty, read-only dict, so lookups can be chained the way
// Python chains .get(key, {}).
type Map struct {
	keys []string
	m    map[string]any
}

// NewMap builds a Map from alternating keys and values.
func NewMap(kv ...any) *Map {
	d := &Map{m: make(map[string]any, len(kv)/2)}
	for i := 0; i+1 < len(kv); i += 2 {
		d.Set(kv[i].(string), kv[i+1])
	}
	return d
}

func (d *Map) Len() int {
	if d == nil {
		return 0
	}
	return len(d.keys)
}

func (d *Map) Keys() []string {
	if d == nil {
		return nil
	}
	return append([]string(nil), d.keys...)
}

// Values returns the values in key order.
func (d *Map) Values() []any {
	if d == nil {
		return nil
	}
	out := make([]any, len(d.keys))
	for i, k := range d.keys {
		out[i] = d.m[k]
	}
	return out
}

func (d *Map) Has(k string) bool {
	if d == nil {
		return false
	}
	_, ok := d.m[k]
	return ok
}

// Get returns the value or nil (dict.get(k)).
func (d *Map) Get(k string) any {
	if d == nil {
		return nil
	}
	return d.m[k]
}

// GetOr returns the value when the key is present (even if null), else def
// (dict.get(k, def)).
func (d *Map) GetOr(k string, def any) any {
	if d == nil {
		return def
	}
	if v, ok := d.m[k]; ok {
		return v
	}
	return def
}

func (d *Map) Lookup(k string) (any, bool) {
	if d == nil {
		return nil, false
	}
	v, ok := d.m[k]
	return v, ok
}

// Set assigns d[k] = v, keeping the original position of an existing key.
func (d *Map) Set(k string, v any) *Map {
	if d.m == nil {
		d.m = map[string]any{}
	}
	if _, ok := d.m[k]; !ok {
		d.keys = append(d.keys, k)
	}
	d.m[k] = v
	return d
}

// SetDefault is dict.setdefault.
func (d *Map) SetDefault(k string, v any) any {
	if cur, ok := d.Lookup(k); ok {
		return cur
	}
	d.Set(k, v)
	return v
}

// Delete removes k if present.
func (d *Map) Delete(k string) {
	if d == nil {
		return
	}
	if _, ok := d.m[k]; !ok {
		return
	}
	delete(d.m, k)
	for i, key := range d.keys {
		if key == k {
			d.keys = append(d.keys[:i], d.keys[i+1:]...)
			break
		}
	}
}

// Pop is dict.pop(k, def).
func (d *Map) Pop(k string, def any) any {
	v, ok := d.Lookup(k)
	if !ok {
		return def
	}
	d.Delete(k)
	return v
}

// Update is dict.update(other).
func (d *Map) Update(other *Map) *Map {
	for _, k := range other.Keys() {
		d.Set(k, other.m[k])
	}
	return d
}

// UpdateKV is dict.update(k=v, ...).
func (d *Map) UpdateKV(kv ...any) *Map {
	for i := 0; i+1 < len(kv); i += 2 {
		d.Set(kv[i].(string), kv[i+1])
	}
	return d
}

// Copy is a shallow dict(d).
func (d *Map) Copy() *Map {
	out := NewMap()
	for _, k := range d.Keys() {
		out.Set(k, d.m[k])
	}
	return out
}

// Typed accessors. They never panic: a missing or mistyped value yields the
// zero value (or nil Map/list), like a defensive Python .get(...) chain.

func (d *Map) Str(k string) string    { s, _ := d.Get(k).(string); return s }
func (d *Map) Int(k string) int       { n, _ := AsInt(d.Get(k)); return n }
func (d *Map) Float(k string) float64 { f, _ := AsFloat(d.Get(k)); return f }
func (d *Map) Bool(k string) bool     { b, _ := d.Get(k).(bool); return b }
func (d *Map) Map(k string) *Map      { m, _ := d.Get(k).(*Map); return m }
func (d *Map) List(k string) []any    { l, _ := d.Get(k).([]any); return l }

// Truthy reports Python truthiness of d[k].
func (d *Map) Truthy(k string) bool { return Truthy(d.Get(k)) }

// MarshalJSON encodes the Map as a JSON object in key order.
func (d *Map) MarshalJSON() ([]byte, error) {
	if d == nil {
		return []byte("null"), nil
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range d.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := marshal(k)
		b.Write(key)
		b.WriteByte(':')
		value, err := marshal(d.m[k])
		if err != nil {
			return nil, err
		}
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// AsInt converts JSON/TOML numbers. Floats convert only when integral.
func AsInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case int32:
		return int(n), true
	case float64:
		if n == math.Trunc(n) && !math.IsInf(n, 0) {
			return int(n), true
		}
		return int(n), false
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// AsFloat converts any number.
func AsFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// IsNumber is isinstance(v, (int, float)) and not bool.
func IsNumber(v any) bool {
	switch v.(type) {
	case int, int64, float64:
		return true
	}
	return false
}

// IsInt is type(v) is int (bools excluded).
func IsInt(v any) bool {
	switch v.(type) {
	case int, int64:
		return true
	}
	return false
}

// Truthy is Python bool(v).
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case *Map:
		return x.Len() > 0
	case []string:
		return len(x) > 0
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Map, reflect.Array, reflect.String:
		return rv.Len() > 0
	case reflect.Pointer, reflect.Interface:
		return !rv.IsNil()
	}
	return true
}

// ---- decoding ----

// JSONLoads parses JSON into nil/bool/int/float64/string/[]any/*Map,
// preserving object key order. Like Python, it accepts NaN/Infinity only
// as produced by json.dumps; duplicate keys keep the last value.
func JSONLoads(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("invalid JSON: extra data after the value")
	}
	return v, nil
}

// JSONLoadsString is JSONLoads for a string.
func JSONLoadsString(s string) (any, error) { return JSONLoads([]byte(s)) }

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	return decodeToken(dec, tok)
}

func decodeToken(dec *json.Decoder, tok json.Token) (any, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			m := NewMap()
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := kt.(string)
				if !ok {
					return nil, fmt.Errorf("invalid object key")
				}
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				m.Set(key, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return m, nil
		case '[':
			list := []any{}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return list, nil
		}
		return nil, fmt.Errorf("unexpected delimiter %v", t)
	case json.Number:
		s := string(t)
		if !strings.ContainsAny(s, ".eE") {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return int(n), nil
			}
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, err
		}
		return f, nil
	default:
		return t, nil // nil, bool, string
	}
}

// ---- encoding ----

// marshal is json.Marshal without HTML escaping: the data files and the
// dashboard's JSON are read by people and tools, never embedded in HTML.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// JSONCompact is the compact JSON encoding of v.
func JSONCompact(v any) string { return string(mustMarshal(marshal(v))) }

// JSONIndent is the JSON encoding of v indented by n spaces per level.
func JSONIndent(v any, n int) string {
	raw := mustMarshal(marshal(v))
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", strings.Repeat(" ", n)); err != nil {
		panic(TypeError("cannot encode JSON: " + err.Error()))
	}
	return b.String()
}

// JSONSorted is the compact JSON encoding of v with object keys sorted,
// a stable form for hashing.
func JSONSorted(v any) string { return string(mustMarshal(marshal(sortedValue(v)))) }

func sortedValue(v any) any {
	switch x := v.(type) {
	case *Map:
		if x == nil {
			return nil
		}
		m := make(map[string]any, x.Len())
		for _, k := range x.keys {
			m[k] = sortedValue(x.m[k])
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = sortedValue(item)
		}
		return out
	}
	return v
}

func mustMarshal(b []byte, err error) []byte {
	if err != nil {
		panic(TypeError("cannot encode JSON: " + err.Error()))
	}
	return b
}

// ---- text ----

// Str formats a dynamic value as text: strings as they are, nil as "",
// other values in their JSON notation.
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case error:
		return x.Error()
	case fmt.Stringer:
		return x.String()
	case bool, int, int64, float64:
		return fmt.Sprint(x)
	}
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return fmt.Sprint(v)
}

// ---- subscripting and comparison ----

// Idx is Python subscripting v[k1][k2]...: string keys index a *Map (KeyError
// when missing), int keys index a list (negative from the end, IndexError when
// out of range), and subscripting None or a scalar raises TypeError.
func Idx(v any, keys ...any) any {
	for _, k := range keys {
		switch x := v.(type) {
		case *Map:
			ks, ok := k.(string)
			if !ok {
				panic(KeyError(k))
			}
			if x == nil {
				panic(TypeError("cannot index null"))
			}
			val, found := x.Lookup(ks)
			if !found {
				panic(KeyError(ks))
			}
			v = val
		case []any:
			i, ok := k.(int)
			if !ok {
				panic(TypeError("list indices must be integers or slices, not " + typeName(k)))
			}
			if i < 0 {
				i += len(x)
			}
			if i < 0 || i >= len(x) {
				panic(&PyErr{Type: "IndexError", Msg: "list index out of range"})
			}
			v = x[i]
		case nil:
			panic(TypeError("cannot index null"))
		default:
			panic(TypeError(fmt.Sprintf("cannot index a %s", typeName(v))))
		}
	}
	return v
}

// IdxMap is Idx asserting a dict result (TypeError otherwise; None allowed
// and returned as a nil *Map).
func IdxMap(v any, keys ...any) *Map {
	r := Idx(v, keys...)
	if r == nil {
		return nil
	}
	m, ok := r.(*Map)
	if !ok {
		panic(TypeError("expected dict, got " + typeName(r)))
	}
	return m
}

// IdxList is Idx asserting a list result.
func IdxList(v any, keys ...any) []any {
	r := Idx(v, keys...)
	l, ok := r.([]any)
	if !ok {
		panic(TypeError(fmt.Sprintf("expected a list, got %s", typeName(r))))
	}
	return l
}

// IdxStr is Idx asserting a string result.
func IdxStr(v any, keys ...any) string {
	r := Idx(v, keys...)
	s, ok := r.(string)
	if !ok {
		panic(TypeError("expected str, got " + typeName(r)))
	}
	return s
}

// IdxInt is Idx asserting an int result.
func IdxInt(v any, keys ...any) int {
	r := Idx(v, keys...)
	n, ok := AsInt(r)
	if !ok {
		panic(TypeError("expected int, got " + typeName(r)))
	}
	return n
}

// JSONEqual compares JSON values: numbers compare by value across int/float, lists and
// dicts compare element-wise (dict order ignored).
func JSONEqual(a, b any) bool {
	if IsNumber(a) && IsNumber(b) {
		fa, _ := AsFloat(a)
		fb, _ := AsFloat(b)
		return fa == fb
	}
	if ba, ok := a.(bool); ok {
		if bb, ok := b.(bool); ok {
			return ba == bb
		}
		if IsNumber(b) {
			fb, _ := AsFloat(b)
			return (ba && fb == 1) || (!ba && fb == 0)
		}
		return false
	}
	if _, ok := b.(bool); ok && IsNumber(a) {
		return JSONEqual(b, a)
	}
	la, aList := toAnyList(a)
	lb, bList := toAnyList(b)
	if aList || bList {
		if !aList || !bList || len(la) != len(lb) {
			return false
		}
		for i := range la {
			if !JSONEqual(la[i], lb[i]) {
				return false
			}
		}
		return true
	}
	ma, aMap := a.(*Map)
	mb, bMap := b.(*Map)
	if aMap || bMap {
		if !aMap || !bMap || ma.Len() != mb.Len() {
			return false
		}
		for _, k := range ma.Keys() {
			v, ok := mb.Lookup(k)
			if !ok || !JSONEqual(ma.Get(k), v) {
				return false
			}
		}
		return true
	}
	return a == b
}

func toAnyList(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case []string:
		return asList(x), true
	case []int:
		out := make([]any, len(x))
		for i, n := range x {
			out[i] = n
		}
		return out, true
	}
	return nil, false
}

// ToAny converts typed Go slices to []any for JSON-like storage.
func ToAny[T any](items []T) []any {
	out := make([]any, len(items))
	for i, v := range items {
		out[i] = v
	}
	return out
}

// Repr formats a value for messages: strings quoted, others like Str.
func Repr(v any) string {
	if s, ok := v.(string); ok {
		return strconv.Quote(s)
	}
	if v == nil {
		return "null"
	}
	return Str(v)
}

func isStr(v any) bool { _, ok := v.(string); return ok }

// pyTypeName is type(v).__name__.
func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case int, int64, float64:
		return "number"
	case string:
		return "string"
	case []any:
		return "list"
	case *Map:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// asList returns v as a list ([]any), converting []string; nil otherwise.
func asList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	}
	return nil
}
