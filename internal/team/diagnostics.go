package team

// Diagnostics: what went wrong on this host, kept where the user can see it and
// report it. A port of the frozen JS core/diagnostics.js (0.2.71): entries are kept
// in memory and in <home>/logs/diagnostics.jsonl, so a report written after a
// restart still has them; every text is cleaned of saved secret values,
// credential-like strings and the home folder before it is kept and again before it
// is shown, because the report is meant for a public issue. The JS host's own log
// is not migrated: a Go home starts its own.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	diagnosticsKeep          = 200
	diagnosticsLogMaxBytes   = 1 << 20
	diagnosticsStackLines    = 8
	diagnosticsTextMax       = 2000
	diagnosticsReportEntries = 20
	secretMinValue           = 4
	secretWholeValue         = 8
)

// Shapes of credentials that are not saved keys: provider keys, bearer tokens, and
// token or key parameters in addresses (the Web login address carries one).
var credentialPatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_*.-]{6,}`), "sk-[hidden]"},
	{regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{16,}`), "[hidden]"},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{16,}`), "[hidden]"},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), "[hidden]"},
	{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{8,}`), "[hidden]"},
	{regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{20,}`), "[hidden]"},
	// JSON web tokens: three base64url parts, the first always starting eyJ.
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}`), "[hidden]"},
	{regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=*-]{8,}`), "${1} [hidden]"},
	{regexp.MustCompile(`(?i)([?&#](?:token|access_token|api_key|apikey|key|secret|password)=)[^&\s"']+`), "${1}[hidden]"},
	{regexp.MustCompile(`(?i)(["']?(?:api[_-]?key|authorization|x-api-key|password|secret)["']?\s*[:=]\s*["']?)[^\s"',}]{6,}`), "${1}[hidden]"},
}

// cleanDiagnosticText is cleanText: saved values, credential shapes, the home folder,
// and at most 2000 UTF-16 code units.
func cleanDiagnosticText(text string, redact func(string) string, home string) string {
	out := text
	if redact != nil {
		out = redact(out)
	}
	for _, c := range credentialPatterns {
		out = c.pattern.ReplaceAllString(out, c.replacement)
	}
	if len(home) > 1 {
		out = strings.ReplaceAll(out, home, "~")
		// JSON and Windows paths spell the same folder with doubled or forward slashes.
		if slashes := strings.ReplaceAll(home, `\`, "/"); slashes != home {
			out = strings.ReplaceAll(out, slashes, "~")
		}
		if doubled := strings.ReplaceAll(home, `\`, `\\`); doubled != home {
			out = strings.ReplaceAll(out, doubled, "~")
		}
	}
	if utf16Len(out) > diagnosticsTextMax {
		return utf16Prefix(out, diagnosticsTextMax) + "…"
	}
	return out
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// utf16Prefix is JS String.prototype.slice(0, n) for whole characters.
func utf16Prefix(s string, n int) string {
	units := 0
	for i, r := range s {
		size := utf16.RuneLen(r)
		if size < 1 {
			size = 1
		}
		if units+size > n {
			return s[:i]
		}
		units += size
	}
	return s
}

// A secret value the redactor replaces with [secret:NAME].
type SecretValue struct {
	Name  string
	Value string
}

type redactPair struct {
	value, label string
	short        bool
}

// secretRedactor is the JS redactor(entries): every known value, longest first, in
// its plain, JSON-escaped and URL-encoded forms; values shorter than 8 characters
// only as whole words.
func secretRedactor(entries []SecretValue) func(string) string {
	var pairs []redactPair
	for _, e := range entries {
		if utf16Len(e.Value) < secretMinValue {
			continue
		}
		label := "[secret:" + e.Name + "]"
		short := utf16Len(e.Value) < secretWholeValue
		pairs = append(pairs, redactPair{e.Value, label, short})
		escaped := jsonEscaped(e.Value)
		if escaped != e.Value {
			pairs = append(pairs, redactPair{escaped, label, short})
		}
		if encoded := encodeURLComponent(e.Value); encoded != e.Value && encoded != escaped {
			pairs = append(pairs, redactPair{encoded, label, short})
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	sort.SliceStable(pairs, func(i, j int) bool { return len(pairs[i].value) > len(pairs[j].value) })
	return func(text string) string {
		if !slices.ContainsFunc(pairs, func(p redactPair) bool { return strings.Contains(text, p.value) }) {
			return text
		}
		// One pass, so a label already written is never matched again.
		var out strings.Builder
		for i := 0; i < len(text); {
			matched := false
			for _, p := range pairs {
				if !strings.HasPrefix(text[i:], p.value) {
					continue
				}
				if p.short && (letterOrDigitBefore(text, i) || letterOrDigitAfter(text, i+len(p.value))) {
					continue
				}
				out.WriteString(p.label)
				i += len(p.value)
				matched = true
				break
			}
			if !matched {
				_, size := utf8.DecodeRuneInString(text[i:])
				out.WriteString(text[i : i+size])
				i += size
			}
		}
		return out.String()
	}
}

func letterOrDigitBefore(s string, i int) bool {
	if i == 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

func letterOrDigitAfter(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

// jsonEscaped is JSON.stringify(value).slice(1, -1).
func jsonEscaped(value string) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.Encode(value)
	out := strings.TrimSuffix(buf.String(), "\n")
	out = out[1 : len(out)-1]
	// JSON.stringify leaves U+2028 and U+2029 as they are.
	return strings.NewReplacer(` `, " ", ` `, " ").Replace(out)
}

// encodeURLComponent is the JS encodeUrlComponent: encodeURIComponent with
// !'()* encoded too.
func encodeURLComponent(value string) string {
	var out strings.Builder
	for _, b := range []byte(value) {
		switch {
		case b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b >= '0' && b <= '9', b == '-', b == '_', b == '.', b == '~':
			out.WriteByte(b)
		default:
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

// DiagnosticEntry is one kept entry: time (ms), level, source, text, optional facts
// and stack. Entries read back from the log keep every field they had.
type DiagnosticEntry map[string]any

// The facts entryLine prints, in its order.
var entryLineFacts = []string{"sessionId", "turn", "route", "nativeSessionId", "nativeTurnId", "nativeEvent", "nativeSubtype",
	"nativeStopReason", "nativeOrigin", "nativeError", "nativeDurationMs", "disposition", "cause", "outcome", "pendingTools",
	"toolId", "toolName", "exitCode", "processId", "processExitCode", "signal", "timedOut", "late", "elapsedMs",
	"requestedTimeoutMs", "adapterState", "restartId", "restartSource", "mode", "boot", "godbotVersion", "dshVersion", "affected"}

func jsonText(value any) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "null"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func jsText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1e21 {
			return fmt.Sprintf("%.0f", v)
		}
		return fmt.Sprint(v)
	case int64, int:
		return fmt.Sprint(v)
	case bool:
		return fmt.Sprint(v)
	case nil:
		return "null"
	default:
		return jsonText(v)
	}
}

// Diagnostic timestamps are JSON numbers. Like JavaScript Date, fractional
// milliseconds are truncated toward zero.
func diagnosticMillis(value any) (int64, bool) {
	switch t := value.(type) {
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case json.Number:
		n, err := t.Float64()
		return int64(n), err == nil
	}
	return 0, false
}

// entryLine is one log line, as the downloaded log and the report show it.
func entryLine(entry DiagnosticEntry) string {
	var where []string
	for _, key := range []string{"bot", "where"} {
		if s := jsTruthyText(entry[key]); s != "" {
			where = append(where, s)
		}
	}
	code := ""
	if c := jsTruthyText(entry["code"]); c != "" {
		status := ""
		if s := jsTruthyText(entry["status"]); s != "" {
			status = " " + s
		}
		code = " [" + c + status + "]"
	}
	var facts []string
	for _, key := range entryLineFacts {
		if value, ok := entry[key]; ok && value != nil {
			facts = append(facts, key+"="+jsonText(value))
		}
	}
	millis, _ := diagnosticMillis(entry["time"])
	line := time.UnixMilli(millis).UTC().Format("2006-01-02T15:04:05.000Z") + " " + strings.ToUpper(str(entry["level"])) + " " + jsText(entry["source"])
	if len(where) > 0 {
		line += " (" + strings.Join(where, " · ") + ")"
	}
	line += code + " " + jsText(entry["text"])
	if len(facts) > 0 {
		line += " " + strings.Join(facts, " ")
	}
	return line
}

// jsTruthyText is the text of a value JS would treat as truthy in filter(Boolean).
func jsTruthyText(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		if !v {
			return ""
		}
	case float64:
		if v == 0 || math.IsNaN(v) {
			return ""
		}
	}
	return jsText(value)
}

// DiagnosticFacts describe this host for a report; empty values are left out, as
// JS leaves undefined out.
type DiagnosticFacts struct {
	BotVersion string `json:"botVersion,omitempty"`
	DshVersion string `json:"dshVersion,omitempty"`
	OS         string `json:"os,omitempty"`
	Node       string `json:"node,omitempty"`
	Team       string `json:"team,omitempty"`
	Models     string `json:"models,omitempty"`
	ReadOnly   string `json:"readOnly,omitempty"`
}

type diagnosticClient struct {
	Surface, Language, UserAgent string
}

// reportMarkdown is the Markdown block for an issue; entries are already cleaned.
func reportMarkdown(facts DiagnosticFacts, client diagnosticClient, entries, clientEntries []DiagnosticEntry) string {
	lines := []string{"| | |", "|---|---|"}
	row := func(label, value string) {
		if value != "" {
			lines = append(lines, "| "+label+" | "+strings.ReplaceAll(value, "|", `\|`)+" |")
		}
	}
	row("Godbot", facts.BotVersion)
	row("DSH", facts.DshVersion)
	row("Surface", client.Surface)
	row("OS", facts.OS)
	row("Node", facts.Node)
	row("Browser", client.UserAgent)
	row("Language", client.Language)
	row("Team", facts.Team)
	row("Models", facts.Models)
	row("Read-only", facts.ReadOnly)
	recent := entries[max(0, len(entries)-diagnosticsReportEntries):]
	out := append(lines, "")
	if len(recent) == 0 {
		out = append(out, "No host diagnostics recorded.")
	} else {
		out = append(out, fmt.Sprintf("Recent host diagnostics (%d of %d, oldest first):", len(recent), len(entries)))
		out = append(out, "```")
		for _, entry := range recent {
			out = append(out, entryLine(entry))
		}
		out = append(out, "```")
	}
	var stacks []DiagnosticEntry
	for _, entry := range recent {
		if jsTruthyText(entry["stack"]) != "" {
			stacks = append(stacks, entry)
		}
	}
	for _, entry := range stacks[max(0, len(stacks)-3):] {
		summary := strings.ReplaceAll(utf16Prefix(jsText(entry["text"]), 80), "<", "&lt;")
		out = append(out, "", "<details><summary>Stack: "+summary+"</summary>", "", "```", jsText(entry["stack"]), "```", "</details>")
	}
	if len(clientEntries) > 0 {
		out = append(out, "", fmt.Sprintf("Recent browser errors (%d):", min(len(clientEntries), 10)), "```")
		for _, entry := range clientEntries[max(0, len(clientEntries)-10):] {
			out = append(out, entryLine(entry))
		}
		out = append(out, "```")
	}
	return strings.Join(out, "\n")
}

// Diagnostics keeps the entries of this host and its log file.
type Diagnostics struct {
	mu         sync.Mutex
	path       string // "" keeps entries in memory only
	home       string
	now        func() time.Time
	redact     func(string) string
	earlier    []DiagnosticEntry // the log as it was when the host started
	fresh      []DiagnosticEntry
	cleared    int64
	stopped    bool
	fileFailed bool
}

// OpenDiagnostics reads the entries an earlier run of this home left in path (the
// last 200 well-formed lines) and appends new ones there. An empty path keeps
// entries in memory only.
func OpenDiagnostics(path string) *Diagnostics {
	home, _ := os.UserHomeDir()
	d := &Diagnostics{path: path, home: home, now: time.Now}
	if path == "" {
		return d
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return d
	}
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64<<10), diagnosticsLogMaxBytes*2)
	for scanner.Scan() {
		if line := scanner.Text(); line != "" {
			lines = append(lines, line)
		}
	}
	for _, line := range lines[max(0, len(lines)-diagnosticsKeep):] {
		var entry DiagnosticEntry
		if json.Unmarshal([]byte(line), &entry) != nil || entry == nil {
			continue
		}
		if _, ok := entry["time"].(float64); !ok {
			continue
		}
		if _, ok := entry["text"].(string); !ok {
			continue
		}
		d.earlier = append(d.earlier, entry)
	}
	return d
}

