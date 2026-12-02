// Work item discussions adapted from src/host/work-board-discussion.js; the
// comment mention rule follows src/team/mentions.js. See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

// Work item discussions on a writable host (src/host/work-board-discussion.js and
// work-board-comment-store.js): comments, replies, files and reactions, the Bot
// runs a comment wakes (each delivered into the card's conversation with that Bot
// and answered as a reply under the comment), and the activity comments the
// lifecycle files for a Bot (started, progress, blocker, submitted). The read path
// (internal/team board_discussion.go) serves board-discussion and the files.

const (
	commentLength    = 8000
	commentFileLimit = 2 * 1024 * 1024
	commentFileCount = 5
	commentRunPrefix = "board-comment/"
)

var commentReactions = []string{"👍", "❤️", "🎉", "👀", "✅", "🙏"}
var runningRunStates = map[string]bool{"sending": true, "sent": true, "running": true, "waiting": true, "unknown": true}

func isCommentRun(id string) bool { return strings.HasPrefix(id, commentRunPrefix) }

var errAbsentComment = refusal{"bot/not-found", "The comment does not exist or is not accessible."}
var errChangedComment = refusal{"bot/stale", "The comment was updated. Refresh before editing it."}

type discussion struct {
	b       *board
	mu      sync.Mutex
	opening map[string]*sync.Mutex
	sending map[string]bool
}

func newDiscussion(b *board) *discussion {
	return &discussion{b: b, opening: map[string]*sync.Mutex{}, sending: map[string]bool{}}
}

func (d *discussion) changed(number int64) {
	d.b.r.publish("work-board-discussion", object{"id": cardID(number)})
}

// recover: a send a restart cut may still be answered; it is not sent twice.
func (d *discussion) recover() {
	_ = d.b.transact(func(t *btx) {
		t.exec("UPDATE board_comment_runs SET state='unknown' WHERE state IN ('sending','sent','running','waiting')")
	})
	go d.schedule()
}

// targets are the Bots a card's discussion may wake (boardCommentTargets).
func (env *boardEnv) commentTargets(card object) map[string]object {
	out := map[string]object{}
	if room := str(card["room"]); room != "" {
		r := env.visibleRoom(room)
		for _, bot := range env.visibleBots {
			if r != nil && slices.Contains(strs(r["members"]), str(bot["id"])) {
				out[str(bot["id"])] = bot
			}
		}
		return out
	}
	for _, bot := range env.visibleBots {
		out[str(bot["id"])] = bot
	}
	return out
}

func commentAssignee(card object, allowed map[string]object) string {
	owner := str(card["owner"])
	if str(card["source"]) != "draft" && !slices.Contains([]string{"done", "history"}, str(card["phase"])) && allowed[owner] != nil {
		return owner
	}
	return ""
}

func commentBody(body any) string {
	value, _ := body.(string)
	value = strings.TrimSpace(strings.ReplaceAll(value, "\x00", ""))
	if utf16Length(value) > commentLength {
		throwRefused("A comment can be at most 8000 characters long.")
	}
	return value
}

// --- the comment store --------------------------------------------------------------

func unpackComment(row object) object {
	if row == nil {
		return nil
	}
	entry := parseObject(row["data"])
	if entry == nil {
		entry = object{}
	}
	entry["id"], entry["number"], entry["rootId"], entry["parentId"], entry["seq"] = row["id"], row["number"], row["root_id"], row["parent_id"], row["seq"]
	return entry
}

func (t *btx) comment(number int64, id string) object {
	return unpackComment(t.row("SELECT * FROM board_comments WHERE number=? AND id=?", number, id))
}

func (t *btx) requireComment(number int64, id string) object {
	entry := t.comment(number, id)
	if entry == nil {
		throw(errAbsentComment)
	}
	return entry
}

func (d *discussion) insertComment(t *btx, number int64, parent object, data object) string {
	id := d.b.r.cfg.NewID()
	entry := object{"revision": float64(1), "createdAt": float64(d.b.r.now())}
	for key, value := range data {
		entry[key] = value
	}
	root := id
	var parentID any
	if parent != nil {
		root, parentID = str(parent["rootId"]), parent["id"]
	}
	t.exec("INSERT INTO board_comments(id,number,root_id,parent_id,data) VALUES(?,?,?,?,?)", id, number, root, parentID, string(jsonText(entry)))
	if parent != nil {
		if top := t.requireComment(number, str(parent["rootId"])); top["resolvedAt"] != nil {
			d.updateComment(t, top, object{"resolvedAt": nil, "conclusionId": nil})
		}
	}
	return id
}

func (d *discussion) updateComment(t *btx, entry object, patch object) {
	data := object{}
	for key, value := range entry {
		switch key {
		case "id", "seq", "number", "rootId", "parentId":
			continue
		}
		data[key] = value
	}
	for key, value := range patch {
		data[key] = value
	}
	t.exec("UPDATE board_comments SET data=? WHERE id=?", string(jsonText(data)), entry["id"])
}

var unsafeName = regexp.MustCompile("[\\\\/\x00-\x1f\x7f]")
var mimePattern = regexp.MustCompile(`^[\w.+-]+/[\w.+-]+$`)
var base64Body = regexp.MustCompile(`^[A-Za-z0-9+/]*={0,2}$`)

func attachmentName(name any) string {
	s, ok := name.(string)
	if !ok {
		return ""
	}
	return utf16Head(strings.TrimSpace(unsafeName.ReplaceAllString(s, "_")), 180)
}

