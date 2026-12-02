package host

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

type secretCard struct {
	id, botID string
	row       object
}

func secretCards(value any) []secretCard {
	var cards []secretCard
	for owner, stored := range obj(value) {
		for _, row := range objects(stored) {
			cards = append(cards, secretCard{str(row["id"]), owner, row})
		}
		if legacy := obj(stored); legacy != nil {
			cards = append(cards, secretCard{firstString(legacy["id"], owner), str(legacy["botId"]), legacy})
		}
	}
	return cards
}

func pendingSecretCard(cards []secretCard, id string) (secretCard, error) {
	var target secretCard
	for _, card := range cards {
		if id == "" || card.id != id {
			continue
		}
		if target.row != nil {
			return secretCard{}, refused("This request is ambiguous")
		}
		target = card
	}
	if target.row == nil {
		return secretCard{}, refused("This request is gone")
	}
	if str(target.row["status"]) != "pending" {
		return secretCard{}, refused("This request was already answered")
	}
	return target, nil
}

type secretCardNote struct{ botID, part, text string }

func (card secretCard) note(st *teamState, text string) secretCardNote {
	if bot := st.bot(card.botID); bot != nil {
		part := firstString(liveConversationHead(bot, str(card.row["sessionId"])), currentPart(bot))
		return secretCardNote{card.botID, part, text}
	}
	return secretCardNote{}
}

func (r *Runtime) deliverSecretNote(note secretCardNote) {
	if note.part == "" {
		return
	}
	if err := r.ensureSession(r.ctx, note.part); err != nil {
		r.warn("godbot: a secret request reply could not reopen its Bot session")
		return
	}
	if _, err := r.engine.Deliver(r.ctx, turns.Delivery{To: note.botID, Text: note.text, Role: "secret", SessionID: note.part}); err != nil {
		r.warn("godbot: a secret request reply could not be delivered back to its Bot")
	}
}

// cancelSecretRequest lets an owner dismiss an outstanding request after an
// upgrade, even while the vault is locked. It leaves credential scope alone.
func (r *Runtime) cancelSecretRequest(ctx context.Context, id string) error {
	var note secretCardNote
	err := r.change(ctx, func(st *teamState) error {
		card, err := pendingSecretCard(secretCards(st.fields["secretRequests"]), id)
		if err != nil {
			return err
		}
		name := str(card.row["name"])
		if !secrets.NamePattern.MatchString(name) {
			name = "a key"
		}
		card.row["status"], card.row["settledAt"] = "canceled", r.now()
		st.touch("secretRequests")
		note = card.note(st, "The user canceled your request for "+name+
			". Do not ask for it again unless the user brings it up; carry on without it, or tell the user what you cannot do without it.")
		return nil
	})
	if err != nil {
		return err
	}
	r.deliverSecretNote(note)
	return nil
}

func (r *Runtime) allowSecretRequest(ctx context.Context, id string) (object, error) {
	entry, notes, err := r.grantSecretRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, note := range notes {
		r.deliverSecretNote(note)
	}
	return secretMetadata(entry), nil
}

// grantSecretRequest keeps the settled card and the expanded secret scope in one
// store transaction. Only settings metadata changes; the existing value stays
// in the vault. Notes are sent after both the team and secret locks are released.
func (r *Runtime) grantSecretRequest(ctx context.Context, id string) (secrets.Entry, []secretCardNote, error) {
	vault := &r.secretStore
	vault.mu.Lock()
	defer vault.mu.Unlock()
	vault.loaded = false
	if err := vault.load(ctx, r); err != nil {
		return secrets.Entry{}, nil, err
	}
	if vault.locked {
		return secrets.Entry{}, nil, refused(errSecretsLocked.Error())
	}
	var entry secrets.Entry
	var notes []secretCardNote
	var next []secrets.Entry
	var document object
	var raw json.RawMessage
	err := r.change(ctx, func(st *teamState) error {
		cards := secretCards(st.fields["secretRequests"])
		card, err := pendingSecretCard(cards, id)
		if err != nil {
			return err
		}
		if st.bot(card.botID) == nil {
			return refused("The Bot that requested this key no longer exists")
		}
		name := str(card.row["name"])
		at := slices.IndexFunc(vault.entries, func(entry secrets.Entry) bool { return entry.Name == name })
		if !secrets.NamePattern.MatchString(name) || at < 0 || vault.values[name] == "" {
			return refused("The requested key is not saved yet")
		}
		entry = vault.entries[at]
		if !entry.CanUse(card.botID) {
			entry.Scope.Bots = append(slices.Clone(entry.Scope.Bots), card.botID)
		}
		now := r.now()
		entry.UpdatedAt = now
		next = slices.Clone(vault.entries)
		next[at] = entry
		document = cloneObject(vault.raw)
		document["secrets"] = next
		raw, err = json.Marshal(document)
		if err != nil {
			return err
		}
		for _, pending := range cards {
			if str(pending.row["status"]) != "pending" || str(pending.row["name"]) != name {
				continue
			}
			if !entry.CanUse(pending.botID) {
				pending.row["kind"] = "allow"
				continue
			}
			status := "saved"
			lead := "The user saved " + name + ", and you may use it now."
			if pending.id == id {
				status = "allowed"
				lead = "The user let you use " + name + "."
			}
			pending.row["status"], pending.row["settledAt"], pending.row["scope"] = status, now, entry.Scope
			notes = append(notes, pending.note(st, lead+" Use it through the environment variable "+secrets.EnvName(name)+
				". You cannot see the value. Never print, echo, or log it, and never ask the user to paste it into the chat."))
		}
		st.touch("secretRequests")
		return nil
	}, func(tx *store.WriteTx) error { return tx.PutSettings("secrets", raw) })
	if err != nil {
		return secrets.Entry{}, nil, err
	}
	vault.entries, vault.raw = next, document
	return entry, notes, nil
}
