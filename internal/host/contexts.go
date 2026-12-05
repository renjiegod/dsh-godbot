package host

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

// Runtime contexts are what dsh kept in a conversation as its session reminder,
// for the team's part: the shared skills a Bot may load (the skill catalog), the
// Bot's own skills (bot-skills.js, godbot-bot-skills) and, for a Bot on a local
// agent CLI, its memory section (local-agents.js godbot-memory: a CLI reads only
// the Bot's identity as its instructions). Each is a user message of its own
// (source runtime-context with the context's name), added before a step when its
// text differs from the one the conversation last had, so the instructions above
// stay the same and a change reaches the next step.

const runtimeContextSource = "runtime-context"

const sessionReminder = "The following information describes your current session. It replaces earlier versions of this context, including any retained in conversation summaries."

type contextCache struct {
	mu    sync.Mutex
	shown map[string]map[string]string // session → context name → text
	// profile is each Bot's profile change not yet told, by the chat it goes to.
	profile map[string]profileNote
}

type profileNote struct {
	sessionID          string
	role, instructions bool
}

const profileUpdated = "[Your profile was updated — follow the latest version]"

// noteProfile keeps a Bot's role or instructions change for its chat's next turn.
func (r *Runtime) noteProfile(botID string, role, instructions bool) {
	sessionID := teamView{r}.ChatOf(botID)
	c := &r.ctxCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.profile == nil {
		c.profile = map[string]profileNote{}
	}
	note := c.profile[botID]
	if note.sessionID != sessionID {
		note = profileNote{sessionID: sessionID}
	}
	note.role = note.role || role
	note.instructions = note.instructions || instructions
	c.profile[botID] = note
}

// profileContext is the godbot-profile context of a Bot's chat.
func (r *Runtime) profileContext(sessionID string) string {
	botID := teamView{r}.Owner(sessionID).BotID
	r.ctxCache.mu.Lock()
	note, ok := r.ctxCache.profile[botID]
	r.ctxCache.mu.Unlock()
	if !ok || note.sessionID != sessionID {
		return ""
	}
	var role, instructions string
	r.read(func(st *teamState) {
		bot := st.bot(botID)
		role, instructions = str(bot["role"]), str(bot["instructions"])
	})
	lines := []string{profileUpdated}
	if note.role {
		if role == "" {
			role = "(none)"
		}
		lines = append(lines, "Your role is now \""+role+"\"")
	}
	if note.instructions {
		if instructions == "" {
			instructions = "(none)"
		}
		lines = append(lines, "Your instructions now read:\n"+instructions)
	}
	return "<system-reminder>\n" + sessionReminder + "\n\n" + strings.Join(lines, "\n") + "\n</system-reminder>"
}

// contextShown reads the contexts a session last had, once from its log.
func (r *Runtime) contextShown(ctx context.Context, sessionID string) map[string]string {
	c := &r.ctxCache
	c.mu.Lock()
	if c.shown == nil {
		c.shown = map[string]map[string]string{}
	}
	known := c.shown[sessionID]
	c.mu.Unlock()
	if known != nil {
		return known
	}
	known = map[string]string{}
	if events, err := r.db.Read(ctx, sessionID, 0); err == nil {
		for _, e := range events {
			if e.Type != session.TypeUserMessage {
				continue
			}
			var data struct {
				Message llm.Message
			}
			if decode(e.Data, &data.Message) != nil {
				continue
			}
			var source struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			}
			_ = json.Unmarshal(data.Message.Source, &source)
			if source.Kind == runtimeContextSource && source.Name != "" {
				known[source.Name] = messageText(data.Message)
			}
		}
	}
	c.mu.Lock()
	if existing := c.shown[sessionID]; existing != nil {
		known = existing
	} else {
		c.shown[sessionID] = known
	}
	c.mu.Unlock()
	return known
}

// contexts are the runtime context messages a step brings first.
func (r *Runtime) contexts(ctx context.Context, sessionID string, input []turns.Message) []turns.Message {
	owner := teamView{r}.Owner(sessionID)
	if owner.Kind != turns.PrivateChat && owner.Kind != turns.GroupMember {
		return nil
	}
	local := r.localSession(sessionID)
	type named struct{ name, text string }
	var wanted []named
	if !local {
		// A CLI lists its own skills.
		wanted = append(wanted, named{"skill-catalog", r.skillCatalog(sessionID)})
	}
	if skills := r.botSkillsContext(sessionID); skills != "" {
		wanted = append(wanted, named{"godbot-bot-skills", "<system-reminder>\n" + sessionReminder + "\n\n" + skills + "\n</system-reminder>"})
	} else {
		wanted = append(wanted, named{"godbot-bot-skills", ""})
	}
	if local {
		wanted = append(wanted, named{"godbot-memory", r.memory.sectionFor(sessionID)})
	}
	wanted = append(wanted, named{"godbot-profile", r.profileContext(sessionID)}, named{"godbot-learning", r.learning.context(sessionID)})
	if owner.Kind == turns.PrivateChat && r.record(store.ConversationStarts, sessionID) != nil {
		const freshConversation = "This is a fresh conversation. Earlier conversations stay in their own sessions and can be found with read_own_chat."
		wanted = append(wanted, named{"godbot-new-conversation", "<system-reminder>\n" + sessionReminder + "\n\n" + freshConversation + "\n</system-reminder>"})
	}
	shown := r.contextShown(ctx, sessionID)
	var out []turns.Message
	r.ctxCache.mu.Lock()
	defer r.ctxCache.mu.Unlock()
	for _, w := range wanted {
		if w.text == "" || shown[w.name] == w.text {
			continue
		}
		shown[w.name] = w.text
		source := map[string]any{"kind": runtimeContextSource, "name": w.name, "form": "snapshot"}
		out = append(out, turns.Message{ID: r.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{llm.Text(w.text)}, Source: mustJSON(source)})
	}
	return out
}
