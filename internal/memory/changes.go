// Memory changes adapted from Godbot 0.2.71 core/memory.js (addEntry,
// replaceEntry, removeEntry, memoryPin, memoryLayer, memoryMove, memoryRestore).
// See THIRD_PARTY_NOTICES.

package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// Change is one write: what it says, where, by whom. Check runs inside the
// writer's line, after the files are read: a Bot or group deleted while the
// write waited, or a writer that lost its right, refuses it there.
type Change struct {
	Scope  Scope
	Topic  string // where to add, or where to look
	Text   string
	Match  string // the entry replaced or removed
	Meta   []Pair
	Actor  Actor
	Label  string
	Moving bool
	// TopicOnly refuses to replace an entry of MEMORY.md (a team entry that every
	// conversation reads, without always).
	TopicOnly bool
	Check     func() error
}

// Result says what a change did.
type Result struct {
	Changed bool
	File    File
	Line    string // the line written (add, replace) or removed
	Message string
}

func capital(text string) string {
	if text == "" {
		return text
	}
	r := []rune(text)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

type room struct {
	lines  []string
	moved  []string
	steps  []step
	topics []string
}

func overflowName(at int) string {
	if at == 1 {
		return Overflow
	}
	return fmt.Sprintf("%s-%d", Overflow, at)
}

func findTopic(files []File, name string) *File {
	for i := range files {
		if files[i].Topic == name && name != "" {
			return &files[i]
		}
	}
	return nil
}

// placeMoved spreads the moved lines over earlier, earlier-2, … as each fills.
func placeMoved(files []File, moved []string) ([]string, map[string][]string) {
	placed := map[string][]string{}
	var order []string
	at := 1
	size := 0
	if f := findTopic(files, overflowName(at)); f != nil {
		size = Length(f.Content)
	}
	for _, line := range moved {
		for size > 0 && size+Length(line)+1 > Limits["topic"] {
			at++
			size = 0
			if f := findTopic(files, overflowName(at)); f != nil {
				size = Length(f.Content)
			}
		}
		name := overflowName(at)
		if _, ok := placed[name]; !ok {
			order = append(order, name)
		}
		placed[name] = append(placed[name], line)
		size += Length(line) + 1
	}
	return order, placed
}

// makeRoom moves MEMORY.md's oldest entries to [[earlier]] while it is past its
// size; keep is the line this change writes, which does not move.
func (s *Store) makeRoom(files []File, scope Scope, lines []string, keep string) room {
	main := files[0]
	limit := s.MainLimit(scope)
	kept := lines
	var moved []string
	var order []string
	placed := map[string][]string{}
	linked := func() []string {
		out := kept
		for _, name := range order {
			if !slices.Contains(main.Links, name) {
				out = AddLink(out, name)
			}
		}
		return out
	}
	bodyOf := func(lines []string) int { return BodySize(Parse(JoinLines(lines))) }
	grew := bodyOf(lines) > BodySize(main)
	today := s.Today()
	for grew && bodyOf(linked()) > limit {
		parsed := Parse(JoinLines(kept))
		var candidates []Entry
		for _, e := range parsed.Entries {
			if kept[e.Line] != keep && !IsPinned(e) {
				candidates = append(candidates, e)
			}
		}
		if len(candidates) == 0 {
			break
		}
		age := func(e Entry) string {
			if IsExpired(e, today) {
				return ""
			}
			return e.Meta["added"]
		}
		oldest := candidates[0]
		for _, e := range candidates[1:] {
			if age(e) < age(oldest) {
				oldest = e
			}
		}
		moved = append(moved, kept[oldest.Line])
		kept = slices.Delete(slices.Clone(kept), oldest.Line, oldest.Line+1)
		order, placed = placeMoved(files, moved)
	}
	r := room{lines: linked(), moved: moved, topics: order}
	for _, name := range order {
		base := Parse("# " + name + "\n").Lines
		if f := findTopic(files, name); f != nil && len(f.Lines) > 0 {
			base = f.Lines
		}
		for _, line := range placed[name] {
			base = InsertEntry(base, line)
		}
		r.steps = append(r.steps, s.writeStep(filepath.Join(s.Dir(scope), name+".md"), JoinLines(base)))
	}
	return r
}

func movedNote(r room) string {
	if len(r.moved) == 0 {
		return ""
	}
	var names []string
	for _, name := range r.topics {
		names = append(names, "[["+name+"]]")
	}
	what, which := "its oldest entry", "it"
	if len(r.moved) > 1 {
		what, which = fmt.Sprintf("its %d oldest entries", len(r.moved)), "them"
	}
	return fmt.Sprintf(" MEMORY.md was at its size, so %s moved to %s, where recall finds %s.", what, strings.Join(names, ", "), which)
}

func movedRow(r room, row Row) Row {
	if len(r.moved) > 0 {
		row["moved"] = r.moved
		var to []string
		for _, name := range r.topics {
			to = append(to, name+".md")
		}
		row["movedTo"] = to
	}
	return row
}

func actorRow(a Actor, row Row) Row {
	row["actor"], row["actorName"] = a.ID, a.Name
	if a.Auto {
		row["auto"] = true
	}
	if a.Session != "" {
		row["session"] = a.Session
	}
	return row
}

// roomInTopic is the topic an entry goes in: the topic, or its next part when it
// is full; "" when no topic is left and the entry goes to MEMORY.md.
func roomInTopic(files []File, scope Scope, topic string, length int) string {
	if topic == "" {
		return ""
	}
	for at := 1; ; at++ {
		name := topic
		if at > 1 {
			name = fmt.Sprintf("%s-%d", topic, at)
		}
		f := findTopic(files, name)
		if f == nil {
			if scope.Kind != "team" && len(files)-1 >= Limits["topics"] {
				return ""
			}
			return name
		}
		if Length(f.Content)+length+1 <= Limits["topic"] {
			return name
		}
	}
}

func (s *Store) run(c Change, f func() (Result, error)) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.recoverLocked(); err != nil {
		return Result{}, err
	}
	if c.Check != nil {
		if err := c.Check(); err != nil {
			return Result{}, err
		}
	}
	return f()
}

