// The memory store adapted from Godbot 0.2.71 core/memory.js and memory-pending.js.
// See THIRD_PARTY_NOTICES.

package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Error codes the tools and the panel route on.
const (
	CodeNoMatch    = "memory/no-match"
	CodeGone       = "memory/bot-gone"
	CodeDenied     = "memory/denied"
	CodeRefused    = "memory/refused"
	CodeFailed     = "memory/failed"
	CodeEmpty      = "memory/empty"
	CodeUnreadable = "memory/unreadable"
	CodePending    = "memory/pending"
	CodeTooLarge   = "memory/too-large"
)

// Error is a memory failure with the code that names it.
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Message }

func fail(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// CodeOf is an error's memory code, or "".
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// Scope names one memory: the team's, a Bot's own, a group chat's or a Bot
// section's.
type Scope struct{ Kind, ID string }

// The scopes.
func Team() Scope              { return Scope{Kind: "team"} }
func Bot(id string) Scope      { return Scope{Kind: "bot", ID: id} }
func Group(id string) Scope    { return Scope{Kind: "group", ID: id} }
func Section(id string) Scope  { return Scope{Kind: "section", ID: id} }
func (s Scope) IsZero() bool   { return s.Kind == "" }
func (s Scope) String() string { return s.Key() }

// Key is how the change log names a scope: team, bot:<id>, group:<id>, section:<id>.
func (s Scope) Key() string {
	if s.Kind == "team" {
		return "team"
	}
	return s.Kind + ":" + s.ID
}

// ParseKey reads a change log scope.
func ParseKey(key string) (Scope, bool) {
	if key == "team" {
		return Team(), true
	}
	kind, id, ok := strings.Cut(key, ":")
	if !ok || id == "" || (kind != "bot" && kind != "group" && kind != "section") {
		return Scope{}, false
	}
	return Scope{Kind: kind, ID: id}, true
}

var safeID = regexp.MustCompile(`^[\w-]{1,128}$`)

// SafeID is a folder name for an id: the id itself, else a hash, so no id can
// leave the folder.
func SafeID(id string) string {
	if safeID.MatchString(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:32]
}

// Actor is who made a change: "user" or a Bot.
type Actor struct {
	ID, Name, Session string
	Auto              bool
}

// User is the user, from the memory panel.
var User = Actor{ID: "user", Name: "user"}

// Row is one row of the change log.
type Row map[string]any

func (r Row) str(key string) string {
	s, _ := r[key].(string)
	return s
}

// Config sets up a Store.
type Config struct {
	Root string
	Now  func() time.Time
	// NewID makes change ids.
	NewID func() string
	// MainLimit is a scope's MEMORY.md size (prefs.memoryLimits, else Limits).
	MainLimit func(Scope) int
	// PrivateJournal is the change log of a private Bot's own memory ("" for the
	// shared log): its before and after text never reach the team-wide log.
	PrivateJournal func(botID string) string
	Warn           func(format string, args ...any)
}

// Store keeps a home's memory files. One change runs at a time.
type Store struct {
	cfg Config
	mu  sync.Mutex

	recentMu sync.Mutex
	recent   []Row
	tails    map[string]bool
}

// New opens the memory under cfg.Root.
func New(cfg Config) *Store {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MainLimit == nil {
		cfg.MainLimit = func(s Scope) int { return DefaultLimit(s) }
	}
	if cfg.Warn == nil {
		cfg.Warn = func(string, ...any) {}
	}
	return &Store{cfg: cfg, tails: map[string]bool{}}
}

// DefaultLimit is a scope's MEMORY.md size without the user's choice.
func DefaultLimit(s Scope) int {
	kind := s.Kind
	if kind == "section" {
		kind = "group"
	}
	return Limits[kind]
}

// Root is the memory folder.
func (s *Store) Root() string { return s.cfg.Root }

// Today is the local day, YYYY-MM-DD.
func (s *Store) Today() string { return s.cfg.Now().Format("2006-01-02") }

func (s *Store) stamp() string { return s.cfg.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// Dir is a scope's folder.
func (s *Store) Dir(scope Scope) string {
	switch scope.Kind {
	case "team":
		return filepath.Join(s.cfg.Root, "team")
	case "section":
		return filepath.Join(s.cfg.Root, "sections", SafeID(scope.ID))
	case "group":
		return filepath.Join(s.cfg.Root, "groups", SafeID(scope.ID))
	}
	return filepath.Join(s.cfg.Root, "bots", SafeID(scope.ID))
}

// MainLimit is a scope's MEMORY.md size.
func (s *Store) MainLimit(scope Scope) int { return s.cfg.MainLimit(scope) }

func unreadable(path string, err error) error {
	return fail(CodeUnreadable, "Memory file %s could not be read (%s). Godbot leaves it as it is; fix or move the file.", path, errName(err))
}

func errName(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// ReadText reads a file; a missing one is empty.
func ReadText(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", unreadable(path, err)
	}
	return string(data), nil
}

// Topics lists a scope's topics by name.
func (s *Store) Topics(scope Scope) ([]string, error) {
	dir := s.Dir(scope)
	names, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, unreadable(dir, err)
	}
	var topics []string
	for _, entry := range names {
		name := entry.Name()
		if strings.HasSuffix(name, ".md") && name != Main && !entry.IsDir() {
			topics = append(topics, strings.TrimSuffix(name, ".md"))
		}
	}
	sort.Strings(topics)
	return topics, nil
}

// Load reads MEMORY.md, then the topics by name.
func (s *Store) Load(scope Scope) ([]File, error) {
	topics, err := s.Topics(scope)
	if err != nil {
		return nil, err
	}
	dir := s.Dir(scope)
	files := make([]File, 0, len(topics)+1)
	for i, topic := range append([]string{""}, topics...) {
		name := Main
		if i > 0 {
			name = topic + ".md"
		}
		path := filepath.Join(dir, name)
		text, err := ReadText(path)
		if err != nil {
			return nil, err
		}
		f := Parse(text)
		f.Topic, f.Name, f.Path, f.Content = topic, name, path, text
		files = append(files, f)
	}
	return files, nil
}

// FileName is how a message names a file.
func FileName(f *File) string {
	if f == nil || f.Topic == "" {
		return Main
	}
	return "topic [[" + f.Topic + "]]"
}

// SizeNote says how full a file is.
func (s *Store) SizeNote(f File, scope Scope) string {
	if f.Topic == "" {
		return fmt.Sprintf("%s: %d of %d characters", Main, BodySize(f), s.MainLimit(scope))
	}
	return fmt.Sprintf("%s: %d of %d characters", f.Name, Length(f.Content), Limits["topic"])
}

// --- publishing a change -------------------------------------------------------------

// step is one file a change writes or removes, relative to the memory folder.
type step struct {
	Action string  `json:"action"`
	Path   string  `json:"path"`
	Text   *string `json:"text,omitempty"`
}

type record struct {
	ID    string `json:"id"`
	Time  string `json:"time"`
	Op    string `json:"op"`
	Scope string `json:"scope"`
	Steps []step `json:"steps"`
	Row   Row    `json:"row"`
}

const pendingFile = "pending.json"
const pendingMax = 1 << 20

func (s *Store) pendingPath() string { return filepath.Join(s.cfg.Root, pendingFile) }

func (s *Store) writeStep(path, text string) step {
	rel, _ := filepath.Rel(s.cfg.Root, path)
	return step{Action: "write", Path: filepath.ToSlash(rel), Text: &text}
}

func (s *Store) removeStep(path string) step {
	rel, _ := filepath.Rel(s.cfg.Root, path)
	return step{Action: "remove", Path: filepath.ToSlash(rel)}
}

func (s *Store) inside(path string) (string, error) {
	base := filepath.Clean(s.cfg.Root)
	full := filepath.Clean(filepath.Join(base, filepath.FromSlash(path)))
	if full != base && !strings.HasPrefix(full, base+string(filepath.Separator)) {
		return "", fmt.Errorf("the path %s is outside the memory folder", path)
	}
	return full, nil
}

// WriteFile writes a file whole, through a temporary file beside it.
func WriteFile(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	base := filepath.Base(path)
	if len(base) > 32 {
		base = base[:32]
	}
	temp, err := os.CreateTemp(filepath.Dir(path), "."+base+".*.tmp")
	if err != nil {
		return err
	}
	if _, err := temp.WriteString(text); err != nil {
		temp.Close()
		os.Remove(temp.Name())
		return err
	}
	if err := temp.Close(); err != nil {
		os.Remove(temp.Name())
		return err
	}
	if err := os.Chmod(temp.Name(), 0o600); err != nil {
		os.Remove(temp.Name())
		return err
	}
	return os.Rename(temp.Name(), path)
}

func (s *Store) apply(steps []step) error {
	for _, st := range steps {
		path, err := s.inside(st.Path)
		if err != nil {
			return err
		}
		if st.Action == "remove" {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			continue
		}
		if st.Text == nil {
			return fmt.Errorf("a write without text")
		}
		if err := WriteFile(path, *st.Text); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) readPending() (*record, error) {
	data, err := os.ReadFile(s.pendingPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fail(CodePending, "%s could not be read (%s)", pendingFile, errName(err))
	}
	if len(data) > pendingMax {
		return nil, fail(CodePending, "%s is larger than a memory change record", pendingFile)
	}
	var rec record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fail(CodePending, "%s is not readable (%s)", pendingFile, err)
	}
	if rec.ID == "" || rec.Op == "" || rec.Scope == "" || len(rec.Steps) == 0 || rec.Row == nil || rec.Row.str("id") == "" {
		return nil, fail(CodePending, "%s is not a memory change record", pendingFile)
	}
	for _, st := range rec.Steps {
		if st.Path == "" || (st.Action == "remove") != (st.Text == nil) || (st.Action != "remove" && st.Action != "write") {
			return nil, fail(CodePending, "%s is not a memory change record", pendingFile)
		}
	}
	return &rec, nil
}

// Pending reports a change waiting to be finished; err when its record is broken.
func (s *Store) Pending() (bool, error) {
	rec, err := s.readPending()
	return rec != nil, err
}

// journalOf is the change log a scope's rows go to.
func (s *Store) journalOf(scopeKey, op string) string {
	if op != "archive" && strings.HasPrefix(scopeKey, "bot:") && s.cfg.PrivateJournal != nil {
		if path := s.cfg.PrivateJournal(strings.TrimPrefix(scopeKey, "bot:")); path != "" {
			return path
		}
	}
	return filepath.Join(s.cfg.Root, "journal.jsonl")
}

func readJournal(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", unreadable(path, err)
	}
	return string(data), nil
}

