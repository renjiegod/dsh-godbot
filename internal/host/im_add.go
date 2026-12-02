package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/im/telegram"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func (r *Runtime) addIM(ctx context.Context, caller team.Caller, body object) (object, error) {
	if !caller.IsOwner() {
		return nil, refusal{"bot/forbidden", "IM connection settings require the profile owner."}
	}
	if str(body["platform"]) != "telegram" || r.cfg.telegramRegistrationTransport == nil {
		return nil, refusal{"bot/unavailable", "IM registration requires the live IM runtime."}
	}
	botID := str(body["botId"])
	var botExists bool
	r.read(func(st *teamState) { botExists = st.bot(botID) != nil })
	if !botExists {
		return nil, refused("Choose a Bot first")
	}
	token := strings.TrimSpace(str(obj(body["fields"])["token"]))
	checkCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	account, err := telegram.CheckRegistration(checkCtx, token, r.cfg.telegramRegistrationTransport)
	if errors.Is(err, telegram.ErrRegistrationToken) {
		return nil, refused(err.Error())
	}
	if err != nil {
		return nil, refused("Telegram could not verify this Bot token.")
	}
	return r.saveTelegramRegistration(ctx, botID, account, token)
}

// saveTelegramRegistration writes a disabled connection. The two SQLite rows
// become visible together. A durable marker covers the native vault write
// until that commit, so an interruption leaves only recoverable staging data.
func (r *Runtime) saveTelegramRegistration(ctx context.Context, botID string, account telegram.Account, token string) (object, error) {
	cache := &r.secretStore
	cache.mu.Lock()
	defer cache.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st.bot(botID) == nil {
		return nil, refused("Choose a Bot first")
	}
	if !r.managedSecretVault() || r.recoverSecretLayout(ctx) != nil {
		return nil, refusal{"bot/unavailable", "IM registration requires the native vault owned by this Godbot home."}
	}
	saved := obj(r.st.fields["im"])
	connections := obj(saved["connections"])
	for _, raw := range connections {
		connection := obj(raw)
		if connection["platform"] == "telegram" && str(obj(connection["account"])["id"]) == account.ID {
			return nil, refused("This Telegram Bot is already registered.")
		}
	}
	prior, err := r.secretSettings(ctx)
	if err != nil {
		return nil, err
	}
	if secrets.IsEncryptedTeamFile(prior) {
		return nil, refusal{"bot/unavailable", "IM registration requires native vault metadata."}
	}
	doc, rows, err := layoutDocument(prior)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(rows, func(row object) bool { return row["value"] != nil }) {
		return nil, refusal{"bot/unavailable", "IM registration requires native vault metadata."}
	}
	reserved, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}
	id := "im_" + reserved.String()[:8]
	name := imSecretName(id, "telegram", "TOKEN")
	if _, exists := connections[id]; exists || slices.ContainsFunc(rows, func(row object) bool { return str(row["name"]) == name }) {
		return nil, refused("The IM connection identifier collided. Try again.")
	}
	ref := secretVaultItem(name) + ":" + uuid.NewString()
	now := r.now()
	entry := secrets.Entry{Name: name, VaultItem: ref, Purpose: "Telegram IM bot", CreatedAt: now, UpdatedAt: now}
	// Keep existing metadata fields, including fields unknown to this version.
	var entryRow object
	if err := decode(mustJSON(entry), &entryRow); err != nil {
		return nil, err
	}
	doc["secrets"] = append(rows, entryRow)
	nextSecrets, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	connection := object{
		"id": id, "platform": "telegram", "account": object{"id": account.ID, "name": account.Name}, "botId": botID,
		"settings": object{}, "secrets": object{"token": name}, "enabled": false, "paired": []any{},
		"requests": []any{}, "chats": object{}, "createdAt": now,
	}
	next := maps.Clone(saved)
	if next == nil {
		next = object{}
	}
	nextConnections := maps.Clone(connections)
	if nextConnections == nil {
		nextConnections = object{}
	}
	nextConnections[id] = connection
	next["connections"] = nextConnections
	if err := r.commitIMRegistration(ctx, id, ref, token, prior, nextSecrets, next); err != nil {
		return nil, err
	}
	cache.clearLayout()
	r.announceTeamSaved()
	return team.IMConnectionView(connection), nil
}

func (r *Runtime) commitIMRegistration(ctx context.Context, id, ref, token string, prior, nextSecrets []byte, nextIM object) error {
	cleanup := imRemoval{Platform: "telegram", VaultRefs: []string{ref}, PendingAdd: true}
	if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		_, exists, err := tx.Record(imRemovalRecords, id)
		if err != nil {
			return err
		}
		if exists {
			return refused("The IM connection identifier collided. Try again.")
		}
		return tx.PutRecord(imRemovalRecords, id, mustJSON(cleanup))
	}); err != nil {
		return err
	}

	var revision int64
	err := r.cfg.Vault.Put(ref, token)
	if err == nil {
		err = r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
			current, err := layoutSetting(tx, "secrets")
			if err != nil {
				return err
			}
			if !bytes.Equal(current, prior) {
				return errors.New("the team secret storage changed during IM registration")
			}
			if err := tx.PutSettings("secrets", nextSecrets); err != nil {
				return err
			}
			if err := tx.SetField("im", mustJSON(nextIM)); err != nil {
				return err
			}
			if err := tx.DeleteRecord(imRemovalRecords, id); err != nil {
				return err
			}
			revision, err = tx.BumpRevision()
			return err
		})
	}
	if err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if r.cleanIMRemoval(cleanupCtx, id, cleanup) != nil {
			r.warn("godbot: staged IM credentials are waiting for cleanup")
		}
		return err
	}
	r.st.fields["im"], r.st.revision = nextIM, revision
	delete(r.st.dirtyFields, "im")
	return nil
}
