// $DSH_SECRET_<NAME> placeholders and outbound redaction, ported from
// src/host/team-runtime/core/secrets.js, capabilities.js and connectors/index.js
// (Godbot 0.2.71).

package secrets

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// EnvPrefix is the environment prefix of a secret inside a Bot's shell.
const EnvPrefix = "DSH_SECRET_"

// Value limits (secrets.js). A value shorter than WholeValue is replaced only
// where it stands alone, so a PIN does not erase ordinary words.
const (
	MinValue   = 4
	WholeValue = 8
	MaxValue   = 16384
)

var (
	// NamePattern is a valid secret name.
	NamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	// Reference matches a placeholder in a command, URL, header or environment value.
	Reference      = regexp.MustCompile(`\$DSH_SECRET_([A-Z][A-Z0-9_]*)`)
	namePrefix     = regexp.MustCompile(`(?i)^\$(env:)?`)
	nameEnvPrefix  = regexp.MustCompile(`(?i)^DSH_SECRET_`)
	nameSeparators = regexp.MustCompile(`[\s-]+`)
)

// EnvName is the variable a secret has in a Bot's shell.
func EnvName(name string) string { return EnvPrefix + name }

// NormalizeName turns what a Bot or a user typed into a secret name.
func NormalizeName(raw string) string {
	name := strings.TrimSpace(raw)
	name = namePrefix.ReplaceAllString(name, "")
	name = nameEnvPrefix.ReplaceAllString(name, "")
	name = nameSeparators.ReplaceAllString(name, "_")
	return strings.ToUpper(name)
}

// Lookup resolves a secret name to its value.
type Lookup func(name string) (string, bool)

// Expand replaces every placeholder with its value; an unknown name becomes the
// empty string, as the JS host's resolveRefs does.
func Expand(text string, lookup Lookup) string {
	return Reference.ReplaceAllStringFunc(text, func(match string) string {
		value, _ := lookup(match[len("$"+EnvPrefix):])
		return value
	})
}

// ExpandURL replaces placeholders with URL-encoded values, for a URL's path or
// query.
func ExpandURL(text string, lookup Lookup) string {
	return Reference.ReplaceAllStringFunc(text, func(match string) string {
		value, _ := lookup(match[len("$"+EnvPrefix):])
		return EncodeURLComponent(value)
	})
}

// EncodeURLComponent is encodeURIComponent with !'()* encoded too, so the URL
// sent out holds the same text the redactor looks for.
func EncodeURLComponent(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			out.WriteByte(c)
			continue
		}
		fmt.Fprintf(&out, "%%%02X", c)
	}
	return out.String()
}

// Named is a secret name and value for the redactor.
type Named struct {
	Name  string
	Value string
}

type redaction struct {
	value string
	label string
	short bool
}

// Redactor returns a function that replaces every known value in a string with
// [secret:<NAME>]: longest values first, JSON-escaped and URL-encoded forms too,
// short values only where no letter or digit touches them.
func Redactor(entries []Named) func(string) string {
	var pairs []redaction
	for _, entry := range entries {
		if jsLength(entry.Value) < MinValue {
			continue
		}
		label := "[secret:" + entry.Name + "]"
		short := jsLength(entry.Value) < WholeValue
		pairs = append(pairs, redaction{entry.Value, label, short})
		escaped := jsonEscaped(entry.Value)
		if escaped != entry.Value {
			pairs = append(pairs, redaction{escaped, label, short})
		}
		if utf8.ValidString(entry.Value) {
			if encoded := EncodeURLComponent(entry.Value); encoded != entry.Value && encoded != escaped {
				pairs = append(pairs, redaction{encoded, label, short})
			}
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool { return len(pairs[i].value) > len(pairs[j].value) })
	if len(pairs) == 0 {
		return func(text string) string { return text }
	}
	return func(text string) string {
		found := false
		for _, pair := range pairs {
			if strings.Contains(text, pair.value) {
				found = true
				break
			}
		}
		if !found {
			return text
		}
		var out strings.Builder
		previous := rune(-1)
		for i := 0; i < len(text); {
			matched := false
			for _, pair := range pairs {
				if !strings.HasPrefix(text[i:], pair.value) {
					continue
				}
				if pair.short {
					next, _ := utf8.DecodeRuneInString(text[i+len(pair.value):])
					if isWordRune(previous) || (i+len(pair.value) < len(text) && isWordRune(next)) {
						continue
					}
				}
				out.WriteString(pair.label)
				last, _ := utf8.DecodeLastRuneInString(pair.value)
				previous = last
				i += len(pair.value)
				matched = true
				break
			}
			if matched {
				continue
			}
			r, size := utf8.DecodeRuneInString(text[i:])
			out.WriteString(text[i : i+size])
			previous = r
			i += size
		}
		return out.String()
	}
}

func isWordRune(r rune) bool {
	return r >= 0 && (unicode.IsLetter(r) || unicode.IsNumber(r))
}

// jsonEscaped is JSON.stringify(value).slice(1, -1).
func jsonEscaped(value string) string {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	text := strings.TrimSuffix(out.String(), "\n")
	text = strings.ReplaceAll(text, ` `, " ")
	text = strings.ReplaceAll(text, ` `, " ")
	return text[1 : len(text)-1]
}

// RedactDeep applies redact to every string in decoded JSON (maps, slices,
// strings); other values are returned as they are.
func RedactDeep(value any, redact func(string) string) any {
	switch typed := value.(type) {
	case string:
		return redact(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = RedactDeep(item, redact)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = RedactDeep(item, redact)
		}
		return out
	}
	return value
}

// EntryLookup resolves placeholders for one Bot: a name resolves when the Bot may
// use the secret; an imported entry's value comes from the vault.
func EntryLookup(entries []Entry, vault *Vault, botID string) Lookup {
	return func(name string) (string, bool) {
		for _, entry := range entries {
			if entry.Name != name || !entry.CanUse(botID) {
				continue
			}
			if entry.Value != "" || entry.VaultItem == "" || vault == nil {
				return entry.Value, entry.Value != ""
			}
			value, ok, err := vault.Get(entry.VaultItem)
			return value, ok && err == nil
		}
		return "", false
	}
}
