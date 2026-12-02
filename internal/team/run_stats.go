// Projection rules based on @deepseek-ai/dsh-session-stats and dsh-token-meter
// 0.2.2-rc.5 (MIT). See THIRD_PARTY_NOTICES.
package team

import (
	"unicode/utf16"

	"github.com/renjiegod/godbot/internal/session"
)

type stepWindow struct {
	turn, step, startedAt, firstToken int64
}

type pressureFold struct {
	surface, sampled, prompt int64
	hasUsage                 bool
	claim                    object
	window                   any
}

func firstStreamToken(records any) (int64, bool) {
	for _, record := range objects(records) {
		switch str(record["type"]) {
		case "chunk":
			chunk := obj(record["chunk"])
			switch str(chunk["type"]) {
			case "text-delta", "reasoning-delta":
				if str(chunk["text"]) != "" {
					return integer(record["time"])
				}
			case "tool-call-delta":
				if str(chunk["argumentsDelta"]) != "" || chunk["name"] != nil {
					return integer(record["time"])
				}
			}
		case "text-chunks", "reasoning-chunks", "tool-call-chunks":
			at, valid := integer(record["time0"])
			if !valid {
				continue
			}
			fragment := record["texts"]
			if str(record["type"]) == "tool-call-chunks" {
				fragment = record["args"]
				if record["name"] != nil {
					return at, true
				}
			}
			gaps := array(record["dt"])
			for i, text := range array(fragment) {
				if i > 0 && i-1 < len(gaps) {
					at += number(gaps[i-1])
				}
				if str(text) != "" {
					return at, true
				}
			}
		}
	}
	return 0, false
}

func eventUsage(kind string, data object) object {
	if use := obj(data["usage"]); (kind == "assistant/message" || kind == session.TypePrivateAssistantReply) && use != nil {
		return use
	}
	stream := objects(data["stream"])
	for i := len(stream) - 1; i >= 0; i-- {
		chunk := obj(stream[i]["chunk"])
		if str(stream[i]["type"]) == "chunk" && str(chunk["type"]) == "usage" {
			return obj(chunk["usage"])
		}
	}
	return nil
}

func estimateChars(text string) int64 { return int64(len(utf16.Encode([]rune(text)))) }

func estimateSurfaceEvent(kind string, data object) int64 {
	msg := obj(data["message"])
	if kind == "user/message" {
		msg = data
	}
	blocks := objects(msg["content"])
	switch kind {
	case "system/message", "developer/message", "assistant/message":
		if len(blocks) == 0 {
			return 0
		}
	case "user/message", "tool/result":
	default:
		return 0
	}
	rate := func(n int64) int64 { return (n + 3) / 4 }
	var total int64
	isSystem := str(msg["role"]) == "system"
	for _, block := range blocks {
		blockType := str(block["type"])
		if isSystem {
			if blockType == "text" {
				total += estimateChars(str(block["text"]))
			} else {
				total += estimateChars(string(encodeJSJSON(block)))
			}
			continue
		}
		total += 4
		switch blockType {
		case "text", "reasoning":
			total += rate(estimateChars(str(block["text"])))
		case "tool-call":
			total += rate(estimateChars(str(block["name"]))) + rate(estimateChars(str(block["arguments"])))
		default:
			if blockType == "image" {
				block = clone(block)
				delete(block, "offloaded")
			}
			total += rate(estimateChars(string(encodeJSJSON(block))))
		}
	}
	if isSystem {
		total = rate(total)
	}
	return 4 + total
}

func (p *pressureFold) apply(kind string, event, data object) {
	if kind == "request/context" {
		p.window = data["contextWindow"]
	}
	if kind == "compaction/summary" || kind == "compaction/prune" {
		p.claim = data
		return
	}
	defer func() { p.claim = nil }()
	op := event["surfaceOp"]
	switch {
	case op == "append":
		p.surface += estimateSurfaceEvent(kind, data)
	case obj(op) != nil && p.claim != nil:
		replace, logged := obj(op), obj(p.claim["shadowedRange"])
		if number(logged["start"]) == number(replace["startSeq"]) && number(logged["end"]) == number(replace["endSeq"]) {
			p.surface += estimateSurfaceEvent(kind, data) - number(p.claim["shadowedTokenCount"])
		}
	}
}

