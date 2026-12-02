// Memory entries and files adapted from Godbot 0.2.71 core/memory-entries.js and
// memory-search.js. See THIRD_PARTY_NOTICES.

// Package memory is a Godbot memory library (plan step P4.2): Markdown files in
// the Agent Memory Repo format, one folder per scope (a Bot's own memory, the
// team's, a group chat's, a Bot section's) under <home>/memory. An entry is one
// bullet ending in [key: value; …] metadata; MEMORY.md is what every
// conversation reads, topics hold the rest. Every change is published through a
// pending record (pending.json) and a row in the change log (journal.jsonl),
// so an interrupted change is finished at the next start and any change can be
// undone from the log. The file formats are the JavaScript host's.
package memory

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
)

// Limits are core/memory-entries.js MEMORY_LIMITS, in characters of entry text:
// metadata does not count.
var Limits = map[string]int{"entry": 300, "group": 12000, "bot": 8000, "team": 4000, "topic": 16000, "topics": 40}

// WindowShare is what one MEMORY.md may take of a model's window.
const WindowShare = 0.02

const (
	// Main is the file every conversation reads.
	Main = "MEMORY.md"
	// TeamShared is the topic where the team's entries wait for whoever needs them.
	TeamShared = "shared"
	// EmptyMain is a fresh MEMORY.md.
	EmptyMain = "# Memory\n\n## Index\n"
	// Overflow is where MEMORY.md's oldest entries go when it is at its size.
	Overflow = "earlier"
)

