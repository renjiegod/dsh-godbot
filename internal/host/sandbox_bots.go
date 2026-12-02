package host

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/sandbox"
	"github.com/renjiegod/godbot/internal/store"
)

type sandboxBotSelection struct {
	ref, accountID, kind string
	binding              sandbox.Binding
}

func (r *Runtime) limaScope() sandbox.LimaScope {
	return sandbox.LimaScope{UserHome: r.cfg.UserHome, ProfileHome: r.home.Dir}
}

// sandboxBotForCreation follows a provider preference only when a new Bot is
// created from the base route. Existing Bots retain their recorded bindings.
func (l *localAgents) sandboxBotForCreation(ctx context.Context, ref, dir string) (*sandboxBotSelection, error) {
	route, model := splitRef(strings.TrimSpace(ref))
	kind, id, tag := sandbox.RouteInfo(route)
	if strings.HasPrefix(route, "local-sandbox-") && kind == "" {
		return nil, refused("Choose a valid sandbox provider")
	}
	explicit := kind != ""
	if !explicit {
		for _, entry := range accountKinds {
			if entry.route == route {
				kind = entry.kind
				break
			}
		}
	}
	if kind == "" {
		return nil, nil
	}
	var selection *sandboxBotSelection
	err := l.r.home.Read(ctx, func(tx *store.ReadTx) error {
		enabled, err := sandboxSettings(tx)
		if err != nil {
			return err
		}
		if !enabled {
			if explicit {
				return refused("Enable sandbox accounts in settings first")
			}
			return nil
		}
		state, err := readProviderAccounts(tx)
		if err != nil {
			return err
		}
		prefs := state.Providers[kind]
		if !explicit {
			id = prefs.defaultID()
			if id == "" {
				return nil
			}
		}
		pin, account, err := accountTarget(tx, kind, id)
		if err != nil {
			return err
		}
		if prefs != nil {
			if saved := prefs.Accounts[id]; saved != nil && saved.Removed {
				return refused("Add the account to this provider first")
			}
			if !explicit && prefs.DefaultBinding != "" && prefs.DefaultBinding != pin {
				return refused("The preferred sandbox account has changed. Re-select it in provider settings")
			}
		}
		if model != "default" {
			return refused("Select the CLI default model for the sandbox account")
		}
		dir = strings.TrimSpace(dir)
		if dir == "" {
			dir = account.Workspaces[0].HostPath
		}
		pinned, err := account.Select(kind, dir)
		if err != nil {
			return refused(err.Error())
		}
		if tag != "" && tag != pinned.Tag() {
			return refused("The sandbox route belongs to a different workspace")
		}
		if err := l.r.limaScope().CheckBinding(ctx, account); err != nil {
			return refused(err.Error())
		}
		if !explicit {
			route = sandbox.Route(kind, id)
		}
		selection = &sandboxBotSelection{ref: route + "/" + model, kind: kind, accountID: id, binding: pinned.Binding}
		return nil
	})
	return selection, err
}

// sandboxRoutes lists account routes using owner-approved metadata only. The
// settings page and Bot picker must remain readable without any guest running.
func (l *localAgents) sandboxRoutes() []any {
	enabled, err := l.sandboxSettings(l.r.ctx)
	if err != nil || !enabled {
		return nil
	}
	accounts, err := sandbox.List()
	if err != nil {
		return nil
	}
	rows := []any{}
	for _, account := range accounts {
		for _, entry := range accountKinds {
			if account.Programs[entry.kind] == "" {
				continue
			}
			def, ok := l.lookup(entry.route)
			if !ok {
				continue
			}
			rows = append(rows, object{
				"route": sandbox.Route(entry.kind, account.ID), "name": account.Name + " · " + def.Name, "kind": entry.kind,
				"accountProfileId": account.ID, "sandbox": true, "signedIn": nil, "signInMethods": []any{},
			})
		}
	}
	return rows
}

func sandboxBindingOf(raw any) sandbox.Binding {
	b := obj(raw)
	return sandbox.Binding{ID: str(b["bindingId"]), HostCwd: str(b["hostCwd"]), GuestCwd: str(b["guestCwd"])}
}

func sandboxBindingObject(b sandbox.Binding) object {
	return object{"bindingId": b.ID, "hostCwd": b.HostCwd, "guestCwd": b.GuestCwd}
}

