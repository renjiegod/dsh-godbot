package host

import (
	"os"
	"testing"

	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
)

func TestMigratedDefaultPermissionForNewCodexConversations(t *testing.T) {
	const legacyDefault = "(process.env.DSH_PERMISSION_MODE ?? 'danger-full-access') === 'danger-full-access' ? 'danger-full-access' : 'workspace-write'"
	for _, tt := range []struct {
		name       string
		configured string
		env        string
		sandbox    tools.SandboxMode
		policy     tools.Policy
	}{
		{"legacy default", legacyDefault, "", tools.DangerFullAccess, tools.PolicyNever},
		{"legacy restricted mode", legacyDefault, "workspace-write", tools.WorkspaceWrite, tools.PolicyAsk},
		{"explicit restricted preset", "read-only", "danger-full-access", tools.ReadOnly, tools.PolicyAsk},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DSH_PERMISSION_MODE", tt.env)
			if tt.env == "" {
				if err := os.Unsetenv("DSH_PERMISSION_MODE"); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			home, err := store.OpenHome(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer home.Close()
			if err := home.Write(ctx, func(tx *store.WriteTx) error {
				if err := tx.PutModelConfig("permission", mustJSON(object{"config": object{"defaultPreset": tt.configured}})); err != nil {
					return err
				}
				return tx.PutEntity("bots", "bot", mustJSON(object{"id": "bot", "name": "Codex", "model": "local-codex-cli/default"}))
			}); err != nil {
				t.Fatal(err)
			}
			r, err := Open(ctx, Config{Home: home})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			service := team.NewService(team.NewRepository(home, nil), team.Config{Writer: r})
			r.SetTeam(service)

			state := service.Call(ctx, team.BrowserOwner, team.Request{Endpoint: "state"})
			if !state.OK {
				t.Fatalf("read team state: %+v", state.Error)
			}
			var view struct {
				Permissions struct{ DefaultPreset string }
			}
			if err := decode(mustJSON(*state.Value), &view); err != nil {
				t.Fatal(err)
			}
			if got := view.Permissions.DefaultPreset; got != string(tt.sandbox) {
				t.Errorf("team default = %q, want %q", got, tt.sandbox)
			}

			part, err := (teamView{r}).NewConversation(ctx, "bot", "")
			if err != nil {
				t.Fatal(err)
			}
			events, err := r.db.Read(ctx, part, 0)
			if err != nil {
				t.Fatal(err)
			}
			permission := (tools.Knobs{}).Fold(events)
			if permission.Preset == nil || *permission.Preset != string(tt.sandbox) ||
				permission.Sandbox == nil || *permission.Sandbox != tt.sandbox ||
				permission.Approval == nil || *permission.Approval != tt.policy {
				t.Errorf("new conversation did not record preset %q, sandbox %q and policy %q", tt.sandbox, tt.sandbox, tt.policy)
			}
			binding, ok := r.local.bind(ctx, part)
			if !ok || binding.Route != "local-codex-cli" || binding.Preset != cli.Preset(tt.sandbox) {
				t.Errorf("Codex binding route = %q, preset = %q, want local-codex-cli and %q", binding.Route, binding.Preset, tt.sandbox)
			}
		})
	}
}
