// update-bot adapted from Godbot 0.2.71 src/host/team-runtime/roster.js
// (updateBot) and core/models.js (resolveEffort, resolveModelOptions). See
// THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

// engineOf is what a model ref runs on: the local agent's route, or "model" for
// Godbot's own models (local-agents.js engineOf).
func engineOf(ref string) string {
	if ref == "" {
		return ""
	}
	if isLocalRef(ref) || remoteRef(ref) {
		provider, _ := splitRef(ref)
		return provider
	}
	return "model"
}

// updateBot is roster.js updateBot for the fields a Bot's settings and the model
// menu change: its name, role, instructions and color, its model, thinking level
// and model options. A model or level that does not pass leaves the rest unchanged.
func (r *Runtime) updateBot(ctx context.Context, body map[string]any) (object, error) {
	id := str(body["id"])
	var bot object
	r.read(func(st *teamState) {
		if b := st.bot(id); b != nil {
			bot = object{}
			for key, value := range b {
				bot[key] = value
			}
		}
	})
	if bot == nil {
		return nil, refused("Unknown Bot")
	}
	var permission string
	if raw, ok := body["permission"]; ok {
		if r.set == nil {
			return nil, refused("Permissions are not available in this Godbot host")
		}
		var err error
		permission, err = r.set.Presets().CheckBotPreset(str(raw), "a Bot's")
		if err != nil {
			return nil, refused(err.Error())
		}
	}
	var workDir *string
	if value, ok := body["workDir"]; ok {
		path, err := r.cleanBotFolder(str(value), id)
		if err != nil {
			return nil, err
		}
		workDir = &path
	}
	current := firstString(bot["model"], bot["appliedModel"])
	var modelRef *string
	if value, ok := body["model"]; ok {
		route, _ := splitRef(str(value))
		if str(value) != current && (bot["accountProfileId"] != nil || strings.HasPrefix(route, "local-sandbox-")) {
			return nil, refused("Change a sandbox account in the Bot's runtime settings")
		}
		ref := ""
		if value != nil && value != "" {
			resolved, err := r.resolveModel(ctx, fmt.Sprint(value))
			if err != nil {
				return nil, err
			}
			ref = resolved
		}
		before := engineOf(current)
		if before == "" {
			before = "model"
		}
		if ref == "" && before != "model" {
			return nil, refused(str(bot["name"]) + " runs on a local agent and keeps a model of it")
		}
		if ref != "" && engineOf(ref) != before && body["changeEngine"] != true {
			return nil, refused("Changing what " + str(bot["name"]) + " runs on needs a confirmation in the Bot's settings")
		}
		modelRef = &ref
	}
	effortRef := current
	if modelRef != nil {
		effortRef = *modelRef
		if effortRef == "" {
			effortRef = str(bot["appliedModel"])
		}
	}
	var effort *string
	if value, ok := body["effort"]; ok {
		level := ""
		if value != nil && value != "" {
			if effortRef == "" {
				return nil, refused("Pick a model before choosing a thinking level")
			}
			resolved, err := r.resolveEffort(ctx, effortRef, fmt.Sprint(value))
			if err != nil {
				return nil, err
			}
			level = resolved
		}
		effort = &level
	}
	var options map[string]any
	clearOptions := false
	if value, ok := body["modelOptions"]; ok {
		switch patch := value.(type) {
		case nil:
			clearOptions = true
		case map[string]any:
			clearing := true
			for _, pick := range patch {
				clearing = clearing && (pick == nil || pick == "")
			}
			if effortRef == "" && !clearing {
				return nil, refused("Pick a model before choosing its options")
			}
			var offered []cli.ModelOption
			if isLocalRef(effortRef) {
				route, model := splitRef(effortRef)
				r.local.probeModels(ctx, route)
				offered = r.local.offered(route, model)
			}
			next, err := cli.PatchModelOptions(obj(bot["modelOptions"]), patch, offered)
			if err != nil {
				return nil, refused(err.Error())
			}
			options = next
			clearOptions = next == nil
		default:
			return nil, invalid("Model options must be an object")
		}
	}
	private, privacySet := body["private"]
	if _, legacy := body["failover"]; legacy {
		return nil, refused("Bot failover has been retired. Use Agent routing in the Bot's settings.")
	}
	var routing *agentRoutingConfig
	if raw, ok := body["agentRouting"]; ok {
		var err error
		routing, err = cleanRoutingConfig(raw)
		if err != nil {
			return nil, err
		}
	}
	var name string
	if value, ok := body["name"]; ok {
		name = strings.TrimSpace(fmt.Sprint(value))
		if utf8.RuneCountInString(name) > 40 {
			name = string([]rune(name)[:40])
		}
	}
	avatarInput, avatarSet := body["avatar"]
	avatar, avatarErr := cleanBotAvatar(avatarInput)
	if avatarErr != nil {
		return nil, avatarErr
	}
	modelChanged := false
	roleBefore, instructionsBefore := str(bot["role"]), str(bot["instructions"])
	var out object
	var permissionParts []string
	mutate := func(st *teamState) error {
		live := st.bot(id)
		if live == nil {
			return refused("Unknown Bot")
		}
		if modelRef != nil && !st.modelStillAvailable(*modelRef) {
			return refused("远程 Agent 已移除或模型不存在")
		}
		nextPrivate := yes(live["private"])
		if privacySet {
			nextPrivate = yes(private)
		}
		if nextPrivate && (privacySet || workDir != nil) {
			directory := str(live["workDir"])
			if workDir != nil {
				directory = *workDir
			}
			if err := r.checkPrivateBot(st, live, directory); err != nil {
				return err
			}
		}
		if privacySet {
			if yes(private) {
				live["private"] = true
			} else {
				if yes(live["private"]) {
					r.windowPolicy.revoke(id)
				}
				delete(live, "private")
			}
		}
		if _, ok := body["name"]; ok {
			for _, other := range st.all("bots") {
				if str(other["id"]) != id && strings.EqualFold(str(other["name"]), name) {
					return refused("Name " + name + " is not available")
				}
			}
			if name == "" {
				return refused("Name " + name + " is not available")
			}
			if name != str(live["name"]) {
				if problem := nameProblem(name); problem != "" {
					return refused(problem)
				}
			}
			live["name"] = name
		}
		if value, ok := body["role"]; ok {
			live["role"] = clip(strings.TrimSpace(fmt.Sprint(value)), 24)
		}
		if value, ok := body["instructions"]; ok {
			live["instructions"] = strings.TrimSpace(fmt.Sprint(value))
		}
		if value, ok := body["color"]; ok {
			if value == nil {
				delete(live, "color")
			} else if color := str(value); color != "" {
				live["color"] = color
			}
		}
		if avatarSet {
			if len(avatar) == 0 {
				delete(live, "avatar")
			} else {
				live["avatar"] = avatar
			}
		}
		if workDir != nil {
			if *workDir == "" {
				delete(live, "workDir")
			} else {
				live["workDir"] = *workDir
			}
		}
		if modelRef != nil {
			if *modelRef != str(live["model"]) {
				delete(live, "blocked")
			}
			if *modelRef == "" {
				delete(live, "model")
			} else {
				live["model"] = *modelRef
				live["appliedModel"] = *modelRef
			}
			modelChanged = true
		}
		if effort != nil {
			if *effort == "" {
				delete(live, "effort")
			} else {
				live["effort"] = *effort
			}
			modelChanged = true
		}
		if permission != "" {
			live["permission"] = permission
			for part, owner := range st.idx.owners {
				if owner.BotID != id {
					continue
				}
				if owner.Kind == turns.PrivateChat || (owner.Kind == turns.GroupMember && str(st.room(owner.RoomID)["permission"]) == "") {
					permissionParts = append(permissionParts, part)
				}
			}
			slices.Sort(permissionParts)
		}
		if modelChanged && str(live["appliedModel"]) != "" {
			if level := str(live["effort"]); level != "" {
				live["appliedEffort"] = level
			} else {
				delete(live, "appliedEffort")
			}
		}
		if routing != nil {
			for part, owner := range st.idx.owners {
				if !routeOwned(owner) || owner.BotID != id {
					continue
				}
				if routing.Mode == "auto" && r.terminals.holds(part) {
					return refused("Hand the native terminal back before enabling automatic Agent routing.")
				}
				if routing.Mode == "fixed" && routingConfigOf(live).Mode == "auto" {
					state, err := r.readAgentRoute(ctx, part)
					if err != nil {
						return err
					}
					if state.Status == "running" || state.Status == "needs-recovery" {
						return refused("Review the previous Agent's result and reset the conversation route before changing to fixed routing.")
					}
				}
			}
			if err := saveRoutingConfig(st, live, routing); err != nil {
				return err
			}
		}
		if clearOptions {
			delete(live, "modelOptions")
		} else if options != nil {
			live["modelOptions"] = options
		}
		if modelChanged || options != nil || clearOptions {
			if model := str(live["model"]); model != "" && str(live["appliedModel"]) == "" {
				live["appliedModel"] = model
			}
		}
		st.touchEntity("bots", id)
		st.reindex()
		out = object{}
		for key, value := range live {
			if key != "kickoff" {
				out[key] = value
			}
		}
		return nil
	}
	effects := func(tx *store.WriteTx) error {
		for _, part := range permissionParts {
			if err := r.applySessionPreset(ctx, tx, part, permission); err != nil {
				return err
			}
		}
		return nil
	}
	apply := func() error { return r.change(ctx, mutate, effects) }
	var err error
	if routing != nil {
		err = r.engine.ConfigureIdleBot(id, apply)
	} else {
		err = apply()
	}
	if err != nil {
		return nil, err
	}
	if privacySet && !yes(private) {
		r.cancelNativeWindows(id)
	}
	// A changed role or instructions is told in the Bot's chat as context of its
	// next turn there (prompt.js noteProfile): the edit itself starts no turn.
	if role, instructions := str(out["role"]) != roleBefore, str(out["instructions"]) != instructionsBefore; (role || instructions) && out["kickoff"] == nil {
		var held bool
		r.read(func(st *teamState) { held = st.bot(id)["kickoff"] != nil })
		if !held {
			r.noteProfile(id, role, instructions)
		}
	}
	if modelChanged {
		// A new model lifted what blocked the Bot; a held greeting goes out on it.
		var blocked bool
		r.read(func(st *teamState) { blocked = st.bot(id)["blocked"] != nil })
		if !blocked {
			hooks{r: r}.ReleaseKickoff(id)
		}
	}
	return out, nil
}