func attachmentMime(mime any) string {
	s, ok := mime.(string)
	if ok && len(s) < 100 && mimePattern.MatchString(s) {
		return strings.ToLower(s)
	}
	return "application/octet-stream"
}

func fileKey(name, mime string) string {
	sum := sha256.Sum256(jsonText([]any{name, mime}))
	return hex.EncodeToString(sum[:])
}

func (d *discussion) attach(t *btx, id string, filesIn, retainIn any) {
	files, ok1 := filesIn.([]any)
	retain, ok2 := retainIn.([]any)
	if filesIn == nil {
		files, ok1 = []any{}, true
	}
	if retainIn == nil {
		retain, ok2 = []any{}, true
	}
	if !ok1 || !ok2 || len(files)+len(retain) > commentFileCount {
		throwRefused("A comment can have at most 5 attachments.")
	}
	kept := map[string]bool{}
	for _, f := range retain {
		kept[str(f)] = true
	}
	saved := t.rows("SELECT id,name,mime,length(bytes) AS size FROM board_comment_files WHERE comment_id=? AND id NOT IN (SELECT id FROM board_retired_artifacts) ORDER BY rowid", id)
	available := map[string]bool{}
	for _, f := range saved {
		available[str(f["id"])] = true
	}
	if len(kept) != len(retain) {
		throw(errAbsentComment)
	}
	for _, f := range retain {
		if !available[str(f)] {
			throw(errAbsentComment)
		}
	}
	total := int64(0)
	replacements := map[string]bool{}
	for _, raw := range files {
		f := obj(raw)
		replacements[fileKey(attachmentName(f["name"]), attachmentMime(f["mime"]))] = true
	}
	for _, f := range saved {
		if kept[str(f["id"])] {
			total += num(f["size"])
			continue
		}
		if replacements[fileKey(str(f["name"]), str(f["mime"]))] {
			t.exec("INSERT OR IGNORE INTO board_retired_artifacts(id) VALUES(?)", f["id"])
		} else {
			t.exec("DELETE FROM board_comment_files WHERE id=?", f["id"])
		}
	}
	number := num(t.row("SELECT number FROM board_comments WHERE id=?", id)["number"])
	for _, raw := range files {
		f := obj(raw)
		name := attachmentName(f["name"])
		data, isText := f["data"].(string)
		if name == "" || name == "." || name == ".." || !isText || len(data) > (commentFileLimit+2)/3*4 || len(data)%4 != 0 || !base64Body.MatchString(data) {
			throwRefused("A comment attachment is invalid or too large.")
		}
		bytes, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			throwRefused("A comment attachment is invalid or too large.")
		}
		total += int64(len(bytes))
		if total > commentFileLimit {
			throwRefused("The attachments on one comment cannot exceed 2 MB in total.")
		}
		mime := attachmentMime(f["mime"])
		fileID := d.b.r.cfg.NewID()
		t.exec("INSERT INTO board_comment_files(id,comment_id,name,mime,bytes) VALUES(?,?,?,?,?)", fileID, id, name, mime, bytes)
		key := fileKey(name, mime)
		t.exec(`INSERT INTO board_artifact_versions(file_id,number,artifact_key,version,created)
      SELECT ?,?,?,COALESCE(MAX(version),0)+1,? FROM board_artifact_versions WHERE number=? AND artifact_key=?`,
			fileID, number, key, d.b.r.now(), number, key)
	}
}

func (d *discussion) hasFiles(t *btx, id string) bool {
	return t.row("SELECT 1 AS one FROM board_comment_files WHERE comment_id=? AND id NOT IN (SELECT id FROM board_retired_artifacts) LIMIT 1", id) != nil
}

func (d *discussion) links(t *btx, entry object) []object {
	if yes(entry["deleted"]) {
		return nil
	}
	return t.rows("SELECT id,name,mime,length(bytes) AS size FROM board_comment_files WHERE comment_id=? AND id NOT IN (SELECT id FROM board_retired_artifacts) ORDER BY rowid", entry["id"])
}

// copySnapshotFiles copies a discussion's files to a card made from it.
func (d *discussion) copySnapshotFiles(t *btx, from []object, destination string) []any {
	out := []any{}
	for _, f := range from {
		row := t.row("SELECT * FROM board_comment_files WHERE id=? AND comment_id=?", f["id"], f["commentId"])
		if row == nil {
			throw(errAbsentComment)
		}
		key := d.b.r.cfg.NewID()
		t.exec("INSERT INTO board_comment_files(id,comment_id,name,mime,bytes) VALUES(?,?,?,?,?)", key, destination, row["name"], row["mime"], []byte(str(row["bytes"])))
		out = append(out, object{"id": key, "name": row["name"], "mime": row["mime"], "size": len(str(row["bytes"]))})
	}
	return out
}

