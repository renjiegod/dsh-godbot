package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

// maxEventRecords bounds one session/events answer.
const maxEventRecords = 5000

// RPC serves the methods only a running team has: dsh's session controller
// methods the Web composer and the release e2e suite call (typert
// session/prompt, session/updateQueue, session/state and session/events, with
// their {request} parameter), over the turn engine.
func (r *Runtime) RPC(ctx context.Context, method string, args json.RawMessage) (team.Reply, bool) {
	r.updateDrain.RLock()
	defer r.updateDrain.RUnlock()
	if r.updateDraining {
		return team.Failure("bot/refused", "Godbot is restarting after an update."), true
	}
	switch method {
	case "account":
		return r.accountRPC(ctx, args), true
	case "clusterManage":
		return r.clusterManage(ctx, args), true
	case "workbench":
		return r.workbenches.Handle(ctx, args), true
	case "machine", "machineHost":
		return r.machineRPC(ctx, method, args), true
	case "dispatch":
		return r.dispatch(ctx, args), true
	case "terminalStatus", "terminalOpen", "terminalRead", "terminalWrite", "terminalResize", "terminalClose":
		return r.terminalRPC(ctx, method, args), true
	case "commands/list":
		var body struct {
			AgentID string `json:"agentId"`
		}
		_ = json.Unmarshal(args, &body)
		return team.Success(r.commandsList(body.AgentID)), true
	case "session/prompt":
		return r.rpcPrompt(ctx, args), true
	case "session/updateQueue":
		return r.rpcUpdateQueue(ctx, args), true
	case "session/state":
		return r.rpcState(ctx, args), true
	case "session/events":
		var body struct {
			Request struct {
				Address struct {
					Kind      string `json:"kind"`
					SessionID string `json:"sessionId"`
				} `json:"address"`
				AfterSeq *int64 `json:"afterSeq"`
			} `json:"request"`
		}
		if err := json.Unmarshal(args, &body); err != nil || body.Request.Address.Kind != "session" || body.Request.Address.SessionID == "" {
			return team.Failure("bot/invalid", "session/events needs a session address."), true
		}
		from := int64(0)
		if body.Request.AfterSeq != nil {
			from = *body.Request.AfterSeq + 1
		}
		events, err := r.db.Read(ctx, body.Request.Address.SessionID, from)
		if errors.Is(err, session.ErrNotFound) {
			return team.Failure("bot/not-found", "Unknown session."), true
		}
		if err != nil {
			return team.Failure("bot/internal", "Could not read the session."), true
		}
		more := len(events) > maxEventRecords
		if more {
			events = events[:maxEventRecords]
		}
		records := make([]any, 0, len(events))
		for _, event := range events {
			records = append(records, map[string]any{"event": event})
		}
		return team.Success(map[string]any{"records": records, "more": more}), true
	}
	return team.Reply{}, false
}

// engineFailure answers an engine rejection with its session controller code
// (session/agent-busy, session/steer-unavailable, …).
func engineFailure(err error) team.Reply {
	var te *turns.Error
	if errors.As(err, &te) {
		return team.Failure(te.Code, te.Message)
	}
	var r refusal
	if errors.As(err, &r) {
		return team.Failure(r.code, r.message)
	}
	return team.Failure("bot/internal", err.Error())
}

type promptBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	MediaType string `json:"mediaType"`
	Data      string `json:"data"`
	Name      string `json:"name"`
}

