// Conversation schedules as the dsh schedule service stored them: one unit
// (schedule.json, version 2) of tasks, each with its timing record, delivery
// target, status, involved sessions and delivery history. A Go host keeps the
// unit in godbot.db's dsh_storages row "schedule", the row the importer copied
// schedule.json into, so imported active and paused tasks go on where they were.
// Adapted from @deepseek-ai/dsh-schedule 0.2.2-rc.5 src/storage.ts and
// src/delivery-history.ts (MIT, Copyright (c) 2026 DeepSeek). See
// THIRD_PARTY_NOTICES.

package schedule

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
)

// Task statuses.
const (
	StatusActive = "active"
	StatusPaused = "paused"
	StatusEnded  = "ended"
)

// Delivery history retention (dsh deliveryHistoryDays and deliveryHistoryRecords).
const (
	historyDays    = 30
	historyRecords = 200
)

// Target is where a task delivers. Godbot creates only session targets; the
// new_once and new targets of other dsh sessions are kept as they were.
type Target struct {
	Kind      string          `json:"kind"`
	SessionID string          `json:"sessionId,omitempty"`
	Create    json.RawMessage `json:"create,omitempty"`
}

// Receipt acknowledges one durable inbox delivery (not model completion).
type Receipt struct {
	ScheduledAt     string `json:"scheduledAt"`
	DeliveredAt     string `json:"deliveredAt"`
	MessageID       string `json:"messageId"`
	TargetSessionID string `json:"targetSessionId"`
}

// Delivery is a saved receipt with the prompt it sent.
type Delivery struct {
	Receipt
	Prompt string `json:"prompt,omitempty"`
}

// History is a task's saved deliveries, oldest first.
type History struct {
	Records                   []Delivery `json:"records"`
	EarlierRecordsUnavailable bool       `json:"earlierRecordsUnavailable"`
	EarlierRecordsPruned      bool       `json:"earlierRecordsPruned"`
}

// Task is one stored conversation schedule.
type Task struct {
	Record          Record    `json:"record"`
	Target          Target    `json:"target"`
	Status          string    `json:"status"`
	Involved        []string  `json:"involvedSessionIds"`
	CreatedAt       string    `json:"createdAt,omitempty"`
	UpdatedAt       string    `json:"updatedAt,omitempty"`
	LastDelivery    *Receipt  `json:"lastDelivery,omitempty"`
	DeliveryHistory History   `json:"deliveryHistory"`
	PendingDelivery *struct { // a new target's reserved session
		TargetSessionID string `json:"targetSessionId"`
	} `json:"pendingDelivery,omitempty"`
}

// SessionTarget is the existing session a task delivers to; "" for a target
// that opens sessions of its own.
func (t Task) SessionTarget() string {
	if t.Target.Kind == "session" {
		return t.Target.SessionID
	}
	return ""
}

func (t Task) clone() Task {
	out := t
	out.Record.Weekdays = slices.Clone(t.Record.Weekdays)
	out.Involved = slices.Clone(t.Involved)
	out.DeliveryHistory.Records = slices.Clone(t.DeliveryHistory.Records)
	if t.LastDelivery != nil {
		receipt := *t.LastDelivery
		out.LastDelivery = &receipt
	}
	return out
}

// storedTask reads a task row of either unit version: a v1 row may have a
// top-level sessionId instead of a target, the status "inactive" for ended and
// no delivery history.
type storedTask struct {
	Task
	SessionID       string          `json:"sessionId"`
	Status          string          `json:"status"`
	Involved        []string        `json:"involvedSessionIds"`
	DeliveryHistory json.RawMessage `json:"deliveryHistory"`
	Target          *Target         `json:"target"`
}

func decodeTask(id string, raw json.RawMessage) (Task, error) {
	var stored storedTask
	if err := json.Unmarshal(raw, &stored); err != nil {
		return Task{}, fmt.Errorf("schedule task %s: %w", id, err)
	}
	t := stored.Task
	if t.Record.ID == "" {
		t.Record.ID = id
	}
	if t.Record.ID != id {
		return Task{}, fmt.Errorf("schedule task key %s does not match record id %s", id, t.Record.ID)
	}
	switch {
	case stored.Target != nil:
		t.Target = *stored.Target
	case stored.SessionID != "":
		t.Target = Target{Kind: "session", SessionID: stored.SessionID}
	default:
		t.Target = Target{Kind: "new_once", SessionID: "session-" + id}
	}
	switch stored.Status {
	case "", StatusActive:
		t.Status = StatusActive
	case "inactive":
		t.Status = StatusEnded
	default:
		t.Status = stored.Status
	}
	t.Involved = stored.Involved
	if t.Involved == nil {
		t.Involved = []string{}
		if t.Target.Kind != "new" && t.Target.SessionID != "" {
			t.Involved = []string{t.Target.SessionID}
		}
	}
	if len(stored.DeliveryHistory) == 0 || string(stored.DeliveryHistory) == "null" {
		// Old rows keep only their latest receipt; earlier ones are not invented.
		t.DeliveryHistory = History{Records: []Delivery{}, EarlierRecordsUnavailable: true}
		if t.LastDelivery != nil {
			receipt := *t.LastDelivery
			if receipt.TargetSessionID == "" {
				receipt.TargetSessionID = t.SessionTarget()
			}
			t.DeliveryHistory.Records = []Delivery{{Receipt: receipt}}
		}
	} else if err := json.Unmarshal(stored.DeliveryHistory, &t.DeliveryHistory); err != nil {
		return Task{}, fmt.Errorf("schedule task %s history: %w", id, err)
	}
	if t.DeliveryHistory.Records == nil {
		t.DeliveryHistory.Records = []Delivery{}
	}
	return t, nil
}