// SetRedactor replaces the saved-secret redactor (nil: none).
func (d *Diagnostics) SetRedactor(redact func(string) string) {
	d.mu.Lock()
	d.redact = redact
	d.mu.Unlock()
}

func (d *Diagnostics) clean(text string) string {
	return cleanDiagnosticText(text, d.redact, d.home)
}

// Clean removes saved secret values, credential shapes and the home folder from
// a text, as every entry is cleaned.
func (d *Diagnostics) Clean(text string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.clean(text)
}

var stackFrame = regexp.MustCompile(`^\s+at `)

// Note keeps one entry. Fields: source ("host", "turn", "api"), level, code, status,
// bot, where, sessionId and the other entryLine facts, stack.
func (d *Diagnostics) Note(text string, fields map[string]any) DiagnosticEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := DiagnosticEntry{"time": d.now().UnixMilli(), "level": "error", "source": "host"}
	var stack string
	for key, value := range fields {
		switch key {
		case "stack":
			stack, _ = value.(string)
			continue
		case "text", "time":
			continue
		}
		if value == nil || value == "" {
			continue
		}
		if s, ok := value.(string); ok {
			value = d.clean(s)
		}
		entry[key] = value
	}
	entry["text"] = d.clean(text)
	// Frames only: the first line repeats the message, which is already the text.
	var frames []string
	for _, line := range strings.Split(stack, "\n") {
		if stackFrame.MatchString(line) && len(frames) < diagnosticsStackLines {
			frames = append(frames, strings.TrimSpace(line))
		}
	}
	if len(frames) > 0 {
		entry["stack"] = d.clean(strings.Join(frames, "\n"))
	}
	d.fresh = append(d.fresh, entry)
	if len(d.fresh) > diagnosticsKeep {
		d.fresh = d.fresh[len(d.fresh)-diagnosticsKeep:]
	}
	d.append(entry)
	return entry
}

