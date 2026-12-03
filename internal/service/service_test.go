package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOnlyAllowedVariablesReachTheService(t *testing.T) {
	spec := FromEnvironment("/u/bin/godbot", "/u/.godbot", "", []string{
		"HOME=/u", "PATH=/usr/bin:/bin", "LANG=zh_CN.UTF-8", "AWS_SECRET_ACCESS_KEY=leak", "OPENAI_API_KEY=leak",
		"GH_TOKEN=leak", "TMPDIR=/tmp/x", "USER=u", "SHELL=/bin/zsh", "malformed",
	})
	for _, rendered := range []string{string(spec.LaunchdPlist()), string(spec.SystemdUnit())} {
		if strings.Contains(rendered, "leak") {
			t.Fatalf("a credential reached the service definition:\n%s", rendered)
		}
		for _, want := range []string{"GODBOT_HOME", "/u/.godbot", "127.0.0.1:3090", "serve", "--no-open", "zh_CN.UTF-8"} {
			if !strings.Contains(rendered, want) {
				t.Fatalf("missing %q in\n%s", want, rendered)
			}
		}
	}
}

func TestDefinitionsEscapeValues(t *testing.T) {
	spec := FromEnvironment(`/a b/<godbot>&"`, "/h", "127.0.0.1:4000", []string{`TERM=x"%y`})
	plist := string(spec.LaunchdPlist())
	if !strings.Contains(plist, "/a b/&lt;godbot&gt;&amp;&#34;") {
		t.Fatalf("plist values must be XML-escaped:\n%s", plist)
	}
	unit := string(spec.SystemdUnit())
	if !strings.Contains(unit, `ExecStart="/a b/<godbot>&\""`) || !strings.Contains(unit, `Environment="TERM=x\"%%y"`) ||
		!strings.Contains(unit, "\nWorkingDirectory=/h\n") {
		t.Fatalf("unit values must be quoted:\n%s", unit)
	}
}

func TestInstallRunsThePlatformManager(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			var calls []string
			m := Manager{
				GOOS: goos, Dir: t.TempDir(),
				Run: func(name string, args ...string) error {
					calls = append(calls, name+" "+strings.Join(args, " "))
					return nil
				},
				Output: func(string, ...string) ([]byte, error) {
					return []byte("\tstate = running\n"), nil
				},
			}
			home := t.TempDir()
			if err := m.Install(FromEnvironment("/bin/godbot", home, "", nil)); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(m.File()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(home, "logs")); err != nil {
				t.Fatal("the log directory should exist before the service starts")
			}
			joined := strings.Join(calls, "\n")
			want := map[string]string{"darwin": "launchctl bootstrap gui/", "linux": "systemctl --user enable --now " + Label + ".service"}[goos]
			if !strings.Contains(joined, want) {
				t.Fatalf("expected %q in %s", want, joined)
			}
			calls = nil
			restartCalls := []string{"systemctl --user restart " + Label + ".service"}
			if goos == "darwin" {
				restartCalls = []string{"launchctl bootout " + domain() + "/" + Label, "launchctl bootstrap " + domain() + " " + m.File()}
			}
			if err := m.Restart(); err != nil || strings.Join(calls, "\n") != strings.Join(restartCalls, "\n") {
				t.Fatalf("restart: %v %v", err, calls)
			}
			if err := m.Uninstall(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(m.File()); !os.IsNotExist(err) {
				t.Fatal("uninstall should remove the definition")
			}
			if err := m.Restart(); err == nil {
				t.Fatal("restarting a removed service should fail")
			}
		})
	}
}

func TestManagedServiceDefinitionsUseTheSupervisor(t *testing.T) {
	spec := FromEnvironment("/test/bin/godbot", "/test/home", "127.0.0.1:3098", nil)
	spec.Managed = true
	plist := string(spec.LaunchdPlist())
	if !strings.Contains(plist, "<string>service</string>\n    <string>supervise</string>") {
		t.Fatal("the managed launchd definition did not select the supervisor")
	}
	unit := string(spec.SystemdUnit())
	if !strings.Contains(unit, `ExecStart="/test/bin/godbot" "service" "supervise" "--listen" "127.0.0.1:3098"`) {
		t.Fatal("the managed systemd definition did not select the supervisor")
	}
}

func TestComputerLaunchAgentUsesIndependentArgumentsAndMinimalEnvironment(t *testing.T) {
	plist := string(ComputerLaunchdPlist("io.example.computer", "/test/bin/godbot", "/test/target", "wss://relay.example/v1/link", "Office & Studio",
		[]string{"HOME=/test/account", "PATH=/usr/bin:/bin", "GODBOT_HOME=/test/web", "OPENAI_API_KEY=secret"}))
	for _, want := range []string{
		"<key>Label</key><string>io.example.computer</string>", "<string>computer</string>", "<string>serve</string>",
		"<string>--headless</string>", "<string>--home</string>", "<string>/test/target</string>",
		"<string>--relay</string>", "<string>wss://relay.example/v1/link</string>", "<string>Office &amp; Studio</string>",
		"<key>HOME</key><string>/test/account</string>", "<key>RunAtLoad</key><true/>",
	} {
		if !strings.Contains(plist, want) {
			t.Fatalf("missing %q", want)
		}
	}
	for _, excluded := range []string{"GODBOT_HOME", "/test/web", "secret", "OPENAI_API_KEY", "supervise"} {
		if strings.Contains(plist, excluded) {
			t.Fatalf("unexpected %q", excluded)
		}
	}
}

func TestComputerBundleConfigurationStaysWithTheWritableHost(t *testing.T) {
	env := []string{"HOME=/fixture/account", "GODBOT_COMPUTER_HOME=/fixture/target",
		"GODBOT_COMPUTER_PREPARED_DESKTOP=/fixture/prepared", "GODBOT_DESKTOP_FFMPEG=/unverified/encoder"}
	spec := FromEnvironment("/fixture/godbot", "/fixture/web", "", env)
	if spec.Env["GODBOT_COMPUTER_HOME"] != "/fixture/target" ||
		spec.Env["GODBOT_COMPUTER_PREPARED_DESKTOP"] != "/fixture/prepared" || spec.Env["GODBOT_DESKTOP_FFMPEG"] != "" {
		t.Fatalf("wrong writable host environment: %+v", spec.Env)
	}
	plist := string(BundledComputerLaunchdPlist("fixture", "/fixture/bin/godbot-computer", "/fixture/target",
		"ws://127.0.0.1:1/v1/link", "", "/fixture/verified/ffmpeg", env))
	if !strings.Contains(plist, "<key>GODBOT_DESKTOP_FFMPEG</key><string>/fixture/verified/ffmpeg</string>") ||
		strings.Contains(plist, "/unverified") || strings.Contains(plist, "GODBOT_COMPUTER_PREPARED_DESKTOP") {
		t.Fatalf("wrong bundled terminal environment: %s", plist)
	}
}
