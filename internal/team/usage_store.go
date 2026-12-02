package team

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/renjiegod/godbot/internal/session"
)

type meterCall struct {
	session, provider, model, kind string
	time                           int64
	live                           bool
	missing                        bool
	owner                          string
	count                          usageCount
}

type meterFold struct {
	provider, model               string
	retryTurn, retryStep, retries int64
}

func meterSeed(fold object) meterFold {
	retry := obj(fold["retry"])
	return meterFold{str(fold["provider"]), str(fold["model"]), number(retry["turn"]), number(retry["step"]), number(retry["count"])}
}

func (f *meterFold) apply(kind string, event object, sessionID string) (string, meterCall, bool) {
	data := obj(event["data"])
	turn, step := number(data["turn"]), number(data["step"])
	switch kind {
	case "request/header", "request/context":
		config := data
		if kind == "request/header" {
			config = obj(obj(data["header"])["config"])
		}
		provider, model := str(config["provider"]), str(config["model"])
		if provider != "" && model != "" {
			f.provider, f.model = provider, model
		}
	case "llm/retry-started":
		if turn == f.retryTurn && step == f.retryStep {
			f.retries++
		} else {
			f.retryTurn, f.retryStep, f.retries = turn, step, 1
		}
	case "assistant/message", "assistant/attempt", session.TypePrivateAssistantReply:
		usage := eventUsage(kind, data)
		if usage == nil {
			break
		}
		attempt := int64(0)
		if turn == f.retryTurn && step == f.retryStep {
			attempt = f.retries
		}
		key := sessionID + "#" + strconv.FormatInt(turn, 10) + ":" + strconv.FormatInt(step, 10) + ":" + strconv.FormatInt(attempt, 10)
		count := usageCount{
			max(0, number(usage["inputTokens"])), max(0, number(usage["cacheReadTokens"])),
			max(0, number(usage["cacheWriteTokens"])), max(0, number(usage["outputTokens"])), 1,
		}
		return key, meterCall{session: sessionID, provider: f.provider, model: f.model, kind: "turn", time: number(event["time"]), count: count}, true
	}
	return "", meterCall{}, false
}

type meterBucket struct {
	session, provider, model, kind string
	slot                           int64
}

// Keep the imported billing ledger and fold only the later committed events.
// A retained row referenced by a retry/sample may be replaced in memory. No
// watermark or billing row is written by this read-only service.
func (v *readView) meterCalls(since, until int64, localOnly bool) map[string]meterCall {
	calls := map[string]meterCall{}
	query := "SELECT key, session, time, provider, model, kind, live, input, cache_read, cache_write, output FROM calls"
	var args []any
	if localOnly {
		query += " WHERE provider LIKE 'local-%' AND time BETWEEN ? AND ?"
		args = []any{since, until}
	}
	for _, row := range v.rowMap(v.db, query, args...) {
		calls[str(row["key"])] = meterCall{
			session: str(row["session"]), provider: str(row["provider"]), model: str(row["model"]), kind: str(row["kind"]),
			time: number(row["time"]), live: number(row["live"]) == 1,
			count: usageCount{number(row["input"]), number(row["cache_read"]), number(row["cache_write"]), number(row["output"]), 1},
		}
	}
	tails := v.rowMap(v.db, `SELECT s.id, COALESCE(m.through,-1) AS through, m.fold AS fold
		FROM sessions s LEFT JOIN marks m ON m.session=s.id
		WHERE s.last_seq > COALESCE(m.through,-1) ORDER BY s.id`)
	for _, saved := range tails {
		session := str(saved["id"])
		fold := meterSeed(decodedObject(saved["fold"]))
		rows := v.jsonRows(`SELECT line FROM session_events WHERE session_id=? AND seq>? AND type IN
			('request/header','request/context','session/end-seed','assistant/message','assistant/attempt','llm/retry-started') ORDER BY seq`,
			session, number(saved["through"]))
		for _, event := range rows {
			kind := str(event["type"])
			if kind == "session/end-seed" && yes(obj(event["data"])["inherited"]) {
				for id, call := range calls {
					if call.session == session && !call.live {
						delete(calls, id)
					}
				}
			}
			if id, row, valid := fold.apply(kind, event, session); valid &&
				(!localOnly || (row.time >= since && row.time <= until && strings.HasPrefix(row.provider, "local-"))) {
				calls[id] = row
			}
		}
	}
	return calls
}

func (v *readView) meterGroups() []object {
	calls := v.meterCalls(0, 0, false)
	storedOwners := map[string]object{}
	for _, owner := range v.rowMap(v.db, "SELECT session, owner, name FROM owners") {
		storedOwners[str(owner["session"])] = owner
	}
	storedKinds := map[string]string{}
	for _, row := range v.rowMap(v.db, "SELECT session, kind FROM kinds") {
		storedKinds[str(row["session"])] = str(row["kind"])
	}
	buckets := map[meterBucket]usageCount{}
	for _, row := range calls {
		id := meterBucket{row.session, row.provider, row.model, row.kind, row.time / usageSlot.Milliseconds()}
		value := buckets[id]
		value.add(row.count)
		buckets[id] = value
	}
	order := make([]meterBucket, 0, len(buckets))
	for key := range buckets {
		order = append(order, key)
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if ordering := slices.Compare([]string{a.session, a.provider, a.model, a.kind}, []string{b.session, b.provider, b.model, b.kind}); ordering != 0 {
			return ordering < 0
		}
		return a.slot < b.slot
	})
	result := make([]object, 0, len(order))
	for _, id := range order {
		count := buckets[id]
		result = append(result, object{
			"session": id.session, "provider": id.provider, "model": id.model, "kind": id.kind, "slot": id.slot,
			"stored_kind": storedKinds[id.session], "owner": storedOwners[id.session]["owner"], "name": storedOwners[id.session]["name"],
			"input": count[0], "cache_read": count[1], "cache_write": count[2], "output": count[3], "calls": count[4],
		})
	}
	return result
}