// Add saves an entry (memory.js addEntry). An exact copy changes nothing.
func (s *Store) Add(c Change) (Result, error) {
	return s.run(c, func() (Result, error) { return s.addNow(c) })
}

func (s *Store) addNow(c Change) (Result, error) {
	files, err := s.Load(c.Scope)
	if err != nil {
		return Result{}, err
	}
	entries := All(files)
	id := ""
	for _, p := range c.Meta {
		if p.Key == "id" {
			id = p.Value
		}
	}
	if id == "" {
		var plain []Entry
		for _, e := range entries {
			plain = append(plain, e.Entry)
		}
		id = NewEntryID(plain)
	}
	line := FormatEntry(c.Text, WithID(id, c.Meta))
	for _, e := range entries {
		if Squash(e.Text) != Squash(c.Text) {
			continue
		}
		if c.Moving && (FormatEntry(e.Text, WithID(e.Meta["id"], e.Pairs())) != line || (c.Scope.Kind == "team" && e.File.Topic == "")) {
			return Result{}, errors.New("the destination already has this entry with different details")
		}
		return Result{File: *e.File, Message: fmt.Sprintf("Already in %s (%s): %q. Nothing changed.", c.Label, FileName(e.File), e.Text)}, nil
	}
	if c.Moving {
		for _, e := range entries {
			if EntryID(e.Entry) == id {
				return Result{}, errors.New("the destination already uses this entry id for another entry")
			}
		}
	}
	main := files[0]
	name := roomInTopic(files, c.Scope, c.Topic, Length(line))
	target := &files[0]
	fresh := false
	if name != "" {
		if f := findTopic(files, name); f != nil {
			target = f
		} else {
			fresh = true
			t := Parse("# " + name + "\n")
			t.Topic, t.Name, t.Path = name, name+".md", filepath.Join(s.Dir(c.Scope), name+".md")
			target = &t
		}
	}
	isMain := target.Topic == ""
	base := target.Lines
	if len(base) == 0 {
		if isMain {
			base = Parse(EmptyMain).Lines
		} else {
			base = Parse("# " + name + "\n").Lines
		}
	}
	written := InsertEntry(base, line)
	mainLines := main.Lines
	if len(mainLines) == 0 {
		mainLines = Parse(EmptyMain).Lines
	}
	seen := files
	if !isMain {
		seen = nil
		for _, f := range files {
			if f.Topic != target.Topic {
				seen = append(seen, f)
			}
		}
		t := Parse(JoinLines(written))
		t.Topic, t.Name, t.Path, t.Content = target.Topic, target.Name, target.Path, JoinLines(written)
		seen = append(seen, t)
		slices.SortStableFunc(seen, func(a, b File) int {
			if a.Topic == "" {
				return -1
			}
			if b.Topic == "" {
				return 1
			}
			return strings.Compare(a.Topic, b.Topic)
		})
	}
	var r room
	switch {
	case isMain:
		r = s.makeRoom(seen, c.Scope, written, line)
	case !slices.Contains(main.Links, name):
		r = s.makeRoom(seen, c.Scope, AddLink(mainLines, name), "")
	default:
		r = s.makeRoom(seen, c.Scope, mainLines, "")
	}
	var steps []step
	if isMain {
		steps = append(steps, s.writeStep(main.Path, JoinLines(r.lines)))
	} else {
		steps = append(steps, s.writeStep(target.Path, JoinLines(written)))
		if !slices.Equal(r.lines, mainLines) {
			steps = append(steps, s.writeStep(main.Path, JoinLines(r.lines)))
		}
	}
	steps = append(steps, r.steps...)
	row := movedRow(r, actorRow(c.Actor, Row{"op": "add", "scope": c.Scope.Key(), "file": target.Name, "after": line}))
	if err := s.publish("add", c.Scope, steps, row); err != nil {
		return Result{}, err
	}
	where := Main
	after := r.lines
	if !isMain {
		after = written
		where = "topic [[" + name + "]]"
		if fresh {
			where = "the new topic [[" + name + "]], linked from MEMORY.md"
		}
	}
	shown := Parse(JoinLines(after))
	shown.Topic, shown.Name, shown.Content = target.Topic, target.Name, JoinLines(after)
	return Result{Changed: true, File: *target, Line: line,
		Message: fmt.Sprintf("Saved to %s, in %s (%s).%s", c.Label, where, s.SizeNote(shown, c.Scope), movedNote(r))}, nil
}

