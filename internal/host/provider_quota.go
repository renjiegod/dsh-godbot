// Official account quota, adapted from Godbot 0.2.71 src/host/provider-usage.js.
// See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode"

	godbot "github.com/renjiegod/godbot"
	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/sandbox"
	"github.com/renjiegod/godbot/internal/store"
)

const quotaSettings = "provider-usage"
const quotaFreshness = 5 * time.Minute

var quotaSource = map[string]string{
	"antigravity": "antigravity-statusline",
	"claude":      "claude-usage",
	"codex":       "codex-app-server",
}

type quotaTarget struct {
	binding, program string
	slot             sandbox.Account
	hostEnv          map[string]string
	identity         *providerAccountIdentity
}

type quotaCache struct {
	Version  int                 `json:"version"`
	Accounts map[string]quotaRow `json:"accounts"`
}

type quotaRow struct {
	Binding   string       `json:"binding"`
	Status    string       `json:"status"`
	Reason    string       `json:"reason"`
	CheckedAt string       `json:"checkedAt"`
	Sample    *quotaSample `json:"sample"`
}

type quotaSample struct {
	Subject   string   `json:"subject"`
	EmailHash string   `json:"emailHash"`
	UpdatedAt string   `json:"updatedAt"`
	Plan      any      `json:"plan"`
	Windows   []object `json:"windows"`
	Credits   object   `json:"credits"`
}

type quotaCheck struct {
	done chan struct{}
	view object
	err  error
}

func readQuotaCache(tx settingsReader) (quotaCache, error) {
	cache := quotaCache{Version: 1, Accounts: map[string]quotaRow{}}
	if err := readSetting(tx, quotaSettings, &cache); err != nil {
		return cache, err
	}
	if cache.Version != 1 || cache.Accounts == nil {
		return cache, errors.New("invalid provider quota cache")
	}
	return cache, nil
}

// localQuotaTarget uses the same CLI and configuration directories as the
// host account. Its environment carries directory overrides only.
func (l *localAgents) localQuotaTarget(kind string) quotaTarget {
	route := sandbox.BaseRoute(kind)
	def, ok := l.lookup(route)
	if !ok {
		return quotaTarget{}
	}
	program := ""
	for _, name := range append([]string{def.Command}, def.Commands...) {
		if path := cli.FindExecutable(name); path != "" {
			program = path
			break
		}
	}
	dirs := []string{"HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME"}
	env := map[string]string{}
	binding := []any{nonempty(program)}
	for _, key := range dirs {
		value := os.Getenv(key)
		if value != "" {
			env[key] = value
		}
		binding = append(binding, nonempty(value))
	}
	target := quotaTarget{binding: sha256Text(jsArrayJSON(binding...)), program: program, hostEnv: env}
	l.mu.Lock()
	if agent := l.found[route]; agent != nil && agent.path == program && agent.signedIn != nil && l.checkedKind == kind {
		status := "signed-out"
		if *agent.signedIn {
			status = "signed-in"
		}
		target.identity = &providerAccountIdentity{Identity: sandbox.Identity{Status: status}, CheckedAt: toISO(l.checkedAt.UnixMilli()), Binding: target.binding}
	}
	l.mu.Unlock()
	return target
}

func selectQuotaTarget(tx settingsReader, kind, accountID string, local quotaTarget) (quotaTarget, error) {
	target := local
	if accountID != localAccountKey {
		binding, slot, err := accountTarget(tx, kind, accountID)
		if err != nil {
			return quotaTarget{}, err
		}
		target = quotaTarget{binding: binding, slot: slot}
	}
	state, err := readProviderAccounts(tx)
	if err != nil {
		return quotaTarget{}, err
	}
	if prefs := state.Providers[kind]; prefs != nil {
		if account := prefs.Accounts[accountID]; account != nil {
			if account.Removed {
				return quotaTarget{}, refused("Add the account to this provider first")
			}
			if identity := account.Identity; identity != nil && identity.Binding == target.binding {
				target.identity = identity
			}
			target.binding += ":" + account.UsageEpoch
			return target, nil
		}
	}
	target.binding += ":"
	return target, nil
}

