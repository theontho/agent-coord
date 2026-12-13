package main

// Python-compatible dynamic values.
//
// pr-coord's data files and outputs were written by Python's json module, and
// existing deployments keep reading and rewriting them. Map keeps insertion
// order like a Python dict, numbers keep the int/float distinction, and
// JSONDumps reproduces json.dumps byte for byte (ensure_ascii, float repr,
// separators), so files and hashes derived from them stay identical.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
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

// MarshalJSON lets encoding/json emit a Map (in key order); prefer JSONDumps.
func (d *Map) MarshalJSON() ([]byte, error) {
	return []byte(JSONDumps(d, DumpOpts{Indent: -1, Separators: [2]string{",", ":"}})), nil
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
		return nil, &PyErr{Type: "JSONDecodeError", Msg: err.Error()}
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, &PyErr{Type: "JSONDecodeError", Msg: "Extra data"}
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

// DumpOpts mirrors json.dumps keyword arguments.
type DumpOpts struct {
	Indent     int       // -1 for None (single line); 0+ for newline-indented output
	SortKeys   bool      // sort_keys=True
	Separators [2]string // item, key separators; zero value means Python's default
	DefaultStr bool      // default=str: encode unknown values with PyStr
	NoASCII    bool      // ensure_ascii=False
}

// JSONCompact is json.dumps(v) with defaults.
func JSONCompact(v any) string { return JSONDumps(v, DumpOpts{Indent: -1}) }

// JSONIndent is json.dumps(v, indent=n).
func JSONIndent(v any, n int) string { return JSONDumps(v, DumpOpts{Indent: n}) }

// JSONDumps is json.dumps with the given options.
func JSONDumps(v any, o DumpOpts) string {
	item, key := o.Separators[0], o.Separators[1]
	if item == "" && key == "" {
		key = ": "
		if o.Indent >= 0 {
			item = ","
		} else {
			item = ", "
		}
	}
	e := &pyEncoder{opts: o, item: item, key: key}
	e.encode(v, 0)
	return e.b.String()
}

type pyEncoder struct {
	b         strings.Builder
	opts      DumpOpts
	item, key string
}

func (e *pyEncoder) newline(level int) {
	if e.opts.Indent < 0 {
		return
	}
	e.b.WriteByte('\n')
	e.b.WriteString(strings.Repeat(" ", e.opts.Indent*level))
}

func (e *pyEncoder) encode(v any, level int) {
	switch x := v.(type) {
	case nil:
		e.b.WriteString("null")
	case bool:
		if x {
			e.b.WriteString("true")
		} else {
			e.b.WriteString("false")
		}
	case int:
		e.b.WriteString(strconv.Itoa(x))
	case int64:
		e.b.WriteString(strconv.FormatInt(x, 10))
	case int32:
		e.b.WriteString(strconv.FormatInt(int64(x), 10))
	case uint64:
		e.b.WriteString(strconv.FormatUint(x, 10))
	case float64:
		e.b.WriteString(pyJSONFloat(x))
	case float32:
		e.b.WriteString(pyJSONFloat(float64(x)))
	case string:
		e.b.WriteString(pyJSONString(x, !e.opts.NoASCII))
	case json.Number:
		e.b.WriteString(string(x))
	case *Map:
		keys := x.Keys()
		if e.opts.SortKeys {
			sort.Strings(keys)
		}
		e.object(level, keys, func(k string) any { return x.Get(k) })
	case []any:
		e.list(level, len(x), func(i int) any { return x[i] })
	case PyValue:
		e.encode(x.PyJSON(), level)
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			if rv.Kind() == reflect.Slice && rv.IsNil() {
				e.b.WriteString("[]")
				return
			}
			e.list(level, rv.Len(), func(i int) any { return rv.Index(i).Interface() })
		case reflect.Map:
			keys := make([]string, 0, rv.Len())
			lookup := map[string]reflect.Value{}
			for _, k := range rv.MapKeys() {
				s := PyStr(k.Interface())
				keys = append(keys, s)
				lookup[s] = k
			}
			// Go maps have no order; sort for determinism.
			sort.Strings(keys)
			e.object(level, keys, func(k string) any { return rv.MapIndex(lookup[k]).Interface() })
		case reflect.Pointer:
			if rv.IsNil() {
				e.b.WriteString("null")
				return
			}
			e.encode(rv.Elem().Interface(), level)
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32:
			e.b.WriteString(fmt.Sprint(v))
		case reflect.String:
			e.b.WriteString(pyJSONString(rv.String(), !e.opts.NoASCII))
		default:
			if e.opts.DefaultStr {
				e.b.WriteString(pyJSONString(PyStr(v), !e.opts.NoASCII))
				return
			}
			panic(TypeError(fmt.Sprintf("Object of type %T is not JSON serializable", v)))
		}
	}
}

func (e *pyEncoder) object(level int, keys []string, get func(string) any) {
	if len(keys) == 0 {
		e.b.WriteString("{}")
		return
	}
	e.b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			e.b.WriteString(e.item)
		}
		e.newline(level + 1)
		e.b.WriteString(pyJSONString(k, !e.opts.NoASCII))
		e.b.WriteString(e.key)
		e.encode(get(k), level+1)
	}
	e.newline(level)
	e.b.WriteByte('}')
}