// unit is the stored schedule document.
type unit struct {
	Unit   json.RawMessage `json:"unit"`
	Global json.RawMessage `json:"global"`
	Tables struct {
		Tasks map[string]json.RawMessage `json:"tasks"`
	} `json:"tables"`
}

// decodeUnit reads the stored document; an empty one holds no tasks.
func decodeUnit(data []byte) (map[string]Task, error) {
	tasks := map[string]Task{}
	if len(data) == 0 {
		return tasks, nil
	}
	var u unit
	if err := json.Unmarshal(data, &u); err != nil {
		return nil, fmt.Errorf("schedule storage: %w", err)
	}
	var stamp struct {
		Name    string `json:"name"`
		Version int    `json:"version"`
	}
	if len(u.Unit) > 0 {
		_ = json.Unmarshal(u.Unit, &stamp)
		if stamp.Version > 2 {
			return nil, fmt.Errorf("schedule storage version %d is newer than this host reads", stamp.Version)
		}
	}
	for id, raw := range u.Tables.Tasks {
		task, err := decodeTask(id, raw)
		if err != nil {
			return nil, err
		}
		tasks[id] = task
	}
	return tasks, nil
}

// encodeUnit writes every task in the current (version 2) format.
func encodeUnit(tasks map[string]Task) ([]byte, error) {
	ids := make([]string, 0, len(tasks))
	for id := range tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	table := make(map[string]Task, len(tasks))
	for _, id := range ids {
		table[id] = tasks[id]
	}
	return json.Marshal(map[string]any{
		"unit":   map[string]any{"name": "schedule", "version": 2},
		"global": nil,
		"tables": map[string]any{"tasks": table},
	})
}

// appendDelivery adds one acknowledgment and prunes to the retention window and
// record cap, keeping the latest receipt.
func appendDelivery(t *Task, receipt Receipt) {
	appended := append(slices.Clone(t.DeliveryHistory.Records), Delivery{Receipt: receipt, Prompt: t.Record.Prompt})
	delivered, _ := ParseInstant(receipt.DeliveredAt)
	floor := delivered - historyDays*dayMs
	kept := make([]Delivery, 0, len(appended))
	for _, d := range appended {
		if at, ok := ParseInstant(d.DeliveredAt); ok && at >= floor {
			kept = append(kept, d)
		}
	}
	if len(kept) > historyRecords {
		kept = kept[len(kept)-historyRecords:]
	}
	pruned := len(kept) != len(appended)
	t.LastDelivery = &receipt
	t.DeliveryHistory = History{Records: kept,
		EarlierRecordsUnavailable: t.DeliveryHistory.EarlierRecordsUnavailable || pruned,
		EarlierRecordsPruned:      t.DeliveryHistory.EarlierRecordsPruned || pruned}
}

// HistoryPage is one newest-first page of a task's deliveries.
type HistoryPage struct {
	ID                        string           `json:"id"`
	Records                   []map[string]any `json:"records"`
	EarlierRecordsUnavailable bool             `json:"earlierRecordsUnavailable"`
	EarlierRecordsPruned      bool             `json:"earlierRecordsPruned"`
	Retention                 map[string]int   `json:"retention"`
	NextBefore                string           `json:"nextBefore,omitempty"`
}

// page reads deliveries newest first before an exclusive message cursor.
func (t Task) page(limit int, before string) (HistoryPage, bool) {
	records := t.DeliveryHistory.Records
	end := len(records)
	if before != "" {
		end = slices.IndexFunc(records, func(d Delivery) bool { return d.MessageID == before })
		if end < 0 {
			return HistoryPage{}, false
		}
	}
	start := max(0, end-limit)
	out := HistoryPage{ID: t.Record.ID, Records: []map[string]any{},
		EarlierRecordsUnavailable: t.DeliveryHistory.EarlierRecordsUnavailable,
		EarlierRecordsPruned:      t.DeliveryHistory.EarlierRecordsPruned,
		Retention:                 map[string]int{"days": historyDays, "records": historyRecords}}
	for i := end - 1; i >= start; i-- {
		d := records[i]
		row := map[string]any{"scheduledAt": d.ScheduledAt, "deliveredAt": d.DeliveredAt, "messageId": d.MessageID,
			"targetSessionId": d.TargetSessionID}
		if d.Prompt != "" {
			row["prompt"] = d.Prompt
		}
		out.Records = append(out.Records, row)
	}
	if start > 0 && len(out.Records) > 0 {
		out.NextBefore = records[start].MessageID
	}
	return out, true
}