// snapshot is the discussion a new card is made from (WorkBoardDiscussion.snapshot).
func (d *discussion) snapshot(t *btx, env *boardEnv, id, commentID string) object {
	row := d.b.checkedRow(t, env, object{"id": id})
	card := row.summary()
	allowed := env.commentTargets(card)
	meta := row.meta()
	comment := t.requireComment(row.number, commentID)
	if yes(comment["deleted"]) || (str(comment["botId"]) != "" && allowed[str(comment["botId"])] == nil) {
		throw(errAbsentComment)
	}
	source := t.rows("SELECT id FROM board_comments WHERE number=? AND root_id=? AND seq<=? ORDER BY seq LIMIT 257", row.number, comment["rootId"], comment["seq"])
	if len(source) > 256 {
		throwRefused("The discussion has more than 256 comments. Split from an earlier comment.")
	}
	refs := strs(card["refs"])
	var attachments []any
	comments := []any{}
	for _, item := range source {
		entry := t.comment(row.number, str(item["id"]))
		bot := str(entry["botId"])
		if yes(entry["deleted"]) || (bot != "" && allowed[bot] == nil) {
			continue
		}
		author := "User"
		if bot != "" {
			if !slices.Contains(refs, "bot/"+bot) {
				refs = append(refs, "bot/"+bot)
			}
			author = str(allowed[bot]["name"])
		}
		for _, f := range d.links(t, entry) {
			f["commentId"] = entry["id"]
			attachments = append(attachments, f)
		}
		comments = append(comments, object{"text": entry["body"], "author": author, "at": entry["createdAt"]})
	}
	context := object{"title": card["title"], "description": str(meta["description"]), "comments": comments}
	if len(jsonText(context)) > 120_000 || len(attachments) > 100 {
		throwRefused("The source discussion is too large to copy. Split a smaller range.")
	}
	if attachments == nil {
		attachments = []any{}
	}
	return object{"id": id, "commentId": commentID, "refs": anyStrings(refs), "at": float64(d.b.r.now()), "context": context,
		"attachments": attachments, "sourceRevision": card["version"]}
}

// --- mentions (src/team/mentions.js, work-board-discussion-format.js) -------------------

var literalSpans = regexp.MustCompile("```[\\s\\S]*?(?:```|$)|`[^`\\n]*`|\\[[^\\]\\n]*\\]\\([^)\\s]*(?:\\s+(?:\"[^\"\\n]*\"|'[^'\\n]*'))?\\)")

func nameGoesOn(rest string) bool {
	r, size := utf8.DecodeRuneInString(rest)
	if size == 0 {
		return false
	}
	if unicode.IsLetter(r) && r < 128 || unicode.IsDigit(r) && r < 128 || r == '_' || r == '-' || r == '/' || r == '\\' {
		return true
	}
	if r == '.' {
		next, n := utf8.DecodeRuneInString(rest[size:])
		return n > 0 && (next < 128 && (unicode.IsLetter(next) || unicode.IsDigit(next)) || next == '_' || next == '-')
	}
	return false
}

func addressBefore(text string, at int) bool {
	if at == 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(text[:at])
	return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)) || r == '_' || r == '.' || r == '/'
}

// commentMentions is who a comment calls and whether it calls anyone at all.
func commentMentions(text string, bots []object) (ids []string, addressed, unmatched bool) {
	var skip [][2]int
	for _, span := range literalSpans.FindAllStringIndex(text, -1) {
		skip = append(skip, [2]int{span[0], span[1]})
	}
	inSkip := func(at int) bool {
		for _, span := range skip {
			if at >= span[0] && at < span[1] {
				return true
			}
		}
		return false
	}
	sorted := slices.Clone(bots)
	slices.SortStableFunc(sorted, func(a, b object) int { return len(str(b["name"])) - len(str(a["name"])) })
	matched := map[int]bool{}
	for at := strings.IndexByte(text, '@'); at != -1; {
		if !addressBefore(text, at) && !inSkip(at) {
			rest := text[at+1:]
			for _, bot := range sorted {
				name := str(bot["name"])
				if name != "" && len(rest) >= len(name) && strings.EqualFold(rest[:len(name)], name) && !nameGoesOn(rest[len(name):]) {
					addressed = true
					matched[at] = true
					if !slices.Contains(ids, str(bot["id"])) {
						ids = append(ids, str(bot["id"]))
					}
					break
				}
			}
		}
		next := strings.IndexByte(text[at+1:], '@')
		if next == -1 {
			break
		}
		at += next + 1
	}
	word := regexp.MustCompile(`@([\p{L}\p{N}_-]+)`)
	for _, m := range word.FindAllStringSubmatchIndex(text, -1) {
		at := m[0]
		if matched[at] || inSkip(at) || addressBefore(text, at) {
			continue
		}
		addressed = true
		if name := strings.ToLower(text[m[2]:m[3]]); !slices.Contains([]string{"you", "user", "我", "用户"}, name) {
			unmatched = true
		}
	}
	return ids, addressed, unmatched
}

// --- actions ------------------------------------------------------------------------------

var requestIDPattern = regexp.MustCompile(`^[\w-]{1,180}$`)