// findOne is the one entry a request means; topic narrows where to look.
func findOne(files []File, topic, wanted, label string) (Located, error) {
	pool := files
	if topic != "" {
		pool = nil
		for _, f := range files {
			if f.Topic == topic {
				pool = append(pool, f)
			}
		}
		if len(pool) == 0 {
			return Located{}, fail(CodeNoMatch, "%s has no topic [[%s]].", capital(label), topic)
		}
	}
	found := Match(All(pool), wanted)
	shown := wanted
	if r := []rune(shown); len(r) > 80 {
		shown = string(r[:80])
	}
	in := ""
	if topic != "" {
		in = " (topic [[" + topic + "]])"
	}
	if len(found) == 0 {
		return Located{}, fail(CodeNoMatch, "No entry in %s%s matches %q. recall shows what is saved.", label, in, shown)
	}
	if len(found) > 1 {
		var lines []string
		for i, e := range found {
			if i == 8 {
				break
			}
			lines = append(lines, fmt.Sprintf("- %s (%s)", e.Text, FileName(e.File)))
		}
		return Located{}, fail(CodeNoMatch, "%q matches %d entries in %s; quote more of the one you mean:\n%s", shown, len(found), label, strings.Join(lines, "\n"))
	}
	// The entry's file, by name, from the full list (pool is a copy).
	for i := range files {
		if files[i].Name == found[0].File.Name {
			found[0].File = &files[i]
		}
	}
	return found[0], nil
}

