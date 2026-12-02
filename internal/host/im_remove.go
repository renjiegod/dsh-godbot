package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/im/telegram"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const imRemovalRecords = "im-removal-cleanup"

var imConnectionID = regexp.MustCompile(`^im_[0-9a-f]{8}$`)

// Frozen platform names and the secret fields saved by im-add and QR sign-in.
var imSecretFields = map[string]struct {
	platform string
	fields   map[string]string
}{
	"telegram": {"Telegram", map[string]string{"token": "TOKEN"}},
	"weixin":   {"WeChat", map[string]string{"token": "TOKEN"}},
	"feishu":   {"Feishu / Lark", map[string]string{"appSecret": "APP_SECRET"}},
	"dingtalk": {"DingTalk", map[string]string{"clientSecret": "CLIENT_SECRET"}},
	"wecom":    {"WeCom", map[string]string{"secret": "SECRET"}},
	"qq":       {"QQ", map[string]string{"appSecret": "APP_SECRET"}},
	"discord":  {"Discord", map[string]string{"token": "TOKEN"}},
	"slack":    {"Slack", map[string]string{"appToken": "APP_TOKEN", "botToken": "BOT_TOKEN"}},
}

func imSecretName(id, platform, suffix string) string {
	return "IM_" + strings.ToUpper(platform) + "_" + strings.ToUpper(id[3:9]) + "_" + suffix
}

func reservedIMSecrets(id, platform string, connection object) map[string]string {
	out := map[string]string{}
	policy := imSecretFields[platform]
	for key, suffix := range policy.fields {
		name := imSecretName(id, platform, suffix)
		if name == str(obj(connection["secrets"])[key]) {
			out[name] = policy.platform + " IM bot"
		}
	}
	return out
}

type imRemoval struct {
	AccountID      string   `json:"accountId,omitempty"`
	WeixinLogin    string   `json:"weixinLogin,omitempty"`
	Platform       string   `json:"platform,omitempty"`
	VaultRefs      []string `json:"vaultRefs,omitempty"`
	PendingAdd     bool     `json:"pendingAdd,omitempty"`
	KeepConnection bool     `json:"keepConnection,omitempty"`
}

type imSecretRemoval struct {
	before, after []byte
	legacy        *secrets.TeamPayload
	refs          []string
}

// removeMigratedIM removes a persisted connection. Vault and runtime files
// are cleaned after the SQLite commit makes the routing unavailable.
func (r *Runtime) removeMigratedIM(ctx context.Context, caller team.Caller, id string) error {
	if !caller.IsOwner() {
		return refusal{"bot/forbidden", "IM connection settings require the profile owner."}
	}
	cache := &r.secretStore
	cache.mu.Lock()
	defer cache.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	saved := obj(r.st.fields["im"])
	connections := obj(saved["connections"])
	connection := obj(connections[id])
	if id == "" || str(connection["id"]) != id {
		return refused("No such IM bot")
	}
	if err := r.finishPendingIMCredentialCleanup(ctx, id); err != nil {
		return err
	}
	next := withIMConnection(saved, id, nil)

	var plan imSecretRemoval
	canonical := imConnectionID.MatchString(id)
	platform := str(connection["platform"])
	if canonical {
		fieldSnapshot := maps.Clone(r.st.fields)
		fieldSnapshot["im"] = next
		if names := reservedIMSecrets(id, platform, connection); len(names) > 0 {
			var err error
			plan, err = r.planIMSecretRemoval(ctx, names, mustJSON(fieldSnapshot))
			if err != nil {
				return err
			}
		}
	}
	cleanup := imRemoval{Platform: platform, VaultRefs: plan.refs}
	if managedTelegram(connection) && yes(connection["telegramPolling"]) {
		cleanup.AccountID = str(obj(connection["account"])["id"])
	}
	if managedWeixin(connection) {
		cleanup.WeixinLogin = str(connection["weixinLogin"])
	}
	var revision int64
	if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		if err := tx.SetField("im", mustJSON(next)); err != nil {
			return err
		}
		if plan.after != nil {
			current, err := layoutSetting(tx, "secrets")
			if err != nil || !bytes.Equal(current, plan.before) {
				return errors.New("the team secret storage changed during IM removal")
			}
			if err := tx.PutSettings("secrets", plan.after); err != nil {
				return err
			}
		}
		if canonical {
			if err := tx.PutRecord(imRemovalRecords, id, mustJSON(cleanup)); err != nil {
				return err
			}
		}
		var err error
		revision, err = tx.BumpRevision()
		return err
	}); err != nil {
		return err
	}
	r.st.fields["im"], r.st.revision = next, revision
	if plan.after != nil {
		if plan.legacy != nil {
			cache.loadLegacy(plan.after, *plan.legacy)
		} else {
			cache.clearLayout()
		}
	}
	r.announceTeamSaved()
	if canonical && r.cleanIMRemoval(ctx, id, cleanup) != nil {
		r.warn("godbot: removed IM data is waiting for cleanup")
	}
	return nil
}