// action is board-comment (WorkBoardDiscussion.action).
func (d *discussion) action(ctx context.Context, req object) (any, error) {
	b := d.b
	if b.isClosed() {
		return nil, refused("This workspace is read-only.")
	}
	requestID, _ := req["requestId"].(string)
	if !requestIDPattern.MatchString(requestID) {
		return nil, refused("This action needs a valid request ID.")
	}
	b.flush()
	b.mu.Lock()
	b.warm()
	env := b.env()
	op := str(req["op"])
	digest := fingerprint(req)
	var id string
	var number int64
	err := b.transact(func(t *btx) {
		row := b.checkedRow(t, env, object{"id": req["id"]})
		number = row.number
		if prior := t.row("SELECT * FROM board_comment_requests WHERE id=?", requestID); prior != nil {
			if num(prior["number"]) != row.number || str(prior["fingerprint"]) != digest {
				throwRefused("This request ID was already used for another action.")
			}
			id = str(prior["comment_id"])
			return
		}
		card := row.summary()
		allowed := env.commentTargets(card)
		id = str(req["commentId"])
		switch op {
		case "post", "edit":
			var current object
			if op == "edit" {
				current = t.requireComment(row.number, id)
				if str(current["botId"]) != "" || yes(current["deleted"]) {
					throw(errAbsentComment)
				}
				if !sameNumber(req["expectedRevision"], current["revision"]) {
					throw(errChangedComment)
				}
			}
			parentID := str(req["parentId"])
			if current != nil {
				parentID = str(current["parentId"])
			}
			var original, root, parent object
			if parentID != "" {
				original = t.requireComment(row.number, parentID)
				root = t.requireComment(row.number, str(original["rootId"]))
				parent = original
				if bot := str(original["botId"]); bot != "" && allowed[bot] == nil {
					parent = object{"deleted": true}
				}
			}
			if current == nil && parent != nil && yes(parent["deleted"]) {
				throw(errAbsentComment)
			}
			body := commentBody(req["body"])
			var bots []object
			for _, botID := range sortedKeysOf(toObject(allowed)) {
				bots = append(bots, allowed[botID])
			}
			mentions, addressed, unmatched := commentMentions(body, bots)
			continuation := ""
			if current == nil {
				if parent != nil {
					if !yes(parent["deleted"]) {
						continuation = firstString(parent["botId"], root["continuation"])
					}
				} else {
					continuation = commentAssignee(card, allowed)
				}
			}
			var planned []string
			if req["quiet"] != true {
				if addressed {
					planned = mentions
				} else if continuation != "" && allowed[continuation] != nil {
					planned = []string{continuation}
				}
			}
			var runs []object
			if current != nil {
				runs = t.rows("SELECT * FROM board_comment_runs WHERE comment_id=? ORDER BY rowid", id)
			}
			var send []string
			for _, botID := range planned {
				if !slices.ContainsFunc(runs, func(run object) bool { return str(run["bot_id"]) == botID }) {
					send = append(send, botID)
				}
			}
			if len(send) > 8 {
				throwRefused("A comment can wake at most 8 Bots.")
			}
			if req["targets"] != nil {
				targets, ok := req["targets"].([]any)
				want := slices.Clone(send)
				got := strs(targets)
				slices.Sort(want)
				slices.Sort(got)
				if !ok || !slices.Equal(want, got) {
					throw(errChangedComment)
				}
			}
			var cont any
			if current != nil {
				cont = current["continuation"]
			} else if len(send) == 1 {
				cont = send[0]
			}
			data := object{"body": body, "mentions": anyStrings(mentions), "unmatched": unmatched, "quiet": req["quiet"] == true, "continuation": cont}
			if mentions == nil {
				data["mentions"] = []any{}
			}
			if req["annotations"] != nil {
				data["annotations"] = d.annotations(t, row, allowed, req["annotations"])
			} else if current != nil {
				data["annotations"] = current["annotations"]
			}
			if current != nil {
				data["revision"], data["editedAt"] = num(current["revision"])+1, float64(b.r.now())
				d.updateComment(t, current, data)
				for _, run := range runs {
					if req["quiet"] == true || (slices.Contains(strs(current["mentions"]), str(run["bot_id"])) && !slices.Contains(mentions, str(run["bot_id"]))) {
						t.exec("UPDATE board_comment_runs SET state='cancelled' WHERE id=? AND state='queued'", run["id"])
					}
				}
			} else {
				id = d.insertComment(t, row.number, original, data)
			}
			d.attach(t, id, req["files"], req["keepFiles"])
			if body == "" && !d.hasFiles(t, id) && len(objectsAny(data["annotations"])) == 0 {
				throwRefused("Write a comment or attach a file.")
			}
			modes := obj(req["modes"])
			var active object
			if modes != nil {
				active = d.b.activeRuns(t, env, row)
			}
			for _, botID := range send {
				mode := obj(modes[botID])
				kind := str(mode["mode"])
				if kind == "note" {
					continue
				}
				if mode != nil && !slices.Contains([]string{"queue", "steer", "restart"}, kind) {
					throw(errChangedComment)
				}
				if mode != nil && kind != "queue" {
					bound := obj(active[botID])
					if bound == nil || str(bound["runId"]) != str(mode["runId"]) || !sameNumber(bound["turnId"], mode["turnId"]) {
						throw(errChangedComment)
					}
					if kind == "steer" && (!yes(bound["steer"]) || d.hasFiles(t, id)) {
						throwRefused("Only plain text can be sent into a run that accepts interjections.")
					}
				}
				if kind == "" {
					kind = "queue"
				}
				t.exec(`INSERT INTO board_comment_runs (id,number,comment_id,bot_id,state,created,mode,bound_id,bound_turn,retry_of)
          VALUES(?,?,?,?,'queued',?,?,?,?,?)`, commentRunPrefix+b.r.cfg.NewID(), row.number, id, botID, b.r.now(), kind,
					nilIfEmpty(str(mode["runId"])), mode["turnId"], nil)
			}
		default:
			current := t.requireComment(row.number, id)
			if bot := str(current["botId"]); bot != "" && allowed[bot] == nil {
				throw(errAbsentComment)
			}
			switch op {
			case "delete":
				if str(current["botId"]) != "" || yes(current["deleted"]) {
					throw(errAbsentComment)
				}
				if !sameNumber(req["expectedRevision"], current["revision"]) {
					throw(errChangedComment)
				}
				d.updateComment(t, current, object{"deleted": true, "body": "", "mentions": []any{}, "reactions": []any{}, "revision": num(current["revision"]) + 1})
				t.exec("DELETE FROM board_retired_artifacts WHERE id IN (SELECT id FROM board_comment_files WHERE comment_id=?)", id)
				t.exec("DELETE FROM board_comment_files WHERE comment_id=?", id)
				t.exec("UPDATE board_comment_runs SET state='cancelled' WHERE comment_id=? AND state='queued'", id)
			case "react":
				emoji := str(req["emoji"])
				active, ok := req["active"].(bool)
				if yes(current["deleted"]) || !slices.Contains(commentReactions, emoji) || !ok {
					throw(errAbsentComment)
				}
				reactions := strs(current["reactions"])
				if active && !slices.Contains(reactions, emoji) {
					reactions = append(reactions, emoji)
				}
				if !active {
					reactions = slices.DeleteFunc(reactions, func(s string) bool { return s == emoji })
				}
				d.updateComment(t, current, object{"reactions": anyStrings(reactions)})
			case "resolve":
				resolved, ok := req["resolved"].(bool)
				if str(current["parentId"]) != "" || !ok {
					throw(errAbsentComment)
				}
				var conclusion object
				if resolved && str(req["conclusionId"]) != "" {
					conclusion = t.requireComment(row.number, str(req["conclusionId"]))
					if str(conclusion["rootId"]) != str(current["id"]) || str(conclusion["parentId"]) == "" || yes(conclusion["deleted"]) ||
						(str(conclusion["botId"]) != "" && allowed[str(conclusion["botId"])] == nil) {
						throw(errAbsentComment)
					}
				}
				var at any
				if resolved {
					at = float64(b.r.now())
				}
				d.updateComment(t, current, object{"resolvedAt": at, "conclusionId": nilIfEmpty(str(conclusion["id"]))})
			default:
				throwRefused("Unknown comment action.")
			}
		}
		t.exec("INSERT INTO board_comment_requests VALUES(?,?,?,?)", requestID, row.number, id, digest)
		if op == "post" || op == "edit" || op == "delete" {
			b.changed(t)
		}
	})
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	d.changed(number)
	go d.schedule()
	return object{"commentId": id}, nil
}

