package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/sandbox"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const (
	sandboxSettingsKey  = "sandbox-settings"
	providerAccountsKey = "provider-accounts"
	localAccountKey     = "@local"
)

type providerAccountState struct {
	Version   int                                    `json:"version"`
	Providers map[string]*providerAccountPreferences `json:"providers"`
}

type providerAccountPreferences struct {
	Accounts         map[string]*providerAccountPreference `json:"accounts"`
	DefaultAccountID *string                               `json:"defaultAccountId"`
	DefaultBinding   string                                `json:"defaultBinding,omitempty"`
}

func (p *providerAccountPreferences) defaultID() string {
	if p == nil || p.DefaultAccountID == nil {
		return ""
	}
	return *p.DefaultAccountID
}

func (s providerAccountState) ensure(kind, key string) (*providerAccountPreferences, *providerAccountPreference) {
	prefs := s.Providers[kind]
	if prefs == nil {
		prefs = &providerAccountPreferences{Accounts: map[string]*providerAccountPreference{}}
		s.Providers[kind] = prefs
	}
	account := prefs.Accounts[key]
	if account == nil {
		account = &providerAccountPreference{}
		prefs.Accounts[key] = account
	}
	return prefs, account
}

type providerAccountPreference struct {
	Managed    bool                     `json:"managed,omitempty"`
	Removed    bool                     `json:"removed,omitempty"`
	CustomName string                   `json:"customName,omitempty"`
	Identity   *providerAccountIdentity `json:"identity,omitempty"`
	UsageEpoch string                   `json:"usageEpoch,omitempty"`
}

type providerAccountIdentity struct {
	sandbox.Identity
	CheckedAt string `json:"checkedAt"`
	Binding   string `json:"binding"`
}

type settingsReader interface {
	Settings(string) (json.RawMessage, error)
}

