package turns

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// Origin is where a turn's work comes from (run-origin.js): a person, a schedule,
// a handoff from another Bot, … Execution policies and approvals read it, and a
// failover to a backup Bot only follows work a person or a schedule started.
type Origin struct {
	Kind        string `json:"kind"`
	Actor       string `json:"actor,omitempty"`
	TriggerID   string `json:"triggerId,omitempty"`
	Unattended  bool   `json:"unattended"`
	ReadOnly    bool   `json:"readOnly,omitempty"`
	RootKind    string `json:"rootKind,omitempty"`
	DelegatedBy string `json:"delegatedBy,omitempty"`
}

var originKinds = []string{"person", "schedule", "workflow", "ci", "webhook", "github", "handoff", "service", "unknown"}

// OriginKinds returns the origins recognized by workspace execution policies.
func OriginKinds() []string { return slices.Clone(originKinds) }

func runOrigin(kind, triggerID, actor string) *Origin {
	if actor == "" {
		actor = "owner"
	}
	return &Origin{Kind: kind, Actor: actor, TriggerID: triggerID, Unattended: kind != "person" && kind != "workflow"}
}

// PersonOrigin is the origin of work the user started (run-origin.js
// runOrigin("person")): a group round's calls carry it unless it knows better.
func PersonOrigin() *Origin { return runOrigin("person", "", "") }

// delegatedOrigin is the origin of work a Bot hands on under parent.
func delegatedOrigin(parent *Origin, botID string) *Origin {
	base := runOrigin("unknown", "", "")
	if parent != nil {
		copied := *parent
		base = &copied
	}
	root := "unknown"
	switch {
	case parent != nil && parent.RootKind != "":
		root = parent.RootKind
	case parent != nil && parent.Kind != "":
		root = parent.Kind
	}
	base.Kind, base.Unattended, base.RootKind, base.DelegatedBy = "handoff", true, root, botID
	return base
}

func mergeOrigins(current, incoming *Origin) *Origin {
	switch {
	case current == nil:
		return incoming
	case incoming == nil || current.ReadOnly && !incoming.ReadOnly:
		return current
	case incoming.ReadOnly && !current.ReadOnly:
		return incoming
	case incoming.Unattended && !current.Unattended:
		return incoming
	}
	return current
}

func (o *Origin) root() string {
	if o == nil {
		return ""
	}
	if o.RootKind != "" {
		return o.RootKind
	}
	return o.Kind
}

// governance is stage 1 of the pipeline (core/governance.js): the origin of each
// turn, for execution policies, approvals, failover and recovery.
type governance struct {
	// checkOnly reports a schedule the team marked check-only (state.scheduleCheckIns).
	checkOnly func(scheduleID string) bool
	active    map[string]*Origin
	pending   map[string]*Origin
	last      map[string]*Origin
	prompts   map[string]*Origin // requestId → origin a prompt registered
}

func (g *governance) init() {
	g.active, g.pending, g.last, g.prompts = map[string]*Origin{}, map[string]*Origin{}, map[string]*Origin{}, map[string]*Origin{}
}

// CheckOnlyMarker opens the prompt of a schedule that only checks and reports
// (run-origin.js checkOnlyScheduleMarker).
const CheckOnlyMarker = "[GODBOT CHECK-ONLY]\n"

var (
	reminderHead   = regexp.MustCompile(`^\[SCHEDULE REMINDER(?: BATCH)?\]`)
	directSchedule = regexp.MustCompile(`(?m)^schedule_id_json: ("schedule-[0-9a-f-]{36}")$`)
	scheduleID     = regexp.MustCompile(`^schedule-[0-9a-f-]{36}$`)
)