func (e *pyEncoder) list(level, n int, get func(int) any) {
	if n == 0 {
		e.b.WriteString("[]")
		return
	}
	e.b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			e.b.WriteString(e.item)
		}
		e.newline(level + 1)
		e.encode(get(i), level+1)
	}
	e.newline(level)
	e.b.WriteByte(']')
}

// PyValue lets a Go type choose its JSON representation.
type PyValue interface{ PyJSON() any }

// pyJSONFloat is float.__repr__ as json.dumps writes it (NaN/Infinity allowed).
func pyJSONFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return PyFloatRepr(f)
}

// PyFloatRepr is repr(float): shortest round-trip digits, scientific notation
// when the exponent is < -4 or >= 16, and always a ".0" or exponent.
func PyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	s := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±XX
	mant, expStr, _ := strings.Cut(s, "e")
	exp, _ := strconv.Atoi(expStr)
	neg := strings.HasPrefix(mant, "-")
	mant = strings.TrimPrefix(mant, "-")
	digits := strings.Replace(mant, ".", "", 1)
	sign := ""
	if neg {
		sign = "-"
	}
	if exp < -4 || exp >= 16 {
		m := digits[:1]
		if len(digits) > 1 {
			m += "." + digits[1:]
		}
		es := "+"
		if exp < 0 {
			es = "-"
			exp = -exp
		}
		return fmt.Sprintf("%s%se%s%02d", sign, m, es, exp)
	}
	if exp < 0 {
		return sign + "0." + strings.Repeat("0", -exp-1) + digits
	}
	if len(digits) <= exp+1 {
		return sign + digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
	}
	return sign + digits[:exp+1] + "." + digits[exp+1:]
}

// pyJSONString quotes s like json.dumps (ensure_ascii escapes non-ASCII).
func pyJSONString(s string, ascii bool) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 || (ascii && r > 0x7e) {
				if r > 0xffff {
					r1, r2 := utf16.EncodeRune(r)
					fmt.Fprintf(&b, `\u%04x\u%04x`, r1, r2)
				} else {
					fmt.Fprintf(&b, `\u%04x`, r)
				}
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ---- str() and repr() ----

// PyStr is Python str(v) for the dynamic values used here.
func PyStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil, bool, int, int64, float64, *Map, []any, []string, []int:
		return PyRepr(v)
	case error:
		return x.Error()
	case fmt.Stringer:
		return x.String()
	}
	return fmt.Sprint(v)
}

// PyRepr is Python repr(v).
func PyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return PyFloatRepr(x)
	case string:
		return pyStrRepr(x)
	case *Map:
		parts := make([]string, 0, x.Len())
		for _, k := range x.Keys() {
			parts = append(parts, pyStrRepr(k)+": "+PyRepr(x.Get(k)))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, len(x))
		for i, item := range x {
			parts[i] = PyRepr(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, len(x))
		for i, item := range x {
			parts[i] = pyStrRepr(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []int:
		parts := make([]string, len(x))
		for i, item := range x {
			parts[i] = strconv.Itoa(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprint(v)
}

// pyStrRepr is repr(str): single quotes unless the text has a single quote
// and no double quote.
func pyStrRepr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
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
				panic(TypeError("'NoneType' object is not subscriptable"))
			}
			val, found := x.Lookup(ks)
			if !found {
				panic(KeyError(ks))
			}
			v = val
		case []any:
			i, ok := k.(int)
			if !ok {
				panic(TypeError("list indices must be integers or slices, not " + pyTypeName(k)))
			}
			if i < 0 {
				i += len(x)
			}
			if i < 0 || i >= len(x) {
				panic(&PyErr{Type: "IndexError", Msg: "list index out of range"})
			}
			v = x[i]
		case nil:
			panic(TypeError("'NoneType' object is not subscriptable"))
		default:
			panic(TypeError("'" + pyTypeName(v) + "' object is not subscriptable"))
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
		panic(TypeError("expected dict, got " + pyTypeName(r)))
	}
	return m
}

// IdxList is Idx asserting a list result.
func IdxList(v any, keys ...any) []any {
	r := Idx(v, keys...)
	l, ok := r.([]any)
	if !ok {
		panic(TypeError("'" + pyTypeName(r) + "' object is not iterable"))
	}
	return l
}

// IdxStr is Idx asserting a string result.
func IdxStr(v any, keys ...any) string {
	r := Idx(v, keys...)
	s, ok := r.(string)
	if !ok {
		panic(TypeError("expected str, got " + pyTypeName(r)))
	}
	return s
}

// IdxInt is Idx asserting an int result.
func IdxInt(v any, keys ...any) int {
	r := Idx(v, keys...)
	n, ok := AsInt(r)
	if !ok {
		panic(TypeError("expected int, got " + pyTypeName(r)))
	}
	return n
}

// PyEqual is Python ==: numbers compare by value across int/float, lists and
// dicts compare element-wise (dict order ignored).
func PyEqual(a, b any) bool {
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
		return PyEqual(b, a)
	}
	la, aList := toAnyList(a)
	lb, bList := toAnyList(b)
	if aList || bList {
		if !aList || !bList || len(la) != len(lb) {
			return false
		}
		for i := range la {
			if !PyEqual(la[i], lb[i]) {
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
			if !ok || !PyEqual(ma.Get(k), v) {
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
