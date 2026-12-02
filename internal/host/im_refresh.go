package host

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

type imProviderCredential struct {
	connection object
	metadata   []byte
	document   object
	rows       []object
	index      int
	ref        string
	value      string
}

// refreshTelegramIM verifies a token outside the host locks and rechecks both
// authorities before publishing. A disabled connection keeps its paired users,
// requests and chat bindings, so its credential must identify the same Bot.
func (r *Runtime) refreshTelegramIM(ctx context.Context, body object) (object, error) {
	id := str(body["id"])
	snapshot, err := r.readTelegramIMCredential(ctx, id, body)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(str(obj(body["fields"])["token"]))
	if token == "" {
		token = snapshot.value
	}
	account, err := r.checkTelegramIMToken(ctx, token)
	if err != nil {
		return nil, err
	}
	if str(obj(snapshot.connection["account"])["id"]) != account.ID {
		return nil, refused("Use a token for the same Telegram Bot.")
	}

	r.secretStore.mu.Lock()
	defer r.secretStore.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	current, err := r.telegramIMCredentialLocked(ctx, id, body)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(current.metadata, snapshot.metadata) || current.value != snapshot.value ||
		!bytes.Equal(mustJSON(current.connection), mustJSON(snapshot.connection)) {
		return nil, refusal{"bot/stale", "The IM connection changed. Refresh and try again."}
	}

	connection := maps.Clone(current.connection)
	accountView := maps.Clone(obj(connection["account"]))
	accountView["name"] = account.Name
	connection["account"] = accountView
	if bot, change := body["botId"]; change {
		if yes(connection["telegramPolling"]) && connection["botId"] != str(bot) {
			connection["telegramRouteEpoch"] = uuid.NewString()
		}
		connection["botId"] = str(bot)
	}
	saved := obj(r.st.fields["im"])
	next := withIMConnection(saved, id, connection)
	if token == current.value {
		if !bytes.Equal(mustJSON(current.connection), mustJSON(connection)) {
			if err := r.replaceTeamFieldLocked(ctx, "im", next); err != nil {
				return nil, err
			}
		}
		return team.IMConnectionView(connection), nil
	}

	if err := r.replaceIMCredentialLocked(ctx, id, "telegram", current, token, next, nil); err != nil {
		return nil, err
	}
	return team.IMConnectionView(connection), nil
}

func (r *Runtime) replaceIMCredentialLocked(ctx context.Context, id, platform string, current imProviderCredential,
	token string, next object, finalize func(*store.WriteTx, string) error) error {
	name := str(current.rows[current.index]["name"])
	ref := secretVaultItem(name) + ":" + uuid.NewString()
	current.rows[current.index]["vaultItem"], current.rows[current.index]["updatedAt"] = ref, r.now()
	current.document["secrets"] = current.rows
	metadata, err := json.Marshal(current.document)
	if err != nil {
		return err
	}
	return r.commitIMCredential(ctx, imCredentialWrite{
		id: id, platform: platform, stagedRef: ref, retiredRef: current.ref, token: token,
		prior: current.metadata, metadata: metadata, teamIM: next, finalize: finalize,
	})
}

func (r *Runtime) readTelegramIMCredential(ctx context.Context, id string, body object) (imProviderCredential, error) {
	r.secretStore.mu.Lock()
	defer r.secretStore.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.finishPendingIMCredentialCleanup(ctx, id); err != nil {
		return imProviderCredential{}, err
	}
	return r.telegramIMCredentialLocked(ctx, id, body)
}

func (r *Runtime) telegramIMCredentialLocked(ctx context.Context, id string, body object) (imProviderCredential, error) {
	saved := obj(r.st.fields["im"])
	connections := obj(saved["connections"])
	connection := obj(connections[id])
	if id == "" || str(connection["id"]) != id {
		return imProviderCredential{}, refused("No such IM bot")
	}
	unavailable := refusal{"bot/unavailable", "Changing IM provider fields requires a disabled Telegram connection with a privately managed credential."}
	if !imConnectionID.MatchString(id) || str(connection["platform"]) != "telegram" || connection["enabled"] != false {
		return imProviderCredential{}, unavailable
	}
	if enabled, change := body["enabled"]; change {
		if value, ok := enabled.(bool); !ok {
			return imProviderCredential{}, invalid("The IM enabled setting must be true or false.")
		} else if value {
			return imProviderCredential{}, refusal{"bot/unavailable", "Enabling an IM connection requires the live IM runtime."}
		}
	}
	if bot, change := body["botId"]; change && r.st.bot(str(bot)) == nil {
		return imProviderCredential{}, refused("Choose a Bot first")
	}
	return r.imProviderCredentialLocked(ctx, id, "telegram", connection, unavailable)
}

// imProviderCredentialLocked resolves only a native vendor-owned item scoped
// to one connection and proves there are no other owners of the reference.
func (r *Runtime) imProviderCredentialLocked(ctx context.Context, id, platform string, connection object, unavailable error) (imProviderCredential, error) {
	saved := obj(r.st.fields["im"])
	policy := imSecretFields[platform]
	if !r.managedSecretVault() || r.recoverSecretLayout(ctx) != nil {
		return imProviderCredential{}, unavailable
	}
	name := imSecretName(id, platform, policy.fields["token"])
	if str(obj(connection["secrets"])["token"]) != name {
		return imProviderCredential{}, unavailable
	}
	metadata, err := r.secretSettings(ctx)
	if err != nil {
		return imProviderCredential{}, err
	}
	if secrets.IsEncryptedTeamFile(metadata) {
		return imProviderCredential{}, unavailable
	}
	document, rows, err := layoutDocument(metadata)
	if err != nil {
		return imProviderCredential{}, err
	}
	if slices.ContainsFunc(rows, func(row object) bool { return row["value"] != nil }) {
		return imProviderCredential{}, unavailable
	}
	index := slices.IndexFunc(rows, func(row object) bool { return str(row["name"]) == name })
	if index < 0 {
		return imProviderCredential{}, unavailable
	}
	row := rows[index]
	ref := str(row["vaultItem"])
	scope, scoped := row["scope"].([]any)
	if row["purpose"] != policy.platform+" IM bot" || !scoped || len(scope) != 0 || row["requestedBy"] != nil || !teamVaultRef(name, ref) {
		return imProviderCredential{}, unavailable
	}
	for i, row := range rows {
		if i != index && str(row["vaultItem"]) == ref {
			return imProviderCredential{}, unavailable
		}
	}
	otherFields := maps.Clone(r.st.fields)
	otherFields["im"] = withIMConnection(saved, id, nil)
	if bytes.Contains(mustJSON(otherFields), []byte(name)) {
		return imProviderCredential{}, unavailable
	}
	shared, err := r.providerCredentialUsesIMRef(ctx, ref)
	if err != nil {
		return imProviderCredential{}, err
	}
	if shared {
		return imProviderCredential{}, unavailable
	}
	value, _, err := r.cfg.Vault.Get(ref)
	if err != nil {
		return imProviderCredential{}, err
	}
	return imProviderCredential{connection: connection, metadata: metadata, document: document, rows: rows, index: index, ref: ref, value: value}, nil
}
