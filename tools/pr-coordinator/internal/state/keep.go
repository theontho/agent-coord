package state

import (
	"bytes"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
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

var namesCache sync.Map // reflect.Type -> map[string]bool

// jsonNames returns the JSON object keys a struct type models.
func jsonNames(t reflect.Type) map[string]bool {
	if v, ok := namesCache.Load(t); ok {
		return v.(map[string]bool)
	}
	names := map[string]bool{}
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
		names[name] = true
	}
	namesCache.Store(t, names)
	return names
}

// decodeKeep decodes data into v (a pointer to a struct) and keeps the
// keys v does not model in extra.
func decodeKeep(data []byte, v any, extra *Extra) error {
	if err := json.Unmarshal(data, v); err != nil {
		return err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	names := jsonNames(reflect.TypeOf(v).Elem())
	*extra = nil
	for k, raw := range all {
		if !names[k] || isEmpty(raw) {
			if *extra == nil {
				*extra = Extra{}
			}
			(*extra)[k] = raw
		}
	}
	return nil
}

// isEmpty reports whether raw is an empty JSON value.
func isEmpty(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "null", `""`, "0", "false", "[]", "{}":
		return true
	}
	return false
}

// encodeKeep encodes v (a struct) followed by the keys in extra that it
// did not write.
func encodeKeep(v any, extra Extra) ([]byte, error) {
	b, err := Marshal(v)
	if err != nil || len(extra) == 0 {
		return b, err
	}
	var written map[string]json.RawMessage
	if err := json.Unmarshal(b, &written); err != nil {
		return nil, err
	}
	out := bytes.NewBuffer(b[:len(b)-1]) // drop the closing brace
	first := len(b) == 2
	for _, k := range slices.Sorted(maps.Keys(extra)) {
		if _, ok := written[k]; ok {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		key, _ := Marshal(k)
		out.Write(key)
		out.WriteByte(':')
		out.Write(extra[k])
	}
	out.WriteByte('}')
	return out.Bytes(), nil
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