func (r *Runtime) planIMSecretRemoval(ctx context.Context, names map[string]string, otherSettings []byte) (imSecretRemoval, error) {
	raw, err := r.secretSettings(ctx)
	if err != nil {
		return imSecretRemoval{}, err
	}
	var plan imSecretRemoval
	document := raw
	encrypted := secrets.IsEncryptedTeamFile(raw)
	if encrypted {
		passphrase := r.secretStore.legacyPassphrase
		if passphrase == "" {
			return plan, nil // frozen IM removal still succeeds while locked
		}
		document, err = secrets.DecryptTeamDocument(raw, passphrase)
		if err != nil {
			return plan, nil
		}
		defer clear(document)
	} else if !r.managedSecretVault() {
		return plan, nil
	}
	doc, rows, err := layoutDocument(document)
	if err != nil {
		return plan, nil
	}
	counts := map[string]int{}
	for _, row := range rows {
		if !encrypted && row["value"] != nil {
			return plan, nil // never rewrite an inline plaintext legacy document
		}
		counts[str(row["vaultItem"])]++
	}
	kept := make([]object, 0, len(rows))
	for _, row := range rows {
		name, ref := str(row["name"]), str(row["vaultItem"])
		scope, scoped := row["scope"].([]any)
		owned := names[name] != "" && names[name] == str(row["purpose"]) && scoped && len(scope) == 0 && row["requestedBy"] == nil
		if encrypted && (row["vaultItem"] != nil || str(row["value"]) == "") {
			owned = false
		}
		// Conservatively preserve names appearing in other settings, including
		// $DSH_SECRET_ references and pending requests, not just IM fields.
		if !owned || bytes.Contains(otherSettings, []byte(name)) || (!encrypted && (!teamVaultRef(name, ref) || counts[ref] != 1)) {
			kept = append(kept, row)
			continue
		}
		if !encrypted {
			shared, err := r.providerCredentialUsesIMRef(ctx, ref)
			if err != nil {
				return imSecretRemoval{}, err
			}
			if shared {
				kept = append(kept, row)
				continue
			}
			plan.refs = append(plan.refs, ref)
		}
	}
	if len(kept) == len(rows) {
		return imSecretRemoval{}, nil
	}
	doc["secrets"] = kept
	next, err := json.Marshal(doc)
	if err != nil {
		return imSecretRemoval{}, err
	}
	plan.before, plan.after = raw, next
	if encrypted {
		defer clear(next)
		var payload secrets.TeamPayload
		if err := json.Unmarshal(next, &payload); err != nil {
			return imSecretRemoval{}, err
		}
		plan.legacy = &payload
		plan.after, err = secrets.EncryptTeamDocument(next, r.secretStore.legacyPassphrase)
	}
	return plan, err
}