func toObject(m map[string]object) object {
	out := object{}
	for key, value := range m {
		out[key] = value
	}
	return out
}

func (d *discussion) annotations(t *btx, row *cardRow, allowed map[string]object, inputs any) []any {
	list, ok := inputs.([]any)
	if !ok || len(list) > 20 {
		throw(errChangedComment)
	}
	meta := row.meta()
	out := []any{}
	for _, raw := range list {
		input := obj(raw)
		var source object
		if id := str(input["commentId"]); id != "" {
			source = t.requireComment(row.number, id)
			if yes(source["deleted"]) || (str(source["botId"]) != "" && allowed[str(source["botId"])] == nil) {
				throw(errAbsentComment)
			}
		}
		body := str(meta["description"])
		if source != nil {
			body = str(source["body"])
		}
		units := []rune(body)
		start, okStart := integer(input["start"])
		end, okEnd := integer(input["end"])
		if !okStart || !okEnd || start < 0 || end <= start || int(end) > len(units) || end-start > 4000 || string(units[start:end]) != str(input["quote"]) {
			throw(errChangedComment)
		}
		text := commentBody(input["note"])
		if text == "" || utf16Length(text) > 2000 {
			throwRefused("Write an annotation of 1–2000 characters.")
		}
		out = append(out, object{"commentId": nilIfEmpty(str(source["id"])), "botId": nilIfEmpty(str(source["botId"])), "quote": input["quote"], "note": text})
	}
	if len(jsonText(out)) > 24_000 {
		throwRefused("The annotations are too long. Shorten them and send again.")
	}
	return out
}

// --- activity comments ----------------------------------------------------------------

// conversationOf is boardConversation: the conversation an execution ran in.
func (env *boardEnv) conversationOf(execution object) object {
	botID, sessionID := str(execution["botId"]), str(execution["sessionId"])
	if botID == "" || sessionID == "" {
		return nil
	}
	out := object{"botId": botID, "sessionId": sessionID, "turnId": execution["turnId"]}
	if place, ok := env.places[sessionID]; ok && place.BotID == botID && place.RoomID != "" {
		out["roomId"] = place.RoomID
	} else if room := str(execution["memberRoomId"]); room != "" {
		out["roomId"] = room
	}
	return out
}

// appendActivity files a Bot's activity comment on a card, once per key.
func (d *discussion) appendActivity(t *btx, env *boardEnv, row *cardRow, execution object, activity, body string, key []any, parent object) object {
	conversation := env.conversationOf(execution)
	if row == nil || row.summaryJS == nil || conversation == nil {
		return nil
	}
	allowed := env.commentTargets(row.summary())
	if allowed[str(conversation["botId"])] == nil {
		return nil
	}
	receipt := ""
	if key != nil {
		receipt = string(jsonText(append([]any{"activity", row.number, conversation["botId"]}, key...)))
		if prior := t.row("SELECT * FROM board_comment_requests WHERE id=?", receipt); prior != nil {
			return object{"id": prior["comment_id"], "replayed": true}
		}
	}
	text := strings.TrimSpace(body)
	if utf16Length(text) > commentLength {
		text = utf16Head(text, commentLength)
	}
	id := d.insertComment(t, row.number, parent, object{"botId": conversation["botId"], "conversation": conversation, "activity": activity, "body": text, "quiet": true})
	if receipt != "" {
		t.exec("INSERT INTO board_comment_requests VALUES(?,?,?,?)", receipt, row.number, id, "activity")
	}
	t.then(func() { d.changed(row.number) })
	return object{"id": id}
}