// checkPrivateBot is the owner-side privacy transition (privacy.js checkChange).
// The Bot cannot keep a shared folder or belong to a group when it becomes private.
func (r *Runtime) checkPrivateBot(st *teamState, bot object, dir string) error {
	id, name := str(bot["id"]), str(bot["name"])
	if st.isMain(id) {
		return refused(name + " is a Main Bot, so it cannot be private")
	}
	if dir == "" {
		return refused(name + " needs a folder of its own to be private")
	}
	for _, room := range st.all("rooms") {
		if slices.Contains(strs(room["members"]), id) {
			return refused(name + " is in a group chat, where every member reads what is said. Remove it from its groups first")
		}
	}
	paths := privacyPaths(dir)
	check := func(label, folder string) error {
		for _, other := range privacyPaths(folder) {
			for _, path := range paths {
				if path == other || strings.HasPrefix(path, strings.TrimRight(other, string(filepath.Separator))+string(filepath.Separator)) ||
					strings.HasPrefix(other, strings.TrimRight(path, string(filepath.Separator))+string(filepath.Separator)) {
					return refused(dir + " is in or around " + label + ", so " + name + " cannot be private there. Give it a folder of its own")
				}
			}
		}
		return nil
	}
	if err := check("the team workspace", firstString(obj(st.fields["team"])["workDir"], r.cfg.WorkDir)); err != nil {
		return err
	}
	if err := check("the Godbot data directory", r.home.Dir); err != nil {
		return err
	}
	for _, other := range append(st.all("bots"), objects(st.fields["privateArchives"])...) {
		if str(other["id"]) != id {
			if err := check("the folder of "+str(other["name"]), str(other["workDir"])); err != nil {
				return err
			}
		}
	}
	for _, room := range st.all("rooms") {
		label := "the folder of " + fmt.Sprintf("%q", str(room["name"]))
		if err := check(label, str(room["workDir"])); err != nil {
			return err
		}
		for _, member := range strs(room["members"]) {
			if err := check(label, str(obj(room["memberDirs"])[member])); err != nil {
				return err
			}
		}
	}
	return nil
}