func (l *localAgents) providerQuota(ctx context.Context, request object) (object, error) {
	kind, ok := request["kind"].(string)
	if !ok || kind == "" {
		return nil, invalid("Choose a valid provider")
	}
	accountID := localAccountKey
	var wireID any
	if value := request["accountId"]; value != nil {
		id, ok := value.(string)
		if !ok || id == "" || id == localAccountKey {
			return nil, invalid("Choose a valid account")
		}
		accountID, wireID = id, id
	}
	source := nonempty(quotaSource[kind])
	view := object{"kind": kind, "accountId": wireID, "source": source, "status": "unchecked",
		"checkedAt": nil, "updatedAt": nil, "reason": nil, "plan": nil, "windows": []object{}, "credits": nil}
	if source == nil {
		if wireID != nil {
			return nil, invalid("Choose a supported provider")
		}
		view["status"], view["reason"] = "unavailable", "unsupported"
		return view, nil
	}
	key := kind + ":" + accountID
	var local quotaTarget
	if accountID == localAccountKey {
		local = l.localQuotaTarget(kind)
	}
	var target quotaTarget
	var row quotaRow
	if err := l.r.home.Read(ctx, func(tx *store.ReadTx) error {
		var err error
		target, err = selectQuotaTarget(tx, kind, accountID, local)
		if err != nil {
			return err
		}
		cache, err := readQuotaCache(tx)
		row = cache.Accounts[key]
		return err
	}); err != nil {
		return nil, err
	}
	if request["action"] != "provider-usage-refresh" {
		return quotaView(view, target, row, l.r.cfg.Now()), nil
	}

	operation := key + ":" + target.binding
	l.quotaMu.Lock()
	if pending := l.quotaChecks[operation]; pending != nil {
		l.quotaMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-pending.done:
			return pending.view, pending.err
		}
	}
	pending := &quotaCheck{done: make(chan struct{})}
	if l.quotaChecks == nil {
		l.quotaChecks = map[string]*quotaCheck{}
	}
	l.quotaChecks[operation] = pending
	l.quotaMu.Unlock()

	pending.view, pending.err = l.refreshQuota(ctx, kind, accountID, key, view, target)

	l.quotaMu.Lock()
	delete(l.quotaChecks, operation)
	close(pending.done)
	l.quotaMu.Unlock()
	return pending.view, pending.err
}