// scheduleOrigin is the origin of a scheduled reminder (governance.js
// scheduleOrigin): the task that sent it, read-only when that task only checks
// and reports.
func scheduleOrigin(content []llm.Block, checkOnly func(string) bool) *Origin {
	text := textOf(content)
	if !reminderHead.MatchString(text) {
		return runOrigin("schedule", "", "")
	}
	field := func(name string, into any) bool {
		for _, line := range strings.Split(text, "\n") {
			if rest, ok := strings.CutPrefix(line, name); ok {
				return json.Unmarshal([]byte(rest), into) == nil
			}
		}
		return false
	}
	type reminder struct {
		ID     string `json:"schedule_id"`
		Prompt any    `json:"reminder_prompt"`
	}
	var reminders []reminder
	if m := directSchedule.FindStringSubmatch(text); m != nil {
		var id string
		_ = json.Unmarshal([]byte(m[1]), &id)
		var prompt any
		field("reminder_prompt_json: ", &prompt)
		reminders = []reminder{{ID: id, Prompt: prompt}}
	} else {
		var batch []reminder
		if field("reminders_json: ", &batch) {
			for _, row := range batch {
				if scheduleID.MatchString(row.ID) {
					reminders = append(reminders, row)
				}
			}
		}
	}
	var restricted *reminder
	for i, row := range reminders {
		prompt, _ := row.Prompt.(string)
		if (checkOnly != nil && checkOnly(row.ID)) || strings.HasPrefix(prompt, CheckOnlyMarker) {
			restricted = &reminders[i]
			break
		}
	}
	trigger := ""
	if restricted != nil {
		trigger = restricted.ID
	} else if len(reminders) > 0 {
		trigger = reminders[0].ID
	}
	origin := runOrigin("schedule", trigger, "")
	origin.ReadOnly = restricted != nil
	return origin
}

// messageSource is the origin a message brings (governance.js messageSource).
func (g *governance) messageSource(source Source, content []llm.Block) *Origin {
	switch source.Kind {
	case KindSchedule:
		return scheduleOrigin(content, g.checkOnly)
	case KindUser:
		if origin := g.prompts[source.RPCID]; source.RPCID != "" && origin != nil {
			return origin
		}
		return runOrigin("person", "", "")
	case KindQuestionReply:
		return runOrigin("person", "", "")
	case KindBot:
		if source.GodbotInitiator != nil && slices.Contains(originKinds, source.GodbotInitiator.Kind) {
			return source.GodbotInitiator
		}
		if source.SenderSessionID != "" {
			return delegatedOrigin(nil, source.SenderSessionID)
		}
		if source.Role == "kickoff" {
			return runOrigin("service", "", "")
		}
		return runOrigin("unknown", "", "")
	}
	return nil
}

func (g *governance) keep(id string, origin *Origin) {
	if origin == nil {
		delete(g.active, id)
		return
	}
	g.active[id] = origin
	g.last[id] = origin
}

// current is the origin of the turn a session runs.
func (g *governance) current(id string) *Origin {
	if origin, ok := g.active[id]; ok && origin != nil {
		return origin
	}
	if origin := g.last[id]; origin != nil {
		return origin
	}
	return runOrigin("unknown", "", "")
}

func (g *governance) lastOrigin(id string) *Origin {
	if origin := g.active[id]; origin != nil {
		return origin
	}
	return g.last[id]
}

func (g *governance) delegate(id, botID string) *Origin {
	return delegatedOrigin(g.lastOrigin(id), botID)
}

// observe is the stage itself.
func (e *Engine) governanceStage(id string, owner Owner, event session.Event, running bool) {
	if owner.BotID == "" && owner.Kind != GroupRoom {
		return
	}
	g := &e.origin
	switch event.Type {
	case session.TypeTurnStart:
		g.keep(id, g.pending[id])
		delete(g.pending, id)
	case session.TypeUserMessage:
		message := userMessageOf(event)
		origin := g.messageSource(decodeSource(message.Source), message.Content)
		if origin == nil {
			return
		}
		if _, active := g.active[id]; active || running {
			g.keep(id, mergeOrigins(g.active[id], origin))
		} else {
			g.pending[id] = mergeOrigins(g.pending[id], origin)
		}
	case session.TypeTurnEnd:
		delete(g.active, id)
	}
}

// RegisterPrompt records the origin of a prompt by its request id, which the turn
// that reads it inherits.
func (e *Engine) RegisterPrompt(requestID string, origin Origin) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.origin.prompts[requestID] = &origin
}

// CurrentOrigin returns the origin tracked for the current or last turn.
func (e *Engine) CurrentOrigin(sessionID string) Origin {
	e.mu.Lock()
	defer e.mu.Unlock()
	return *e.origin.current(sessionID)
}