func journalled(text, id string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if !strings.Contains(line, id) {
			continue
		}
		var row Row
		if json.Unmarshal([]byte(line), &row) == nil && row.str("id") == id {
			return true
		}
	}
	return false
}

// journalRow appends a row once; a half-written last row is kept beside the log
// (journal.torn) and the log cut back to its whole rows.
func (s *Store) journalRow(row Row) error {
	path := s.journalOf(row.str("scope"), row.str("op"))
	text, err := readJournal(path)
	if err != nil {
		return err
	}
	if journalled(text, row.str("id")) {
		return nil
	}
	cut := strings.LastIndex(text, "\n") + 1
	half := text[cut:]
	line, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	s.remember(row)
	appendTo := func(p, data string) error {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.WriteString(data)
		return err
	}
	if half == "" {
		return appendTo(path, string(line)+"\n")
	}
	var whole any
	if json.Unmarshal([]byte(half), &whole) == nil {
		if _, ok := whole.(map[string]any); ok {
			return appendTo(path, "\n"+string(line)+"\n")
		}
	}
	torn := strings.TrimSuffix(path, ".jsonl") + ".torn"
	if err := appendTo(torn, half+"\n"); err != nil {
		return err
	}
	if err := os.Truncate(path, int64(cut)); err != nil {
		return err
	}
	return appendTo(path, string(line)+"\n")
}