// Replace changes an entry in place (memory.js replaceEntry).
func (s *Store) Replace(c Change) (Result, error) {
	return s.run(c, func() (Result, error) {
		files, err := s.Load(c.Scope)
		if err != nil {
			return Result{}, err
		}
		old, err := findOne(files, c.Topic, c.Match, c.Label)
		if err != nil {
			return Result{}, err
		}
		if c.TopicOnly && old.File.Topic == "" {
			return Result{}, fail(CodeDenied, "Changing a team entry that every conversation reads requires always: true.")
		}
		meta := WithID(EntryID(old.Entry), c.Meta)
		if pin := old.Meta["pinned"]; pin != "" {
			meta = Set(meta, "pinned", pin)
		}
		line := FormatEntry(c.Text, meta)
		lines := slices.Clone(old.File.Lines)
		before := lines[old.Line]
		lines[old.Line] = line
		r := room{lines: lines}
		if old.File.Topic == "" {
			r = s.makeRoom(files, c.Scope, lines, line)
		}
		steps := append([]step{s.writeStep(old.File.Path, JoinLines(r.lines))}, r.steps...)
		row := movedRow(r, actorRow(c.Actor, Row{"op": "replace", "scope": c.Scope.Key(), "file": old.File.Name, "before": before, "after": line}))
		if err := s.publish("replace", c.Scope, steps, row); err != nil {
			return Result{}, err
		}
		return Result{Changed: true, File: *old.File, Line: line,
			Message: fmt.Sprintf("Updated in %s (%s): %q is now %q.%s", c.Label, FileName(old.File), old.Text, c.Text, movedNote(r))}, nil
	})
}

// Remove takes a whole entry out (memory.js removeEntry).
func (s *Store) Remove(c Change) (Result, error) {
	return s.run(c, func() (Result, error) {
		files, err := s.Load(c.Scope)
		if err != nil {
			return Result{}, err
		}
		old, err := findOne(files, c.Topic, c.Match, c.Label)
		if err != nil {
			return Result{}, err
		}
		return s.removeNow(c, files, old)
	})
}

func onlyTitle(lines []string) bool {
	for _, line := range lines {
		if strings.TrimSpace(line) != "" && !headingRE.MatchString(line) {
			return false
		}
	}
	return true
}

func (s *Store) removeNow(c Change, files []File, old Located) (Result, error) {
	before := old.File.Lines[old.Line]
	lines := slices.Delete(slices.Clone(old.File.Lines), old.Line, old.Line+1)
	empty := old.File.Topic != "" && onlyTitle(lines)
	var steps []step
	if empty {
		steps = append(steps, s.removeStep(old.File.Path))
		if main := files[0]; slices.Contains(main.Links, old.File.Topic) {
			steps = append(steps, s.writeStep(main.Path, JoinLines(RemoveLink(main.Lines, old.File.Topic))))
		}
	} else {
		steps = append(steps, s.writeStep(old.File.Path, JoinLines(lines)))
	}
	row := actorRow(c.Actor, Row{"op": "remove", "scope": c.Scope.Key(), "file": old.File.Name, "before": before})
	if empty {
		row["removedTopic"] = true
	}
	if err := s.publish("remove", c.Scope, steps, row); err != nil {
		return Result{}, err
	}
	gone := ""
	if empty {
		gone = fmt.Sprintf(" The topic [[%s]] was empty, so it is gone too.", old.File.Topic)
	}
	return Result{Changed: true, File: *old.File, Line: before,
		Message: fmt.Sprintf("Removed from %s (%s): %q, all of it, so save again with remember any part that is still true. The change log keeps a copy.%s", c.Label, FileName(old.File), old.Text, gone)}, nil
}

