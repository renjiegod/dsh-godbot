// Bot creation and the first Main Bot adapted from Godbot 0.2.71
// src/host/team-runtime/roster.js. See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strconv"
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
	copyName, sectionID                                            string
	main                                                           bool
	avatar                                                         object
	modelOptions                                                   object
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

var avatarShapePattern = regexp.MustCompile(`^[a-z][A-Za-z0-9_-]{0,31}$`)
var avatarImagePattern = regexp.MustCompile(`^data:image/(png|jpeg|webp|gif|svg\+xml);base64,[A-Za-z0-9+/=]+$`)

func cleanBotAvatar(value any) (object, error) {
	input := obj(value)
	avatar := object{}
	if shape := str(input["shape"]); avatarShapePattern.MatchString(shape) {
		avatar["shape"] = shape
	}
	if image, ok := input["image"].(string); ok {
		if len(image) > 160000 {
			return nil, invalid("Avatar image is too large")
		}
		if !avatarImagePattern.MatchString(image) {
			return nil, invalid("Avatar images must be PNG, JPEG, WebP, GIF, or SVG")
		}
		avatar["image"] = image
	}
	return avatar, nil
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
	avatar, avatarErr := cleanBotAvatar(o.avatar)
	if avatarErr != nil {
		return nil, avatarErr
	}
	var model string
	var selection *sandboxBotSelection
	if strings.TrimSpace(o.model) != "" {
		selected, err := r.local.sandboxBotForCreation(ctx, o.model, o.workDir)
		if err != nil {
			return nil, err
		}
		selection = selected
		if selected != nil {
			model = selected.ref
			o.workDir = selected.binding.HostCwd
		} else {
			resolved, err := r.resolveModel(ctx, o.model)
			if err != nil {
				return nil, err
			}
			model = resolved
		}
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
	case o.copyName != "":
		kickoff = "The user just made you as a copy of " + o.copyName + ": same job, fresh memory. Greet the user in one short message, then ask in one short question what this copy should focus on."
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
	if len(avatar) != 0 {
		bot["avatar"] = avatar
	}
	if model != "" {
		bot["model"] = model
		if len(o.modelOptions) > 0 {
			bot["modelOptions"] = o.modelOptions
		}
	}
	if effort != "" {
		bot["effort"] = effort
	}
	if dir := strings.TrimSpace(o.workDir); dir != "" {
		bot["workDir"] = dir
	}
	if selection != nil {
		bot["accountProfileId"] = selection.accountID
		bot["sandboxKind"] = selection.kind
		bot["sandboxBinding"] = sandboxBindingObject(selection.binding)
	}
	greeting := object{"text": text, "from": nil}
	if o.main {
		greeting["main"] = true
	}
	if model == "" || selection != nil && selection.kind != "antigravity" {
		bot["kickoff"] = greeting
	}
	err := r.change(ctx, func(st *teamState) error {
		if !st.modelStillAvailable(model) {
			return refused("远程 Agent 已移除或模型不存在")
		}
		if o.copyName != "" {
			stem := name
			for n := 2; botNameTaken(st, name); n++ {
				name = stem + " " + strconv.Itoa(n)
			}
			bot["name"] = name
		} else if botNameTaken(st, name) {
			return refused("A Bot named " + name + " already exists")
		}
		if o.sectionID != "" && slices.ContainsFunc(objects(st.fields["sections"]), func(section object) bool {
			return str(section["id"]) == o.sectionID
		}) {
			bot["sectionId"] = o.sectionID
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
	if model != "" && (selection == nil || selection.kind == "antigravity") {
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

func botNameTaken(st *teamState, name string) bool {
	return slices.ContainsFunc(st.all("bots"), func(bot object) bool {
		return strings.EqualFold(str(bot["name"]), name)
	})
}

func (r *Runtime) duplicateBot(ctx context.Context, id string) (object, error) {
	var bot object
	r.read(func(st *teamState) { bot = cloneObject(st.bot(id)) })
	if bot == nil {
		return nil, refused("Unknown Bot")
	}
	name := str(bot["name"])
	if yes(bot["private"]) {
		return nil, refused(name + " is private, so it cannot be copied")
	}
	opts := botOptions{name: runesPrefix(name+" copy", 34), copyName: name, role: str(bot["role"]),
		instructions: str(bot["instructions"]), color: str(bot["color"]), avatar: cloneObject(obj(bot["avatar"])), sectionID: str(bot["sectionId"])}
	if dir := str(bot["workDir"]); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			opts.workDir = dir
		}
	}
	if model := str(bot["model"]); model != "" {
		if _, err := r.resolveModel(ctx, model); err == nil {
			opts.model, opts.effort, opts.modelOptions = model, str(bot["effort"]), cloneObject(obj(bot["modelOptions"]))
		}
	}
	return r.createBot(ctx, opts)
}

// releasePrivateArchive removes the protection the owner previously left on a
// deleted Bot. It leaves the archived sessions, memory and folder themselves alone.
func (r *Runtime) releasePrivateArchive(ctx context.Context, id string) error {
	return r.change(ctx, func(st *teamState) error {
		archives := objects(st.fields["privateArchives"])
		kept := slices.DeleteFunc(slices.Clone(archives), func(entry object) bool { return str(entry["id"]) == id })
		if len(kept) == len(archives) {
			return refused("Nothing kept closed for this Bot")
		}
		st.fields["privateArchives"] = kept
		st.touch("privateArchives")
		return nil
	})
}

func (r *Runtime) deleteBot(ctx context.Context, id string) error {
	var sessions []string
	if err := r.change(ctx, func(st *teamState) error {
		bot := st.bot(id)
		if bot == nil {
			return refused("Unknown Bot")
		}
		if slices.Contains(st.mainBotIDs(), id) {
			return refused("A Main Bot cannot be deleted; remove its Main Bot role first")
		}
		sessions = append(sessions, id)
		for part, owner := range st.idx.owners {
			if owner.BotID == id && part != id {
				sessions = append(sessions, part)
			}
		}
		slices.Sort(sessions)
		if yes(bot["private"]) {
			archive := object{"id": id, "name": bot["name"], "sessionIds": anyList(sessions)}
			if dir := str(bot["workDir"]); dir != "" {
				archive["workDir"] = dir
			}
			st.fields["privateArchives"] = append(listOf(st.fields["privateArchives"]), archive)
			st.touch("privateArchives")
		}
		delete(st.objectField("bots"), id)
		st.dropEntity("bots", id)
		for _, part := range sessions {
			for _, field := range []string{"questions", "views", "closedCards", "exchangeTurns", "switching"} {
				if entries := obj(st.fields[field]); entries[part] != nil {
					delete(entries, part)
					st.touch(field)
				}
			}
		}
		for _, room := range st.all("rooms") {
			members := strs(room["members"])
			if !slices.Contains(members, id) {
				continue
			}
			members = slices.DeleteFunc(members, func(member string) bool { return member == id })
			room["members"] = anyList(members)
			if !yes(room["named"]) {
				room["name"] = r.autoRoomName(st, members)
			}
			if str(room["admin"]) == id {
				room["admin"] = nil
			}
			for _, field := range []string{"sessions", "seen", "memberDirs"} {
				delete(obj(room[field]), id)
			}
			st.touchEntity("rooms", str(room["id"]))
		}
		return nil
	}); err != nil {
		return err
	}
	r.browsers.closeBot(id)
	r.mu.Lock()
	delete(r.windowPolicy.holds, id)
	r.mu.Unlock()
	r.cancelNativeWindows(id)
	return r.archiveRemovedSessions(context.WithoutCancel(ctx), sessions)
}

func (r *Runtime) archiveRemovedSessions(ctx context.Context, sessions []string) error {
	var errs []error
	for _, id := range sessions {
		errs = append(errs, r.stopRemovedSession(ctx, id))
		_, err := r.home.Main.ExecContext(ctx, "UPDATE sessions SET archived = 1 WHERE id = ?", id)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (r *Runtime) stopRemovedSession(ctx context.Context, id string) error {
	r.toolApprovals.Cancel(id)
	_ = r.engine.Cancel(ctx, id, turns.Cause{Kind: turns.CauseUser}, false)
	r.changes.forget(id)
	r.terminals.closeSession(id)
	r.local.exec.Runner().Close(ctx, id, "conversation deleted")
	return r.sched.Tasks.StopSession(ctx, id)
}

func anys(list []string) []any {
	out := make([]any, 0, len(list))
	for _, item := range list {
		out = append(out, item)
	}
	return out
}
