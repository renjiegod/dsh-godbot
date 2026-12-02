package host

import (
	"context"
	"maps"
	"slices"
	"strconv"

	"github.com/google/uuid"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

// changeMigratedIM updates connection settings and owner decisions.
func (r *Runtime) changeMigratedIM(ctx context.Context, caller team.Caller, endpoint string, body object) (any, error) {
	if !caller.IsOwner() {
		return nil, refusal{"bot/forbidden", "IM connection settings require the profile owner."}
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
	var effects []func(*store.WriteTx) error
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
			if err := approveTelegramDirect(connection, obj(requests[index]), r.now()); err != nil {
				return nil, err
			}
			link := r.telegramWelcomeLocked(connection, sender)
			effects = append(effects, func(tx *store.WriteTx) error {
				return tx.PutRecord(telegramOutboxRecords(id), link.Welcome.ID, mustJSON(link))
			})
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
		if grants := maps.Clone(obj(connection["telegramReplyGrants"])); grants != nil {
			delete(grants, sender)
			connection["telegramReplyGrants"] = grants
		}
	case "im-chat":
		if err := r.changeMigratedIMChat(connection, body); err != nil {
			return nil, err
		}
		if _, changed := body["target"]; changed || yes(body["remove"]) {
			changeIMRouteEpoch(connection)
		}
	}
	if err := r.replaceTeamFieldLocked(ctx, "im", withIMConnection(saved, id, connection), effects...); err != nil {
		return nil, err
	}
	return result, nil
}

// updateMigratedIMConnection stores routing and explicit Telegram activation.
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
		return invalid("Choose a Bot or change whether this IM connection is enabled.")
	}
	if changeEnabled {
		enabled, ok := rawEnabled.(bool)
		if !ok {
			return invalid("The IM enabled setting must be true or false.")
		}
		if enabled {
			if (!managedTelegram(connection) && !managedWeixin(connection)) || !r.managedSecretVault() {
				return refusal{"bot/unavailable", "Enabling this IM connection requires a supported provider and the native team vault."}
			}
			if managedTelegram(connection) {
				connection["telegramPolling"] = true
				if str(connection["telegramRouteEpoch"]) == "" {
					connection["telegramRouteEpoch"] = uuid.NewString()
				}
			}
		}
		if connection["enabled"] != enabled {
			changeIMRouteEpoch(connection)
		}
		connection["enabled"] = enabled
	}
	if changeBot {
		bot := r.st.bot(str(rawBot))
		if bot == nil {
			return refused("Choose a Bot first")
		}
		if connection["botId"] != bot["id"] {
			changeIMRouteEpoch(connection)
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
	if hasRoom && (yes(connection["telegramPolling"]) || managedWeixin(connection)) {
		return refusal{"bot/unavailable", "This IM connection routes direct messages to private Bot conversations."}
	}
	if hasBot {
		chat["target"] = object{"botId": bot}
	} else {
		chat["target"] = object{"roomId": room}
	}
	return nil
}

func approveTelegramDirect(connection, request object, now int64) error {
	sender := str(request["id"])
	chat := str(request["chatKey"])
	number, err := strconv.ParseInt(sender, 10, 64)
	if !activeTelegram(connection) {
		return refusal{"bot/unavailable", "Approving IM pairing requires the live IM runtime."}
	}
	if str(request["chatKind"]) != "direct" || chat != sender || err != nil || number <= 0 || strconv.FormatInt(number, 10) != sender {
		return refusal{"bot/unavailable", "Approving this IM pairing requires an enabled Telegram direct conversation."}
	}
	paired := listOf(connection["paired"])
	if !slices.ContainsFunc(paired, func(row any) bool { return str(obj(row)["id"]) == sender }) {
		connection["paired"] = append(slices.Clone(paired), object{"id": sender, "name": request["name"], "at": now})
	}
	chats := maps.Clone(obj(connection["chats"]))
	if chats == nil {
		chats = object{}
	}
	if existing := obj(chats[chat]); str(existing["kind"]) != "direct" {
		chats[chat] = object{"kind": "direct", "title": request["name"], "at": now}
	}
	connection["chats"] = chats
	grants := maps.Clone(obj(connection["telegramReplyGrants"]))
	if grants == nil {
		grants = object{}
	}
	grants[sender] = uuid.NewString()
	connection["telegramReplyGrants"] = grants
	return nil
}

func changeIMRouteEpoch(connection object) {
	if yes(connection["telegramPolling"]) {
		connection["telegramRouteEpoch"] = uuid.NewString()
	}
	if managedWeixin(connection) {
		connection["weixinRouteEpoch"] = uuid.NewString()
	}
}
