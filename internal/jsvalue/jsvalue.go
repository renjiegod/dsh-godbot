// Package jsvalue holds JSON values the way JavaScript's JSON.parse and
// JSON.stringify see them: numbers are float64 and printed as Number#toString
// prints them, objects keep JavaScript's property order (integer-index keys first,
// ascending, then the other keys in insertion order), and strings are escaped as
// JSON.stringify escapes them. The godbot command line prints what the JS
// bin/godbot.mjs printed, and workspace backups carry state.json and records as
// the JS host wrote them, so both need these rules rather than encoding/json's.
//
// A value is nil (null), bool, float64, string, []any or *Object.
package jsvalue

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Object is a JSON object in JavaScript property order.
type Object struct {
	keys []string // insertion order
	vals map[string]any
}

// NewObject returns an empty object.
func NewObject() *Object { return &Object{vals: map[string]any{}} }

// Obj builds an object from key, value pairs in order.
func Obj(pairs ...any) *Object {
	o := NewObject()
	for i := 0; i+1 < len(pairs); i += 2 {
		o.Set(pairs[i].(string), pairs[i+1])
	}
	return o
}

// arrayIndex reports whether key is a canonical array index, which JavaScript
// orders before every other key.
func arrayIndex(key string) (uint64, bool) {
	if key == "" || len(key) > 10 || (len(key) > 1 && key[0] == '0') {
		return 0, false
	}
	n, err := strconv.ParseUint(key, 10, 64)
	if err != nil || n >= math.MaxUint32 {
		return 0, false
	}
	return n, true
}

// Keys returns the keys in JavaScript's property order.
func (o *Object) Keys() []string {
	if o == nil {
		return nil
	}
	var index []string
	var rest []string
	for _, key := range o.keys {
		if _, ok := arrayIndex(key); ok {
			index = append(index, key)
		} else {
			rest = append(rest, key)
		}
	}
	if len(index) == 0 {
		return rest
	}
	sort.Slice(index, func(i, j int) bool {
		a, _ := arrayIndex(index[i])
		b, _ := arrayIndex(index[j])
		return a < b
	})
	return append(index, rest...)
}

// Len is the number of keys.
func (o *Object) Len() int {
	if o == nil {
		return 0
	}
	return len(o.keys)
}

// Get returns a key's value.
func (o *Object) Get(key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.vals[key]
	return v, ok
}

// Has reports whether the object has the key (Object.hasOwn).
func (o *Object) Has(key string) bool {
	_, ok := o.Get(key)
	return ok
}

// Set writes a key: an existing key keeps its place, a new one goes last.
func (o *Object) Set(key string, value any) {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = value
}

// Delete removes a key.
func (o *Object) Delete(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
}

// Clone copies a value deeply.
func Clone(v any) any {
	switch t := v.(type) {
	case *Object:
		out := NewObject()
		for _, key := range t.keys {
			out.Set(key, Clone(t.vals[key]))
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = Clone(item)
		}
		return out
	}
	return v
}

// Val drops the found flag of a lookup: Val(o.Get(key)).
func Val(v any, _ bool) any { return v }

