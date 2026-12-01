package host

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf16"
)

// The team state keeps state.json's JSON as the JS host wrote it: objects decoded
// with json.Number, changed in place and written back whole.
type object = map[string]any

func decode(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(value)
}

func obj(value any) object {
	if m, ok := value.(map[string]any); ok {
		return m
	}
	return nil
}

func objects(value any) []object {
	var out []object
	switch list := value.(type) {
	case []any:
		for _, item := range list {
			if m := obj(item); m != nil {
				out = append(out, m)
			}
		}
	case []object:
		out = list
	}
	return out
}

func str(value any) string {
	s, _ := value.(string)
	return s
}

func strs(value any) []string {
	var out []string
	switch list := value.(type) {
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
	case []string:
		out = append(out, list...)
	}
	return out
}

func yes(value any) bool { return value == true }

func firstString(values ...any) string {
	for _, value := range values {
		if s := str(value); s != "" {
			return s
		}
	}
	return ""
}

func integer(value any) (int64, bool) {
	switch n := value.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		if n == float64(int64(n)) {
			return int64(n), true
		}
	case int:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

func anyList(values []string) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

// splitRef splits provider/model.
func splitRef(ref string) (provider, model string) {
	provider, model, ok := strings.Cut(ref, "/")
	if !ok {
		return "", ref
	}
	return provider, model
}

// normalize is core/text.js normalize.
func normalize(value string) string { return strings.ToLower(strings.TrimSpace(value)) }

// unquote is core/text.js unquote.
func unquote(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimLeft(text, "\"'“”「『《")
	text = strings.TrimRight(text, "\"'“”」』》")
	return strings.TrimSpace(text)
}

// jsStringify encodes like JSON.stringify: no HTML escaping, no newline.
func jsStringify(value any) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		panic(err)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func mustJSON(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

func clip(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

// utf16Length is a text's length as JavaScript counts it.
func utf16Length(text string) int { return len(utf16.Encode([]rune(text))) }

// headOfText is the start of a text, at most n UTF-16 units (text.js headOf).
func headOfText(text string, n int) string {
	units := utf16.Encode([]rune(text))
	if len(units) <= n {
		return text
	}
	return string(utf16.Decode(units[:n]))
}