// Pin pins an entry, or lets go of it (memory.js memoryPin).
func (s *Store) Pin(c Change, pin bool) error {
	_, err := s.run(c, func() (Result, error) {
		files, err := s.Load(c.Scope)
		if err != nil {
			return Result{}, err
		}
		old, err := findOne(files, c.Topic, c.Match, c.Label)
		if err != nil {
			return Result{}, err
		}
		meta := WithID(EntryID(old.Entry), Without(old.Pairs(), "pinned"))
		if pin {
			meta = append(meta, Pair{"pinned", "user"})
		}
		line := FormatEntry(old.Text, meta)
		lines := slices.Clone(old.File.Lines)
		before := lines[old.Line]
		lines[old.Line] = line
		row := actorRow(c.Actor, Row{"op": "replace", "scope": c.Scope.Key(), "file": old.File.Name, "before": before, "after": line})
		return Result{}, s.publish("replace", c.Scope, []step{s.writeStep(old.File.Path, JoinLines(lines))}, row)
	})
	return err
}

// Layer brings a team entry in front of every Bot (always), or sends it back to
// wait in [[shared]] (memory.js memoryLayer).
func (s *Store) Layer(c Change, always bool) error {
	_, err := s.run(c, func() (Result, error) {
		files, err := s.Load(c.Scope)
		if err != nil {
			return Result{}, err
		}
		old, err := findOne(files, c.Topic, c.Match, c.Label)
		if err != nil {
			return Result{}, err
		}
		if always == (old.File.Topic == "") {
			return Result{}, nil
		}
		line := old.File.Lines[old.Line]
		remaining := slices.Delete(slices.Clone(old.File.Lines), old.Line, old.Line+1)
		main := files[0]
		var steps []step
		to := Main
		if always {
			emptied := onlyTitle(remaining)
			mainBase := main.Lines
			if len(mainBase) == 0 {
				mainBase = Parse(EmptyMain).Lines
			}
			if emptied {
				mainBase = RemoveLink(mainBase, old.File.Topic)
			}
			put := InsertEntry(mainBase, line)
			var seen []File
			for _, f := range files {
				if f.Name == old.File.Name {
					t := Parse(JoinLines(remaining))
					t.Topic, t.Name, t.Path, t.Content = f.Topic, f.Name, f.Path, JoinLines(remaining)
					seen = append(seen, t)
					continue
				}
				seen = append(seen, f)
			}
			r := s.makeRoom(seen, c.Scope, put, line)
			if emptied {
				steps = append(steps, s.removeStep(old.File.Path))
			} else {
				steps = append(steps, s.writeStep(old.File.Path, JoinLines(remaining)))
			}
			steps = append(steps, s.writeStep(main.Path, JoinLines(r.lines)))
			steps = append(steps, r.steps...)
		} else {
			shared := roomInTopic(files, c.Scope, TeamShared, Length(line))
			to = shared + ".md"
			base := Parse("# " + shared + "\n").Lines
			if f := findTopic(files, shared); f != nil && len(f.Lines) > 0 {
				base = f.Lines
			}
			left := remaining
			if !slices.Contains(main.Links, shared) {
				left = AddLink(remaining, shared)
			}
			steps = append(steps, s.writeStep(filepath.Join(s.Dir(c.Scope), to), JoinLines(InsertEntry(base, line))), s.writeStep(main.Path, JoinLines(left)))
		}
		row := actorRow(c.Actor, Row{"op": "move", "scope": c.Scope.Key(), "file": old.File.Name, "to": to, "after": line})
		return Result{}, s.publish("move", c.Scope, steps, row)
	})
	return err
}

