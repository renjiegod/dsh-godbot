package team

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// JSON text that the frozen JS host builds with JSON.stringify and shows to people
// (tool inputs and outputs, diagnostics facts) must read the same from the Go host.
// JSON.stringify differs from encoding/json in three ways that matter here: it
// leaves <, > and & as they are, it writes U+2028 and U+2029 as the characters,
// and it keeps an object's own key order (integer-like keys first, ascending, then
// the rest as they were inserted) where Go sorts map keys.

// unescapeLineSeparators turns the   and   escapes encoding/json always
// writes back into the characters, as JSON.stringify leaves them. Escapes occur
// only inside strings; an escaped backslash followed by "u2028" is left alone.
func unescapeLineSeparators(src []byte) []byte {
	if !bytes.Contains(src, []byte(`\u202`)) {
		return src
	}
	out := make([]byte, 0, len(src))
	for i := 0; i < len(src); i++ {
		if src[i] != '\\' || i+1 >= len(src) {
			out = append(out, src[i])
			continue
		}
		if src[i+1] == 'u' && i+5 < len(src) && string(src[i+2:i+5]) == "202" && (src[i+5] == '8' || src[i+5] == '9') {
			if src[i+5] == '8' {
				out = append(out, " "...)
			} else {
				out = append(out, " "...)
			}
			i += 5
			continue
		}
		out = append(out, src[i], src[i+1]) // any other escape, kept whole
		i++
	}
	return out
}

// keyOrder remembers, per decoded object, the order its keys had in the stored
// JSON. It lives for one read (readView), keyed by the map's identity.
type keyOrder map[uintptr][]string

func mapID(m map[string]any) uintptr { return reflect.ValueOf(m).Pointer() }

// decodeOrdered decodes stored JSON into the values decodeStored produces (an
// object at the top, map[string]any, []any and json.Number below) and records
// every object's key order in order.
func decodeOrdered(raw string, order keyOrder) (object, error) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeValue(decoder, order)
	if err == nil {
		if _, extra := decoder.Token(); extra != io.EOF {
			err = fmt.Errorf("trailing data")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("invalid stored JSON: %w", err)
	}
	top, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid stored JSON: not an object")
	}
	return object(top), nil
}

func decodeValue(decoder *json.Decoder, order keyOrder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	switch delim {
	case '[':
		items := []any{}
		for decoder.More() {
			item, err := decodeValue(decoder, order)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		_, err := decoder.Token()
		return items, err
	case '{':
		fields := map[string]any{}
		var keys []string
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, _ := token.(string)
			value, err := decodeValue(decoder, order)
			if err != nil {
				return nil, err
			}
			if _, seen := fields[key]; !seen {
				keys = append(keys, key)
			}
			fields[key] = value
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
		order[mapID(fields)] = keys
		return fields, nil
	}
	return nil, fmt.Errorf("unexpected %v", delim)
}

// arrayIndex reports a key JavaScript orders as an array index: a canonical
// decimal below 2^32 - 1.
func arrayIndex(key string) (uint64, bool) {
	if key == "" || (len(key) > 1 && key[0] == '0') {
		return 0, false
	}
	n, err := strconv.ParseUint(key, 10, 32)
	return n, err == nil && n < 1<<32-1
}

// jsKeys lists an object's keys in JavaScript's own-property order: array
// indexes ascending, then the rest in the recorded order (sorted when the object
// was not decoded with its order).
func jsKeys(m map[string]any, order keyOrder) []string {
	keys := order[mapID(m)]
	if len(keys) != len(m) || slices.ContainsFunc(keys, func(key string) bool { _, ok := m[key]; return !ok }) {
		keys = make([]string, 0, len(m))
		for key := range m {
			keys = append(keys, key)
		}
		slices.Sort(keys)
	}
	var indexes, names []string
	for _, key := range keys {
		if _, ok := arrayIndex(key); ok {
			indexes = append(indexes, key)
		} else {
			names = append(names, key)
		}
	}
	slices.SortFunc(indexes, func(a, b string) int {
		x, _ := arrayIndex(a)
		y, _ := arrayIndex(b)
		return int(x) - int(y)
	})
	return append(indexes, names...)
}

// jsString is JSON.stringify(text).
func jsString(text string) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text)
	return string(unescapeLineSeparators(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))))
}

// stringifyOptions select the JSON.stringify call being reproduced.
type stringifyOptions struct {
	indent string   // the space argument; "" writes compact JSON
	order  keyOrder // key orders of decoded objects
	// elideBase64 is the replacer of the tool detail reader: an object
	// {type:'base64', data:<string>} is written with data '…'.
	elideBase64 bool
}

// jsStringify writes a decoded JSON value as JSON.stringify(value, replacer, indent).
func jsStringify(value any, options stringifyOptions) string {
	var b strings.Builder
	writeJS(&b, value, options, "")
	return b.String()
}

func writeJS(b *strings.Builder, value any, options stringifyOptions, prefix string) {
	inner := prefix + options.indent
	open := func(delim byte) {
		b.WriteByte(delim)
		if options.indent != "" {
			b.WriteString("\n" + inner)
		}
	}
	next := func() {
		b.WriteByte(',')
		if options.indent != "" {
			b.WriteString("\n" + inner)
		}
	}
	end := func(delim byte) {
		if options.indent != "" {
			b.WriteString("\n" + prefix)
		}
		b.WriteByte(delim)
	}
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case string:
		b.WriteString(jsString(v))
	case json.Number:
		b.WriteString(jsNumber(v))
	case float64:
		b.WriteString(jsNumber(json.Number(strconv.FormatFloat(v, 'g', -1, 64))))
	case []any:
		if len(v) == 0 {
			b.WriteString("[]")
			return
		}
		open('[')
		for i, item := range v {
			if i > 0 {
				next()
			}
			writeJS(b, item, options, inner)
		}
		end(']')
	case object:
		writeJS(b, map[string]any(v), options, prefix)
	case map[string]any:
		keys := jsKeys(v, options.order)
		if len(keys) == 0 {
			b.WriteString("{}")
			return
		}
		_, isText := v["data"].(string)
		elide := options.elideBase64 && v["type"] == "base64" && isText
		open('{')
		for i, key := range keys {
			if i > 0 {
				next()
			}
			b.WriteString(jsString(key))
			b.WriteByte(':')
			if options.indent != "" {
				b.WriteByte(' ')
			}
			if elide && key == "data" {
				b.WriteString(jsString("…"))
				continue
			}
			writeJS(b, v[key], options, inner)
		}
		end('}')
	default:
		// Values this reader never decodes (Go structs and the like).
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent(prefix, options.indent)
		if err := encoder.Encode(v); err != nil {
			b.WriteString("null")
			return
		}
		b.Write(unescapeLineSeparators(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))))
	}
}

// jsNumber writes a number the way JavaScript prints the double it parses to.
// encoding/json formats float64 with ECMAScript's rules; JSON.stringify writes -0 as 0.
func jsNumber(n json.Number) string {
	f, err := strconv.ParseFloat(string(n), 64)
	if math.IsInf(f, 0) {
		return "null" // JSON.stringify writes Infinity as null
	}
	if err != nil {
		return n.String()
	}
	if f == 0 {
		return "0"
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return "null" // NaN and Infinity, which JSON.stringify writes as null
	}
	return string(raw)
}