func sandboxBound(row object) bool {
	return str(row["accountProfileId"]) != "" || strings.HasPrefix(str(row["route"]), "local-sandbox-") ||
		strings.HasPrefix(str(row["model"]), "local-sandbox-") || strings.HasPrefix(str(row["appliedModel"]), "local-sandbox-")
}

func (l *localAgents) sandboxTurnTarget(ctx context.Context, sessionID, route string, bot, record object) (*sandbox.Target, error) {
	kind, id, tag := sandbox.RouteInfo(route)
	if kind != "antigravity" || id != str(bot["accountProfileId"]) || kind != str(bot["sandboxKind"]) ||
		strings.SplitN(firstString(bot["model"], bot["appliedModel"]), "/", 2)[0] != route {
		return nil, refused("The conversation has no supported sandbox account binding")
	}
	enabled, err := l.sandboxSettings(ctx)
	if err != nil || !enabled {
		return nil, refused("Sandbox accounts are disabled")
	}
	account, err := sandbox.Read(id)
	if err != nil {
		return nil, refused("The sandbox account is unavailable")
	}
	selection, err := account.Select(kind, str(bot["workDir"]))
	if err != nil || selection.Binding != sandboxBindingOf(bot["sandboxBinding"]) ||
		(tag != "" && tag != selection.Tag()) {
		return nil, refused("The sandbox workspace changed. Rebind it in the Bot settings")
	}
	if record != nil && (str(record["route"]) != route || str(record["accountProfileId"]) != id ||
		sandboxBindingOf(record["sandboxBinding"]) != selection.Binding) {
		return nil, refused("The existing native session belongs to another environment")
	}
	if err := l.r.rememberSandboxSource(ctx, sessionID); err != nil {
		return nil, err
	}
	return &sandbox.Target{Account: account, Kind: kind, Binding: selection.Binding, Lima: l.r.limaScope()}, nil
}

func (r *Runtime) rememberSandboxSource(ctx context.Context, part string) error {
	return r.change(ctx, func(st *teamState) error {
		owner := st.idx.owners[part]
		local := st.objectField("localAgents")
		marked := obj(local["sandboxHistory"])
		if marked == nil {
			marked = object{}
			local["sandboxHistory"] = marked
		}
		if yes(marked[part]) && (owner.RoomID == "" || yes(marked[owner.RoomID])) {
			return nil
		}
		marked[part] = true
		if owner.RoomID != "" {
			marked[owner.RoomID] = true
		}
		st.touch("localAgents")
		return nil
	})
}

// sandboxConversation guards model-driven summaries, titles and routing for
// both current and archived sandbox conversations and their group rooms.
func (r *Runtime) sandboxConversation(id string) bool {
	if id == "" {
		return false
	}
	var protected bool
	r.read(func(st *teamState) {
		local := obj(st.fields["localAgents"])
		marked := obj(local["sandboxHistory"])
		records := obj(local["sessions"])
		markedPart := func(part string) bool {
			return part != "" && (yes(marked[part]) || sandboxBound(obj(records[part])))
		}
		if markedPart(id) {
			protected = true
			return
		}
		place, live := st.idx.places[id]
		if !live {
			place = st.idx.past[id]
		}
		if sandboxBound(st.bot(firstString(place.BotID, id))) {
			protected = true
			return
		}
		roomID := firstString(place.RoomID, id)
		if markedPart(roomID) {
			protected = true
			return
		}
		for _, member := range strs(st.room(roomID)["members"]) {
			if sandboxBound(st.bot(member)) {
				protected = true
				return
			}
		}
		for part, place := range st.idx.past {
			if place.RoomID == roomID && markedPart(part) {
				protected = true
				return
			}
		}
	})
	return protected
}

func (l *localAgents) closeSandboxParts(ctx context.Context) error {
	var ids []string
	l.r.read(func(st *teamState) {
		for part, place := range st.idx.places {
			if sandboxBound(st.bot(place.BotID)) {
				ids = append(ids, part)
			}
		}
	})
	var err error
	for _, id := range ids {
		if !l.r.terminals.closeSandboxPart(id) {
			err = errors.Join(err, refused("Could not confirm that the sandbox terminal closed"))
		}
		if closeErr := l.exec.Runner().CloseVerified(ctx, id, "Sandbox accounts are disabled"); closeErr != nil {
			err = errors.Join(err, refused("Could not confirm sandbox chat cleanup"))
		}
	}
	return err
}