// Warn keeps a host warning, as the JS rt.warn does (without its "godbot: " prefix).
func (d *Diagnostics) Warn(text, code string) {
	d.Note(strings.TrimPrefix(text, "godbot: "), map[string]any{"level": "warn", "source": "host", "code": code})
}

func (d *Diagnostics) append(entry DiagnosticEntry) {
	if d.path == "" || d.stopped {
		return
	}
	err := func() error {
		if err := os.MkdirAll(filepath.Dir(d.path), 0o700); err != nil {
			return err
		}
		if info, err := os.Stat(d.path); err == nil && info.Size() > diagnosticsLogMaxBytes {
			if err := os.Rename(d.path, d.path+".1"); err != nil {
				return err
			}
		}
		file, err := os.OpenFile(d.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = file.WriteString(jsonText(entry) + "\n")
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		return err
	}()
	if err != nil && !d.fileFailed {
		d.fileFailed = true
		code := "write"
		if pathErr, ok := err.(*os.PathError); ok {
			code = pathErr.Op
		}
		fmt.Fprintln(os.Stderr, "[godbot] diagnostics log not written:", code)
	}
}

// Entries are the kept entries, oldest first, cleaned again for showing.
func (d *Diagnostics) Entries() []DiagnosticEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	var list []DiagnosticEntry
	for _, entry := range d.earlier {
		if millis, _ := diagnosticMillis(entry["time"]); millis > d.cleared {
			list = append(list, entry)
		}
	}
	list = append(list, d.fresh...)
	list = list[max(0, len(list)-diagnosticsKeep):]
	out := make([]DiagnosticEntry, len(list))
	for i, entry := range list {
		copied := DiagnosticEntry{}
		for key, value := range entry {
			copied[key] = value
		}
		copied["text"] = d.clean(jsText(entry["text"]))
		if stack := jsTruthyText(entry["stack"]); stack != "" {
			copied["stack"] = d.clean(stack)
		}
		out[i] = copied
	}
	return out
}

