package host

import (
	"context"

	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/turns"
)

// cancelSecretRequest lets an owner dismiss an outstanding request after an
// upgrade, even while the vault is locked. It leaves credential scope alone.
func (r *Runtime) cancelSecretRequest(ctx context.Context, id string) error {
	if id == "" {
		return refused("This request is gone")
	}
	var botID, name, part string
	err := r.change(ctx, func(st *teamState) error {
		var target object
		for owner, stored := range obj(st.fields["secretRequests"]) {
			cards := objects(stored)
			legacy := obj(stored)
			byID := legacy != nil && owner == id
			if byID {
				owner = str(legacy["botId"])
				cards = []object{legacy}
			}
			for _, card := range cards {
				cardID := str(card["id"])
				if cardID != id && !(byID && cardID == "") {
					continue
				}
				if target != nil {
					return refused("This request is ambiguous")
				}
				target, botID = card, owner
			}
		}
		if target == nil {
			return refused("This request is gone")
		}
		if str(target["status"]) != "pending" {
			return refused("This request was already answered")
		}
		target["status"], target["settledAt"] = "canceled", r.now()
		st.touch("secretRequests")
		bot := st.bot(botID)
		if bot != nil {
			part = firstString(liveConversationHead(bot, str(target["sessionId"])), currentPart(bot))
		}
		name = str(target["name"])
		return nil
	})
	if err != nil || part == "" {
		return err
	}
	if err := r.ensureSession(r.ctx, part); err != nil {
		r.warn("godbot: a canceled secret request could not reopen its Bot session")
		return nil
	}
	if !secrets.NamePattern.MatchString(name) {
		name = "a key"
	}
	text := "The user canceled your request for " + name +
		". Do not ask for it again unless the user brings it up; carry on without it, or tell the user what you cannot do without it."
	if _, err := r.engine.Deliver(r.ctx, turns.Delivery{To: botID, Text: text, Role: "secret", SessionID: part}); err != nil {
		r.warn("godbot: a canceled secret request could not be delivered back to its Bot")
	}
	return nil
}
