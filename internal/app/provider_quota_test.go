package app

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A quota read is passive. Only the explicit action probes the named sandbox;
// its sanitized result is reused by the Bot and remains available after restart.
func TestSandboxProviderQuotaRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("the synthetic provider account requires Node")
	}
	fixture, err := filepath.Abs(filepath.Join("..", "..", "test", "e2e", "fixtures", "provider-account-runner.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	registry := t.TempDir()
	audit := filepath.Join(t.TempDir(), "probe.jsonl")
	t.Setenv("GODBOT_SANDBOX_ACCOUNTS_DIR", registry)
	for i, slot := range []string{"alpha", "beta"} {
		workspace, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		id := "test-" + slot
		prefix := []string{node, fixture, audit, slot}
		doc := map[string]any{
			"id": id, "name": "Quota test " + slot, "uid": 1000,
			"machineId": strings.Repeat(string(rune('1'+i)), 32),
			"ssh":       append(append([]string{}, prefix...), "ssh"),
			"start":     append(append([]string{}, prefix...), "start"),
			"programs":  map[string]string{"antigravity": "/opt/fixture/agy"},
			"workspaces": []map[string]any{{
				"hostPath": workspace, "guestPath": "/project", "filesystem": "virtiofs", "source": "fixture-" + slot, "readOnly": false,
			}},
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(registry, id+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := newG2Host(t)
	var clock atomic.Int64
	clock.Store(time.Now().UnixMilli())
	h.now = func() time.Time { return time.UnixMilli(clock.Load()) }
	h.start()
	type quota struct {
		AccountID string
		Status    string
		Plan      string
		Windows   []struct {
			ID          string
			UsedPercent float64
		}
	}
	action := func(name string, values map[string]any, out any) reply {
		values["action"] = name
		return h.rpc("dispatch", map[string]any{"request": values}, out)
	}
	if got := action("sandbox-settings-set", map[string]any{"enabled": true}, nil); !got.OK {
		t.Fatalf("enable synthetic sandbox registry: %+v", got.Error)
	}
	read := func(name string, account any) quota {
		var result quota
		got := action(name, map[string]any{"kind": "antigravity", "accountId": account}, &result)
		if !got.OK {
			t.Fatalf("%s: %+v", name, got.Error)
		}
		if strings.Contains(string(got.Value), "@example.test") || result.Status == "" {
			t.Fatalf("invalid quota projection: %+v", result)
		}
		return result
	}
	checked := func(row quota) bool {
		return row.Status == "available" && row.AccountID == "test-alpha" && row.Plan == "Fixture quota" &&
			len(row.Windows) == 1 && row.Windows[0].UsedPercent == 20
	}
	if got := read("provider-usage", "test-alpha"); got.Status != "unchecked" {
		t.Fatalf("initial account quota: %+v", got)
	}
	if got := action("local-provider-usage", map[string]any{"refreshHistory": true}, nil); !got.OK {
		t.Fatalf("refresh journal history: %+v", got.Error)
	}
	if _, err := os.Stat(audit); !os.IsNotExist(err) {
		t.Fatalf("a passive read started the fixture: %v", err)
	}
	if got := read("provider-usage-refresh", "test-alpha"); !checked(got) {
		t.Fatalf("explicit quota: %+v", got)
	}
	var bot quota
	h.call("local-agent-quota", map[string]any{"route": "local-antigravity", "accountId": "test-alpha"}, &bot)
	if !checked(bot) {
		t.Fatalf("cached Bot quota: %+v", bot)
	}
	for _, key := range []any{nil, "test-beta"} {
		if got := read("provider-usage", key); got.Status != "unchecked" {
			t.Fatalf("another account inherited quota: %+v", got)
		}
	}
	h.restart()
	if got := read("provider-usage", "test-alpha"); !checked(got) {
		t.Fatalf("cached quota after restart: %+v", got)
	}
	clock.Add((6 * time.Minute).Milliseconds())
	if got := read("provider-usage", "test-alpha"); got.Status != "stale" || len(got.Windows) != 0 {
		t.Fatalf("expired balance is hidden: %+v", got)
	}
	log, err := os.ReadFile(audit)
	if err != nil || strings.Count(string(log), `"action":"usage"`) != 1 || strings.Contains(string(log), `"slot":"beta"`) {
		t.Fatalf("quota probe isolation: %s, %v", log, err)
	}
}