// LogText is the downloadable log: one line per entry, stacks indented below.
func (d *Diagnostics) LogText() string {
	var lines []string
	for _, entry := range d.Entries() {
		line := entryLine(entry)
		if stack := jsTruthyText(entry["stack"]); stack != "" {
			line += "\n" + regexp.MustCompile(`(?m)^`).ReplaceAllString(stack, "    ")
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// Clear drops every entry up to now and empties the log file.
func (d *Diagnostics) Clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cleared = d.now().UnixMilli()
	d.fresh = nil
	if d.path == "" || d.stopped {
		return
	}
	if _, err := os.Stat(filepath.Dir(d.path)); err == nil {
		os.WriteFile(d.path, nil, 0o600)
	}
}

// Close stops writing the log; entries stay readable.
func (d *Diagnostics) Close() {
	d.mu.Lock()
	d.stopped = true
	d.mu.Unlock()
}

// Report is the diagnostics endpoint: the newest 50 entries first, the total, the
// Markdown block and the issues address.
func (d *Diagnostics) Report(facts DiagnosticFacts, body object, issuesURL string) object {
	list := d.Entries()
	clientBody := obj(body["client"])
	pick := func(key string, max int) string {
		value, ok := clientBody[key].(string)
		if !ok {
			return ""
		}
		return d.clean(utf16Prefix(value, max))
	}
	client := diagnosticClient{Surface: pick("surface", 40), Language: pick("language", 20), UserAgent: pick("userAgent", 200)}
	var clientEntries []DiagnosticEntry
	errorsList := array(body["clientErrors"])
	for _, item := range errorsList[max(0, len(errorsList)-20):] {
		e := obj(item)
		text, ok := e["text"].(string)
		t, tok := diagnosticMillis(e["time"])
		if !ok || !tok {
			continue
		}
		level := "error"
		if e["level"] == "warn" {
			level = "warn"
		}
		entry := DiagnosticEntry{"time": t, "level": level, "source": "browser", "text": d.clean(utf16Prefix(text, 500))}
		if code, ok := e["code"].(string); ok {
			entry["code"] = d.clean(utf16Prefix(code, 40))
		}
		clientEntries = append(clientEntries, entry)
	}
	newest := slices.Clone(list[max(0, len(list)-50):])
	slices.Reverse(newest)
	var issues any
	if issuesURL != "" {
		issues = issuesURL
	}
	if newest == nil {
		newest = []DiagnosticEntry{}
	}
	return object{"facts": facts, "entries": newest, "total": len(list),
		"markdown": reportMarkdown(facts, client, list, clientEntries), "issuesUrl": issues}
}

// diagnosticTeam is the facts' team line and model list, from the team state.
func diagnosticTeam(ws *workspace) (team, models string) {
	bots := ws.all("bots")
	count := func(n int, one, many string) string {
		if n == 1 {
			return fmt.Sprintf("%d %s", n, one)
		}
		return fmt.Sprintf("%d %s", n, many)
	}
	groups := len(ws.all("rooms"))
	team = fmt.Sprintf("%s, %d Main, %s", count(len(bots), "Bot", "Bots"), len(stringsOf(ws.fields["mainBotIds"])), count(groups, "group chat", "group chats"))
	var list []string
	for _, bot := range bots {
		model := jsTruthyText(bot["model"])
		if model == "" {
			model = jsTruthyText(bot["appliedModel"])
		}
		if model != "" && !slices.Contains(list, model) {
			list = append(list, model)
		}
	}
	return team, strings.Join(list, ", ")
}

// NodeOS is the os fact as Node spells it: platform, kernel release, architecture.
func NodeOS(goos, goarch, release string) string {
	platform := map[string]string{"windows": "win32"}[goos]
	if platform == "" {
		platform = goos
	}
	arch := map[string]string{"amd64": "x64", "386": "ia32"}[goarch]
	if arch == "" {
		arch = goarch
	}
	return strings.Join(slices.DeleteFunc([]string{platform, release, arch}, func(s string) bool { return s == "" }), " ")
}

// plaintextSecretValues are the values a plaintext secrets document holds; an
// encrypted one keeps them out of this process.
func plaintextSecretValues(doc object) []SecretValue {
	if isEncrypted(doc) {
		return nil
	}
	var out []SecretValue
	for _, entry := range objects(doc["secrets"]) {
		if value, ok := entry["value"].(string); ok && str(entry["name"]) != "" {
			out = append(out, SecretValue{Name: str(entry["name"]), Value: value})
		}
	}
	return out
}
