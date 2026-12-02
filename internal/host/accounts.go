// The provider accounts of the local agents page, adapted from Godbot 0.2.71
// src/host/team-runtime/sandbox-agents.js and provider-accounts.js.
// See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"time"
)

// accountKinds are the CLIs whose accounts the page lists (provider-accounts.js).
var accountKinds = []struct{ kind, route string }{
	{"antigravity", "local-antigravity"}, {"claude", "local-claude-code"}, {"codex", "local-codex-cli"},
}

const localAccountName = "本机默认"

// dispatch serves the local agents page's actions of godbot/dispatch; handled false
// leaves an action to the host's other pages.
func (l *localAgents) dispatch(ctx context.Context, request map[string]any) (any, bool, error) {
	switch str(request["action"]) {
	case "sandbox-settings", "sandbox-settings-set", "sandbox-setup", "sandbox-create", "sandbox-manage":
		value, err := l.sandboxSettingsAction(ctx, request)
		return value, true, err
	case "provider-accounts":
		value, err := l.providerAccounts(ctx)
		return value, true, err
	case "provider-account-save", "provider-account-remove", "provider-account-default", "provider-account-login":
		value, err := l.providerAccountAction(ctx, request)
		return value, true, err
	case "provider-account-check":
		if request["accountId"] != nil {
			value, err := l.providerAccountAction(ctx, request)
			return value, true, err
		}
		kind := str(request["kind"])
		for _, entry := range accountKinds {
			if entry.kind == kind && request["accountId"] == nil {
				l.mu.Lock()
				found := l.found[entry.route]
				l.mu.Unlock()
				if found != nil {
					l.checkSignIn(ctx, found)
					l.mu.Lock()
					l.checkedAt = l.r.cfg.Now()
					l.checkedKind = kind
					l.mu.Unlock()
					l.publish()
				}
				value, err := l.providerAccounts(ctx)
				return value, true, err
			}
		}
		return nil, true, refused("Unknown account")
	case "local-provider-usage":
		view := l.usageJournal(ctx, request["refreshHistory"] == true)
		if view.Error != nil {
			return nil, true, refusal{view.Error.Code, view.Error.Message}
		}
		return view.Value, true, nil
	case "provider-usage":
		return object{"accountId": nil, "checkedAt": nil, "credits": nil, "kind": request["kind"], "plan": nil, "reason": nil,
			"source": str(request["kind"]) + "-usage", "status": "unchecked", "updatedAt": nil, "windows": []any{}}, true, nil
	}
	return nil, false, nil
}

// accounts lists each account-capable CLI's host account: available when the CLI
// is installed, its identity as its own sign-in check last said.
func (l *localAgents) accounts() object {
	used := map[string]bool{}
	l.r.read(func(st *teamState) {
		for _, bot := range st.all("bots") {
			provider, _ := splitRef(firstString(bot["model"], bot["appliedModel"]))
			used[provider] = true
		}
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	providers := []any{}
	for _, entry := range accountKinds {
		found := l.found[entry.route]
		identity := object{"checkedAt": nil, "email": nil, "status": "unchecked"}
		if found != nil && found.signedIn != nil && l.checkedKind == entry.kind {
			identity["checkedAt"] = l.checkedAt.UTC().Format(time.RFC3339Nano)
			identity["status"] = "signed-out"
			if *found.signedIn {
				identity["status"] = "signed-in"
			}
		}
		account := object{"available": found != nil, "customName": nil, "id": nil, "identity": identity, "inUse": used[entry.route],
			"local": true, "managed": true, "name": localAccountName, "removed": false, "slotName": localAccountName, "workspaces": []any{}}
		providers = append(providers, object{"accounts": []any{account}, "defaultAccountId": nil, "defaultAvailable": true, "kind": entry.kind})
	}
	return object{"enabled": false, "providers": providers}
}
