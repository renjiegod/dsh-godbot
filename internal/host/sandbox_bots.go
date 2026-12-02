package host

import (
	"context"
	"strings"

	"github.com/renjiegod/godbot/internal/sandbox"
	"github.com/renjiegod/godbot/internal/store"
)

type sandboxBotSelection struct {
	ref, accountID, kind string
	binding              sandbox.Binding
}

// sandboxBotForCreation follows a provider preference only when a new Bot is
// created from the base route. Existing Bots retain their recorded bindings.
func (l *localAgents) sandboxBotForCreation(ctx context.Context, ref, dir string) (*sandboxBotSelection, error) {
	route, model := splitRef(strings.TrimSpace(ref))
	kind, id, tag := sandbox.RouteInfo(route)
	if strings.HasPrefix(route, "local-sandbox-") && kind == "" {
		return nil, refused("Choose a valid sandbox provider")
	}
	explicit := kind != ""
	if !explicit {
		for _, entry := range accountKinds {
			if entry.route == route {
				kind = entry.kind
				break
			}
		}
	}
	if kind == "" {
		return nil, nil
	}
	var selection *sandboxBotSelection
	err := l.r.home.Read(ctx, func(tx *store.ReadTx) error {
		enabled, err := sandboxSettings(tx)
		if err != nil {
			return err
		}
		if !enabled {
			if explicit {
				return refused("Enable sandbox accounts in settings first")
			}
			return nil
		}
		state, err := readProviderAccounts(tx)
		if err != nil {
			return err
		}
		prefs := state.Providers[kind]
		if !explicit {
			id = prefs.defaultID()
			if id == "" {
				return nil
			}
		}
		pin, account, err := accountTarget(tx, kind, id)
		if err != nil {
			return err
		}
		if prefs != nil {
			if saved := prefs.Accounts[id]; saved != nil && saved.Removed {
				return refused("Add the account to this provider first")
			}
			if !explicit && prefs.DefaultBinding != "" && prefs.DefaultBinding != pin {
				return refused("The preferred sandbox account has changed. Re-select it in provider settings")
			}
		}
		if sandbox.Reserved(id) {
			return refused("Managed sandbox lifecycle is unavailable")
		}
		if model != "default" {
			return refused("Select the CLI default model for the sandbox account")
		}
		dir = strings.TrimSpace(dir)
		if dir == "" {
			dir = account.Workspaces[0].HostPath
		}
		pinned, err := account.Select(kind, dir)
		if err != nil {
			return refused(err.Error())
		}
		if tag != "" && tag != pinned.Tag() {
			return refused("The sandbox route belongs to a different workspace")
		}
		if !explicit {
			route = sandbox.Route(kind, id)
		}
		selection = &sandboxBotSelection{ref: route + "/" + model, kind: kind, accountID: id, binding: pinned.Binding}
		return nil
	})
	return selection, err
}

// sandboxRoutes lists account routes using owner-approved metadata only. The
// settings page and Bot picker must remain readable without any guest running.
func (l *localAgents) sandboxRoutes() []any {
	enabled, err := l.sandboxSettings(l.r.ctx)
	if err != nil || !enabled {
		return nil
	}
	accounts, err := sandbox.List()
	if err != nil {
		return nil
	}
	rows := []any{}
	for _, account := range accounts {
		for _, entry := range accountKinds {
			if account.Programs[entry.kind] == "" {
				continue
			}
			def, ok := l.lookup(entry.route)
			if !ok {
				continue
			}
			rows = append(rows, object{
				"route": sandbox.Route(entry.kind, account.ID), "name": account.Name + " · " + def.Name, "kind": entry.kind,
				"accountProfileId": account.ID, "sandbox": true, "signedIn": nil, "signInMethods": []any{},
			})
		}
	}
	return rows
}
