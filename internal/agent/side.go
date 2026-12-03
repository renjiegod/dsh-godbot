package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

const sidePrompt = "godbot/side\nAnswer from the conversation so far, based on progress up to this snapshot, and from this side chat.\nDo not call any tool.\nIf the answer needs information that is not in the conversation, say so.\nNever claim to have done anything."

// SideRequest captures the committed view of a part when a side question is asked.
func (x *Executor) SideRequest(ctx context.Context, id string) (llm.Request, error) {
	log, err := x.read(ctx, id)
	if err != nil {
		return llm.Request{}, err
	}
	route, _, ok := x.sessionRoute(ctx, log)
	if !ok {
		return llm.Request{}, errors.New("this Bot has not called a model yet; send a normal message first")
	}
	view, err := session.ModelView(log)
	if err != nil {
		return llm.Request{}, err
	}
	return llm.Request{Provider: route.Provider, Model: route.Model, ReasoningEffort: route.ReasoningEffort,
		Messages: sideModelView(view), SessionID: id, System: sidePrompt, Purpose: "side",
		MaxTokens: route.reserve(), ResolveImage: x.resolveImage}, nil
}

// An in-progress turn may still owe the model a result for a tool call.
func sideModelView(view []llm.Message) []llm.Message {
	end := len(view)
	for end > 0 && view[end-1].Role == llm.RoleTool {
		end--
	}
	if end == 0 {
		return nil
	}
	results := make(map[string]bool, len(view)-end)
	for _, message := range view[end:] {
		results[message.ToolCallID] = true
	}
	for _, block := range view[end-1].Content {
		if block.Type == llm.BlockToolCall && (block.ID == "" || !results[block.ID]) {
			return view[:end-1]
		}
	}
	return view
}

// AnswerSide answers the snapshot without dispatching tools or writing to the part.
func (x *Executor) AnswerSide(ctx context.Context, request llm.Request, prior []llm.Message, question string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	request.Messages = append(request.Messages, prior...)
	return x.AnswerText(ctx, request, question)
}

// AnswerText asks the selected model for a text result within the caller's
// deadline. It cannot dispatch model tool calls or write to a conversation.
func (x *Executor) AnswerText(ctx context.Context, request llm.Request, question string) (string, error) {
	request.Tools = nil
	messages := request.Messages

	for _, instruction := range []string{question, "Do not call any tool. Answer in text only.\n\n" + question} {
		request.Messages = append(messages, llm.Message{Role: llm.RoleUser, Content: []llm.Block{llm.Text(instruction)}})
		result, err := x.call(ctx, x.models(), request)
		if err != nil {
			return "", err
		}
		if len(toolCalls(result.content())) > 0 {
			continue
		}
		text := textOf(result.content())
		if result.finished().Kind == llm.FinishMaxTokens {
			return text, errors.New("the answer reached the output limit")
		}
		if strings.TrimSpace(text) == "" {
			return "", errors.New("the assistant gave no answer")
		}
		return text, nil
	}
	return "", errors.New("the assistant attempted to call a tool in a text-only request")
}