// publish writes the record that accepts a change, then its files and its row.
func (s *Store) publish(op string, scope Scope, steps []step, row Row) error {
	id := s.newID()
	at := s.stamp()
	if changes := s.mainChanges(scope, steps, row); changes != nil {
		row["mainChanges"] = changes
	}
	full := Row{"time": at, "id": id}
	for k, v := range row {
		full[k] = v
	}
	rec := record{ID: id, Time: at, Op: op, Scope: scope.Key(), Steps: steps, Row: full}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if len(data) > pendingMax {
		return fail(CodeTooLarge, "The memory change is too large to record (%d of %d bytes). Make the memory file smaller first.", len(data), pendingMax)
	}
	if err := WriteFile(s.pendingPath(), string(data)); err != nil {
		return err
	}
	if err := s.apply(steps); err != nil {
		s.cfg.Warn("godbot: memory change %s is pending: %s", id, err)
		return err
	}
	if err := s.journalRow(full); err != nil {
		s.cfg.Warn("godbot: memory change %s is pending: %s", id, err)
		return err
	}
	if err := os.Remove(s.pendingPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Store) newID() string {
	if s.cfg.NewID != nil {
		return s.cfg.NewID()
	}
	return fmt.Sprintf("%d", s.cfg.Now().UnixNano())
}

// recoverLocked finishes a change an interruption left half done.
func (s *Store) recoverLocked() error {
	rec, err := s.readPending()
	if err != nil || rec == nil {
		return err
	}
	if err := s.apply(rec.Steps); err != nil {
		return err
	}
	if err := s.journalRow(rec.Row); err != nil {
		return err
	}
	if err := os.Remove(s.pendingPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Recover finishes an interrupted change (at the host's start).
func (s *Store) Recover() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recoverLocked()
}

// Settled runs a read after any pending change is finished.
func (s *Store) Settled(read func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.recoverLocked(); err != nil {
		return err
	}
	return read()
}

// mainChanges is what a change did to a scope's MEMORY.md entries, when its row
// alone does not say it (a move, a restore, an overflow).
func (s *Store) mainChanges(scope Scope, steps []step, row Row) []map[string]any {
	path := filepath.Join(s.Dir(scope), Main)
	rel, _ := filepath.Rel(s.cfg.Root, path)
	rel = filepath.ToSlash(rel)
	var last *step
	for i := range steps {
		if steps[i].Path == rel {
			last = &steps[i]
		}
	}
	if last == nil {
		return nil
	}
	byID := func(content string) (map[string][]string, []string) {
		f := Parse(content)
		out := map[string][]string{}
		var order []string
		for _, e := range f.Entries {
			id := EntryID(e)
			if _, ok := out[id]; !ok {
				order = append(order, id)
			}
			out[id] = append(out[id], f.Lines[e.Line])
		}
		return out, order
	}
	beforeText, _ := ReadText(path)
	afterText := ""
	if last.Text != nil {
		afterText = *last.Text
	}
	before, beforeOrder := byID(beforeText)
	after, afterOrder := byID(afterText)
	ids := beforeOrder
	for _, id := range afterOrder {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	var changes []map[string]any
	for _, id := range ids {
		added := slices.Clone(after[id])
		var removed []string
		for _, line := range before[id] {
			if at := slices.Index(added, line); at >= 0 {
				added = slices.Delete(added, at, at+1)
				continue
			}
			removed = append(removed, line)
		}
		for i := 0; i < max(len(removed), len(added)); i++ {
			change := map[string]any{}
			if i < len(removed) {
				change["before"] = removed[i]
			}
			if i < len(added) {
				change["after"] = added[i]
			}
			changes = append(changes, change)
		}
	}
	if changes == nil {
		changes = []map[string]any{}
	}
	op := row.str("op")
	if row.str("file") == Main && (op == "add" || op == "remove" || op == "replace") && len(changes) == 1 {
		b, _ := changes[0]["before"].(string)
		a, _ := changes[0]["after"].(string)
		if b == row.str("before") && a == row.str("after") {
			return nil
		}
	}
	return changes
}

// --- recent changes, for memory updates -------------------------------------------------

const recentMax = 2000
const tailChars = 512 * 1024

func (s *Store) remember(row Row) {
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	for _, known := range s.recent {
		if known.str("id") == row.str("id") {
			return
		}
	}
	s.recent = append(s.recent, row)
	sort.SliceStable(s.recent, func(i, j int) bool { return s.recent[i].str("time") < s.recent[j].str("time") })
	if len(s.recent) > recentMax {
		s.recent = s.recent[len(s.recent)-recentMax:]
	}
}

func (s *Store) readTail(path string) {
	s.recentMu.Lock()
	if s.tails[path] {
		s.recentMu.Unlock()
		return
	}
	s.tails[path] = true
	s.recentMu.Unlock()
	text, err := readJournal(path)
	if err != nil {
		return
	}
	if len(text) > tailChars {
		text = text[len(text)-tailChars:]
	}
	for line := range strings.SplitSeq(text, "\n") {
		var row Row
		if json.Unmarshal([]byte(line), &row) == nil && row.str("id") != "" && row.str("time") != "" {
			s.remember(row)
		}
	}
}

// Recent lists the changes to these scopes after since, oldest first; the private
// logs of the Bots named are read too.
func (s *Store) Recent(keys []string, since string) []Row {
	s.readTail(filepath.Join(s.cfg.Root, "journal.jsonl"))
	for _, key := range keys {
		if strings.HasPrefix(key, "bot:") {
			s.readTail(s.journalOf(key, "read"))
		}
	}
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	var out []Row
	for _, row := range s.recent {
		if row.str("time") > since && slices.Contains(keys, row.str("scope")) {
			out = append(out, row)
		}
	}
	return out
}

// ChangedSince reports a change other than a tidy to a scope after a time.
func (s *Store) ChangedSince(key, since string) bool {
	for _, row := range s.Recent([]string{key}, since) {
		if op := row.str("op"); op != "tidy" && op != "tidy-undo" {
			return true
		}
	}
	return false
}

// --- the log as history ------------------------------------------------------------------

// Rows lists every row of the logs the scopes write to, oldest first.
func (s *Store) Rows(scopes []Scope) ([]Row, error) {
	keys := map[string]bool{}
	var paths []string
	for _, scope := range scopes {
		keys[scope.Key()] = true
		path := s.journalOf(scope.Key(), "restore")
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	var rows []Row
	for _, path := range paths {
		text, err := readJournal(path)
		if err != nil {
			return nil, err
		}
		for line := range strings.SplitSeq(text, "\n") {
			var row Row
			if json.Unmarshal([]byte(line), &row) == nil && row != nil && keys[row.str("scope")] {
				rows = append(rows, row)
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].str("time") < rows[j].str("time") })
	return rows, nil
}

// RowText is the entry text a row's line holds.
func RowText(line string) string {
	text, _, _ := SplitMeta(bulletRE.ReplaceAllString(line, "$1"))
	return text
}

// Stamp is the change log's time of now.
func (s *Store) Stamp() string { return s.stamp() }

// refuse is a change the memory turns down, in words the user reads.
func refuse(message string) error { return &Error{Code: CodeRefused, Message: message} }

func refusef(format string, args ...any) error { return refuse(fmt.Sprintf(format, args...)) }