func (r *Runtime) providerCredentialUsesIMRef(ctx context.Context, ref string) (bool, error) {
	var shared bool
	err := r.home.Main.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credential_refs WHERE vault_item=?)`, ref).Scan(&shared)
	return shared, err
}

// recoverIMRemovals runs during startup before the runtime is published.
func (r *Runtime) recoverIMRemovals(ctx context.Context) error {
	rows, err := r.home.ReadRecords(ctx, imRemovalRecords)
	if err != nil {
		return err
	}
	var failed []error
	for _, row := range rows {
		var item imRemoval
		if err := json.Unmarshal(row.Data, &item); err != nil {
			failed = append(failed, err)
			continue
		}
		if err := r.cleanIMRemoval(ctx, row.ID, item); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

func (r *Runtime) finishPendingIMCredentialCleanup(ctx context.Context, id string) error {
	data, found, err := r.home.ReadRecord(ctx, imRemovalRecords, id)
	if err != nil || !found {
		return err
	}
	var cleanup imRemoval
	if err := json.Unmarshal(data, &cleanup); err != nil {
		return err
	}
	return r.cleanIMRemoval(ctx, id, cleanup)
}

func (r *Runtime) cleanIMRemoval(ctx context.Context, id string, item imRemoval) error {
	existing := obj(obj(obj(r.st.fields["im"])["connections"])[id])
	keepAllowed := item.Platform == "telegram" || item.Platform == "weixin" && managedWeixin(existing)
	if !imConnectionID.MatchString(id) || existing != nil && !item.KeepConnection ||
		item.KeepConnection && (item.PendingAdd || !keepAllowed || len(item.VaultRefs) != 1) {
		return errors.New("invalid or reused IM cleanup record")
	}
	policy := imSecretFields[item.Platform]
	for _, ref := range item.VaultRefs {
		name, _, _ := strings.Cut(strings.TrimPrefix(ref, secretVaultItem("")), ":")
		valid := false
		for _, suffix := range policy.fields {
			valid = valid || imSecretName(id, item.Platform, suffix) == name
		}
		if !valid || !teamVaultRef(name, ref) {
			return errors.New("invalid IM vault cleanup reference")
		}
	}
	if len(item.VaultRefs) > 0 {
		if err := r.cleanIMVaultRefs(ctx, item.VaultRefs); err != nil {
			return err
		}
	}
	if !item.PendingAdd && !item.KeepConnection {
		if err := removeIMRuntimeFile(r.home.Dir, id); err != nil {
			return err
		}
		if item.Platform == "weixin" {
			if err := r.retireWeixinContexts(ctx, id); err != nil {
				return err
			}
		}
	}
	return r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		if item.AccountID != "" && item.Platform == "telegram" && !item.PendingAdd && !item.KeepConnection {
			inbox, err := telegram.NewInbox(r.home, id, item.AccountID)
			if err != nil {
				return err
			}
			if err := inbox.Clear(tx); err != nil {
				return err
			}
			for _, collection := range []string{telegramDeliveryRecords(id), telegramOutboxRecords(id), telegramSendReceipts(id)} {
				if err := tx.DeleteRecordCollection(collection); err != nil {
					return err
				}
			}
		}
		if item.Platform == "weixin" && !item.PendingAdd && !item.KeepConnection {
			if err := clearWeixinInbox(tx, id); err != nil {
				return err
			}
			if weixinLoginID.MatchString(item.WeixinLogin) {
				raw, found, err := tx.Record(weixinLoginReceipts, item.WeixinLogin)
				if err != nil {
					return err
				}
				if found {
					var receipt weixinLoginReceipt
					if err := json.Unmarshal(raw, &receipt); err != nil {
						return err
					}
					if receipt.ID == id {
						if err := tx.DeleteRecord(weixinLoginReceipts, item.WeixinLogin); err != nil {
							return err
						}
					}
				}
			}
		}
		return tx.DeleteRecord(imRemovalRecords, id)
	})
}

func (r *Runtime) cleanIMVaultRefs(ctx context.Context, refs []string) error {
	if !r.managedSecretVault() {
		return errSecretVaultOwnership
	}
	raw, err := r.secretSettings(ctx)
	if err != nil {
		return err
	}
	if secrets.IsEncryptedTeamFile(raw) {
		return errors.New("IM vault cleanup waits for native metadata")
	}
	_, rows, err := layoutDocument(raw)
	if err != nil {
		return err
	}
	discard := make([]string, 0, len(refs))
	for _, ref := range refs {
		if slices.ContainsFunc(rows, func(row object) bool { return str(row["vaultItem"]) == ref }) {
			continue
		}
		shared, err := r.providerCredentialUsesIMRef(ctx, ref)
		if err != nil {
			return err
		}
		if !shared {
			discard = append(discard, ref)
		}
	}
	return r.cfg.Vault.DeleteMany(discard)
}

func removeIMRuntimeFile(home, id string) error {
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat("im")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return errors.New("the IM runtime directory is unavailable")
	}
	dir, err := root.OpenRoot("im")
	if err != nil {
		return err
	}
	defer dir.Close()
	folder, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer folder.Close()
	if opened, err := folder.Stat(); err != nil || !os.SameFile(opened, info) {
		return errors.New("the IM runtime directory changed during cleanup")
	}
	name := id + ".json"
	fi, err := dir.Lstat(name)
	if !errors.Is(err, os.ErrNotExist) {
		if err != nil || !fi.Mode().IsRegular() {
			return errors.New("the IM runtime file is not a regular file")
		}
		if err := dir.Remove(name); err != nil {
			return err
		}
	}
	return folder.Sync()
}