// progressThread is the comment a run answers, when a progress note belongs under it.
func (d *discussion) progressThread(t *btx, row *cardRow, execution object, live liveTurn) object {
	var candidates []object
	for _, id := range uniqueOrdered(append([]string{live.work}, live.works...)) {
		if !isCommentRun(id) {
			continue
		}
		run := t.row("SELECT * FROM board_comment_runs WHERE id=?", id)
		if run != nil && num(run["number"]) == row.number && str(run["bot_id"]) == str(execution["botId"]) &&
			sameNumber(run["turn_id"], execution["turnId"]) && runningRunStates[str(run["state"])] && str(run["session_id"]) == str(execution["sessionId"]) {
			candidates = append(candidates, run)
		}
	}
	if len(candidates) != 1 {
		return nil
	}
	parent := t.comment(row.number, str(candidates[0]["comment_id"]))
	if parent == nil || yes(parent["deleted"]) {
		return nil
	}
	return parent
}

// --- Bot runs --------------------------------------------------------------------------

// openConversation is the conversation a card has with a Bot: the anchor, the
// route it had, or a new one (shared by assignments and discussion replies).
func (d *discussion) openConversation(ctx context.Context, number int64, botID, title, anchor string) (string, error) {
	key := string(jsonText([]any{number, botID}))
	d.mu.Lock()
	lock := d.opening[key]
	if lock == nil {
		lock = &sync.Mutex{}
		d.opening[key] = lock
	}
	d.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	r := d.b.r
	view := teamView{r}
	sessionID := ""
	if anchor != "" {
		if head, err := view.OpenConversation(ctx, botID, anchor); err == nil {
			sessionID = head
		}
	}
	if sessionID == "" {
		var route string
		d.b.mu.Lock()
		_ = d.b.transact(func(t *btx) {
			route = str(t.row("SELECT session_id FROM board_comment_routes WHERE number=? AND bot_id=?", number, botID)["session_id"])
		})
		d.b.mu.Unlock()
		if route != "" {
			if head, err := view.OpenConversation(ctx, botID, route); err == nil {
				sessionID = head
			}
		}
	}
	if sessionID == "" {
		fresh, err := view.NewBackgroundConversation(ctx, botID, cardID(number)+" · "+title)
		if err != nil {
			return "", err
		}
		sessionID = fresh
	}
	var private bool
	r.read(func(st *teamState) {
		bot := st.bot(botID)
		private = bot == nil || yes(bot["private"])
	})
	if private {
		return "", errAbsentComment
	}
	d.b.mu.Lock()
	err := d.b.transact(func(t *btx) {
		t.exec(`INSERT INTO board_comment_routes VALUES(?,?,?) ON CONFLICT(number,bot_id) DO UPDATE SET session_id=excluded.session_id`, number, botID, sessionID)
	})
	d.b.mu.Unlock()
	return sessionID, err
}

// schedule sends the queued runs, one per card and Bot at a time.
func (d *discussion) schedule() {
	b := d.b
	if b.isClosed() {
		return
	}
	b.mu.Lock()
	var runs []object
	_ = b.transact(func(t *btx) {
		for _, run := range t.rows("SELECT id,number,bot_id FROM board_comment_runs WHERE state='queued' ORDER BY created,rowid LIMIT 24") {
			key := string(jsonText([]any{run["number"], run["bot_id"]}))
			d.mu.Lock()
			busy := d.sending[key]
			if !busy {
				d.sending[key] = true
			}
			d.mu.Unlock()
			if busy {
				continue
			}
			t.exec("UPDATE board_comment_runs SET state='sending' WHERE id=?", run["id"])
			run["key"] = key
			runs = append(runs, run)
		}
	})
	b.mu.Unlock()
	for _, run := range runs {
		go func(run object) {
			if err := d.send(str(run["id"])); err != nil {
				b.r.warn("godbot: comment delivery %s: %s", run["id"], err)
				state := "failed"
				b.mu.Lock()
				_ = b.transact(func(t *btx) {
					if str(t.row("SELECT session_id FROM board_comment_runs WHERE id=?", run["id"])["session_id"]) != "" {
						state = "unknown"
					}
				})
				b.mu.Unlock()
				d.update(str(run["id"]), state, utf16Head(err.Error(), 500))
			}
			d.mu.Lock()
			delete(d.sending, str(run["key"]))
			d.mu.Unlock()
			d.schedule()
		}(run)
	}
}

// update moves a run that still runs to state.
func (d *discussion) update(id, state, reason string) {
	if !isCommentRun(id) || d.b.isClosed() {
		return
	}
	var number int64
	d.b.mu.Lock()
	_ = d.b.transact(func(t *btx) {
		row := t.row("SELECT * FROM board_comment_runs WHERE id=?", id)
		if row == nil || str(row["state"]) == state || !runningRunStates[str(row["state"])] {
			return
		}
		t.exec("UPDATE board_comment_runs SET state=?,reason=COALESCE(?,reason) WHERE id=?", state, nilIfEmpty(reason), id)
		number = num(row["number"])
	})
	d.b.mu.Unlock()
	if number != 0 {
		d.changed(number)
	}
}

