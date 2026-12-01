package team

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

func obj(value any) object {
	switch m := value.(type) {
	case object:
		return m
	case map[string]any:
		return m
	default:
		return nil
	}
}

func array(value any) []any {
	rows, _ := value.([]any)
	return rows
}

func objects(value any) []object {
	if rows, ok := value.([]object); ok {
		return rows
	}
	rows := []object{}
	for _, item := range array(value) {
		if m := obj(item); m != nil {
			rows = append(rows, m)
		}
	}
	return rows
}

func str(value any) string {
	s, _ := value.(string)
	return s
}

func stringsOf(value any) []string {
	if rows, ok := value.([]string); ok {
		return rows
	}
	rows := []string{}
	for _, item := range array(value) {
		if s, ok := item.(string); ok {
			rows = append(rows, s)
		}
	}
	return rows
}

func first[T any](items []T) (zero T) {
	if len(items) > 0 {
		return items[0]
	}
	return zero
}

func integer(value any) (int64, bool) {
	switch n := value.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return i, true
		}
		x, err := n.Float64()
		if err == nil {
			return integer(x)
		}
	case float64:
		if math.Trunc(n) == n && n >= -9007199254740991 && n <= 9007199254740991 {
			return int64(n), true
		}
	}
	return 0, false
}

func number(value any) int64 {
	n, _ := integer(value)
	return n
}

// coercedInteger is used only for endpoints where the JS wire applies Number().
func coercedInteger(value any) (int64, bool) {
	if s, ok := value.(string); ok {
		s := strings.TrimSpace(s)
		if s == "" {
			return 0, true
		}
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		return integer(n)
	}
	if value == nil || value == false {
		return 0, true
	}
	if value == true {
		return 1, true
	}
	return integer(value)
}

func yes(value any) bool {
	b, _ := value.(bool)
	return b
}

func firstString(values ...any) string {
	for _, s := range values {
		if text := str(s); text != "" {
			return text
		}
	}
	return ""
}

func nonNull(value, fallback any) any {
	if value == nil {
		return fallback
	}
	return value
}

func selectKeys(value object, keys ...string) object {
	out := object{}
	for _, key := range keys {
		if v, found := value[key]; found {
			out[key] = v
		}
	}
	return out
}

func clone(value object) object {
	out := make(object, len(value))
	for k, v := range value {
		out[k] = v
	}
	return out
}

// firstNonEmpty is the first non-empty string, else "".
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
