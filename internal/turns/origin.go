package turns

import (
	"slices"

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

func runOrigin(kind, triggerID, actor string) *Origin {
	if actor == "" {
		actor = "owner"
	}
	return &Origin{Kind: kind, Actor: actor, TriggerID: triggerID, Unattended: kind != "person" && kind != "workflow"}
}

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
	active  map[string]*Origin
	pending map[string]*Origin
	last    map[string]*Origin
	prompts map[string]*Origin // requestId → origin a prompt registered
}

func (g *governance) init() {
	g.active, g.pending, g.last, g.prompts = map[string]*Origin{}, map[string]*Origin{}, map[string]*Origin{}, map[string]*Origin{}
}

// messageSource is the origin a message brings (governance.js messageSource).
func (g *governance) messageSource(source Source) *Origin {
	switch source.Kind {
	case KindSchedule:
		return runOrigin("schedule", "", "")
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
		origin := g.messageSource(decodeSource(userMessageOf(event).Source))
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
