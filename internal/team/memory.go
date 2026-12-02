package team

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"gopkg.in/yaml.v3"
)

var memoryLimits = object{"entry": 300, "group": 12000, "bot": 8000, "team": 4000, "topic": 16000, "topics": 40}

var (
	memoryHeading = regexp.MustCompile(`^#{1,6}\s`)
	memoryIndex   = regexp.MustCompile(`(?i)^##\s+index\s*$`)
	memoryBullet  = regexp.MustCompile(`^\s*[-*]\s+(.*)$`)
	memoryMeta    = regexp.MustCompile(`\s*\[([A-Za-z][\w-]*:[^\];]*(?:;\s*[A-Za-z][\w-]*:[^\];]*)*)\]\s*$`)
	memoryDay     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	skillName     = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

type memoryScope struct {
	tag string
	key string
	dir string
}

func scopeFor(tag, kind, id string) memoryScope {
	dir := "memory/" + kind
	key := "team"
	if kind != "team" {
		dir += "s/" + safeLedgerName(id, 128)
		key = kind + ":" + id
	}
	return memoryScope{tag, key, dir}
}

func memoryEntries(content string, scope string, topic any, today string) ([]object, []string, int) {
	rows, lines := []object{}, []string{}
	size := 0
	inIndex := false
	content = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(content)
	for line := range strings.SplitSeq(content, "\n") {
		if memoryHeading.MatchString(line) {
			inIndex = memoryIndex.MatchString(strings.TrimSpace(line))
			continue
		}
		match := memoryBullet.FindStringSubmatch(line)
		if inIndex || match == nil {
			continue
		}
		text := match[1]
		meta := map[string]string{}
		at := memoryMeta.FindStringSubmatchIndex(text)
		if at != nil {
			for part := range strings.SplitSeq(text[at[2]:at[3]], ";") {
				key, value, _ := strings.Cut(part, ":")
				meta[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
			}
			text = text[:at[0]]
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		id := meta["id"]
		if id == "" {
			hash := sha256.Sum256([]byte(strings.ToLower(strings.Join(strings.Fields(text), " "))))
			id = hex.EncodeToString(hash[:2])
		}
		row := object{"scope": scope, "topic": topic, "text": text, "id": id,
			"pinned": meta["pinned"] != "", "expired": memoryDay.MatchString(meta["until"]) && meta["until"] < today}
		for _, k := range []string{"added", "by", "source", "until"} {
			var value any
			if field, present := meta[k]; present {
				value = field
			}
			row[k] = value
		}
		rows = append(rows, row)
		size += len(utf16.Encode([]rune(text)))
		prefix := "- "
		if name := str(topic); name != "" {
			prefix += "[[" + name + "]] "
		}
		lines = append(lines, prefix+text)
	}
	return rows, lines, size
}

func (v *readView) treeNames(path string) ([]fs.DirEntry, error) {
	if v.home == nil {
		return nil, nil
	}
	entries, err := fs.ReadDir(v.home.FS(), path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

func readMemoryScope(v *readView, scope memoryScope, today string) ([]object, []string, int, error) {
	names, err := v.treeNames(scope.dir)
	if err != nil {
		return nil, nil, 0, err
	}
	topics := []string{}
	for _, entry := range names {
		name := entry.Name()
		if strings.HasSuffix(name, ".md") && name != "MEMORY.md" {
			topics = append(topics, strings.TrimSuffix(name, ".md"))
		}
	}
	slices.Sort(topics)
	entries, lines, size := []object{}, []string{}, 0
	for i, name := range append([]string{"MEMORY"}, topics...) {
		raw, err := v.file(scope.dir+"/"+name+".md", 4<<20)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, 0, err
		}
		var topic any
		if i > 0 {
			topic = name
		}
		found, text, count := memoryEntries(string(raw), scope.tag, topic, today)
		entries = append(entries, found...)
		lines = append(lines, text...)
		if i == 0 {
			size = count
		}
	}
	return entries, lines, size, nil
}

func (s *Service) memory(v *readView, body object) Reply {
	ws := v.workspace()
	id := str(body["botId"])
	result := object{"botId": id}
	scopes := []memoryScope{scopeFor("own", "bot", id), scopeFor("team", "team", "")}
	switch {
	case body["sectionId"] != nil:
		id = str(body["sectionId"])
		if !slices.ContainsFunc(objects(ws.fields["sections"]), func(section object) bool { return str(section["id"]) == id }) {
			return Failure("bot/refused", "Unknown section")
		}
		result = object{"sectionId": id}
		scopes = []memoryScope{scopeFor("section", "section", id)}
	case body["roomId"] != nil:
		id = str(body["roomId"])
		if ws.entity("rooms", id) == nil {
			return Failure("bot/refused", "Unknown group chat")
		}
		result = object{"roomId": id}
		scopes = []memoryScope{scopeFor("group", "group", id)}
	case ws.entity("bots", id) == nil:
		return Failure("bot/refused", "Unknown Bot")
	}
	entries := []object{}
	limits, sizes, keys := clone(memoryLimits), object{}, object{}
	prefs := obj(obj(ws.fields["prefs"])["memoryLimits"])
	if result["sectionId"] != nil {
		limits = object{"entry": memoryLimits["entry"]}
	}
	for kind := range memoryLimits {
		if n, ok := integer(prefs[kind]); ok && limits[kind] != nil {
			limits[kind] = n
		}
	}
	today := s.config.Now().Format("2006-01-02")
	input := []any{"the language most entries are written in"}
	var tidy object
	for _, scope := range scopes {
		found, lines, size, err := readMemoryScope(v, scope, today)
		if err != nil {
			return Failure("memory/unreadable", "Memory data could not be read.")
		}
		input = append(input, lines)
		entries = append(entries, found...)
		sizes[scope.tag], keys[scope.tag] = size, scope.key
		kind := scope.tag
		switch kind {
		case "own":
			kind = "bot"
		case "section":
			kind = "group"
		}
		limits[scope.tag] = nonNull(prefs[kind], memoryLimits[kind])
		raw, _ := v.file(scope.dir+"/tidied.json", 4<<20)
		var done object
		if decodeStored(string(raw), &done) == nil && done["batch"] != nil && (tidy == nil || str(done["time"]) > str(tidy["at"])) {
			tidy = selectKeys(done, "batch", "merged", "moved", "retired")
			tidy["scope"], tidy["at"], tidy["items"] = scope.tag, done["time"], nonNull(done["items"], []any{})
		}
	}
	result["entries"], result["sizes"], result["limits"] = entries, sizes, limits
	if result["sectionId"] != nil {
		return Success(result)
	}
	saved, _ := v.file("memory/summaries/"+safeLedgerName(id, 128)+".json", 4<<20)
	var memo object
	var summary any
	fresh := len(entries) == 0
	if !fresh && decodeStored(string(saved), &memo) == nil && str(memo["hash"]) != "" && str(memo["text"]) != "" {
		summary = selectKeys(memo, "text", "at")
		digest := sha256.Sum256(encodeJSJSON(input))
		fresh = hex.EncodeToString(digest[:]) == str(memo["hash"])
	}
	places := []object{}
	for _, bot := range ws.all("bots") {
		places = append(places, object{"key": "bot:" + str(bot["id"]), "kind": "bot", "name": bot["name"]})
	}
	for _, room := range ws.all("rooms") {
		places = append(places, object{"key": "group:" + str(room["id"]), "kind": "group", "name": room["name"]})
	}
	result["summary"], result["fresh"], result["summarizing"] = summary, fresh, false
	result["tidy"], result["keys"], result["places"], result["error"] = tidy, keys, places, nil
	return Success(result)
}

func botSkills(v *readView, id string) Reply {
	bot := v.workspace().entity("bots", id)
	if bot == nil {
		return Failure("bot/refused", "Unknown Bot.")
	}
	if ref := firstString(bot["model"], bot["appliedModel"]); strings.HasPrefix(ref, "ag-ui-") || strings.HasPrefix(ref, "remote-agent/") {
		return Failure("bot/refused", "This Bot uses a remote Agent’s skills.")
	}
	key := id
	if len(id) > 128 || !plainLedgerName.MatchString(id) {
		sum := sha256.Sum256([]byte(id))
		key = hex.EncodeToString(sum[:])
	}
	dir := "skills/bots/" + key
	items := []object{}
	for _, part := range []string{"skills", "skills/bots", dir} {
		if v.home != nil {
			if info, err := v.home.Lstat(part); err == nil && !info.IsDir() {
				return Failure("bot/refused", "Bot skill directories must be ordinary directories.")
			}
		}
	}
	names, err := v.treeNames(dir)
	if err != nil {
		return Failure("bot/refused", "Bot skill settings could not be read.")
	}
	for _, entry := range names {
		name := entry.Name()
		if !entry.IsDir() || len(name) > 64 || !skillName.MatchString(name) {
			continue
		}
		path := dir + "/" + name + "/SKILL.md"
		if info, err := v.home.Lstat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		raw, err := v.file(path, 64<<10)
		if err != nil {
			continue
		}
		markdown := strings.ReplaceAll(strings.TrimPrefix(string(raw), "\uFEFF"), "\r\n", "\n")
		before, content, _ := strings.Cut(markdown, "\n")
		if strings.TrimRight(before, " \t") != "---" {
			continue
		}
		var header []string
		for line := range strings.SplitSeq(content, "\n") {
			if strings.TrimRight(line, " \t") == "---" {
				var fields object
				if yaml.Unmarshal([]byte(strings.Join(header, "\n")), &fields) == nil && str(fields["name"]) == name {
					description := head(strings.Join(strings.Fields(str(fields["description"])), " "), 500)
					if description != "" {
						items = append(items, object{"name": name, "description": description})
					}
				}
				break
			}
			header = append(header, line)
		}
	}
	return Success(items)
}
