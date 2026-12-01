package host

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// What a Bot's chat shows about its connector tools (connector-tools.js
// ConnectorTools.view, the details drawer's 连接器工具): for each tool, whether
// the Bot's last tool list (a model request, or a CLI's tools/list over its
// loopback server) had it, why it is not usable now, and the last call's receipt.

type receipt struct {
	at     int64
	err    bool
	callID string
}

type observation struct {
	route    string
	names    []string
	listedAt int64
	pending  map[string]string // call id → tool name
	results  map[string]receipt
}

// observation returns a session's record, fresh when the route changed.
func (h *connectorHub) observationLocked(sessionID, route string) *observation {
	item := h.observed[sessionID]
	if item == nil || item.route != route {
		item = &observation{route: route, pending: map[string]string{}, results: map[string]receipt{}}
		h.observed[sessionID] = item
	}
	return item
}

// listed records the connector tools a session was offered.
func (h *connectorHub) listed(sessionID, route string, names []string) {
	var mine []string
	known := map[string]bool{}
	h.mu.Lock()
	for _, m := range h.mounts {
		for _, tool := range m.tools {
			known[tool.public] = true
		}
	}
	for _, name := range names {
		if known[name] {
			mine = append(mine, name)
		}
	}
	item := h.observationLocked(sessionID, route)
	item.names = mine
	item.listedAt = h.r.now()
	h.mu.Unlock()
}

// botSession reports a Bot's own private chat part.
func (h *connectorHub) botSession(sessionID string) bool {
	owner := teamView{h.r}.Owner(sessionID)
	return owner.BotID != "" && owner.Kind == turns.PrivateChat
}

// observeRequest sees a model request (core: llm/stream): a Bot's own round, not
// an auxiliary request of Godbot's, shows the tools it was offered.
func (h *connectorHub) observeRequest(req llm.Request) {
	if req.Purpose != "" || req.SessionID == "" || isLocalRef(req.Provider+"/"+req.Model) || !h.botSession(req.SessionID) {
		return
	}
	names := make([]string, 0, len(req.Tools))
	for _, tool := range req.Tools {
		names = append(names, tool.Name)
	}
	h.listed(req.SessionID, req.Provider, names)
}