// availableRun is a run whose comment, card and Bot are still there.
func (d *discussion) availableRun(t *btx, env *boardEnv, run object) (row *cardRow, allowed map[string]object, bot, entry object) {
	err := catch(func() { row = d.b.checkedRow(t, env, object{"id": cardID(num(run["number"]))}) })
	if err != nil {
		return nil, nil, nil, nil
	}
	card := row.summary()
	allowed = env.commentTargets(card)
	bot = allowed[str(run["bot_id"])]
	entry = t.comment(num(run["number"]), str(run["comment_id"]))
	if bot == nil || entry == nil || yes(entry["deleted"]) {
		return nil, nil, nil, nil
	}
	if str(entry["parentId"]) == "" && !slices.Contains(strs(entry["mentions"]), str(bot["id"])) && commentAssignee(card, allowed) != str(bot["id"]) {
		return nil, nil, nil, nil
	}
	return row, allowed, bot, entry
}

// send delivers one comment run into the card's conversation with its Bot.
func (d *discussion) send(id string) error {
	b := d.b
	r := b.r
	ctx := r.ctx
	b.mu.Lock()
	env := b.env()
	var run, bot, entry, task object
	var row *cardRow
	var allowed map[string]object
	var title, criteria, description, anchor string
	var context []string
	var fileNames []string
	_ = b.transact(func(t *btx) {
		run = t.row("SELECT * FROM board_comment_runs WHERE id=?", id)
		if run == nil {
			return
		}
		row, allowed, bot, entry = d.availableRun(t, env, run)
		if row == nil {
			return
		}
		meta := row.meta()
		card := row.summary()
		title = str(card["title"])
		description = str(meta["description"])
		criteria = str(meta["criteria"])
		if row.kind == "task" {
			task = t.get("tasks", row.source)
			criteria = str(task["criteria"])
			description = firstString(meta["description"], task["boardDescription"])
		}
		botID := str(bot["id"])
		switch {
		case task != nil && str(task["boardSessionOwner"]) == botID && str(task["boardSession"]) != "":
			anchor = str(task["boardSession"])
		default:
			var execution object
			if row.kind == "task" {
				execution = object{"botId": task["ownerId"], "sessionId": t.get("botTaskDeliveries", str(task["assignmentId"]))["sessionId"]}
			} else if row.kind == "work" {
				execution = obj(workOfMeta(meta)["execution"])
			}
			if str(execution["botId"]) == botID && str(execution["sessionId"]) != "" {
				anchor = str(execution["sessionId"])
			} else if origin := obj(meta["origin"]); str(origin["botId"]) == botID {
				anchor = str(origin["sessionId"])
			}
		}
		for _, cid := range uniqueOrdered([]string{str(entry["rootId"]), str(entry["parentId"])}) {
			if cid == "" || str(entry["parentId"]) == "" {
				continue
			}
			comment := t.comment(row.number, cid)
			if comment == nil || yes(comment["deleted"]) || (str(comment["botId"]) != "" && allowed[str(comment["botId"])] == nil) {
				continue
			}
			name := "User"
			if b := str(comment["botId"]); b != "" {
				name = str(allowed[b]["name"])
			}
			context = append(context, name+": "+utf16Head(str(comment["body"]), 2000))
		}
		for _, f := range d.links(t, entry) {
			fileNames = append(fileNames, str(f["name"]))
		}
	})
	b.mu.Unlock()
	if run == nil {
		return nil
	}
	if row == nil {
		d.update(id, "unavailable", "")
		return nil
	}
	botID := str(bot["id"])
	sessionID, err := d.openConversation(ctx, row.number, botID, title, anchor)
	if err != nil {
		return err
	}
	mode := str(run["mode"])
	if mode == "restart" || mode == "steer" {
		live, ok := b.liveOf(sessionID)
		if !ok || live.work != str(run["bound_id"]) || !sameNumber(run["bound_turn"], float64(live.turn)) {
			d.update(id, "failed", "The selected run has ended or was replaced.")
			return nil
		}
		if mode == "restart" {
			// The turn stops; this comment's run waits in the inbox for the next one.
			if err := r.engine.Cancel(ctx, sessionID, turns.Cause{Kind: turns.CauseUser}, true); err != nil {
				return err
			}
			b.afterStop(str(run["bound_id"]))
		}
	}
	b.mu.Lock()
	still := false
	_ = b.transact(func(t *btx) {
		if str(t.row("SELECT state FROM board_comment_runs WHERE id=?", id)["state"]) == "sending" {
			still = true
			t.exec("UPDATE board_comment_runs SET session_id=? WHERE id=?", sessionID, id)
		}
	})
	b.mu.Unlock()
	if !still {
		return nil
	}
	parts := []string{cardID(row.number) + " · " + title}
	if description != "" {
		parts = append(parts, "Task description:\n"+utf16Head(description, 4000))
	}
	if criteria != "" {
		parts = append(parts, "Acceptance criteria:\n"+utf16Head(criteria, 4000))
	}
	if len(context) > 0 {
		parts = append(parts, "Earlier comments for context:\n"+strings.Join(context, "\n\n"))
	}
	parts = append(parts, "The user posted the following comment on the work item. Answer it here. Use work_progress to add a milestone or blocker under the comment while you work. Your reply will appear under this comment on the work board.")
	if body := str(entry["body"]); body != "" {
		parts = append(parts, body)
	}
	if notes := objectsAny(entry["annotations"]); len(notes) > 0 {
		var list []any
		for _, raw := range notes {
			note := obj(raw)
			list = append(list, object{"quote": note["quote"], "note": note["note"]})
		}
		parts = append(parts, "Quoted text and review notes:\n"+string(jsonText(list)))
	}
	if len(fileNames) > 0 {
		parts = append(parts, "The user attached: "+strings.Join(fileNames, ", "))
	}
	if err := r.ensureSession(ctx, sessionID); err != nil {
		return err
	}
	r.engine.OpenWork(id, turns.Work{To: botID})
	record := false
	if _, err := r.engine.Deliver(ctx, turns.Delivery{Role: "request", Work: id, FromName: "Work board", To: botID, SessionID: sessionID,
		ExchangeID: id, RecordExchange: &record, Text: strings.Join(parts, "\n\n"), Initiator: &turns.Origin{Kind: "person", Actor: "owner"},
		Steer: mode == "steer", BoardInline: mode == "steer"}); err != nil {
		return err
	}
	d.update(id, "sent", "")
	return nil
}