// privacyPaths compares both the given path and the resolved path, including
// links above a working folder that was moved or has not yet been created.
func privacyPaths(path string) []string {
	if path == "" {
		return nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil
	}
	fold := func(path string) string {
		if runtime.GOOS == "linux" {
			return path
		}
		return strings.ToLower(path)
	}
	out := []string{fold(absolute)}
	parent := absolute
	var tail []string
	for {
		if actual, err := filepath.EvalSymlinks(parent); err == nil {
			actual = fold(filepath.Join(append([]string{actual}, tail...)...))
			if actual != out[0] {
				out = append(out, actual)
			}
			return out
		}
		next := filepath.Dir(parent)
		if next == parent {
			return out
		}
		tail = append([]string{filepath.Base(parent)}, tail...)
		parent = next
	}
}

// resolveEffort is core/models.js resolveEffort: a level id, or a name only one
// level of the model has.
func (r *Runtime) resolveEffort(ctx context.Context, ref, wanted string) (string, error) {
	provider, model := splitRef(ref)
	route, err := routes{r}.Resolve(ctx, provider, model)
	if err != nil {
		return "", err
	}
	efforts := route.Info.Efforts
	if len(efforts) == 0 {
		return "", refused("Model " + ref + " has no thinking levels")
	}
	key := normalize(wanted)
	var named []string
	var names []string
	for _, level := range efforts {
		label := firstString(level.Name, level.ID)
		names = append(names, label)
		if normalize(level.ID) == key || normalize(label) == key {
			named = append(named, level.ID)
		}
	}
	if len(named) == 1 {
		return named[0], nil
	}
	return "", refused(fmt.Sprintf("Thinking level %s is not available for %s. Available: %s", wanted, ref, strings.Join(names, ", ")))
}

// resumeBot is the repair card's Retry (core/turns.js resumeBot).
func (r *Runtime) resumeBot(botID string) error {
	var known bool
	r.read(func(st *teamState) { known = st.bot(botID) != nil })
	if !known {
		return refused("Unknown Bot")
	}
	err := r.engine.ResumeBot(botID)
	if err == turns.ErrBackupActive {
		return refused(err.Error())
	}
	return err
}
