// Bot creation and the first Main Bot adapted from Godbot 0.2.71
// src/host/team-runtime/roster.js. See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"errors"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// The team's first Main Bot (runtime.js defaults) and the greeting rules
// (roster.js).
const (
	mainBotName = "GodBot"
	mainBotRole = "Team Lead"
	ownRules    = "Where your instructions say otherwise, follow them."
)

// writeIn is roster.js writeIn.
func writeIn(language string) string {
	if language == "" {
		return "Write in the user's language if known; otherwise Chinese."
	}
	return "Write in " + language + "."
}

// uiLanguage is the language the user's client reads (the team's locale pref).
func (r *Runtime) uiLanguage() string {
	var locale string
	r.read(func(st *teamState) {
		prefs := obj(st.fields["prefs"])
		locale = firstString(prefs["locale"], prefs["language"])
	})
	switch {
	case strings.HasPrefix(locale, "zh-TW"), strings.HasPrefix(locale, "zh-Hant"):
		return "Chinese (繁體中文)"
	case strings.HasPrefix(locale, "zh"):
		return "Chinese (简体中文)"
	case strings.HasPrefix(locale, "en"):
		return "English"
	}
	return ""
}

// botOptions are create-bot's fields.
type botOptions struct {
	name, role, instructions, brief, model, effort, color, workDir string
	main                                                           bool
	avatar                                                         object
}

// nameProblem is roster.js nameProblem for a Bot's name.
func nameProblem(name string) string {
	switch {
	case name == "":
		return "Give the Bot a name"
	case strings.ContainsAny(name, "@\n\r\t"):
		return "A Bot's name cannot contain @ or line breaks"
	}
	return ""
}

// bootstrap gives a team without a Main Bot its first one (roster.js
// bootstrap): GodBot, with no model of its own, so it runs on the profile
// default and its greeting waits until the user picks one.
func (r *Runtime) bootstrap(ctx context.Context) error {
	var has bool
	r.read(func(st *teamState) {
		for _, id := range st.mainBotIDs() {
			if st.bot(id) != nil {
				has = true
			}
		}
	})
	if has {
		return nil
	}
	_, err := r.createBot(ctx, botOptions{name: mainBotName, role: mainBotRole, main: true, color: "cyan",
		avatar: object{"shape": "godbot"}})
	return err
}

// createBot is roster.js createBot for a Bot the user makes: its record, its
// private chat's session, and its greeting, sent on its own model now or held
// until it has one.
func (r *Runtime) createBot(ctx context.Context, o botOptions) (object, error) {
	name := strings.TrimSpace(o.name)
	if utf8.RuneCountInString(name) > 40 {
		name = string([]rune(name)[:40])
	}
	if problem := nameProblem(name); problem != "" {
		return nil, invalid(problem)
	}
	var model string
	if strings.TrimSpace(o.model) != "" {
		resolved, err := r.resolveModel(ctx, o.model)
		if err != nil {
			return nil, err
		}
		model = resolved
	}
	if o.effort != "" && model == "" {
		return nil, refused("Pick a model before choosing a thinking level")
	}
	effort := ""
	if model != "" && o.effort != "" {
		provider, id := splitRef(model)
		route, err := routes{r}.Resolve(ctx, provider, id)
		if err == nil && knowsEffort(route.Info, o.effort) {
			effort = o.effort
		}
	}
	id := "session-" + r.cfg.NewID()
	language := r.uiLanguage()
	kickoff := "The user just created you. Greet the user in one short message, then ask in one short question what you should focus on."
	switch {
	case o.main:
		kickoff = "You were just set up as the user's Main Bot. Greet the user in one or two short messages: say you will run their Bot team and that they can come to you for anything that needs a decision. Then ask in one short question what they want the team to help with first. " + writeIn(language)
	case o.brief != "":
		kickoff = "The user just created you and sent this first message:\n\n" + o.brief + "\n\nIntroduce yourself in one short line, then help with it."
	}
	text := kickoff + "\n" + ownRules
	if !o.main && language != "" {
		text += "\nWrite in " + language + "."
	}
	bot := object{"id": id, "name": name, "role": clip(strings.TrimSpace(o.role), 24), "instructions": strings.TrimSpace(o.instructions),
		"createdAt": r.now(), "createdBy": nil, "capabilities": []any{}}
	if o.color != "" {
		bot["color"] = o.color
	}
	if o.avatar != nil {
		bot["avatar"] = o.avatar
	}
	if model != "" {
		bot["model"] = model
	}
	if effort != "" {
		bot["effort"] = effort
	}
	if dir := strings.TrimSpace(o.workDir); dir != "" {
		bot["workDir"] = dir
	}
	greeting := object{"text": text, "from": nil}
	if o.main {
		greeting["main"] = true
	}
	if model == "" {
		bot["kickoff"] = greeting
	}
	err := r.change(ctx, func(st *teamState) error {
		for _, other := range st.all("bots") {
			if strings.EqualFold(str(other["name"]), name) {
				return refused("A Bot named " + name + " already exists")
			}
		}
		st.objectField("bots")[id] = bot
		st.touchEntity("bots", id)
		if o.main {
			st.fields["mainBotIds"] = append(anys(st.mainBotIDs()), id)
			st.touch("mainBotIds")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	cwd := r.cwdFor(id)
	_ = os.MkdirAll(cwd, 0o700)
	if err := r.db.Create(ctx, session.Header{ID: id, Cwd: cwd, CreatedAt: r.now()}); err != nil && !errors.Is(err, session.ErrExists) {
		return nil, err
	}
	r.seedPermission(ctx, id, teamView{r}.PermissionPreset(id))
	if model != "" {
		r.local.sentKickoff(id, greeting)
		if _, err := r.engine.Deliver(ctx, turns.Delivery{To: id, Text: text, Role: "kickoff"}); err != nil {
			r.warn("godbot: kickoff for %s failed: %s", name, err)
		}
	}
	var out object
	r.read(func(st *teamState) {
		out = object{}
		for key, value := range st.bot(id) {
			if key != "kickoff" {
				out[key] = value
			}
		}
	})
	return out, nil
}

func anys(list []string) []any {
	out := make([]any, 0, len(list))
	for _, item := range list {
		out = append(out, item)
	}
	return out
}