// Move takes one entry to another memory, as it is, with its id, end date and
// pin; the new place is written first (memory.js memoryMove). topic nil looks
// in MEMORY.md.
func (s *Store) Move(c Change, to Scope, toLabel string, toCheck func() error) error {
	if to.Key() == c.Scope.Key() {
		return nil
	}
	_, err := s.run(c, func() (Result, error) {
		files, err := s.Load(c.Scope)
		if err != nil {
			return Result{}, err
		}
		var file *File
		for i := range files {
			if files[i].Topic == c.Topic {
				file = &files[i]
			}
		}
		var old *Located
		if file != nil {
			for _, e := range file.Entries {
				if e.Text == c.Text {
					old = &Located{Entry: e, File: file}
					break
				}
			}
		}
		if old == nil {
			return Result{}, fail(CodeNoMatch, "This entry changed or moved. Reload the memory and try again.")
		}
		if toCheck != nil {
			if err := toCheck(); err != nil {
				return Result{}, err
			}
		}
		topic := ""
		if to.Kind == "team" {
			topic = TeamShared
		}
		meta := WithID(EntryID(old.Entry), old.Pairs())
		if _, err := s.addNow(Change{Scope: to, Topic: topic, Text: old.Text, Meta: meta, Actor: c.Actor, Label: toLabel, Moving: true}); err != nil {
			return Result{}, err
		}
		return s.removeNow(c, files, *old)
	})
	return err
}

// HistoryRow is one change the panel lists.
type HistoryRow struct {
	ID       string `json:"id"`
	Time     string `json:"time"`
	Op       string `json:"op"`
	Scope    string `json:"scope"`
	Text     string `json:"text"`
	By       string `json:"by"`
	Restored bool   `json:"restored"`
}

const historyPage = 50