func runStats(v *readView, sessionID string) object {
	stats := map[string]int64{"turns": 0, "steps": 0, "llmMs": 0, "toolMs": 0, "ttftMs": 0, "ttftSteps": 0, "decodeMs": 0, "decodeTokens": 0}
	keys := []string{"inputTokens", "cacheReadTokens", "cacheWriteTokens", "outputTokens"}
	usage := map[string]int64{"inputTokens": 0, "cacheReadTokens": 0, "cacheWriteTokens": 0, "outputTokens": 0}
	var previousUse object
	var previousTurn, previousStep int64
	var step *stepWindow
	lastClosedTurn := int64(-1)
	calls := map[string]int64{}
	var pressure pressureFold
	rows := v.jsonRows(`SELECT line FROM session_events WHERE session_id = ? ORDER BY seq`, sessionID)
	for _, event := range rows {
		data := obj(event["data"])
		kind := str(event["type"])
		turn, stepID, now := number(data["turn"]), number(data["step"]), number(event["time"])
		var use object
		if kind == "assistant/attempt" || kind == "assistant/message" || kind == session.TypePrivateAssistantReply {
			use = eventUsage(kind, data)
			if use != nil {
				for _, k := range keys {
					prior := int64(0)
					if turn == previousTurn && stepID == previousStep {
						prior = number(previousUse[k])
					}
					usage[k] += number(use[k]) - prior
				}
				previousTurn, previousStep, previousUse = turn, stepID, use
				pressure.prompt = number(use["inputTokens"]) + number(use["cacheReadTokens"]) + number(use["cacheWriteTokens"])
				pressure.sampled, pressure.hasUsage = pressure.surface, true
			}
		}
		pressure.apply(kind, event, data)
		switch kind {
		case "step/start":
			step = &stepWindow{turn: turn, step: stepID, startedAt: now, firstToken: -1}
		case "assistant/attempt", "assistant/message":
			if step == nil || step.turn != turn || step.step != stepID {
				continue
			}
			if step.firstToken == -1 {
				if at, ok := firstStreamToken(data["stream"]); ok {
					step.firstToken = at
				}
			}
			if kind != "assistant/message" {
				continue
			}
			stats["llmMs"] += max(0, now-step.startedAt)
			if step.firstToken >= 0 {
				stats["ttftMs"] += max(0, step.firstToken-step.startedAt)
				stats["ttftSteps"]++
				if output, ok := integer(obj(data["usage"])["outputTokens"]); ok && output >= 0 {
					stats["decodeMs"] += max(0, now-step.firstToken)
					stats["decodeTokens"] += output
				}
			}
			step = nil
		case "step/end":
			stats["steps"]++
			if turn != lastClosedTurn {
				stats["turns"]++
				lastClosedTurn = turn
			}
			step = nil
		case "tool/call":
			if id := str(data["callId"]); id != "" {
				calls[id] = now
			}
		case "tool/result":
			msg := obj(data["message"])
			id := firstString(obj(msg["source"])["callId"], msg["toolCallId"], data["callId"])
			if at, ok := calls[id]; ok {
				stats["toolMs"] += max(0, now-at)
				delete(calls, id)
			}
		case "turn/end":
			clear(calls)
		case "llm/retry-started":
			if turn == previousTurn && stepID == previousStep {
				previousUse = nil
			}
		}
	}
	ctx := object{}
	if pressure.window != nil {
		ctx["contextWindow"] = pressure.window
	}
	if pressure.hasUsage {
		ctx["pressureTokens"], ctx["projectedTokens"] = pressure.prompt, max(0, pressure.prompt+pressure.surface-pressure.sampled)
	}
	usage["uncachedInputTokens"] = usage["inputTokens"]
	delete(usage, "inputTokens")
	return object{"contextPressure": ctx, "sessionStats": stats, "tokenUsage": usage}
}