func readNativeQuota(ctx context.Context, kind string, target quotaTarget) (json.RawMessage, error) {
	python := cli.FindExecutable("python3")
	sources := godbot.ProviderUsageSources(kind)
	if python == "" || target.program == "" || len(sources) == 0 {
		return nil, errors.New("provider quota source unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 43*time.Second)
	defer cancel()
	args := append([]string{"-I", "-c", sources[0], kind, target.program}, sources[1:]...)
	cmd := exec.CommandContext(ctx, python, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = target.hostEnv["HOME"]
	var err error
	cmd.Env, err = cli.Environment(cli.KindACP, nil, target.hostEnv, nil)
	if err != nil {
		return nil, err
	}
	out := &quotaOutput{max: 256 << 10}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return nil, errors.New("provider quota probe failed")
	}
	return out.value, nil
}

// quotaOutput bounds the packaged probe's stdout. Provider stdout/stderr are
// never returned or logged as an error.
type quotaOutput struct {
	value []byte
	max   int
}

func (o *quotaOutput) Write(p []byte) (int, error) {
	if len(p) > o.max-len(o.value) {
		return 0, errors.New("provider quota output limit exceeded")
	}
	o.value = append(o.value, p...)
	return len(p), nil
}

func (l *localAgents) refreshQuota(ctx context.Context, kind, accountID, key string, base object, target quotaTarget) (object, error) {
	var raw json.RawMessage
	if accountID == localAccountKey {
		raw, _ = readNativeQuota(ctx, kind, target)
	} else {
		raw, _ = target.slot.CheckUsage(ctx, kind, l.r.limaScope())
	}
	var local quotaTarget
	if accountID == localAccountKey {
		local = l.localQuotaTarget(kind)
	}
	var result object
	err := l.r.home.Write(ctx, func(tx *store.WriteTx) error {
		current, err := selectQuotaTarget(tx, kind, accountID, local)
		if err != nil {
			return err
		}
		if current.binding != target.binding {
			return refused("Account registration changed during the quota check")
		}
		cache, err := readQuotaCache(tx)
		if err != nil {
			return err
		}
		now := l.r.cfg.Now()
		row := cleanQuota(raw, target.binding, toISO(now.UnixMilli()), cache.Accounts[key])
		if checkedQuotaIdentity(current.identity) != checkedQuotaIdentity(target.identity) &&
			quotaIdentityConflict(current.identity, row.Sample, checkedQuotaIdentity(target.identity)) != "" {
			return refused("Account sign-in changed during the quota check")
		}
		cache.Accounts[key] = row
		data, err := json.Marshal(cache)
		if err != nil {
			return err
		}
		if err := tx.PutSettings(quotaSettings, data); err != nil {
			return err
		}
		result = quotaView(base, current, row, now)
		return nil
	})
	return result, err
}

func cleanQuota(raw json.RawMessage, binding, checkedAt string, previous quotaRow) quotaRow {
	var data object
	_ = json.Unmarshal(raw, &data)
	row := quotaRow{Binding: binding, CheckedAt: checkedAt, Status: "unavailable", Reason: "source-unavailable"}
	if str(data["status"]) == "signed-out" {
		row.Status, row.Reason = "signed-out", "not-authenticated"
		return row
	}
	reason := str(data["reason"])
	if slices.Contains([]string{"not-authenticated", "not-reported", "source-unavailable", "unsupported", "identity-changed"}, reason) {
		row.Reason = reason
	}
	windows, credits := quotaWindows(data["windows"]), quotaCredits(obj(data["credits"]))
	owner := quotaEmailHash(str(data["email"]))
	subject := quotaHash(str(data["accountKey"]))
	if subject == "" {
		subject = owner
	}
	if str(data["status"]) == "available" && (len(windows) != 0 || credits != nil) {
		row.Status, row.Reason = "available", ""
		row.Sample = &quotaSample{Subject: subject, EmailHash: owner, UpdatedAt: checkedAt,
			Plan: nonempty(quotaLabel(data["plan"], 80)), Windows: windows, Credits: credits}
	} else if row.Reason == "source-unavailable" && subject != "" &&
		previous.Binding == binding && previous.Sample != nil && previous.Sample.Subject == subject {
		row.Status, row.Sample = "stale", previous.Sample
	}
	return row
}

func quotaLabel(raw any, limit int) string {
	s := str(raw)
	if len(s) > limit || strings.ContainsFunc(s, unicode.IsControl) {
		return ""
	}
	return strings.TrimSpace(s)
}

func quotaNumber(value any, maxValue float64) any {
	f, ok := value.(float64) // JSON numbers are finite.
	if !ok || f < 0 || (maxValue != 0 && f > maxValue) {
		return nil
	}
	return f
}

func quotaTime(value any) any {
	t, err := time.Parse(time.RFC3339Nano, str(value))
	if err != nil {
		return nil
	}
	return toISO(t.UnixMilli())
}

func quotaWindows(raw any) []object {
	out := []object{}
	items := objects(raw)
	for _, item := range items[:min(len(items), 256)] {
		id := quotaLabel(item["id"], 128)
		if id == "" {
			continue
		}
		used, remaining := quotaNumber(item["usedPercent"], 100), quotaNumber(item["remainingPercent"], 100)
		amount, disabled := quotaNumber(item["remainingAmount"], 0), yes(item["disabled"])
		if used == nil && remaining == nil && amount == nil && !disabled {
			continue
		}
		label := firstString(quotaLabel(item["label"], 96), id)
		out = append(out, object{"id": id, "label": label, "usedPercent": used, "remainingPercent": remaining,
			"remainingAmount": amount, "windowMinutes": quotaNumber(item["windowMinutes"], 0), "resetsAt": quotaTime(item["resetsAt"]), "disabled": disabled})
	}
	return out
}

func quotaCredits(raw object) object {
	credits := object{"hasCredits": nil, "unlimited": nil, "balance": quotaNumber(raw["balance"], 0)}
	for _, key := range []string{"hasCredits", "unlimited"} {
		if value, ok := raw[key].(bool); ok {
			credits[key] = value
		}
	}
	if credits["hasCredits"] == nil && credits["unlimited"] == nil && credits["balance"] == nil {
		return nil
	}
	return credits
}

func quotaHash(s string) string {
	if s == "" || len(s) > 1024 {
		return ""
	}
	return sha256Text(s)
}

func quotaEmailHash(s string) string {
	if !strings.Contains(s, "@") {
		return ""
	}
	return quotaHash(strings.ToLower(strings.TrimSpace(s)))
}

func checkedQuotaIdentity(identity *providerAccountIdentity) string {
	if identity == nil {
		return ""
	}
	return identity.CheckedAt
}

func quotaIdentityConflict(identity *providerAccountIdentity, sample *quotaSample, checkedAt string) string {
	if identity == nil || identity.CheckedAt == "" || identity.CheckedAt < checkedAt {
		return ""
	}
	if identity.Status == "signed-out" {
		return "not-authenticated"
	}
	if email := quotaEmailHash(identity.Email); sample != nil && email != "" && email != sample.EmailHash {
		return "identity-changed"
	}
	return ""
}

func quotaView(base object, target quotaTarget, row quotaRow, now time.Time) object {
	if row.Binding == "" || row.Binding != target.binding {
		return base
	}
	base["checkedAt"] = nonempty(row.CheckedAt)
	if conflict := quotaIdentityConflict(target.identity, row.Sample, row.CheckedAt); conflict != "" {
		base["status"], base["reason"] = "unavailable", conflict
		if conflict == "not-authenticated" {
			base["status"] = "signed-out"
		}
		return base
	}
	base["status"], base["reason"] = row.Status, nonempty(row.Reason)
	if row.Sample == nil {
		return base
	}
	base["updatedAt"] = row.Sample.UpdatedAt
	checked, err := time.Parse(time.RFC3339Nano, row.CheckedAt)
	expired := err != nil || now.Sub(checked) >= quotaFreshness || slices.ContainsFunc(row.Sample.Windows, func(window object) bool {
		at, err := time.Parse(time.RFC3339Nano, str(window["resetsAt"]))
		return err == nil && !at.After(now)
	})
	if expired {
		base["status"], base["reason"] = "stale", "expired"
		return base
	}
	base["plan"], base["credits"], base["windows"] = row.Sample.Plan, row.Sample.Credits, row.Sample.Windows
	return base
}
