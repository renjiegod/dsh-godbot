package host

import (
	"context"
	"maps"

	"github.com/renjiegod/godbot/internal/team"
)

// changeMigratedIM handles settings whose frozen implementation only writes the
// connection record. It never accesses the provider or its credentials.
func (r *Runtime) changeMigratedIM(ctx context.Context, caller team.Caller, endpoint string, body object) (bool, error) {
	if !caller.IsOwner() {
		return false, refusal{"bot/forbidden", "IM connection settings require the profile owner."}
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	id := str(body["id"])
	saved := obj(r.st.fields["im"])
	connections := obj(saved["connections"])
	existing := obj(connections[id])
	if id == "" || str(existing["id"]) != id {
		return false, refused("No such IM bot")
	}
	connection := maps.Clone(existing)
	switch endpoint {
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
			return false, err
		}
	}
	updated := maps.Clone(saved)
	updatedConnections := maps.Clone(connections)
	updatedConnections[id] = connection
	updated["connections"] = updatedConnections
	err := r.replaceTeamFieldLocked(ctx, "im", updated)
	return err == nil, err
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
