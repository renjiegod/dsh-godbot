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
	if str(body["platform"]) != "telegram" || !r.managedSecretVault() {
		return nil, refusal{"bot/unavailable", "This IM registration requires a supported platform and the native team vault."}
	}
	botID := str(body["botId"])
	var botExists bool
	r.read(func(st *teamState) { botExists = st.bot(botID) != nil })
	if !botExists {
		return nil, refused("Choose a Bot first")
	}
	token := strings.TrimSpace(str(obj(body["fields"])["token"]))
	account, err := r.checkTelegramIMToken(ctx, token)
	if err != nil {
		return nil, err
	}
	view, err := r.saveTelegramRegistration(ctx, botID, account, token)
	if err == nil {
		r.telegramIM.sync()
	}
	return view, err
}

func (r *Runtime) checkTelegramIMToken(ctx context.Context, token string) (telegram.Account, error) {
	checkCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	account, err := telegram.CheckRegistration(checkCtx, token, r.cfg.telegramAccountTransport)
	if errors.Is(err, telegram.ErrRegistrationToken) {
		return telegram.Account{}, refused(err.Error())
	}
	if err != nil {
		return telegram.Account{}, refused("Telegram could not verify this Bot token.")
	}
	return account, nil
}

func (r *Runtime) saveTelegramRegistration(ctx context.Context, botID string, account telegram.Account, token string) (object, error) {
	return r.saveIMRegistration(ctx, imRegistration{platform: "telegram", botID: botID, accountID: account.ID,
		name: account.Name, token: token, connection: object{
			"settings": object{}, "telegramPolling": true, "telegramRouteEpoch": uuid.NewString(),
			"paired": []any{}, "requests": []any{}, "chats": object{},
		}})
}

type imRegistration struct {
	platform, botID, accountID, name, token string
	connection                              object
	finalize                                func(*store.WriteTx, string) error
}

// saveIMRegistration publishes a connection and its scoped credential together.
// A durable marker owns the staged native vault write until SQLite commits.
func (r *Runtime) saveIMRegistration(ctx context.Context, request imRegistration) (object, error) {
	cache := &r.secretStore
	cache.mu.Lock()
	defer cache.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st.bot(request.botID) == nil {
		return nil, refused("Choose a Bot first")
	}
	if !r.managedSecretVault() || r.recoverSecretLayout(ctx) != nil {
		return nil, refusal{"bot/unavailable", "IM registration requires the native vault owned by this Godbot home."}
	}
	saved := obj(r.st.fields["im"])
	connections := obj(saved["connections"])
	for _, raw := range connections {
		connection := obj(raw)
		if connection["platform"] == request.platform && str(obj(connection["account"])["id"]) == request.accountID {
			if request.platform == "telegram" {
				return nil, refused("This Telegram Bot is already registered.")
			}
			return nil, refused("This WeChat account is already connected.")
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
	policy := imSecretFields[request.platform]
	name := imSecretName(id, request.platform, policy.fields["token"])
	if _, exists := connections[id]; exists || slices.ContainsFunc(rows, func(row object) bool { return str(row["name"]) == name }) {
		return nil, refused("The IM connection identifier collided. Try again.")
	}
	ref := secretVaultItem(name) + ":" + uuid.NewString()
	now := r.now()
	entry := secrets.Entry{Name: name, VaultItem: ref, Purpose: policy.platform + " IM bot", CreatedAt: now, UpdatedAt: now}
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
	connection := maps.Clone(request.connection)
	connection["id"], connection["platform"], connection["botId"] = id, request.platform, request.botID
	connection["account"], connection["secrets"] = object{"id": request.accountID, "name": request.name}, object{"token": name}
	connection["enabled"], connection["createdAt"] = true, now
	if err := r.commitIMCredential(ctx, imCredentialWrite{
		id: id, platform: request.platform, stagedRef: ref, token: request.token, prior: prior, metadata: nextSecrets,
		teamIM: withIMConnection(saved, id, connection), finalize: request.finalize,
	}); err != nil {
		return nil, err
	}
	return team.IMConnectionView(connection), nil
}

func withIMConnection(saved object, id string, connection object) object {
	next := maps.Clone(saved)
	if next == nil {
		next = object{}
	}
	connections := maps.Clone(obj(saved["connections"]))
	if connections == nil {
		connections = object{}
	}
	if connection == nil {
		delete(connections, id)
	} else {
		connections[id] = connection
	}
	next["connections"] = connections
	return next
}

type imCredentialWrite struct {
	id, platform, stagedRef, retiredRef, token string
	prior, metadata                            []byte
	teamIM                                     object
	finalize                                   func(*store.WriteTx, string) error
}

// commitIMCredential stages a new vault item and publishes its reference and
// connection together. For a rotation the final commit exchanges the staging
// marker for a marker covering the previously published vault item.
func (r *Runtime) commitIMCredential(ctx context.Context, change imCredentialWrite) error {
	rotating := change.retiredRef != ""
	cleanup := imRemoval{Platform: change.platform, VaultRefs: []string{change.stagedRef}, PendingAdd: !rotating, KeepConnection: rotating}
	if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		_, exists, err := tx.Record(imRemovalRecords, change.id)
		if err != nil {
			return err
		}
		if exists {
			return refused("This IM connection has pending credential cleanup. Try again.")
		}
		return tx.PutRecord(imRemovalRecords, change.id, mustJSON(cleanup))
	}); err != nil {
		return err
	}

	var revision int64
	err := r.cfg.Vault.Put(change.stagedRef, change.token)
	if err == nil {
		err = r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
			current, err := layoutSetting(tx, "secrets")
			if err != nil {
				return err
			}
			if !bytes.Equal(current, change.prior) {
				return errors.New("the team secret storage changed during the IM credential update")
			}
			if err := tx.PutSettings("secrets", change.metadata); err != nil {
				return err
			}
			if err := tx.SetField("im", mustJSON(change.teamIM)); err != nil {
				return err
			}
			if change.finalize != nil {
				if err := change.finalize(tx, change.id); err != nil {
					return err
				}
			}
			if rotating {
				if err := tx.PutRecord(imRemovalRecords, change.id, mustJSON(imRemoval{
					Platform: change.platform, VaultRefs: []string{change.retiredRef}, KeepConnection: true,
				})); err != nil {
					return err
				}
			} else if err := tx.DeleteRecord(imRemovalRecords, change.id); err != nil {
				return err
			}
			revision, err = tx.BumpRevision()
			return err
		})
	}
	if err != nil {
		r.tryIMCredentialCleanup(ctx, change.id)
		return err
	}
	r.st.fields["im"], r.st.revision = change.teamIM, revision
	delete(r.st.dirtyFields, "im")
	r.secretStore.clearLayout()
	r.announceTeamSaved()
	if rotating {
		r.tryIMCredentialCleanup(ctx, change.id)
	}
	return nil
}

func (r *Runtime) tryIMCredentialCleanup(ctx context.Context, id string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if r.finishPendingIMCredentialCleanup(cleanupCtx, id) != nil {
		r.warn("godbot: IM credentials are waiting for cleanup")
	}
}
