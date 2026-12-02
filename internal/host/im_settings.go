package host

import (
	"context"
	"maps"
	"slices"

	"github.com/renjiegod/godbot/internal/team"
)

// changeMigratedIM handles writes to persisted IM settings. Credential
// refresh is enabled only with the isolated Telegram account checker.
func (r *Runtime) changeMigratedIM(ctx context.Context, caller team.Caller, endpoint string, body object) (any, error) {
	if !caller.IsOwner() {
		return nil, refusal{"bot/forbidden", "IM connection settings require the profile owner."}
	}
	if _, changingFields := body["fields"]; endpoint == "im-update" && changingFields && r.cfg.telegramAccountTransport != nil {
		return r.refreshTelegramIM(ctx, body)
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	id := str(body["id"])
	saved := obj(r.st.fields["im"])
	connections := obj(saved["connections"])
	existing := obj(connections[id])
	if id == "" || str(existing["id"]) != id {
		return nil, refused("No such IM bot")
	}
	connection := maps.Clone(existing)
	var result any = true
	switch endpoint {
	case "im-update":
		if err := r.updateMigratedIMConnection(connection, body); err != nil {
			return nil, err
		}
		result = team.IMConnectionView(connection)
	case "im-pair":
		sender := str(body["senderId"])
		requests := listOf(connection["requests"])
		index := slices.IndexFunc(requests, func(entry any) bool {
			return sender != "" && str(obj(entry)["id"]) == sender
		})
		if index < 0 {
			return nil, refused("This request is gone")
		}
		if yes(body["allow"]) {
			return nil, refusal{"bot/unavailable", "Approving IM pairing requires the live IM runtime."}
		}
		connection["requests"] = slices.Delete(slices.Clone(requests), index, index+1)
	case "im-unpair":
		sender := str(body["senderId"])
		paired := []any{}
		for _, entry := range listOf(connection["paired"]) {
			if entry := obj(entry); entry != nil && str(entry["id"]) == sender {
				continue
			}
			paired = append(paired, entry)
		}
		connection["paired"] = paired
	case "im-chat":
		if err := r.changeMigratedIMChat(connection, body); err != nil {
			return nil, err
		}
	}
	updated := maps.Clone(saved)
	updatedConnections := maps.Clone(connections)
	updatedConnections[id] = connection
	updated["connections"] = updatedConnections
	if err := r.replaceTeamFieldLocked(ctx, "im", updated); err != nil {
		return nil, err
	}
	return result, nil
}

// updateMigratedIMConnection applies only changes that need no provider session.
// Frozen field edits recheck the provider account; enabling would start a runner.
func (r *Runtime) updateMigratedIMConnection(connection, body object) error {
	if _, known := imSecretFields[str(connection["platform"])]; !known {
		return refused("No such platform")
	}
	if _, fields := body["fields"]; fields {
		return refusal{"bot/unavailable", "Changing IM provider fields requires the live IM runtime."}
	}
	rawBot, changeBot := body["botId"]
	rawEnabled, changeEnabled := body["enabled"]
	if !changeBot && !changeEnabled {
		return invalid("Choose a Bot or disable this migrated IM connection.")
	}
	if changeEnabled {
		enabled, ok := rawEnabled.(bool)
		if !ok {
			return invalid("The IM enabled setting must be true or false.")
		}
		if enabled {
			return refusal{"bot/unavailable", "Enabling an IM connection requires the live IM runtime."}
		}
		connection["enabled"] = false
	}
	if changeBot {
		bot := r.st.bot(str(rawBot))
		if bot == nil {
			return refused("Choose a Bot first")
		}
		connection["botId"] = bot["id"]
	}
	return nil
}

func (r *Runtime) changeMigratedIMChat(connection, body object) error {
	key := str(body["chatKey"])
	chats := obj(connection["chats"])
	existing := obj(chats[key])
	if key == "" || existing == nil {
		return refused("No such chat")
	}
	updated := maps.Clone(chats)
	connection["chats"] = updated
	if yes(body["remove"]) {
		delete(updated, key)
		return nil
	}
	raw, hasTarget := body["target"]
	if !hasTarget {
		return nil
	}
	chat := maps.Clone(existing)
	updated[key] = chat
	if raw == nil {
		delete(chat, "target")
		return nil
	}
	target := obj(raw)
	bot, hasBot := target["botId"]
	room, hasRoom := target["roomId"]
	if (!hasBot && !hasRoom) || (hasBot && r.st.bot(str(bot)) == nil) || (hasRoom && r.st.room(str(room)) == nil) {
		return refused("Choose a Bot or a group")
	}
	if hasBot {
		chat["target"] = object{"botId": bot}
	} else {
		chat["target"] = object{"roomId": room}
	}
	return nil
}