// event sees a session's tool calls and results.
func (h *connectorHub) event(sessionID string, e session.Event) {
	if e.Type != session.TypeToolCall && e.Type != session.TypeToolResult && e.Type != session.TypeTurnEnd {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	item := h.observed[sessionID]
	if item == nil {
		return
	}
	switch e.Type {
	case session.TypeTurnEnd:
		clear(item.pending)
	case session.TypeToolCall:
		var data struct {
			CallID string `json:"callId"`
			Name   string `json:"name"`
		}
		if json.Unmarshal(e.Data, &data) == nil && strings.HasPrefix(data.Name, "mcp__") && h.knownToolLocked(data.Name) {
			item.pending[data.CallID] = data.Name
		}
	case session.TypeToolResult:
		var data struct {
			Message struct {
				ToolCallID string `json:"toolCallId"`
				IsError    bool   `json:"isError"`
			} `json:"message"`
		}
		if json.Unmarshal(e.Data, &data) != nil {
			return
		}
		name := item.pending[data.Message.ToolCallID]
		if name == "" {
			return
		}
		delete(item.pending, data.Message.ToolCallID)
		at := e.Time
		if at == 0 {
			at = h.r.now()
		}
		item.results[name] = receipt{at: at, err: data.Message.IsError, callID: data.Message.ToolCallID}
	}
}

func (h *connectorHub) knownToolLocked(name string) bool {
	for _, m := range h.mounts {
		for _, tool := range m.tools {
			if tool.public == name {
				return true
			}
		}
	}
	return false
}

// toolsView is the connector.tools dispatch.
func (h *connectorHub) toolsView(ctx context.Context, botID, sessionID string) (any, error) {
	owner := teamView{h.r}.Owner(sessionID)
	var model string
	var exists bool
	h.r.read(func(st *teamState) {
		if bot := st.bot(botID); bot != nil {
			exists = true
			model = firstString(bot["model"], bot["appliedModel"])
		}
	})
	if !exists || owner.Kind != turns.PrivateChat || owner.BotID != botID {
		return nil, refused("请选择当前成员的私聊。")
	}
	configured, _ := splitRef(model)
	var started bool
	if err := h.r.home.Main.QueryRowContext(ctx, "SELECT count(*) > 0 FROM sessions WHERE id = ?", sessionID).Scan(&started); err != nil {
		started = false
	}
	view := h.view()
	saved := h.saved()
	h.mu.Lock()
	defer h.mu.Unlock()
	history := h.observed[sessionID]
	var last *observation
	if history != nil && (configured == "" || history.route == configured) {
		last = history
	}
	route := configured
	if route == "" && last != nil {
		route = last.route
	}
	cli := isLocalRef(route + "/x")
	rows := []any{}
	for _, raw := range objects(view["connectors"]) {
		if str(raw["state"]) == "off" {
			continue
		}
		id := str(raw["id"])
		enabled := !slices.Contains(strs(raw["offFor"]), botID)
		m := h.mounts[id]
		toolRows := []any{}
		if m != nil {
			available := h.usable(saved, m, botID)
			for _, tool := range m.tools {
				reason := ""
				switch {
				case !enabled:
					reason = "该成员已停用"
				case cli && tool.unsupported != "":
					reason = tool.unsupported
				case str(raw["state"]) != "ready":
					reason = "连接器尚未就绪"
				case !started:
					reason = "等待会话启动"
				case !available:
					reason = "当前会话未获准"
				}
				row := object{"name": tool.public, "listed": last != nil && slices.Contains(last.names, tool.public)}
				if reason != "" {
					row["reason"] = reason
				}
				if last != nil {
					if result, ok := last.results[tool.public]; ok {
						row["result"] = object{"at": result.at, "error": result.err, "callId": result.callID}
					}
				}
				toolRows = append(toolRows, row)
			}
		}
		rows = append(rows, object{"id": id, "name": raw["name"], "state": raw["state"], "enabled": enabled,
			"readOnly": yes(raw["readOnly"]), "tools": toolRows})
	}
	var listedAt any
	if last != nil {
		listedAt = last.listedAt
	}
	return object{"botId": botID, "sessionId": sessionID, "route": route, "listedAt": listedAt, "rows": rows}, nil
}

// --- the connector team tools ------------------------------------------------------------

// listConnectors is list_connectors.
func (h *connectorHub) listConnectors(call agent.ToolCall) (agent.ToolResult, error) {
	botID := h.r.botOfSession(call.SessionID)
	if botID == "" {
		return agent.TextResult("Only Bots on the team can use list_connectors."), nil
	}
	saved := h.saved()
	mailAccounts := len(objects(obj(saved["mail"])["accounts"])) > 0
	var lines []string
	entries := h.entries(saved)
	credentials := map[string]bool{}
	for _, entry := range entries {
		credentials[entry.ID] = entry.ID != "mail" && h.hasCredential(saved, entry)
	}
	h.mu.Lock()
	for _, entry := range entries {
		if entry.ID == "mail" && !mailAccounts {
			continue
		}
		connected := false
		if entry.ID == "mail" {
			connected = mailAccounts
		} else {
			_, mounted := h.mounts[entry.ID]
			_, hasStatus := h.statuses[entry.ID]
			connected = (!hasStatus && mounted) || credentials[entry.ID]
		}
		state := "not connected"
		if connected {
			state = "connected"
		}
		line := "- " + entry.Name + " (" + entry.ID + ") — " + entry.About + " — " + state
		if slices.Contains(offFor(saved, entry.ID), botID) {
			line += "; turned off for you"
		}
		lines = append(lines, line)
	}
	h.mu.Unlock()
	if len(lines) == 0 {
		return agent.TextResult("No connectors are set up."), nil
	}
	return agent.TextResult(strings.Join(append([]string{"Connectors:"}, lines...), "\n")), nil
}

// requestConnector is request_connector: a card in the Bot's own chat asking the
// user to connect a service.
func (h *connectorHub) requestConnector(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		ID      string `json:"id"`
		Purpose string `json:"purpose"`
	}
	_ = json.Unmarshal(call.Arguments, &args)
	id := strings.TrimSpace(args.ID)
	saved := h.saved()
	entry, ok := h.entryFor(saved, id)
	if id == "mail" {
		entry, ok = connectorEntry{}, false
		for _, item := range h.entries(saved) {
			if item.ID == "mail" {
				entry, ok = item, true
			}
		}
	}
	if !ok {
		return agent.TextResult("No connector named " + id + "."), nil
	}
	owner := teamView{h.r}.Owner(call.SessionID)
	botID := owner.BotID
	if botID == "" {
		return agent.TextResult("Only Bots on the team can use request_connector."), nil
	}
	connected := h.hasCredential(saved, entry)
	if id == "mail" {
		connected = len(objects(obj(saved["mail"])["accounts"])) > 0
	}
	h.mu.Lock()
	signIn := h.statuses[id].state == "needs-sign-in"
	h.mu.Unlock()
	off := slices.Contains(offFor(saved, id), botID)
	if connected && !signIn && !off {
		return agent.TextResult(entry.Name + " is already connected; use its tools (mcp__" + id + "__*)."), nil
	}
	if off {
		return agent.TextResult(entry.Name + " is turned off for you. The user can turn it on in your details."), nil
	}
	if owner.Kind == turns.GroupMember {
		return agent.TextResult("Connector cards only work in your own chat. Tell the group you will ask the user in your own chat, and call request_connector there."), nil
	}
	if owner.Kind != turns.PrivateChat {
		return agent.TextResult("Connector cards only work in your current own chat."), nil
	}
	now := h.r.now()
	err := h.r.change(ctx, func(st *teamState) error {
		bot := st.bot(botID)
		requests := st.objectField("connectorRequests")
		list := listOf(requests[botID])
		here := conversationID(bot, call.SessionID)
		for _, item := range list {
			request := obj(item)
			if request != nil && str(request["status"]) == "pending" && str(request["connectorId"]) == id &&
				replacesCard(bot, str(request["sessionId"]), here) {
				request["status"], request["settledAt"] = "canceled", now
			}
		}
		card := object{"id": h.r.cfg.NewID(), "sessionId": call.SessionID, "connectorId": id, "name": entry.Name,
			"purpose": clip(strings.TrimSpace(args.Purpose), 300), "status": "pending", "askedAt": now}
		if call.CallID != "" {
			card["callId"] = call.CallID
		}
		list = append(list, card)
		for len(list) > maxConnectorRequests {
			at := slices.IndexFunc(list, func(item any) bool { return str(obj(item)["status"]) != "pending" })
			if at < 0 {
				at = 0
			}
			list = slices.Delete(list, at, at+1)
		}
		requests[botID] = list
		st.touch("connectorRequests")
		return nil
	})
	if err != nil {
		return agent.ToolResult{}, err
	}
	result := agent.TextResult(fmt.Sprintf("The card asking the user to connect %s is on screen. A note arrives when the user connects or dismisses it.", entry.Name))
	result.ConcludesTurn = true
	return result, nil
}

