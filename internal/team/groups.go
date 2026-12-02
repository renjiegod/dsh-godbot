package team

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

const ledgerMax = 64 << 20

var plainLedgerName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func safeLedgerName(s string, limit int) string {
	if len(s) <= limit && plainLedgerName.MatchString(s) {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func (v *readView) book(dir, name string) ([]object, bool) {
	raw, err := v.file(dir+"/"+name+".jsonl", ledgerMax)
	if err != nil {
		return nil, false
	}
	rows := []object{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		var row object
		if line != "" && decodeStored(line, &row) == nil && row != nil {
			rows = append(rows, row)
		}
	}
	return rows, true
}

func (v *readView) groupBook(room object) []object {
	id := str(room["id"])
	if rows, found := v.book("ledger", safeLedgerName("group-"+id, 160)); found {
		return rows
	}
	index := map[int64]object{}
	for i, raw := range objects(room["log"]) {
		row := clone(raw)
		seq, ok := integer(row["seq"])
		if !ok {
			if _, set := integer(room["seq"]); set {
				continue
			}
			seq = int64(i + 1)
			row["seq"] = seq
		}
		if row["length"] != nil && plainLedgerName.MatchString(id) {
			if raw, err := v.file("group-lines/"+id+"/"+strconv.FormatInt(seq, 10)+".txt", ledgerMax); err == nil {
				row["text"] = string(raw)
			}
			delete(row, "length")
		}
		index[seq] = row
	}
	legacy, _ := v.book("group-logs", safeLedgerName(id, 128))
	for _, row := range legacy {
		if seq, ok := integer(row["seq"]); ok {
			index[seq] = row
		}
	}
	rows := make([]object, 0, len(index))
	for _, row := range index {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return number(rows[i]["seq"]) < number(rows[j]["seq"]) })
	return rows
}

type groupRoundStatusReader interface {
	GroupRoundStatus(roomID string) GroupRoundStatus
}

func groupRows(v *readView, endpoint string, body object, reader groupRoundStatusReader) Reply {
	ws := v.workspace()
	room := ws.roomOf(str(body["roomId"]))
	var live GroupRoundStatus
	if reader != nil && room != nil {
		live = reader.GroupRoundStatus(str(room["id"]))
	}
	if endpoint == "room-progress" {
		if live.CallID == "" {
			return Success([]object{})
		}
		var replies any = []object{}
		if live.From > 0 {
			replies = groupRange(ws, room, v.groupBook(room), object{"from": live.From})["rows"]
		}
		return Success([]object{{"callId": live.CallID, "replies": replies, "speaking": live.Speaking}})
	}
	var book []object
	if room != nil {
		book = v.groupBook(room)
	}
	rangeView := func(body object) object {
		view := groupRange(ws, room, book, body)
		if live.Active && yes(view["open"]) {
			view["active"], view["speaking"] = true, live.Speaking
		}
		return view
	}
	if endpoint == "group-rows" {
		return Success(rangeView(body))
	}
	result := []object{}
	for _, rangeBody := range array(body["ranges"])[:min(500, len(array(body["ranges"])))] {
		result = append(result, rangeView(obj(rangeBody)))
	}
	return Success(result)
}

func groupSearch(v *readView, body object) Reply {
	const maxHits, maxTerms, maxQuery = 20, 8, 200
	ws := v.workspace()
	roomID := str(body["roomId"])
	room := ws.roomOf(roomID)
	if room == nil && roomID != "" {
		// Like the frozen host, accept the group's own parts and former member
		// parts. A current hidden member session is not a group search address.
		for _, candidate := range ws.all("rooms") {
			for _, history := range obj(candidate["segments"]) {
				for _, segment := range objects(history) {
					if str(segment["sessionId"]) == roomID {
						room = candidate
					}
				}
			}
		}
	}
	if room == nil {
		return Failure("bot/not-found", "Unknown group chat")
	}
	query := utf16.Encode([]rune(strings.ToLower(str(body["query"]))))
	seen := map[string]bool{}
	terms := make([]string, 0, maxTerms)
	for _, term := range strings.FieldsFunc(string(utf16.Decode(query[:min(maxQuery, len(query))])), searchSpace) {
		if seen[term] {
			continue
		}
		seen[term] = true
		terms = append(terms, term)
		if len(terms) == maxTerms {
			break
		}
	}
	hits := make([]object, 0, maxHits)
	result := object{"results": hits, "hasMore": false}
	if len(terms) == 0 {
		return Success(result)
	}
	book := v.groupBook(room)
	before, bounded := integer(body["before"])
	offset := number(body["offset"])
	for i := len(book) - 1; i >= 0; i-- {
		row := book[i]
		if seq, ok := integer(row["seq"]); bounded && (!ok || seq >= before) {
			continue
		}
		text := strings.ToLower(str(row["text"]))
		if strings.TrimFunc(text, searchSpace) == "" {
			continue
		}
		matched := true
		for _, term := range terms {
			if !strings.Contains(text, term) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		if offset > 0 {
			offset--
			continue
		}
		if len(hits) == maxHits {
			result["hasMore"] = true
			break
		}
		hit := groupSearchLine(row)
		if i > 0 {
			if neighbor := groupSearchLine(book[i-1]); neighbor != nil {
				hit["before"] = neighbor
			}
		}
		if i+1 < len(book) {
			if neighbor := groupSearchLine(book[i+1]); neighbor != nil {
				hit["after"] = neighbor
			}
		}
		hits = append(hits, hit)
	}
	result["results"] = hits
	return Success(result)
}

func searchSpace(r rune) bool {
	return unicode.IsSpace(r) && r != '\u0085' || r == '\ufeff'
}

func groupSearchLine(row object) object {
	if strings.TrimFunc(str(row["text"]), searchSpace) == "" {
		return nil
	}
	line := selectKeys(row, "seq", "time", "text", "botId")
	if name, ok := row["who"]; ok {
		line["name"] = name
	}
	return line
}

func groupRange(ws *workspace, room object, book []object, body object) object {
	rows := []object{}
	result := object{"rows": rows, "open": false, "speaking": []string{}}
	fromValue, given := body["from"]
	from, scalar := coercedInteger(fromValue)
	if room == nil || !given || !scalar {
		return result
	}
	endValue, bounded := body["to"]
	end, scalar := coercedInteger(endValue)
	if bounded && !scalar {
		return result
	}
	if !bounded {
		anchor := str(body["anchor"])
		at := -1
		for i, row := range book {
			if str(row["event"]) == "anchor" && anchor != "" && str(row["id"]) == anchor {
				at = i
				break
			}
		}
		for _, row := range book[at+1:] {
			next, ok := integer(row["from"])
			if !ok || str(row["event"]) != "anchor" || at < 0 && next <= from {
				continue
			}
			if !bounded || end > next-1 {
				end, bounded = next-1, true
			}
			if at >= 0 {
				break
			}
		}
	}
	for _, row := range book {
		seq, hasSeq := integer(row["seq"])
		if !hasSeq || seq < from || bounded && seq > end || yes(row["session"]) {
			continue
		}
		if visible := groupRow(ws, row); visible != nil {
			rows = append(rows, visible)
		}
	}
	result["rows"], result["open"], result["active"] = rows, !bounded, false
	return result
}

func groupRow(ws *workspace, row object) object {
	id := firstString(row["botId"], row["about"])
	bot := ws.entity("bots", id)
	kind := str(row["kind"])
	if kind == "" && row["botId"] == nil {
		out := selectKeys(row, "text", "time", "via")
		out["kind"] = "user"
		return out
	}
	out := selectKeys(row, "time")
	if id != "" {
		out["botId"] = id
	}
	name := row["who"]
	if kind == "notice" {
		name = first(stringsOf(row["names"]))
	}
	if s := firstString(bot["name"], name); s != "" {
		out["name"] = s
	}
	if color := bot["color"]; color != nil {
		out["color"] = color
	}
	if kind != "" {
		out["kind"] = kind
	}
	switch kind {
	case "notice":
		return noticeRow(out, row, bot)
	case "":
		for k, value := range selectKeys(row, "text", "duration", "claims", "changes", "work") {
			out[k] = value
		}
	case "lookup":
		if text, ok := row["text"]; ok {
			out["text"] = text
		}
	default:
		for k, value := range selectKeys(row, "changes", "work") {
			out[k] = value
		}
	}
	return out
}

func noticeRow(out, row, bot object) object {
	reason := str(row["reason"])
	out["kind"] = reason
	switch reason {
	case "failed":
		for key, value := range selectKeys(row, "code", "status") {
			out[key] = value
		}
		out["text"] = nonNull(row["message"], row["detail"])
	case "helper-failed":
		for key, value := range selectKeys(row, "stopReason", "helper") {
			out[key] = value
		}
		out["text"] = row["detail"]
	case "missed", "admin-passed":
	case "paused":
		for key, value := range selectKeys(row, "idle", "limit", "names") {
			out[key] = value
		}
		out["count"] = nonNull(row["count"], row["limit"])
		out["name"] = firstString(bot["name"], row["from"])
	case "folder":
		return object{"kind": reason, "time": row["time"], "text": "The group's folder " + str(row["path"]) + " is gone, so its members work in the team workspace; set the group's folder again in the group's settings."}
	case "goal":
		fields := clone(row)
		for _, key := range []string{"who", "reason", "seq", "about"} {
			delete(fields, key)
		}
		fields["kind"] = reason
		return fields
	default:
		return nil
	}
	return out
}