var (
	headingRE = regexp.MustCompile(`^#{1,6}\s`)
	indexRE   = regexp.MustCompile(`(?i)^##\s+index\s*$`)
	bulletRE  = regexp.MustCompile(`^\s*[-*]\s+(.*)$`)
	metaRE    = regexp.MustCompile(`\s*\[([A-Za-z][\w-]*:[^\];]*(?:;\s*[A-Za-z][\w-]*:[^\];]*)*)\]\s*$`)
	linkRE    = regexp.MustCompile(`\[\[([^\]]+)\]\]`)
	linkLine  = regexp.MustCompile(`^\s*[-*]\s+\[\[([^\]]+)\]\]\s*$`)
	dayRE     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	addedDay  = regexp.MustCompile(`^\d{4}-(\d{2}-\d{2})$`)
	spaces    = regexp.MustCompile(`\s+`)
	bullets   = regexp.MustCompile(`^(?:[-*•]\s+)+`)
	metaBad   = regexp.MustCompile(`[;\[\]\n]`)
	topicName = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}_-]{0,47}$`)
	shortID   = regexp.MustCompile(`^[0-9a-f]{4}$`)
	latin     = regexp.MustCompile(`[a-z0-9]{3,}`)
	hanRun    = regexp.MustCompile(`[\x{4e00}-\x{9fff}]{2,}`)
	aboutRE   = regexp.MustCompile(`^>\s*\S`)
)

// Pair is one metadata key and value, in written order.
type Pair struct{ Key, Value string }

// Entry is one bullet outside the Index.
type Entry struct {
	Line int
	Text string
	Meta map[string]string
	Keys []string // metadata keys in written order
}

// Pairs is the entry's metadata in written order.
func (e Entry) Pairs() []Pair {
	out := make([]Pair, 0, len(e.Keys))
	for _, key := range e.Keys {
		out = append(out, Pair{key, e.Meta[key]})
	}
	return out
}

// File is a parsed memory file.
type File struct {
	Topic   string // "" for MEMORY.md
	Name    string // MEMORY.md or <topic>.md
	Path    string
	Content string
	Lines   []string
	Entries []Entry
	Links   []string
}

// Length is a string's length as JavaScript counts it (UTF-16 code units).
func Length(text string) int { return len(utf16.Encode([]rune(text))) }

// SplitMeta is memory-entries.js splitMeta.
func SplitMeta(body string) (string, map[string]string, []string) {
	at := metaRE.FindStringSubmatchIndex(body)
	if at == nil {
		return strings.TrimSpace(body), map[string]string{}, nil
	}
	meta := map[string]string{}
	var keys []string
	for pair := range strings.SplitSeq(body[at[2]:at[3]], ";") {
		key, value, _ := strings.Cut(pair, ":")
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" {
			continue
		}
		if _, seen := meta[key]; !seen {
			keys = append(keys, key)
		}
		meta[key] = strings.TrimSpace(value)
	}
	return strings.TrimSpace(body[:at[0]]), meta, keys
}

// Parse is memory-entries.js parseMemory: bullets outside `## Index` are entries;
// the Index holds [[links]]; other lines are kept as they are.
func Parse(content string) File {
	content = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(content)
	lines := strings.Split(content, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	f := File{Content: content, Lines: lines}
	inIndex := false
	for i, line := range lines {
		if headingRE.MatchString(line) {
			inIndex = indexRE.MatchString(strings.TrimSpace(line))
			continue
		}
		m := bulletRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if inIndex {
			for _, link := range linkRE.FindAllStringSubmatch(m[1], -1) {
				f.Links = append(f.Links, strings.TrimSpace(link[1]))
			}
			continue
		}
		text, meta, keys := SplitMeta(m[1])
		if text != "" {
			f.Entries = append(f.Entries, Entry{Line: i, Text: text, Meta: meta, Keys: keys})
		}
	}
	return f
}

// Squash folds spaces and case, the way entries are compared.
func Squash(text string) string {
	return strings.ToLower(strings.TrimSpace(spaces.ReplaceAllString(text, " ")))
}

// EntryID is an entry's short id: its own, or one its text gives it.
func EntryID(e Entry) string {
	if id := e.Meta["id"]; id != "" {
		return id
	}
	sum := sha256.Sum256([]byte(Squash(e.Text)))
	return hex.EncodeToString(sum[:])[:4]
}

// NewEntryID is an id no entry has.
func NewEntryID(entries []Entry) string {
	taken := map[string]bool{}
	for _, e := range entries {
		taken[EntryID(e)] = true
	}
	for {
		var b [2]byte
		_, _ = rand.Read(b[:])
		if id := hex.EncodeToString(b[:]); !taken[id] {
			return id
		}
	}
}

// BodySize is the characters of entry text a file holds.
func BodySize(f File) int {
	n := 0
	for _, e := range f.Entries {
		n += Length(e.Text)
	}
	return n
}

// FormatEntry is memory-entries.js formatEntry.
func FormatEntry(text string, meta []Pair) string {
	var pairs []string
	for _, p := range meta {
		value := strings.TrimSpace(spaces.ReplaceAllString(metaBad.ReplaceAllString(p.Value, " "), " "))
		if value != "" {
			pairs = append(pairs, p.Key+": "+value)
		}
	}
	if len(pairs) == 0 {
		return "- " + text
	}
	return "- " + text + " [" + strings.Join(pairs, "; ") + "]"
}

// WithID puts id first in a metadata list, replacing any id there.
func WithID(id string, meta []Pair) []Pair {
	out := []Pair{{"id", id}}
	for _, p := range meta {
		if p.Key != "id" {
			out = append(out, p)
		}
	}
	return out
}

// Set returns meta with key set to value (appended when new).
func Set(meta []Pair, key, value string) []Pair {
	out := slices.Clone(meta)
	for i, p := range out {
		if p.Key == key {
			out[i].Value = value
			return out
		}
	}
	return append(out, Pair{key, value})
}

// Without returns meta without key.
func Without(meta []Pair, key string) []Pair {
	var out []Pair
	for _, p := range meta {
		if p.Key != key {
			out = append(out, p)
		}
	}
	return out
}

// PromptEntry is how a prompt shows an entry: its id and the day it was saved.
func PromptEntry(e Entry) string {
	parts := []string{EntryID(e)}
	if m := addedDay.FindStringSubmatch(e.Meta["added"]); m != nil {
		parts = append(parts, m[1])
	}
	return "- " + e.Text + " [" + strings.Join(parts, " · ") + "]"
}

// IsPinned reports an entry the user pinned.
func IsPinned(e Entry) bool { return e.Meta["pinned"] != "" }

// IsExpired reports an entry whose until day has passed.
func IsExpired(e Entry, today string) bool {
	until := e.Meta["until"]
	return dayRE.MatchString(until) && until < today
}

// CleanDay is a YYYY-MM-DD day, or "".
func CleanDay(raw string) string {
	raw = strings.TrimSpace(raw)
	if dayRE.MatchString(raw) {
		return raw
	}
	return ""
}

// CleanEntry is one line without a bullet or metadata of its own.
func CleanEntry(raw string) string {
	line := strings.TrimSpace(spaces.ReplaceAllString(raw, " "))
	line = bullets.ReplaceAllString(line, "")
	text, _, _ := SplitMeta(line)
	return text
}

// CleanTopic is a topic's file name, or "" when raw cannot be one.
func CleanTopic(raw string) string {
	name := strings.TrimSpace(raw)
	name = strings.TrimPrefix(name, "[[")
	name = strings.TrimSuffix(name, "]]")
	if strings.HasSuffix(strings.ToLower(name), ".md") {
		name = name[:len(name)-3]
	}
	name = spaces.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-")
	if !topicName.MatchString(name) || name == "memory" {
		return ""
	}
	return name
}

// TopicAbout is a topic's navigation note (its first > line).
func TopicAbout(f File) string {
	for _, line := range f.Lines {
		if aboutRE.MatchString(line) {
			note := strings.TrimSpace(strings.TrimPrefix(strings.TrimLeft(line, " "), ">"))
			if r := []rune(note); len(r) > 60 {
				return string(r[:60]) + "…"
			}
			return note
		}
	}
	return ""
}

// JoinLines is a file's text from its lines.
func JoinLines(lines []string) string { return strings.Join(lines, "\n") + "\n" }

// InsertEntry puts a line after the last entry above `## Index`, or at the end.
func InsertEntry(lines []string, line string) []string {
	end := len(lines)
	for i, item := range lines {
		if indexRE.MatchString(strings.TrimSpace(item)) {
			end = i
			break
		}
	}
	at := end
	for at > 0 && strings.TrimSpace(lines[at-1]) == "" {
		at--
	}
	head := slices.Clone(lines[:at])
	if len(head) > 0 && headingRE.MatchString(head[len(head)-1]) {
		head = append(head, "")
	}
	tail := lines[end:]
	out := append(head, line)
	if len(tail) > 0 {
		out = append(out, "")
		out = append(out, tail...)
	}
	return out
}

// AddLink lists a topic in the Index.
func AddLink(lines []string, topic string) []string {
	next := slices.Clone(lines)
	index := -1
	for i, item := range next {
		if indexRE.MatchString(strings.TrimSpace(item)) {
			index = i
			break
		}
	}
	if index == -1 {
		if len(next) > 0 {
			next = append(next, "")
		}
		next = append(next, "## Index")
		index = len(next) - 1
	}
	end := len(next)
	for i := index + 1; i < len(next); i++ {
		if headingRE.MatchString(next[i]) {
			end = i
			break
		}
	}
	at := end
	for at > index+1 && strings.TrimSpace(next[at-1]) == "" {
		at--
	}
	return slices.Insert(next, at, "- [["+topic+"]]")
}

// RemoveLink takes a topic out of the Index.
func RemoveLink(lines []string, topic string) []string {
	var out []string
	for _, line := range lines {
		if m := linkLine.FindStringSubmatch(line); m != nil && strings.TrimSpace(m[1]) == topic {
			continue
		}
		out = append(out, line)
	}
	return out
}

// Located is an entry with the file it is in.
type Located struct {
	Entry
	File *File
	Tag  string
}

// All lists every entry of the files, with its file.
func All(files []File) []Located {
	var out []Located
	for i := range files {
		for _, e := range files[i].Entries {
			out = append(out, Located{Entry: e, File: &files[i]})
		}
	}
	return out
}

// Match is memory-entries.js matchEntries: the entry with that id or exact text,
// else every entry that contains it.
func Match(entries []Located, wanted string) []Located {
	key := Squash(CleanEntry(wanted))
	if key == "" {
		return nil
	}
	for _, e := range entries {
		if e.Meta["id"] == key || (shortID.MatchString(key) && EntryID(e.Entry) == key) {
			return []Located{e}
		}
	}
	for _, e := range entries {
		if Squash(e.Text) == key {
			return []Located{e}
		}
	}
	var out []Located
	for _, e := range entries {
		if strings.Contains(Squash(e.Text), key) {
			out = append(out, e)
		}
	}
	return out
}

// WordsOf is the words compared: Latin words of three letters or more, and pairs
// of Han characters.
func WordsOf(text string) map[string]bool {
	lower := Squash(text)
	words := map[string]bool{}
	for _, w := range latin.FindAllString(lower, -1) {
		words[w] = true
	}
	for _, run := range hanRun.FindAllString(lower, -1) {
		r := []rune(run)
		for i := 0; i+1 < len(r); i++ {
			words[string(r[i:i+2])] = true
		}
	}
	return words
}

// Ranked is a scored entry.
type Ranked struct {
	Entry  Located
	Score  float64
	Hits   int
	Covers float64
}

// Rank is memory-search.js rankEntries (BM25 over the entries' words).
func Rank(entries []Located, query string) []Ranked {
	asked := WordsOf(query)
	if len(asked) == 0 {
		return nil
	}
	type doc struct {
		entry Located
		words map[string]bool
	}
	docs := make([]doc, 0, len(entries))
	total := 0
	for _, e := range entries {
		topic := ""
		if e.File != nil {
			topic = e.File.Topic
		}
		d := doc{e, WordsOf(e.Text + " " + topic)}
		total += len(d.words)
		docs = append(docs, d)
	}
	average := float64(total) / math.Max(float64(len(docs)), 1)
	seenIn := map[string]int{}
	for _, d := range docs {
		for w := range d.words {
			if asked[w] {
				seenIn[w]++
			}
		}
	}
	const k1, b = 1.2, 0.75
	idf := func(w string) float64 {
		n := float64(seenIn[w])
		return math.Log(1 + (float64(len(docs))-n+0.5)/(n+0.5))
	}
	var out []Ranked
	for _, d := range docs {
		var hits []string
		for w := range d.words {
			if asked[w] {
				hits = append(hits, w)
			}
		}
		if len(hits) == 0 {
			continue
		}
		norm := k1 * (1 - b + b*float64(len(d.words))/math.Max(average, 1))
		score := 0.0
		for _, w := range hits {
			score += idf(w) * (k1 + 1) / (1 + norm)
		}
		out = append(out, Ranked{Entry: d.entry, Score: score, Hits: len(hits), Covers: float64(len(hits)) / float64(len(d.words))})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out
}

// PickRecalled keeps what shares enough with what was said.
func PickRecalled(ranked []Ranked, max int) []Ranked {
	var out []Ranked
	for _, hit := range ranked {
		if hit.Hits >= 2 && hit.Covers >= 0.3 {
			out = append(out, hit)
			if len(out) == max {
				break
			}
		}
	}
	return out
}

// FitWindow is memory-entries.js fitWindow: the entries a window has room for,
// newest and pinned kept, shown in their own order. tokens < 0 keeps all.
func FitWindow(entries []Entry, tokens int, measure func(string) int) ([]Entry, int) {
	if tokens < 0 {
		return entries, 0
	}
	order := make([]int, len(entries))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := entries[order[i]], entries[order[j]]
		if IsPinned(a) != IsPinned(b) {
			return IsPinned(a)
		}
		if a.Meta["added"] != b.Meta["added"] {
			return a.Meta["added"] > b.Meta["added"]
		}
		return order[i] > order[j]
	})
	kept := map[int]bool{}
	used := 0
	for _, i := range order {
		cost := measure(PromptEntry(entries[i]))
		if used+cost > tokens {
			continue
		}
		used += cost
		kept[i] = true
	}
	var shown []Entry
	for i, e := range entries {
		if kept[i] {
			shown = append(shown, e)
		}
	}
	return shown, len(entries) - len(kept)
}

// EstimateTokens is text.js estimateTokens, an upper bound: a CJK character is
// about one token, other text about a third.
func EstimateTokens(text string) int {
	tokens := 0.0
	for _, r := range text {
		if r > 0x2e7f {
			tokens++
		} else {
			tokens += 0.34
		}
	}
	return int(math.Ceil(tokens))
}
