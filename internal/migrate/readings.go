package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const (
	bridgeReadingsFile = "migration-readings.json"
	maxReadingsBytes   = 256 << 20
	maxReadingsPages   = 100_000
)

var bridgePhases = []string{"todo", "doing", "attention", "review", "done", "history"}

var errBridgeReading = errors.New("bridge reading was unavailable or invalid")

type bridgeReading struct {
	Endpoint string         `json:"endpoint"`
	Payload  map[string]any `json:"payload"`
	Value    any            `json:"value"`
}

type bridgeReadings struct {
	Schema     int             `json:"schema"`
	CapturedAt int64           `json:"capturedAt"`
	Checks     []bridgeReading `json:"checks"`
}

// The snapshot manifest seals the export with the rest of the source. Read the
// installed Go team's projections through the same service as its Web UI, with
// no writer, scheduler, provider connections or relay attached.
func verifyBridgeReadings(ctx context.Context, result *Verification, home *store.Home, source string) error {
	result.Checks["bridgeReadings"] = 0
	info, err := os.Lstat(filepath.Join(source, bridgeReadingsFile))
	if errors.Is(err, os.ErrNotExist) {
		var version string
		_ = home.Main.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'sourceVersion'").Scan(&version)
		if strings.HasPrefix(version, "0.3.") {
			result.block("bridge-readings-missing")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxReadingsBytes {
		result.block("bridge-readings-invalid")
		return nil
	}
	f, err := os.Open(filepath.Join(source, bridgeReadingsFile))
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, maxReadingsBytes+1))
	var readings bridgeReadings
	if err := dec.Decode(&readings); err != nil || dec.Decode(new(any)) != io.EOF || !readings.complete() {
		result.block("bridge-readings-invalid")
		return nil
	}
	root, err := os.OpenRoot(home.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	captured := time.UnixMilli(readings.CapturedAt)
	service := team.NewService(team.NewRepository(home, root), team.Config{Context: ctx, Now: func() time.Time { return captured }})
	for _, check := range readings.Checks {
		if err := ctx.Err(); err != nil {
			return err
		}
		got, err := check.read(ctx, service)
		result.Checks["bridgeReadings"]++
		switch {
		case err != nil:
			result.Checks["bridgeUnreadable"]++
			result.Checks["bridgeUnreadable:"+check.Endpoint]++
		case !reflect.DeepEqual(check.identity(check.Value), check.identity(got)):
			result.Checks["bridgeContentDifferences"]++
			result.Checks["bridgeContentDifferences:"+check.Endpoint]++
		case !reflect.DeepEqual(check.presentation(check.Value), check.presentation(got)):
			result.Checks["bridgePresentationDifferences"]++
			result.Checks["bridgePresentationDifferences:"+check.Endpoint]++
		}
	}
	if result.Checks["bridgeUnreadable"] > 0 {
		result.block("bridge-reading-unavailable")
	}
	if result.Checks["bridgeContentDifferences"] > 0 {
		result.block("bridge-reading-content-differs")
	}
	if result.Checks["bridgePresentationDifferences"] > 0 {
		result.warn("bridge-reading-presentation-differs")
	}
	return nil
}

// Require every reading described by the captured workspace and board. In
// particular, a truncated or empty export cannot turn comparison into success.
func (r bridgeReadings) complete() bool {
	if r.Schema != 1 || r.CapturedAt <= 0 || len(r.Checks) == 0 || r.Checks[0].Endpoint != "state" {
		return false
	}
	state := readingObject(r.Checks[0].Value)
	if _, ok := state["revision"].(float64); !ok {
		return false
	}
	want := map[string]bool{"state": true, "schedules": true}
	add := func(endpoint string, keys ...string) { want[readingKey(endpoint, keys...)] = true }
	for _, field := range []string{"bots", "rooms", "sections", "models"} {
		if _, ok := state[field].([]any); !ok {
			return false
		}
	}
	for _, raw := range readingArray(state["bots"]) {
		bot := readingObject(raw)
		id, ok := bot["id"].(string)
		if !ok || id == "" {
			return false
		}
		parts := append([]any{bot["sessionId"]}, readingArray(bot["parts"])...)
		for _, raw := range readingArray(bot["conversations"]) {
			parts = append(parts, readingArray(readingObject(raw)["parts"])...)
		}
		for _, raw := range readingArray(bot["openParts"]) {
			part := readingObject(raw)
			parts = append(parts, part["sessionId"])
			parts = append(parts, readingArray(part["parts"])...)
		}
		for _, raw := range parts {
			part, ok := raw.(string)
			if !ok || part == "" {
				return false
			}
			add("chat", id, part)
		}
		if state["memory"] != false {
			add("memory-view", "botId", id)
		}
		add("usage-summary", id)
	}
	for _, field := range []string{"rooms", "sections"} {
		param := "sectionId"
		if field == "rooms" {
			param = "roomId"
		}
		for _, raw := range readingArray(state[field]) {
			id, ok := readingObject(raw)["id"].(string)
			if !ok || id == "" {
				return false
			}
			if field == "rooms" {
				add("room-chat", id)
			}
			if state["memory"] != false {
				add("memory-view", param, id)
			}
		}
	}
	cards := map[string]bool{}
	for _, phase := range bridgePhases {
		add("board-view", phase)
	}
	for _, check := range r.Checks {
		if check.Endpoint != "board-view" {
			continue
		}
		for _, raw := range readingArray(check.Value) {
			id, ok := readingObject(raw)["id"].(string)
			if !ok || id == "" || cards[id] {
				return false
			}
			cards[id] = true
			add("board-item", id)
		}
	}
	for _, check := range r.Checks {
		key := check.key()
		if !want[key] || !check.validValue() {
			return false
		}
		delete(want, key)
	}
	return len(want) == 0
}

func readingKey(endpoint string, keys ...string) string {
	b, _ := json.Marshal(append([]string{endpoint}, keys...))
	if len(keys) == 0 {
		return endpoint
	}
	return string(b)
}

func (r bridgeReading) key() string {
	get := func(key string) string { x, _ := r.Payload[key].(string); return x }
	if r.Payload == nil {
		return ""
	}
	switch r.Endpoint {
	case "state", "schedules":
		if len(r.Payload) == 0 {
			return r.Endpoint
		}
	case "chat":
		if len(r.Payload) == 2 {
			return readingKey(r.Endpoint, get("botId"), get("partId"))
		}
	case "room-chat":
		if len(r.Payload) == 1 {
			return readingKey(r.Endpoint, get("roomId"))
		}
	case "usage-summary":
		if len(r.Payload) == 2 && get("timeZone") == "UTC" {
			return readingKey(r.Endpoint, get("botId"))
		}
	case "memory-view":
		if len(r.Payload) == 1 {
			for _, field := range []string{"botId", "roomId", "sectionId"} {
				if id := get(field); id != "" {
					return readingKey(r.Endpoint, field, id)
				}
			}
		}
	case "board-view":
		if limit, ok := r.Payload["limit"].(float64); len(r.Payload) == 2 && ok && limit == 100 {
			return readingKey(r.Endpoint, get("phase"))
		}
	case "board-item":
		if len(r.Payload) == 1 {
			return readingKey(r.Endpoint, get("id"))
		}
	}
	return ""
}

func (r bridgeReading) validValue() bool {
	switch r.Endpoint {
	case "chat", "room-chat", "board-view":
		_, ok := r.Value.([]any)
		return ok
	case "schedules", "memory-view":
		field := "entries"
		if r.Endpoint == "schedules" {
			field = "tasks"
		}
		_, ok := readingObject(r.Value)[field].([]any)
		return ok
	case "board-item":
		return readingObject(r.Value)["id"] == r.Payload["id"]
	default:
		return readingObject(r.Value) != nil
	}
}

func (r bridgeReading) read(ctx context.Context, service *team.Service) (any, error) {
	call := func(payload map[string]any) (any, error) {
		args, _ := json.Marshal(payload)
		reply := service.Call(ctx, team.BrowserOwner, team.Request{Endpoint: r.Endpoint, Payload: args})
		if !reply.OK || reply.Value == nil {
			return nil, errBridgeReading
		}
		raw, err := json.Marshal(reply.Value)
		if err != nil {
			return nil, err
		}
		var value any
		err = json.Unmarshal(raw, &value)
		return value, err
	}
	phase, _ := r.Payload["phase"].(string)
	if r.Endpoint != "chat" && r.Endpoint != "room-chat" && phase == "" {
		return call(r.Payload)
	}
	payload := make(map[string]any, len(r.Payload)+1)
	for key, value := range r.Payload {
		payload[key] = value
	}
	var pages [][]any
	seen := map[string]bool{}
	for {
		value, err := call(payload)
		if err != nil {
			return nil, err
		}
		page, cursorName := readingObject(value), "cursor"
		if phase != "" {
			columns := readingArray(page["columns"])
			if len(columns) != 1 || readingObject(columns[0])["phase"] != phase {
				return nil, errBridgeReading
			}
			page, cursorName = readingObject(columns[0]), "next"
		}
		items, ok := page["items"].([]any)
		if !ok {
			return nil, errBridgeReading
		}
		pages = append(pages, items)
		cursor := page[cursorName]
		if cursor == nil {
			break
		}
		encoded, _ := json.Marshal(cursor)
		if seen[string(encoded)] || len(pages) == maxReadingsPages {
			return nil, errBridgeReading
		}
		seen[string(encoded)] = true
		if phase == "" {
			payload["cursor"] = cursor
		} else {
			payload["after"] = map[string]any{phase: cursor}
		}
	}
	if phase == "" {
		slices.Reverse(pages)
	}
	return append([]any{}, slices.Concat(pages...)...), nil
}

func readingArray(value any) []any           { xs, _ := value.([]any); return xs }
func readingObject(value any) map[string]any { row, _ := value.(map[string]any); return row }

func readingFields(value any, fields ...string) map[string]any {
	row := readingObject(value)
	out := map[string]any{}
	for _, field := range fields {
		if val, ok := row[field]; ok {
			out[field] = val
		}
	}
	return out
}

func readingRows(value any, fields ...string) []map[string]any {
	rows := []map[string]any{}
	for _, row := range readingArray(value) {
		rows = append(rows, readingFields(row, fields...))
	}
	return rows
}

func (r bridgeReading) identity(value any) any {
	row := readingObject(value)
	switch r.Endpoint {
	case "state":
		ids := readingFields(value, "revision", "workspaceId", "mainBotIds")
		ids["bots"] = readingRows(row["bots"], "id", "sessionId", "parts", "conversations", "openParts")
		ids["rooms"] = readingRows(row["rooms"], "id", "sessionId", "ownParts", "parts", "members")
		ids["sections"] = readingRows(row["sections"], "id")
		return ids
	case "chat", "room-chat":
		messages := []map[string]any{}
		for _, item := range readingArray(value) {
			switch readingObject(item)["kind"] {
			case "user", "bot", "post":
				messages = append(messages, readingFields(item, "id", "kind", "sessionId", "seq", "botId", "text", "texts", "imageRefs"))
			}
		}
		return messages
	case "board-view":
		return readingRows(value, "id")
	case "board-item":
		return row["id"]
	case "schedules":
		return readingRows(row["tasks"], "id", "sessionId")
	case "memory-view":
		return readingRows(row["entries"], "id", "scope", "topic", "text")
	}
	return nil
}

func (r bridgeReading) presentation(value any) any {
	switch r.Endpoint {
	case "state":
		fields := readingFields(value, "revision", "workspaceId", "mainBotIds", "bots", "rooms", "sections", "models", "defaultModel", "profileDefaultModel", "memory")
		for _, raw := range readingArray(fields["bots"]) {
			bot := readingObject(raw)
			for _, field := range []string{"lastAt", "preview", "waiting", "blocked"} {
				delete(bot, field)
			}
		}
		return fields
	case "board-item":
		row := readingObject(value)
		for _, field := range []string{"readOnly", "canEdit", "actions", "reviewBlocked", "pending"} {
			delete(row, field)
		}
	case "memory-view":
		row := readingObject(value)
		delete(row, "summarizing")
	case "usage-summary":
		row := readingObject(value)
		delete(row, "scanning")
	}
	return value
}