// String returns a string value, or "" and false.
func String(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

// GetString reads a string field ("" when absent or not a string).
func (o *Object) GetString(key string) string {
	v, _ := o.Get(key)
	s, _ := v.(string)
	return s
}

// GetObject reads an object field (nil when absent or not an object).
func (o *Object) GetObject(key string) *Object {
	v, _ := o.Get(key)
	obj, _ := v.(*Object)
	return obj
}

// GetArray reads an array field (nil when absent or not an array).
func (o *Object) GetArray(key string) []any {
	v, _ := o.Get(key)
	a, _ := v.([]any)
	return a
}

// ---------------------------------------------------------------------------
// JSON.parse

// SyntaxError is a parse failure, with V8's wording where it matters.
type SyntaxError struct{ Message string }

func (e *SyntaxError) Error() string { return e.Message }

// Parse reads one JSON text as JSON.parse does.
func Parse(data []byte) (any, error) {
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if len(trimmed) == 0 {
		return nil, &SyntaxError{"Unexpected end of JSON input"}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err == nil {
		if _, more := dec.Token(); more != io.EOF {
			err = errors.New("trailing data")
		}
	}
	if err != nil {
		return nil, syntaxError(data, err)
	}
	return v, nil
}

// syntaxError words a failure the way V8 does for the common cases: an empty or
// cut-off text, and an unexpected first character.
func syntaxError(data []byte, err error) error {
	text := strings.TrimSpace(string(data))
	if errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "unexpected EOF") {
		return &SyntaxError{"Unexpected end of JSON input"}
	}
	r, _ := utf8.DecodeRuneInString(text)
	if !strings.ContainsRune("{[\"-0123456789tfn", r) {
		// V8 quotes a source of up to 20 characters whole, a longer one by its
		// first 10.
		if utf8.RuneCountInString(text) > 20 {
			return &SyntaxError{fmt.Sprintf("Unexpected token '%c', \"%s\"... is not valid JSON", r, string([]rune(text)[:10]))}
		}
		return &SyntaxError{fmt.Sprintf("Unexpected token '%c', \"%s\" is not valid JSON", r, text)}
	}
	return &SyntaxError{"Unexpected token in JSON: " + err.Error()}
}

func parseValue(dec *json.Decoder) (any, error) {
	token, err := dec.Token()
	if err != nil {
		if err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return fromToken(dec, token)
}

func fromToken(dec *json.Decoder, token json.Token) (any, error) {
	switch t := token.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := NewObject()
			for dec.More() {
				keyToken, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, errors.New("object key is not a string")
				}
				value, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				o.Set(key, value)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return o, nil
		case '[':
			list := []any{}
			for dec.More() {
				value, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, value)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return list, nil
		}
		return nil, fmt.Errorf("unexpected %v", t)
	case json.Number:
		f, err := strconv.ParseFloat(string(t), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, err
		}
		return f, nil
	case string, bool, nil:
		return t, nil
	}
	return nil, fmt.Errorf("unexpected token %v", token)
}

// FromRaw parses JSON the encoding/json way produced (a stored row, a request
// body) into a value.
func FromRaw(raw []byte) (any, error) { return Parse(raw) }

// ---------------------------------------------------------------------------
// JSON.stringify

// Stringify writes v as JSON.stringify(v) does.
func Stringify(v any) []byte {
	var buf bytes.Buffer
	write(&buf, v, "", "")
	return buf.Bytes()
}

// Indent writes v as JSON.stringify(v, null, indent) does.
func Indent(v any, indent string) []byte {
	var buf bytes.Buffer
	write(&buf, v, indent, "")
	return buf.Bytes()
}

func write(buf *bytes.Buffer, v any, indent, prefix string) {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if t {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case float64:
		buf.WriteString(numberJSON(t))
	case int:
		buf.WriteString(numberJSON(float64(t)))
	case int64:
		buf.WriteString(numberJSON(float64(t)))
	case string:
		Quote(buf, t)
	case []any:
		if len(t) == 0 {
			buf.WriteString("[]")
			return
		}
		buf.WriteByte('[')
		inner := prefix + indent
		for i, item := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			if indent != "" {
				buf.WriteByte('\n')
				buf.WriteString(inner)
			}
			write(buf, item, indent, inner)
		}
		if indent != "" {
			buf.WriteByte('\n')
			buf.WriteString(prefix)
		}
		buf.WriteByte(']')
	case *Object:
		if t == nil {
			buf.WriteString("null")
			return
		}
		keys := t.Keys()
		if len(keys) == 0 {
			buf.WriteString("{}")
			return
		}
		buf.WriteByte('{')
		inner := prefix + indent
		for i, key := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if indent != "" {
				buf.WriteByte('\n')
				buf.WriteString(inner)
			}
			Quote(buf, key)
			buf.WriteByte(':')
			if indent != "" {
				buf.WriteByte(' ')
			}
			write(buf, t.vals[key], indent, inner)
		}
		if indent != "" {
			buf.WriteByte('\n')
			buf.WriteString(prefix)
		}
		buf.WriteByte('}')
	case json.RawMessage:
		parsed, err := Parse(t)
		if err != nil {
			buf.WriteString("null")
			return
		}
		write(buf, parsed, indent, prefix)
	default:
		buf.WriteString("null")
	}
}

// numberJSON is a number in JSON: NaN and the infinities are null.
func numberJSON(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "null"
	}
	return FormatNumber(f)
}

