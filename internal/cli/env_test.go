package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// echo-argv-env.mjs reports what reached the process: only the minimal
// environment, the account's private home and what the launch adds.
func TestMinimalEnvironmentAndPrivateHome(t *testing.T) {
	node := nodePath(t)
	t.Setenv("ANTHROPIC_API_KEY", "host-secret")
	t.Setenv("GODBOT_ADMIN_TOKEN", "host-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "host-secret")
	t.Setenv("LANG", "zh_CN.UTF-8")
	home := filepath.Join(t.TempDir(), "accounts", "work")
	names := "HOME,PATH,LANG,ANTHROPIC_API_KEY,GODBOT_ADMIN_TOKEN,AWS_SECRET_ACCESS_KEY,CLAUDE_CONFIG_DIR,CODEX_HOME,CLINE_SESSION_BACKEND_MODE,LAUNCH_EXTRA"
	for _, c := range []struct {
		route string
		want  map[string]any
	}{
		{claudeRoute, map[string]any{"HOME": home, "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"), "CODEX_HOME": nil, "CLINE_SESSION_BACKEND_MODE": nil}},
		{codexRoute, map[string]any{"HOME": home, "CLAUDE_CONFIG_DIR": nil, "CODEX_HOME": filepath.Join(home, ".codex"), "CLINE_SESSION_BACKEND_MODE": nil}},
		{"local-cline", map[string]any{"HOME": home, "CLAUDE_CONFIG_DIR": nil, "CODEX_HOME": nil, "CLINE_SESSION_BACKEND_MODE": "local"}},
	} {
		def := definition(t, c.route)
		launch := Launch{Command: node, Args: []string{fixture("echo-argv-env.mjs")}, Account: &Account{ID: "work", Home: home},
			Env: map[string]string{"ECHO_ARGV_ENV_NAMES": names, "LAUNCH_EXTRA": "kept", "HOME": "/not/the/account"}}
		engine, err := NewEngine(def, launch)
		must(t, err)
		bin, args, err := engine.executable()
		must(t, err)
		env, err := engine.env(nil)
		must(t, err)
		proc, err := startProcess(procSpec{Path: bin, Args: append(args, "acp", "a b"), Env: env, Dir: t.TempDir()})
		must(t, err)
		out, err := io.ReadAll(proc.stdout)
		must(t, err)
		<-proc.done
		var seen struct {
			Argv []string       `json:"argv"`
			Env  map[string]any `json:"env"`
		}
		must(t, json.Unmarshal(out, &seen))
		mustEqual(t, "argv", strings.Join(seen.Argv, "|"), "acp|a b")
		for _, secret := range []string{"ANTHROPIC_API_KEY", "GODBOT_ADMIN_TOKEN", "AWS_SECRET_ACCESS_KEY"} {
			if seen.Env[secret] != nil {
				t.Fatalf("%s reached %s", secret, c.route)
			}
		}
		mustEqual(t, "LANG", seen.Env["LANG"], any("zh_CN.UTF-8"))
		mustEqual(t, "extra", seen.Env["LAUNCH_EXTRA"], any("kept"))
		if path, _ := seen.Env["PATH"].(string); !strings.Contains(path, filepath.Dir(node)) {
			t.Fatalf("PATH %q lacks the host's folders", path)
		}
		for key, want := range c.want {
			if seen.Env[key] != want {
				t.Fatalf("%s %s: got %v, want %v", c.route, key, seen.Env[key], want)
			}
		}
	}
	info, err := os.Stat(home)
	must(t, err)
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("the account home is %v", info.Mode().Perm())
	}
}

func TestDefinitions(t *testing.T) {
	defs := Builtin()
	acp := 0
	for _, def := range defs {
		if def.Kind == KindACP {
			acp++
		}
		if !IsRoute(def.Route()) || len(def.Version) == 0 || def.SignIn == "" {
			t.Fatalf("definition %+v", def)
		}
	}
	mustEqual(t, "ACP agents", acp, 22)
	mustEqual(t, "all", len(defs), 24)
	defs[0].Args = append(defs[0].Args, "changed")
	if got, _ := Lookup(defs[0].Route(), nil); len(got.Args) != 1 {
		t.Fatal("Builtin handed out the shared definition")
	}
	if _, ok := Lookup("local-nothing", nil); ok {
		t.Fatal("an unknown route resolved")
	}
	for _, bad := range [][2]string{{"", "agent"}, {"Mine", "agent run"}, {"Mine", "../agent"}, {"Mine", "a;b"}} {
		if _, err := ValidateCustom(bad[0], bad[1], nil); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	if _, err := ValidateCustom("Mine", "agent", []string{"--x\n--y"}); err == nil {
		t.Fatal("accepted an argument with a newline")
	}
	custom, err := ValidateCustom(" Mine ", "~/bin/agent", []string{" acp ", ""})
	must(t, err)
	mustEqual(t, "custom", jsonOf(custom), `{"ID":"","Name":"Mine","Command":"~/bin/agent","Args":["acp"]}`)
	mustEqual(t, "claude mode", NativeMode(KindClaude, DangerFullAccess), "bypassPermissions")
	mustEqual(t, "codex mode", NativeMode(KindCodex, ReadOnly), "read-only")
	mustEqual(t, "acp default", ACPMode(WorkspaceWrite, nil, nil), "accept-edits")
	mustEqual(t, "acp advertised", ACPMode(DangerFullAccess, []string{"default", "yolo"}, nil), "yolo")
	mustEqual(t, "acp none matching", ACPMode(ReadOnly, []string{"agent"}, nil), "")
	agy, _ := Lookup("local-antigravity", nil)
	mustEqual(t, "antigravity", ACPMode(DangerFullAccess, []string{"default", "auto"}, agy.Modes), "auto")
}
