package team

import (
	"context"
	"encoding/json"
	"slices"
)

// WorkbenchScope is attached by the target owner to the one-time pairing offer.
const WorkbenchScope = "workbench"

var workbenchCapabilities = map[string]string{
	"hello": "state", "state": "state", "chat": "chat", "room-chat": "room-chat",
	"send": "send", "board-view": "work-board-v1", "board-action": "work-board-v1",
	"board-discussion": "work-board-discussion-v1", "board-comment": "work-board-discussion-v1",
}

func WorkbenchCapability(endpoint string) string { return workbenchCapabilities[endpoint] }

// ServeWorkbench bounds what even a modified controller can request. The device's
// saved enrollment on this computer is the authority for reaching this path.
func ServeWorkbench(ctx context.Context, call func(context.Context, Caller, Request) Reply, req Request) Reply {
	if WorkbenchCapability(req.Endpoint) == "" {
		return Failure("bot/forbidden", "This operation is outside the workbench grant.")
	}
	var fields object
	if len(req.Payload) > 0 && json.Unmarshal(req.Payload, &fields) != nil {
		return Failure("bot/invalid", "Invalid workbench parameters.")
	}
	switch req.Endpoint {
	case "hello":
		fields = object{"api": []int{1}}
	case "state":
		fields = object{"avatars": "ref"}
	case "chat", "room-chat":
		fields = selectKeys(fields, "botId", "roomId", "partId", "cursor")
	case "send":
		fields = selectKeys(fields, "sessionId", "text", "requestId")
		if !sendRequestID.MatchString(str(fields["requestId"])) {
			return Failure("bot/invalid", "Sending requires a request ID.")
		}
		state := call(ctx, PhoneOwner, Request{Endpoint: "state", Payload: json.RawMessage(`{"avatars":"ref"}`)})
		if !state.OK || state.Value == nil {
			return state
		}
		if !workbenchChatTarget(obj(*state.Value), str(fields["sessionId"])) {
			return Failure("bot/not-found", "The selected conversation is no longer active on this computer.")
		}
	case "board-action":
		if fields["op"] != "create" {
			return Failure("bot/forbidden", "Only creating a work item is available here.")
		}
		fields = selectKeys(fields, "op", "title", "requestId")
	case "board-comment":
		if fields["op"] != "post" {
			return Failure("bot/forbidden", "Only posting a comment is available here.")
		}
		fields = selectKeys(fields, "op", "id", "body", "requestId")
	case "board-view":
		fields = selectKeys(fields, "limit", "phase", "after")
	case "board-discussion":
		fields = selectKeys(fields, "id", "before", "limit")
	}
	req.Payload, _ = json.Marshal(fields)
	result := call(ctx, PhoneOwner, req)
	if !result.OK || result.Value == nil {
		return result
	}
	switch req.Endpoint {
	case "hello":
		hello := selectKeys(obj(*result.Value), "api", "plugin", "readOnly", "capabilities", "boot")
		hello["capabilities"] = slices.DeleteFunc(stringsOf(hello["capabilities"]), func(name string) bool {
			return name == "agent-routing"
		})
		hello["scope"] = WorkbenchScope
		return Success(hello)
	case "state":
		state := obj(*result.Value)
		out := selectKeys(state, "readOnly", "mainBotId", "partTitles", "revision")
		for _, name := range []string{"bots", "rooms"} {
			rows := []object{}
			for _, row := range objects(state[name]) {
				rows = append(rows, selectKeys(row, "id", "name", "sessionId", "conversations"))
			}
			out[name] = rows
		}
		return Success(out)
	}
	return result
}

// Hidden native sessions and archived conversations are never prompt destinations.
func workbenchChatTarget(state object, id string) bool {
	if id == "" {
		return false
	}
	for _, kind := range []string{"bots", "rooms"} {
		for _, entity := range objects(state[kind]) {
			if str(entity["sessionId"]) == id {
				return true
			}
			for _, conv := range objects(entity["conversations"]) {
				if yes(conv["background"]) && str(conv["head"]) == id {
					return true
				}
			}
		}
	}
	return false
}
