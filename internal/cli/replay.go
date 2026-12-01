// Ported from src/host/team-runtime/core/local-agents/adapter.js (renderReplay,
// renderDelta, mergeTextBlocks). See THIRD_PARTY_NOTICES.

package cli

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
)

// Message source kinds the replay reads.
const (
	sourceRuntimeContext = "runtime-context"
	sourceSkillCatalog   = "skill-catalog"
)

type messageSource struct {
	Kind    string `json:"kind"`
	Handoff bool   `json:"handoff"`
}

func sourceOf(m llm.Message) messageSource { return decode[messageSource](m.Source) }

func isRuntimeContext(m llm.Message) bool {
	return m.Role == llm.RoleUser && sourceOf(m).Kind == sourceRuntimeContext
}

// messageText is a message's text blocks, joined.
func messageText(m llm.Message) string {
	var parts []string
	for _, block := range m.Content {
		if block.Type == llm.BlockText {
			parts = append(parts, block.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// latestContext is the newest runtime-context snapshot; each replaces the ones
// before it.
func latestContext(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if isRuntimeContext(messages[i]) {
			return messageText(messages[i])
		}
	}
	return ""
}

type imageResolver func(context.Context, llm.Block) Input

func encodeBase64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

// blocksOfMessage renders a message as text and images; maxText < 0 keeps all of
// its text.
func blocksOfMessage(ctx context.Context, m llm.Message, maxText int, resolve imageResolver) []Input {
	var out []Input
	var text []string
	left := maxText
	flush := func() {
		joined := strings.TrimSpace(strings.Join(text, "\n"))
		text = nil
		if joined != "" {
			out = append(out, TextInput(joined))
		}
	}
	for _, block := range m.Content {
		switch block.Type {
		case llm.BlockText:
			piece := block.Text
			if left >= 0 {
				if runes := []rune(piece); len(runes) > left {
					piece = string(runes[:left])
				}
				left = max(0, left-len([]rune(piece)))
			}
			text = append(text, piece)
		case llm.BlockImage:
			flush()
			out = append(out, resolve(ctx, block))
		}
	}
	flush()
	return out
}

// mergeTextBlocks joins consecutive text blocks with paragraph breaks and keeps
// other blocks in place.
func mergeTextBlocks(blocks []Input) []Input {
	var out []Input
	for _, block := range blocks {
		if block.Type == "text" || block.Type == "" {
			if block.Text == "" {
				continue
			}
			if n := len(out); n > 0 && out[n-1].Type == "text" {
				out[n-1].Text += "\n\n" + block.Text
				continue
			}
			out = append(out, TextInput(block.Text))
			continue
		}
		out = append(out, block)
	}
	return out
}

// conversation drops what the CLI has its own of: the skill catalog lists skills
// loaded with a tool the CLI is not given.
func conversation(messages []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(messages))
	for _, m := range messages {
		if m.Role == llm.RoleUser && sourceOf(m).Kind == sourceSkillCatalog {
			continue
		}
		out = append(out, m)
	}
	return out
}

// renderDelta is what follows the last message the CLI read: the latest runtime
// context, then the user's messages.
func renderDelta(ctx context.Context, messages []llm.Message, resolve imageResolver) []Input {
	messages = conversation(messages)
	var parts []Input
	var contextText []string
	for _, m := range messages {
		if isRuntimeContext(m) {
			if text := messageText(m); text != "" {
				contextText = append(contextText, text)
			}
		}
	}
	if len(contextText) > 0 {
		parts = append(parts, TextInput(strings.Join(contextText, "\n")))
	}
	for _, m := range messages {
		if m.Role != llm.RoleUser || isRuntimeContext(m) {
			continue
		}
		parts = append(parts, blocksOfMessage(ctx, m, -1, resolve)...)
	}
	return mergeTextBlocks(parts)
}

// renderReplay is what a new CLI session stands up on: the team instructions when
// the CLI has no other place for them, the latest runtime context, then the recent
// messages, oldest first, at most ReplayMessages or about ReplayBytes of them. The
// latest input and a handoff note always come whole.
func renderReplay(ctx context.Context, messages []llm.Message, instructions string, resolve imageResolver) []Input {
	messages = conversation(messages)
	contextText := latestContext(messages)
	var body []llm.Message
	for _, m := range messages {
		if m.Role != llm.RoleSystem && !isRuntimeContext(m) {
			body = append(body, m)
		}
	}
	var picked [][]Input
	used := 0
	full := false
	for i := len(body) - 1; i >= 0; i-- {
		m := body[i]
		whole := i == len(body)-1 || sourceOf(m).Handoff
		text := messageText(m)
		prefix := "User:"
		switch m.Role {
		case llm.RoleAssistant:
			prefix = "You:"
		case llm.RoleTool:
			prefix = "Tool result (" + firstNonEmpty(m.ToolCallID, "call") + "):"
		}
		size := len(prefix) + 1 + len(text)
		if !whole {
			size = len(prefix) + 1 + min(len(text), replayTextCap)
			full = full || len(picked) >= ReplayMessages || used+size > ReplayBytes
			if full {
				continue
			}
		}
		limit := -1
		if !whole {
			limit = replayTextCap
		}
		blocks := blocksOfMessage(ctx, m, limit, resolve)
		var entry []Input
		switch {
		case len(blocks) > 0 && blocks[0].Type == "text":
			entry = append([]Input{TextInput(prefix + " " + blocks[0].Text)}, blocks[1:]...)
		case len(blocks) > 0:
			entry = append([]Input{TextInput(prefix)}, blocks...)
		default:
			entry = []Input{TextInput(prefix + " ")}
		}
		picked = append([][]Input{entry}, picked...)
		used += size
	}
	if len(picked) == 0 {
		if contextText == "" {
			return nil
		}
		return []Input{TextInput(contextText)}
	}
	head := ""
	if instructions != "" {
		head = "The team instructions for this conversation:\n" + instructions + "\n\n"
	}
	if contextText != "" {
		head += contextText + "\n\n"
	}
	out := []Input{TextInput(head + "The conversation so far (oldest first):")}
	for _, entry := range picked {
		out = append(out, entry...)
	}
	return mergeTextBlocks(out)
}
