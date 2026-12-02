package host

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/turns"
)

// Toolset is a fixed list of tools offered to every session.
type Toolset struct {
	mu    sync.Mutex
	tools []agent.Tool
}

// NewToolset returns a toolset over tools.
func NewToolset(tools ...agent.Tool) *Toolset { return &Toolset{tools: tools} }

// Add offers more tools.
func (s *Toolset) Add(tools ...agent.Tool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = append(s.tools, tools...)
}

func (s *Toolset) Tools(context.Context, string) ([]agent.Tool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]agent.Tool(nil), s.tools...), nil
}

// BuiltinTools is the host's own small set until P2.5's internal/tools supplies
// dsh's built-in tools and the team tools: ask_user, whose card the team
// channel's answer-question answers.
func BuiltinTools(r *Runtime) *Toolset {
	return NewToolset(r.AskUserTool())
}

const blockingQuestionTool = "ask_user_question"

// AskUserTool is the ask_user team tool (core/tools.js): a question card in the
// Bot's own chat; calling it ends the turn and the answer arrives as the user's
// next message.
func (r *Runtime) AskUserTool() agent.Tool {
	return agent.ToolFunc{
		Schema: llm.ToolSchema{
			Name:        "ask_user",
			Description: "Show the user a short multiple-choice question card in the chat (the user can also type their own answer). Calling it ends your turn; the chosen answer arrives later as the user's next message.",
			Parameters: json.RawMessage(`{"type":"object","properties":{` +
				`"question":{"type":"string","description":"One short question"},` +
				`"options":{"type":"array","description":"Two to four answers","items":{"type":"object","additionalProperties":false,"properties":{"label":{"type":"string","description":"Short answer shown on the option"},"description":{"type":"string","description":"Optional one-line explanation under the label"}},"required":["label"]}},` +
				`"detail":{"type":"string","description":"Optional one-line context shown under the question"},` +
				`"multiSelect":{"type":"boolean","description":"Allow choosing several options"},` +
				`"allowCustom":{"type":"boolean","description":"Also offer a field for an answer in the user's own words"}},` +
				`"required":["question","options"]}`),
		},
		Run: func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
			owner := teamView{r}.Owner(call.SessionID)
			if owner.Kind == turns.GroupMember {
				return agent.TextResult("Question cards only work in your own chat. In a group, ask in your message instead."), nil
			}
			if owner.Kind != turns.PrivateChat {
				return agent.TextResult("Only Bots on the team can use ask_user. Use " + blockingQuestionTool + " if it is available in this session, or ask the user in your reply."), nil
			}
			var args object
			_ = decode(call.Arguments, &args)
			var options []any
			raw, _ := args["options"].([]any)
			for _, item := range raw {
				option := obj(item)
				if label, ok := item.(string); ok {
					option = object{"label": label}
				}
				label := strings.TrimSpace(str(option["label"]))
				if label == "" {
					continue
				}
				row := object{"label": label}
				if description := strings.TrimSpace(str(option["description"])); description != "" {
					row["description"] = description
				}
				options = append(options, row)
				if len(options) == 6 {
					break
				}
			}
			if len(options) == 0 {
				return agent.TextResult("Give at least one option."), nil
			}
			card := object{"id": r.cfg.NewID(), "question": strings.TrimSpace(str(args["question"])), "options": options,
				"multiSelect": yes(args["multiSelect"]), "askedAt": r.now()}
			if call.CallID != "" {
				card["callId"] = call.CallID
			}
			if detail := strings.TrimSpace(str(args["detail"])); detail != "" {
				card["detail"] = detail
			}
			if yes(args["allowCustom"]) {
				card["allowCustom"] = true
			}
			if err := r.change(ctx, func(st *teamState) error {
				st.objectField("questions")[call.SessionID] = card
				st.touch("questions")
				return nil
			}); err != nil {
				return agent.ToolResult{}, err
			}
			r.botNotice(owner.BotID, object{"kind": "question", "sessionId": call.SessionID, "text": card["question"]})
			result := agent.TextResult("The card is on screen; the user's answer arrives as their next message.")
			result.ConcludesTurn = true
			return result, nil
		},
	}
}