// --- conversations (core/threads.js) ---------------------------------------------------------

func endsConversation(part object) bool {
	return yes(part["manual"]) || yes(part["cut"]) || str(part["fallback"]) == "manual"
}

type conversationRow struct {
	id      string
	head    string
	parts   []string
	endedAt int64
}

// conversations are a Bot's live conversations then the archived ones.
func conversations(bot object) []conversationRow {
	var open, archived []conversationRow
	threads := []object{bot}
	openParts := objects(bot["openParts"])
	for i := len(openParts) - 1; i >= 0; i-- {
		threads = append(threads, openParts[i])
	}
	for index, thread := range threads {
		var parts []string
		for _, segment := range objects(thread["segments"]) {
			parts = append(parts, str(segment["sessionId"]))
			if !endsConversation(segment) {
				continue
			}
			ended, _ := integer(segment["endedAt"])
			archived = append(archived, conversationRow{id: parts[0], head: str(segment["sessionId"]), parts: parts, endedAt: ended})
			parts = nil
		}
		head := str(thread["sessionId"])
		if index == 0 {
			head = currentPart(bot)
		}
		parts = append(parts, head)
		open = append(open, conversationRow{id: parts[0], head: head, parts: parts})
	}
	slices.SortStableFunc(archived, func(a, b conversationRow) int {
		switch {
		case a.endedAt > b.endedAt:
			return -1
		case a.endedAt < b.endedAt:
			return 1
		}
		return 0
	})
	return append(open, archived...)
}

// conversationID is the conversation a part belongs to ("" for none).
func conversationID(bot object, part string) string {
	if bot == nil || part == "" {
		return ""
	}
	for _, row := range conversations(bot) {
		if slices.Contains(row.parts, part) {
			return row.id
		}
	}
	return ""
}

// liveThread reports a part that heads one of a Bot's live threads.
func liveThread(bot object, part string) bool {
	if currentPart(bot) == part {
		return true
	}
	for _, open := range objects(bot["openParts"]) {
		if str(open["sessionId"]) == part {
			return true
		}
	}
	return false
}

// liveConversationHead is the part a conversation goes on in now, for any of its
// parts: none for a closed conversation or a part outside the Bot's own chat.
func liveConversationHead(bot object, part string) string {
	if bot == nil || part == "" {
		return ""
	}
	if liveThread(bot, part) {
		return part
	}
	find := func(segments []object, head string) string {
		at := slices.IndexFunc(segments, func(segment object) bool { return str(segment["sessionId"]) == part })
		if at < 0 {
			return ""
		}
		for _, segment := range segments[at:] {
			if endsConversation(segment) {
				return ""
			}
		}
		return head
	}
	if head := find(objects(bot["segments"]), currentPart(bot)); head != "" {
		return head
	}
	for _, open := range objects(bot["openParts"]) {
		if head := find(objects(open["segments"]), str(open["sessionId"])); head != "" {
			return head
		}
	}
	return ""
}

// replacesCard reports a waiting card a new one replaces: the same
// conversation's own, or one whose conversation was closed.
func replacesCard(bot object, askedIn, here string) bool {
	return liveConversationHead(bot, askedIn) == "" || conversationID(bot, askedIn) == here
}