func (l *localAgents) bindSandboxBot(ctx context.Context, request object) (object, error) {
	r := l.r
	botID, kind := str(request["botId"]), str(request["kind"])
	accountValue, supplied := request["accountProfileId"]
	if !supplied || (accountValue != nil && str(accountValue) == "") {
		return nil, invalid("Choose a sandbox or the local account")
	}
	accountID := str(accountValue)
	var bot object
	var active map[string]agent.Place
	r.read(func(st *teamState) {
		bot = maps.Clone(st.bot(botID))
		active = botParts(st, botID)
	})
	if bot == nil {
		return nil, refused("Unknown Bot")
	}
	before := firstString(bot["model"], bot["appliedModel"])
	beforeRoute, _ := splitRef(before)
	previousKind, previousAccount, _ := sandbox.RouteInfo(beforeRoute)
	if previousKind == "" {
		for _, entry := range accountKinds {
			if entry.route == beforeRoute {
				previousKind = entry.kind
			}
		}
	}
	if kind == "" {
		kind = previousKind
	}
	route := sandbox.BaseRoute(kind)
	if route == "" {
		return nil, refused("Choose a supported sandbox provider")
	}
	cwd, cwdSet := request["cwd"].(string)
	var target *sandboxBotSelection
	if accountID != "" {
		route = sandbox.Route(kind, accountID)
		var err error
		target, err = l.sandboxBotForCreation(ctx, route+"/default", cwd)
		if err != nil {
			return nil, err
		}
		if target == nil || target.kind != "antigravity" {
			return nil, refused("This provider has no sandbox chat transport")
		}
		cwd = target.binding.HostCwd
		cwdSet = true
		if previousAccount == accountID && previousKind == kind {
			if target.binding == sandboxBindingOf(bot["sandboxBinding"]) {
				return bot, nil
			}
			route += "_w_" + target.binding.Tag()
		}
	} else if !sandboxBound(bot) && beforeRoute == route {
		return bot, nil
	}
	if cwdSet {
		var err error
		if cwd, err = realDir(strings.TrimSpace(cwd)); err != nil {
			return nil, refused("Choose a valid working directory")
		}
	}

	ids := slices.Sorted(maps.Keys(active))
	claims := map[string]*terminalClaim{}
	defer func() {
		for id, claim := range claims {
			r.terminals.releaseClaim(id, claim)
		}
	}()
	for _, id := range ids {
		claim, err := r.terminals.reserve(id)
		if err != nil {
			return nil, err
		}
		claims[id] = claim
		if err := r.terminals.idle(ctx, id); err != nil {
			return nil, err
		}
	}
	for _, id := range ids {
		if err := l.exec.Runner().CloseVerified(ctx, id, cli.TextSessionClosed); err != nil {
			return nil, refused("Could not confirm cleanup of the previous sandbox session")
		}
	}

	var out object
	err := r.change(ctx, func(st *teamState) error {
		live := st.bot(botID)
		if live == nil || firstString(live["model"], live["appliedModel"]) != before ||
			str(live["workDir"]) != str(bot["workDir"]) || !maps.Equal(active, botParts(st, botID)) {
			return refused("Bot settings changed. Choose the runtime again")
		}
		marks := st.objectField("switching")
		for _, id := range ids {
			if marks[id] != nil {
				return refused("The Bot already has a session switch in progress")
			}
		}
		for _, id := range ids {
			mark := object{"botId": botID}
			if roomID := active[id].RoomID; roomID != "" {
				mark["roomId"] = roomID
			}
			marks[id] = mark
		}
		st.touch("switching")
		ref := route + "/default"
		live["model"], live["appliedModel"] = ref, ref
		delete(live, "blocked")
		delete(live, "effort")
		delete(live, "modelOptions")
		if cwdSet {
			live["workDir"] = cwd
		}
		if target == nil {
			delete(live, "accountProfileId")
			delete(live, "sandboxKind")
			delete(live, "sandboxBinding")
		} else {
			live["accountProfileId"], live["sandboxKind"] = target.accountID, target.kind
			live["sandboxBinding"] = sandboxBindingObject(target.binding)
			delete(live, "failover")
		}
		st.touchEntity("bots", botID)
		out = maps.Clone(live)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		r.loop.MoveEngine(ctx, id)
	}
	return out, nil
}

func botParts(st *teamState, botID string) map[string]agent.Place {
	parts := map[string]agent.Place{}
	for id, place := range st.idx.places {
		if place.BotID == botID {
			parts[id] = place
		}
	}
	return parts
}
