package host

import (
	"context"
	"maps"

	"github.com/renjiegod/godbot/internal/im/weixin"
	"github.com/renjiegod/godbot/internal/store"
)

// finishWeixinLogin serializes the old worker and the provider credential
// change. Only a new connection pairs the scanner automatically.
func (r *Runtime) finishWeixinLogin(ctx context.Context, request imRegistration) (string, error) {
	hub := r.telegramIM
	hub.routes.Lock()
	defer hub.routes.Unlock()
	id, found, err := r.refreshWeixinLocked(ctx, request)
	if err != nil {
		return "", err
	}
	if !found {
		created, err := r.saveIMRegistration(ctx, request)
		if err != nil {
			return "", err
		}
		id = str(created["id"])
	} else {
		hub.mu.Lock()
		if worker := hub.workers[id]; worker != nil {
			worker.cancel()
			hub.setStatusLocked(id, "connecting", "")
		}
		hub.mu.Unlock()
		hub.reapWeixinRouteLocked(ctx, id)
	}
	hub.syncRoutes()
	return id, nil
}

func (r *Runtime) refreshWeixinLocked(ctx context.Context, request imRegistration) (string, bool, error) {
	r.secretStore.mu.Lock()
	defer r.secretStore.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	saved := obj(r.st.fields["im"])
	var id string
	var connection object
	for key, raw := range obj(saved["connections"]) {
		row := obj(raw)
		if row["platform"] == "weixin" && obj(row["account"])["id"] == request.accountID {
			if id != "" {
				return "", true, refused("Multiple connections claim this WeChat account.")
			}
			id, connection = key, row
		}
	}
	if id == "" {
		return "", false, nil
	}
	scanner := str(connection["weixinScanner"])
	if id != connection["id"] || !managedWeixin(connection) || !weixin.ValidID(scanner) {
		return "", true, refused("The original scanner could not be verified for this WeChat connection.")
	}
	if scanner != request.connection["weixinScanner"] {
		return "", true, refusal{"bot/forbidden", "Use the original WeChat account to scan this code."}
	}
	if connection["botId"] != request.botID || r.st.bot(request.botID) == nil {
		return "", true, refused("Choose the Bot already assigned to this WeChat connection.")
	}
	if err := r.finishPendingIMCredentialCleanup(ctx, id); err != nil {
		return "", true, err
	}
	unavailable := refusal{"bot/unavailable", "Renewal requires a privately managed WeChat credential."}
	current, err := r.imProviderCredentialLocked(ctx, id, "weixin", connection, unavailable)
	if err != nil {
		return "", true, err
	}
	next := maps.Clone(connection)
	priorLogin := str(connection["weixinLogin"])
	next["weixinLogin"] = request.connection["weixinLogin"]
	settings := maps.Clone(obj(connection["settings"]))
	settings["baseUrl"] = obj(request.connection["settings"])["baseUrl"]
	next["settings"] = settings
	// Route, enabled state, pairing, cursor and pending work are unchanged.
	finalize := func(tx *store.WriteTx, id string) error {
		if err := tx.DeleteRecord(weixinLoginReceipts, priorLogin); err != nil {
			return err
		}
		return request.finalize(tx, id)
	}
	if err := r.replaceIMCredentialLocked(ctx, id, "weixin", current, request.token, withIMConnection(saved, id, next), finalize); err != nil {
		return "", true, err
	}
	return id, true, nil
}