// observe follows the turns that answer comment runs.
func (d *discussion) observe(env *boardEnv, sessionID string, kind string, work string, works []string, turn int64, reason *turns.EndReason) {
	switch kind {
	case "input":
		d.recordTurn(sessionID, work, turn, "running", "")
	case "end":
		if reason == nil || restartCut(*reason) {
			return
		}
		state, detail := "running", ""
		switch reason.Kind {
		case turns.EndError:
			state, detail = "failed", "The Bot turn failed."
			if reason.Error != nil && reason.Error.Message != "" {
				detail = utf16Head(reason.Error.Message, 500)
			}
		case turns.EndAborted:
			state, detail = "stopped", "The Bot turn was stopped."
		}
		d.recordTurn(sessionID, work, turn, state, detail)
		if state != "running" {
			for _, other := range works {
				if other != work {
					d.recordTurn(sessionID, other, turn, state, detail)
				}
			}
		}
	}
}

func (d *discussion) recordTurn(sessionID, id string, turn int64, state, reason string) {
	if !isCommentRun(id) {
		return
	}
	var number int64
	d.b.mu.Lock()
	_ = d.b.transact(func(t *btx) {
		run := t.row("SELECT * FROM board_comment_runs WHERE id=?", id)
		if run == nil || !runningRunStates[str(run["state"])] {
			return
		}
		if str(run["state"]) == state && str(run["session_id"]) == sessionID && num(run["turn_id"]) == turn {
			return
		}
		t.exec("UPDATE board_comment_runs SET session_id=?,turn_id=?,state=?,reason=COALESCE(?,reason) WHERE id=?",
			sessionID, turn, state, nilIfEmpty(reason), id)
		number = num(run["number"])
	})
	d.b.mu.Unlock()
	if number != 0 {
		d.changed(number)
	}
}

// reply files a Bot's answer under the comment its run answers.
func (d *discussion) reply(id, text string, running map[string]int64) {
	b := d.b
	if !isCommentRun(id) || b.isClosed() {
		return
	}
	b.mu.Lock()
	env := b.env()
	var number int64
	var notice object
	state := ""
	err := b.transact(func(t *btx) {
		run := t.row("SELECT * FROM board_comment_runs WHERE id=?", id)
		if run == nil || !runningRunStates[str(run["state"])] {
			return
		}
		number = num(run["number"])
		var row *cardRow
		if err := catch(func() { row = b.checkedRow(t, env, object{"id": cardID(number)}) }); err != nil {
			state = "unavailable"
			return
		}
		allowed := env.commentTargets(row.summary())
		parent := t.comment(number, str(run["comment_id"]))
		if parent == nil || allowed[str(run["bot_id"])] == nil {
			state = "unavailable"
			return
		}
		answer := strings.TrimSpace(text)
		if answer == "" {
			state = "unknown"
			return
		}
		body := answer
		if utf16Length(answer) > commentLength {
			body = utf16Head(answer, commentLength-1) + "…"
		}
		// The turn that answers: a run carried into a resumed or later turn of its
		// session answers there.
		turn := run["turn_id"]
		if now, ok := running[str(run["session_id"])]; ok && now != 0 {
			turn = now
			t.exec("UPDATE board_comment_runs SET turn_id=? WHERE id=?", now, id)
		}
		conversation := env.conversationOf(object{"botId": run["bot_id"], "sessionId": run["session_id"], "turnId": turn})
		commentID := d.insertComment(t, number, parent, object{"body": body, "botId": run["bot_id"], "conversation": nilObject(conversation)})
		t.exec("UPDATE board_comment_runs SET reply_id=?,state='answered' WHERE id=?", commentID, id)
		card := cardID(number)
		notice = object{"kind": "message", "botId": run["bot_id"], "name": allowed[str(run["bot_id"])]["name"],
			"workItemId": card, "commentId": commentID, "text": card + " · " + utf16Head(team.FlattenNoticeText(body), 160)}
		if sessionID := str(run["session_id"]); sessionID != "" {
			notice["sessionId"] = sessionID
		}
	})
	b.mu.Unlock()
	if err != nil {
		return
	}
	if state != "" {
		d.update(id, state, "")
		return
	}
	if number != 0 {
		d.changed(number)
	}
	if notice != nil && b.r.teamService != nil {
		b.r.teamService.Notify(notice)
	}
}

// stopRun stops a comment run from the board.
func (d *discussion) stopRun(t *btx, id string) {
	t.exec(`UPDATE board_comment_runs SET state='stopped',reason=? WHERE id=? AND state IN ('queued','sending','sent','running','waiting')`,
		"Stopped from the work board.", id)
}