// History lists the entry changes newest first, 50 at a time (memory.js
// memoryHistory); more is the id to page on from, "" at the end.
func (s *Store) History(scopes []Scope, before string) ([]HistoryRow, string, error) {
	var rows []Row
	err := s.Settled(func() error {
		var err error
		rows, err = s.Rows(scopes)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	undone := map[string]bool{}
	for _, row := range rows {
		if id := row.str("restored"); id != "" {
			undone[id] = true
		}
	}
	var newest []Row
	for i := len(rows) - 1; i >= 0; i-- {
		switch rows[i].str("op") {
		case "add", "remove", "replace":
			newest = append(newest, rows[i])
		}
	}
	slice := newest
	if before != "" {
		slice = nil
		for i, row := range newest {
			if row.str("id") == before {
				slice = newest[i+1:]
				break
			}
		}
	}
	page := slice
	if len(page) > historyPage {
		page = page[:historyPage]
	}
	out := make([]HistoryRow, 0, len(page))
	for _, row := range page {
		scope := "own"
		switch key := row.str("scope"); {
		case key == "team":
			scope = "team"
		case strings.HasPrefix(key, "group:"):
			scope = "group"
		case strings.HasPrefix(key, "section:"):
			scope = "section"
		}
		line := row.str("after")
		if row.str("op") == "remove" {
			line = row.str("before")
		}
		by := row.str("actorName")
		if by == "" {
			by = row.str("actor")
		}
		if row.str("actor") == "user" {
			by = "user"
		}
		out = append(out, HistoryRow{ID: row.str("id"), Time: row.str("time"), Op: row.str("op"), Scope: scope, Text: RowText(line), By: by, Restored: undone[row.str("id")]})
	}
	more := ""
	if len(slice) > historyPage {
		more = page[len(page)-1].str("id")
	}
	return out, more, nil
}

func entryLine(line string) bool {
	return line != "" && !strings.ContainsAny(line, "\r\n") && bulletRE.MatchString(line) && strings.TrimSpace(bulletRE.FindStringSubmatch(line)[1]) != ""
}

func flatFile(name string) bool {
	if name == Main {
		return true
	}
	if !strings.HasSuffix(name, ".md") || strings.ContainsAny(name, "/\\:") {
		return false
	}
	for _, r := range name {
		if r < ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

func exactLines(f *File, line string) []Entry {
	var out []Entry
	for _, e := range f.Entries {
		if f.Lines[e.Line] == line {
			out = append(out, e)
		}
	}
	return out
}

// Restore undoes one change of the log with its inverse (memory.js
// memoryRestore). problem checks a line going back as a new entry is checked;
// check is the scope's writability.
func (s *Store) Restore(scopes []Scope, id string, label func(Scope) string, problem func(string) string, check func(Scope) error) error {
	if id == "" {
		return errors.New("give the change log id of the change to restore")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.recoverLocked(); err != nil {
		return err
	}
	rows, err := s.Rows(scopes)
	if err != nil {
		return err
	}
	var row Row
	for _, r := range rows {
		if r.str("id") == id {
			row = r
		}
	}
	if row == nil {
		return refuse("That change is not in the change log of this memory.")
	}
	for _, r := range rows {
		if r.str("restored") == id {
			return refuse("That change is already restored.")
		}
	}
	scope, ok := ParseKey(row.str("scope"))
	if !ok || !flatFile(row.str("file")) {
		return refuse("That change is not a change that can be restored.")
	}
	op := row.str("op")
	if op == "archive" {
		return refuse("An archived memory cannot be restored from the change log.")
	}
	if op != "add" && op != "remove" && op != "replace" {
		return refuse("That change is not a change that can be restored.")
	}
	if check != nil {
		if err := check(scope); err != nil {
			return err
		}
	}
	name := label(scope)
	files, err := s.Load(scope)
	if err != nil {
		return err
	}
	var target *File
	for i := range files {
		if files[i].Name == row.str("file") {
			target = &files[i]
		}
	}
	base := actorRow(User, Row{"scope": scope.Key(), "file": row.str("file"), "restored": id})
	after, hasAfter := row["after"].(string)
	before := row.str("before")
	main := files[0]
	switch op {
	case "add":
		if target == nil || !hasAfter {
			return fail(CodeNoMatch, "The entry the change added is not where the change log left it; it may have changed or been removed since.")
		}
		found := exactLines(target, after)
		if len(found) == 0 {
			return fail(CodeNoMatch, "The entry the change added is no longer in %s; it may have changed or been removed since.", name)
		}
		if len(found) > 1 {
			return fail(CodeNoMatch, "The line the change added is in %s more than once; restore it by hand so the wrong one is not removed.", name)
		}
		if LooksSecret(after) {
			return refuse("The entry the change added cannot be taken out: it looks like a key, token, password, or ID number, which memory never keeps.")
		}
		lines := slices.Delete(slices.Clone(target.Lines), found[0].Line, found[0].Line+1)
		empty := target.Topic != "" && onlyTitle(lines)
		var steps []step
		if empty {
			steps = append(steps, s.removeStep(target.Path))
			if slices.Contains(main.Links, target.Topic) {
				steps = append(steps, s.writeStep(main.Path, JoinLines(RemoveLink(main.Lines, target.Topic))))
			}
		} else {
			steps = append(steps, s.writeStep(target.Path, JoinLines(lines)))
		}
		base["op"], base["before"] = "remove", after
		if empty {
			base["removedTopic"] = true
		}
		return s.publish("remove", scope, steps, base)
	case "remove":
		if !entryLine(before) {
			return refuse("That change is not a change that can be restored.")
		}
		if LooksSecret(before) {
			return refuse("The entry the change removed cannot be put back: it looks like a key, token, password, or ID number, which memory never keeps.")
		}
		back := RowText(before)
		if p := problem(back); p != "" {
			return refusef("The entry the change removed cannot be put back: %s", p)
		}
		for _, e := range Match(All(files), back) {
			if Squash(e.Text) == Squash(back) {
				return fail(CodeNoMatch, "The entry the change removed is already in %s (%s); there is nothing to restore.", name, FileName(e.File))
			}
		}
		file := target
		if file == nil {
			if _, err := os.Stat(filepath.Join(s.Dir(scope), row.str("file"))); err == nil || !errors.Is(err, fs.ErrNotExist) {
				for i := range files {
					if strings.EqualFold(files[i].Name, row.str("file")) {
						file = &files[i]
					}
				}
				if file == nil {
					return fail(CodeNoMatch, "A file named %s is already in %s; the entry the change took out can be restored by hand.", row.str("file"), name)
				}
			} else {
				topic := ""
				if row["removedTopic"] == true && row.str("file") != Main {
					topic = strings.TrimSuffix(row.str("file"), ".md")
				}
				if topic == "" {
					return fail(CodeNoMatch, "The file the change took the entry from is gone; restore it by hand.")
				}
				if LooksSecret(topic) {
					return refuse("The topic the change removed cannot be put back: its name looks like a key, token, password, or ID number, which memory never keeps.")
				}
				t := Parse("# " + topic + "\n")
				t.Topic, t.Name, t.Path = topic, row.str("file"), filepath.Join(s.Dir(scope), row.str("file"))
				file = &t
			}
		}
		lines := file.Lines
		if len(lines) == 0 {
			lines = Parse("# " + file.Topic + "\n").Lines
		}
		put := InsertEntry(lines, before)
		isMain := file.Topic == ""
		var r room
		switch {
		case isMain:
			r = s.makeRoom(files, scope, put, before)
		case !slices.Contains(main.Links, file.Topic):
			r = s.makeRoom(files, scope, AddLink(main.Lines, file.Topic), "")
		default:
			r = s.makeRoom(files, scope, main.Lines, "")
		}
		var steps []step
		if !isMain {
			steps = append(steps, s.writeStep(file.Path, JoinLines(put)))
		}
		if isMain || !slices.Equal(r.lines, main.Lines) {
			steps = append(steps, s.writeStep(main.Path, JoinLines(r.lines)))
		}
		steps = append(steps, r.steps...)
		base["op"], base["file"], base["after"] = "add", file.Name, before
		return s.publish("add", scope, steps, movedRow(r, base))
	}
	// replace: the recorded after-line goes back to before.
	if !entryLine(before) {
		return refuse("That change is not a change that can be restored.")
	}
	if LooksSecret(before) {
		return refuse("The entry the change changed cannot be put back: it looks like a key, token, password, or ID number, which memory never keeps.")
	}
	if target == nil || !hasAfter {
		return fail(CodeNoMatch, "The entry the change changed is not where the change log left it; it may have changed or been removed since.")
	}
	found := exactLines(target, after)
	if len(found) == 0 {
		return fail(CodeNoMatch, "The entry the change changed is no longer in %s; it may have changed or been removed since.", name)
	}
	if len(found) > 1 {
		return fail(CodeNoMatch, "The line the change changed is in %s more than once; restore it by hand so the wrong one is not changed.", name)
	}
	back := RowText(before)
	if p := problem(back); p != "" {
		return refusef("The entry the change changed cannot be put back: %s", p)
	}
	for _, e := range Match(All(files), back) {
		if Squash(e.Text) == Squash(back) && !(e.File.Name == target.Name && e.Line == found[0].Line) {
			return fail(CodeNoMatch, "The entry the change changed is already in %s (%s); there is nothing to restore.", name, FileName(e.File))
		}
	}
	if LooksSecret(after) {
		return refuse("The entry the change wrote cannot be taken out: it looks like a key, token, password, or ID number, which memory never keeps.")
	}
	lines := slices.Clone(target.Lines)
	lines[found[0].Line] = before
	r := room{lines: lines}
	if target.Topic == "" {
		r = s.makeRoom(files, scope, lines, before)
	}
	base["op"], base["before"], base["after"] = "replace", after, before
	return s.publish("replace", scope, append([]step{s.writeStep(target.Path, JoinLines(r.lines))}, r.steps...), movedRow(r, base))
}

// Archive moves a deleted Bot's or group's memory folder to archive/, whole.
func (s *Store) Archive(scope Scope, name string, row Row) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.recoverLocked(); err != nil {
		return "", err
	}
	dir := s.Dir(scope)
	if _, err := os.Stat(dir); err != nil {
		return "", nil
	}
	dest := filepath.Join(s.cfg.Root, "archive", name)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return "", err
	}
	if err := os.Rename(dir, dest); err != nil {
		return "", err
	}
	full := Row{"id": s.newID(), "time": s.stamp(), "op": "archive", "scope": scope.Key(), "actor": "user", "actorName": "user", "to": "archive/" + name}
	for k, v := range row {
		full[k] = v
	}
	if err := s.journalRow(full); err != nil {
		s.cfg.Warn("godbot: archive of memory %s not logged: %s", scope.Key(), err)
	}
	return dest, nil
}