// FormatNumber prints a number as Number#toString() does.
func FormatNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	sign := ""
	if f < 0 {
		sign = "-"
		f = -f
	}
	// The shortest digits that read back as f, and their decimal exponent.
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, exp, _ := strings.Cut(e, "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	n, _ := strconv.Atoi(exp)
	n++ // the position of the decimal point after the first digit
	k := len(digits)
	switch {
	case k <= n && n <= 21:
		return sign + digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return sign + digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return sign + "0." + strings.Repeat("0", -n) + digits
	}
	exponent := n - 1
	expSign := "+"
	if exponent < 0 {
		expSign = "-"
		exponent = -exponent
	}
	if k == 1 {
		return sign + digits + "e" + expSign + strconv.Itoa(exponent)
	}
	return sign + digits[:1] + "." + digits[1:] + "e" + expSign + strconv.Itoa(exponent)
}

const hex = "0123456789abcdef"

// Quote writes a string as JSON.stringify quotes it.
func Quote(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"':
				buf.WriteString(`\"`)
			case '\\':
				buf.WriteString(`\\`)
			case '\b':
				buf.WriteString(`\b`)
			case '\f':
				buf.WriteString(`\f`)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				if c < 0x20 {
					buf.WriteString(`\u00`)
					buf.WriteByte(hex[c>>4])
					buf.WriteByte(hex[c&0xf])
				} else {
					buf.WriteByte(c)
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			buf.WriteString("\ufffd")
		} else {
			buf.WriteString(s[i : i+size])
		}
		i += size
	}
	buf.WriteByte('"')
}

// ---------------------------------------------------------------------------
// Number(value)

// Number converts a value the way JavaScript's Number(value) does.
func Number(v any) float64 {
	switch t := v.(type) {
	case nil:
		return 0
	case bool:
		if t {
			return 1
		}
		return 0
	case float64:
		return t
	case int:
		return float64(t)
	case string:
		return StringNumber(t)
	case []any:
		switch len(t) {
		case 0:
			return 0
		case 1:
			if s, ok := t[0].(string); ok {
				return StringNumber(s)
			}
			if t[0] == nil {
				return 0
			}
			if _, ok := t[0].(*Object); ok {
				return math.NaN()
			}
			return StringNumber(toString(t[0]))
		}
	}
	return math.NaN()
}

func toString(v any) string {
	switch t := v.(type) {
	case float64:
		return FormatNumber(t)
	case bool:
		return strconv.FormatBool(t)
	case string:
		return t
	}
	return ""
}

// whitespace is what String.prototype.trim and Number() strip.
func whitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

// Trim is String.prototype.trim.
func Trim(s string) string { return strings.TrimFunc(s, whitespace) }

// StringNumber is Number(string): StringToNumber of ECMA-262.
func StringNumber(s string) float64 {
	s = Trim(s)
	if s == "" {
		return 0
	}
	if len(s) > 2 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			var f float64
			for _, c := range s[2:] {
				d := strings.IndexRune("0123456789abcdef", toLower(c))
				if d < 0 || d >= base {
					return math.NaN()
				}
				f = f*float64(base) + float64(d)
			}
			return f
		}
	}
	body := s
	if body[0] == '+' || body[0] == '-' {
		body = body[1:]
	}
	if body == "Infinity" {
		if s[0] == '-' {
			return math.Inf(-1)
		}
		return math.Inf(1)
	}
	// StrUnsignedDecimalLiteral: digits, an optional fraction, an optional exponent.
	i := 0
	digits := 0
	for i < len(body) && body[i] >= '0' && body[i] <= '9' {
		i++
		digits++
	}
	if i < len(body) && body[i] == '.' {
		i++
		for i < len(body) && body[i] >= '0' && body[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return math.NaN()
	}
	if i < len(body) && (body[i] == 'e' || body[i] == 'E') {
		i++
		if i < len(body) && (body[i] == '+' || body[i] == '-') {
			i++
		}
		start := i
		for i < len(body) && body[i] >= '0' && body[i] <= '9' {
			i++
		}
		if i == start {
			return math.NaN()
		}
	}
	if i != len(body) {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return math.NaN()
	}
	return f
}

func toLower(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + 'a' - 'A'
	}
	return r
}

// SafeInteger is Number.isSafeInteger.
func SafeInteger(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) && math.Abs(f) <= 1<<53-1
}