func readSetting(tx settingsReader, name string, into any) error {
	raw, err := tx.Settings(name)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

func readProviderAccounts(tx settingsReader) (providerAccountState, error) {
	state := providerAccountState{Version: 1, Providers: map[string]*providerAccountPreferences{}}
	if err := readSetting(tx, providerAccountsKey, &state); err != nil {
		return state, err
	}
	if state.Version != 1 || state.Providers == nil {
		return state, errors.New("invalid provider account settings")
	}
	for _, prefs := range state.Providers {
		if prefs == nil || prefs.Accounts == nil {
			return state, errors.New("invalid provider account settings")
		}
	}
	return state, nil
}

func sandboxSettings(tx settingsReader) (bool, error) {
	var settings struct {
		Enabled bool `json:"enabled"`
	}
	err := readSetting(tx, sandboxSettingsKey, &settings)
	return settings.Enabled, err
}

func (l *localAgents) readAccountSettings(ctx context.Context) (bool, providerAccountState, error) {
	var enabled bool
	var state providerAccountState
	err := l.r.home.Read(ctx, func(tx *store.ReadTx) error {
		var err error
		if enabled, err = sandboxSettings(tx); err != nil {
			return err
		}
		state, err = readProviderAccounts(tx)
		return err
	})
	return enabled, state, err
}

func (l *localAgents) sandboxSettings(ctx context.Context) (bool, error) {
	var enabled bool
	err := l.r.home.Read(ctx, func(tx *store.ReadTx) error {
		var err error
		enabled, err = sandboxSettings(tx)
		return err
	})
	return enabled, err
}

func (l *localAgents) sandboxSettingsAction(ctx context.Context, request object) (any, error) {
	switch request["action"] {
	case "sandbox-settings":
		enabled, err := l.sandboxSettings(ctx)
		return object{"enabled": enabled}, err
	case "sandbox-settings-set":
		enabled, ok := request["enabled"].(bool)
		if !ok {
			return nil, invalid("Choose whether to enable sandbox accounts")
		}
		raw, _ := json.Marshal(object{"enabled": enabled})
		err := l.r.home.Write(ctx, func(tx *store.WriteTx) error { return tx.PutSettings(sandboxSettingsKey, raw) })
		if err == nil {
			if !enabled {
				err = l.closeSandboxParts(ctx)
			}
			l.publish()
			l.r.liveChanged()
		}
		return object{"enabled": enabled}, err
	case "sandbox-setup":
		return l.sandboxSetup(ctx)
	case "sandbox-manage":
		if team.RPCCaller(ctx) != team.BrowserOwner {
			return nil, refused("Only the signed-in profile owner can manage Lima instances")
		}
		if operation := str(request["operation"]); operation == "stop" || operation == "start" {
			id := str(request["id"])
			if err := sandbox.ManageLima(ctx, l.r.cfg.UserHome, l.r.home.Dir, id, operation, l.r.liveChanged); err != nil {
				return nil, refused(err.Error())
			}
			return object{"id": id}, nil
		}
		return nil, refused("This host can only start or stop previously registered Lima instances")
	default:
		return nil, refused("This host does not provide managed sandbox operations")
	}
}

func publicWorkspaces(slot sandbox.Account) []object {
	out := make([]object, 0, len(slot.Workspaces))
	for _, ws := range slot.Workspaces {
		out = append(out, object{"hostPath": ws.HostPath, "guestPath": ws.GuestPath, "readOnly": *ws.ReadOnly})
	}
	return out
}

func (l *localAgents) sandboxSetup(ctx context.Context) (object, error) {
	enabled, err := l.sandboxSettings(ctx)
	if err != nil {
		return nil, err
	}
	accounts := []object{}
	rows := []object{}
	slots, registryErr := sandbox.List()
	readiness := sandbox.InspectLima(ctx, l.r.cfg.UserHome, slots)
	used := l.sandboxBotBindings()
	for _, slot := range slots {
		kinds := []string{}
		for _, kind := range accountKinds {
			if slot.Programs[kind.kind] != "" {
				kinds = append(kinds, kind.kind)
			}
		}
		workspaces := publicWorkspaces(slot)
		if enabled {
			accounts = append(accounts, object{"id": slot.ID, "name": slot.Name, "kinds": kinds, "workspaces": workspaces})
		}
		status := object{"state": "external"}
		managed := sandbox.Reserved(slot.ID)
		row := object{"id": slot.ID, "name": slot.Name, "kinds": kinds, "workspaces": workspaces,
			"managed": managed, "registered": true, "status": status, "actions": []any{}, "bindings": used[slot.ID]}
		if managed {
			view := readiness.VMs[slot.ID]
			status["state"] = firstString(view.State, "unknown")
			if view.Issue != "" {
				status["reason"] = view.Issue
			}
			row["runtimeState"] = nil
			if view.RuntimeState != "" {
				row["runtimeState"] = view.RuntimeState
			}
			if view.ControlKnown {
				row["active"] = view.Active
				row["stoppedByUser"] = view.StoppedByUser
				if view.UpdatedAt > 0 {
					status["updatedAt"] = view.UpdatedAt
				}
			}
			if registryErr == nil {
				actions := []any{}
				if view.StartAvailable {
					actions = append(actions, "start")
				}
				if view.StopAvailable {
					actions = append(actions, "stop")
				}
				row["actions"] = actions
			}
		}
		rows = append(rows, row)
	}
	slices.SortStableFunc(rows, func(a, b object) int { return strings.Compare(str(a["name"]), str(b["name"])) })
	return object{"enabled": enabled, "available": false, "issue": readiness.Issue, "registryIssue": registryErr != nil,
		"accounts": accounts, "sandboxes": rows, "job": nil, "creating": false}, nil
}

func (l *localAgents) sandboxBotBindings() map[string]int {
	used := map[string]int{}
	l.r.read(func(st *teamState) {
		for _, bot := range st.all("bots") {
			if id := str(bot["accountProfileId"]); id != "" {
				used[id]++
			}
		}
	})
	return used
}

func (l *localAgents) providerAccounts(ctx context.Context) (object, error) {
	enabled, state, err := l.readAccountSettings(ctx)
	if err != nil {
		return nil, err
	}
	catalog := l.accounts()
	catalog["enabled"] = enabled
	var slots []sandbox.Account
	if enabled {
		if slots, err = sandbox.List(); err != nil {
			return nil, refused("Sandbox account registry is unavailable")
		}
	}
	used := map[string]bool{}
	l.r.read(func(st *teamState) {
		for _, bot := range st.all("bots") {
			used[str(bot["sandboxKind"])+"/"+str(bot["accountProfileId"])] = true
		}
	})
	for _, raw := range catalog["providers"].([]any) {
		provider := obj(raw)
		kind := str(provider["kind"])
		prefs := state.Providers[kind]
		accounts := provider["accounts"].([]any)
		if prefs != nil {
			if local := prefs.Accounts[localAccountKey]; local != nil && local.CustomName != "" {
				row := obj(accounts[0])
				row["name"], row["customName"] = local.CustomName, local.CustomName
			}
			if enabled && prefs.defaultID() != "" {
				provider["defaultAccountId"] = prefs.defaultID()
				provider["defaultAvailable"] = false
			}
		}
		for _, slot := range slots {
			binding := slot.ProviderBinding(kind)
			if binding == "" {
				continue
			}
			row := object{"available": true, "customName": nil, "id": slot.ID, "inUse": used[kind+"/"+slot.ID],
				"local": false, "managed": false, "name": slot.Name, "removed": false, "slotName": slot.Name,
				"workspaces": publicWorkspaces(slot), "identity": object{"status": "unchecked", "email": nil, "checkedAt": nil}}
			if prefs != nil {
				if account := prefs.Accounts[slot.ID]; account != nil {
					if id := account.Identity; id != nil && id.Binding == binding {
						row["identity"] = object{"status": id.Status, "email": nonempty(id.Email), "checkedAt": id.CheckedAt}
						if id.Email != "" {
							row["name"] = id.Email
						}
					}
					if account.CustomName != "" {
						row["name"], row["customName"] = account.CustomName, account.CustomName
					}
					row["managed"], row["removed"] = account.Managed, account.Removed
					row["inUse"] = !account.Removed && row["inUse"] == true
				}
				if prefs.defaultID() == slot.ID && row["removed"] == false &&
					(prefs.DefaultBinding == "" || prefs.DefaultBinding == binding) {
					provider["defaultAvailable"] = true
				}
			}
			accounts = append(accounts, row)
		}
		provider["accounts"] = accounts
	}
	return catalog, nil
}

func nonempty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func accountTarget(tx settingsReader, kind, id string) (binding string, account sandbox.Account, err error) {
	if sandbox.BaseRoute(kind) == "" {
		return "", account, refused("Choose a supported provider")
	}
	if id == localAccountKey {
		return "", account, nil
	}
	enabled, err := sandboxSettings(tx)
	if err != nil {
		return "", account, err
	}
	if !enabled {
		return "", account, refused("Enable sandbox accounts in settings first")
	}
	account, err = sandbox.Read(id)
	if err != nil || account.ProviderBinding(kind) == "" {
		return "", account, refused("The selected sandbox account is unavailable")
	}
	return account.ProviderBinding(kind), account, nil
}

func (l *localAgents) providerAccountAction(ctx context.Context, request object) (any, error) {
	action, kind := str(request["action"]), str(request["kind"])
	key := localAccountKey
	if raw := request["accountId"]; raw != nil {
		var ok bool
		key, ok = raw.(string)
		if !ok || key == localAccountKey || key == "" {
			return nil, invalid("Choose a valid account")
		}
	}
	if action == "provider-account-check" && key != localAccountKey {
		return l.checkSandboxIdentity(ctx, kind, key)
	}
	binding := ""
	var command string
	err := l.r.home.Write(ctx, func(tx *store.WriteTx) error {
		var err error
		if binding, _, err = accountTarget(tx, kind, key); err != nil {
			return err
		}
		state, err := readProviderAccounts(tx)
		if err != nil {
			return err
		}
		prefs, account := state.ensure(kind, key)
		if account.Removed && action != "provider-account-save" && action != "provider-account-remove" {
			return refused("Add the account to this provider first")
		}
		switch action {
		case "provider-account-save":
			name, ok := request["name"].(string)
			if !ok || utf8.RuneCountInString(strings.TrimSpace(name)) > 120 || strings.ContainsFunc(name, unicode.IsControl) {
				return invalid("Account names can contain up to 120 characters")
			}
			account.Managed, account.Removed, account.CustomName = true, false, strings.TrimSpace(name)
		case "provider-account-remove":
			if key == localAccountKey {
				return refused("The host account cannot be removed")
			}
			account.Managed, account.Removed, account.UsageEpoch = false, true, l.r.cfg.NewID()
			if prefs.defaultID() == key {
				prefs.DefaultAccountID, prefs.DefaultBinding = nil, ""
			}
		case "provider-account-default":
			if key == localAccountKey {
				prefs.DefaultAccountID, prefs.DefaultBinding = nil, ""
			} else {
				account.Managed = true
				prefs.DefaultAccountID, prefs.DefaultBinding = &key, binding
			}
		case "provider-account-login":
			command, err = l.accountLoginCommand(kind, key)
			if err != nil || request["open"] != true {
				return err
			}
			account.Identity, account.UsageEpoch = nil, l.r.cfg.NewID()
		default:
			return refused("Unknown provider account action")
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		return tx.PutSettings(providerAccountsKey, raw)
	})
	if err != nil {
		return nil, err
	}
	if action == "provider-account-login" {
		return object{"command": command, "opened": false}, nil
	}
	l.r.liveChanged()
	return l.providerAccounts(ctx)
}

func (l *localAgents) accountLoginCommand(kind, key string) (string, error) {
	if key != localAccountKey {
		executable, err := os.Executable()
		if err != nil {
			return "", err
		}
		args := []string{executable, "sandbox", "login", key, kind}
		if registry := os.Getenv("GODBOT_SANDBOX_ACCOUNTS_DIR"); registry != "" {
			args = append([]string{"/usr/bin/env", "GODBOT_SANDBOX_ACCOUNTS_DIR=" + registry}, args...)
		}
		return shellCommand(args), nil
	}
	l.mu.Lock()
	found := l.found[sandbox.BaseRoute(kind)]
	l.mu.Unlock()
	if found == nil {
		return "", refused("The provider CLI is not installed on this host")
	}
	return shellCommand(append([]string{found.path}, sandbox.LoginArgs(kind)...)), nil
}

func shellCommand(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "" || strings.ContainsFunc(arg, func(r rune) bool {
			return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_/.:=-", r)
		}) {
			arg = "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
		}
		quoted = append(quoted, arg)
	}
	return strings.Join(quoted, " ")
}

func (l *localAgents) checkSandboxIdentity(ctx context.Context, kind, key string) (any, error) {
	var slot sandbox.Account
	var binding, epoch string
	if err := l.r.home.Read(ctx, func(tx *store.ReadTx) error {
		var err error
		if binding, slot, err = accountTarget(tx, kind, key); err != nil {
			return err
		}
		state, err := readProviderAccounts(tx)
		if err != nil {
			return err
		}
		if prefs := state.Providers[kind]; prefs != nil && prefs.Accounts[key] != nil {
			account := prefs.Accounts[key]
			if account.Removed {
				return refused("Add the account to this provider first")
			}
			epoch = account.UsageEpoch
		}
		return nil
	}); err != nil {
		return nil, err
	}
	identity := slot.CheckIdentity(ctx, kind, l.r.limaScope())
	err := l.r.home.Write(ctx, func(tx *store.WriteTx) error {
		current, _, err := accountTarget(tx, kind, key)
		if err != nil {
			return err
		}
		if current != binding {
			return refused("Account registration changed during the check")
		}
		state, err := readProviderAccounts(tx)
		if err != nil {
			return err
		}
		_, account := state.ensure(kind, key)
		if account.Removed || account.UsageEpoch != epoch {
			return refused("Account settings changed during the check")
		}
		account.Identity = &providerAccountIdentity{Identity: identity, CheckedAt: toISO(l.r.now()), Binding: binding}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		return tx.PutSettings(providerAccountsKey, raw)
	})
	if err != nil {
		return nil, err
	}
	l.r.liveChanged()
	return l.providerAccounts(ctx)
}