// rpcPrompt is session/prompt: one prompt queued or steered into a session.
func (r *Runtime) rpcPrompt(ctx context.Context, args json.RawMessage) team.Reply {
	var body struct {
		Request struct {
			RequestID      string        `json:"requestId"`
			SessionID      string        `json:"sessionId"`
			Mode           string        `json:"mode"`
			Content        []promptBlock `json:"content"`
			ClientTimeZone string        `json:"clientTimeZone"`
		} `json:"request"`
	}
	if err := json.Unmarshal(args, &body); err != nil || body.Request.SessionID == "" || body.Request.RequestID == "" ||
		(body.Request.Mode != "queue" && body.Request.Mode != "steer") {
		return team.Failure(turns.CodeBadRequest, "session/prompt needs a requestId, a sessionId and a queue or steer mode.")
	}
	sessionID, err := r.target(body.Request.SessionID)
	if err != nil {
		return engineFailure(err)
	}
	if err := r.ensureSession(ctx, sessionID); err != nil {
		return engineFailure(err)
	}
	var content []llm.Block
	for _, block := range body.Request.Content {
		switch block.Type {
		case "text":
			content = append(content, llm.Text(block.Text))
		case "image":
			data, err := base64.StdEncoding.DecodeString(block.Data)
			if err != nil || !stagedTypes[block.MediaType] {
				return team.Failure("session/attachment-invalid", "This is not an image Godbot can send.")
			}
			saved, err := r.files.SaveImage(ctx, data, block.MediaType, block.Name)
			if err != nil {
				return team.Failure("session/attachment-invalid", strings.TrimPrefix(err.Error(), "attachment: "))
			}
			content = append(content, llm.Block{Type: llm.BlockImage, Attachment: mustJSON(saved)})
		default:
			return team.Failure(turns.CodeBadRequest, "Unsupported prompt content "+block.Type+".")
		}
	}
	err = r.engine.Prompt(ctx, turns.PromptRequest{RequestID: body.Request.RequestID, SessionID: sessionID,
		Mode: turns.Mode(body.Request.Mode), Content: content, ClientTimeZone: body.Request.ClientTimeZone})
	if err != nil {
		return engineFailure(err)
	}
	return team.Success(map[string]any{"accepted": true})
}

// rpcUpdateQueue is session/updateQueue: edit, remove or steer a queued input.
func (r *Runtime) rpcUpdateQueue(ctx context.Context, args json.RawMessage) team.Reply {
	var body struct {
		Request struct {
			SessionID string `json:"sessionId"`
			ItemID    string `json:"itemId"`
			Action    struct {
				Kind    string        `json:"kind"`
				Content []promptBlock `json:"content"`
			} `json:"action"`
		} `json:"request"`
	}
	if err := json.Unmarshal(args, &body); err != nil || body.Request.SessionID == "" || body.Request.ItemID == "" {
		return team.Failure(turns.CodeBadRequest, "session/updateQueue needs a sessionId, an itemId and an action.")
	}
	var content []llm.Block
	for _, block := range body.Request.Action.Content {
		if block.Type != "text" {
			return team.Failure(turns.CodeBadRequest, "A queued input is edited with text only.")
		}
		content = append(content, llm.Text(block.Text))
	}
	sessionID, err := r.target(body.Request.SessionID)
	if err != nil {
		return engineFailure(err)
	}
	action := turns.QueueAction(body.Request.Action.Kind)
	removed := ""
	if action == turns.QueueRemove {
		removed = r.queuedWeixinRequest(ctx, sessionID, body.Request.ItemID)
	}
	err = r.engine.UpdateQueue(ctx, sessionID, body.Request.ItemID, action, content)
	if err != nil {
		return engineFailure(err)
	}
	if removed != "" && r.queuedWeixinRequest(ctx, sessionID, body.Request.ItemID) == "" {
		r.telegramIM.removeWeixinQueueReply(ctx, sessionID, removed)
	}
	return team.Success(map[string]any{"accepted": true})
}

// rpcState is a subset of session/state: whether a turn runs and the inputs that
// wait, next-step first, so a composer can steer or edit a queued one.
func (r *Runtime) rpcState(ctx context.Context, args json.RawMessage) team.Reply {
	var body struct {
		Request struct {
			SessionID string `json:"sessionId"`
		} `json:"request"`
	}
	if err := json.Unmarshal(args, &body); err != nil || body.Request.SessionID == "" {
		return team.Failure(turns.CodeBadRequest, "session/state needs a sessionId.")
	}
	sessionID, err := r.target(body.Request.SessionID)
	if err != nil {
		return engineFailure(err)
	}
	nextStep, nextTurn, err := r.engine.Pending(ctx, sessionID)
	if err != nil {
		return engineFailure(err)
	}
	view, running := r.engine.Turn(sessionID)
	state := map[string]any{"sessionId": sessionID, "status": "idle",
		"queue": map[string]any{"nextStep": nonNil(nextStep), "nextTurn": nonNil(nextTurn)}}
	if running {
		state["status"] = "running"
		state["turn"] = view.Turn
	}
	return team.Success(state)
}

func nonNil(messages []llm.Message) []llm.Message {
	if messages == nil {
		return []llm.Message{}
	}
	return messages
}
