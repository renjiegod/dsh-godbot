package cli

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waitView(t *testing.T, l *Login, ready func(LoginView) bool) LoginView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		view := l.View()
		if ready(view) {
			return view
		}
		if time.Now().After(deadline) {
			t.Fatalf("sign-in view %+v", view)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// fake-claude-login.mjs hands its link to $BROWSER, prints the manual link and
// asks for a pasted code, the way Claude Code 2.1 does.
func TestClaudeSignInOnPipes(t *testing.T) {
	for _, how := range []string{"paste", "callback"} {
		t.Run(how, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			def := definition(t, claudeRoute)
			def.SignedIn = def.SignedIn.Fallback // the credential file under the account's home
			launch := fakeLaunch(t, "fake-claude-login.mjs")
			launch.Account = &Account{ID: "work", Home: home}
			launch.Env = map[string]string{"FAKE_SIGNED_IN": filepath.Join(home, ".claude", ".credentials.json")}
			if ok, known := SignedIn(context.Background(), def, launch); ok || !known {
				t.Fatalf("signed in before the sign-in: %v %v", ok, known)
			}
			login, err := StartLogin(def, launch, LoginMethods(def)[0])
			must(t, err)
			t.Cleanup(login.Cancel)
			view := waitView(t, login, func(v LoginView) bool { return v.AutoURL != "" && v.URL != "" })
			mustEqual(t, "state", view.State, "waiting")
			if !strings.HasPrefix(view.AutoURL, "https://claude.example/oauth/authorize?code=true") {
				t.Fatalf("browser link %q", view.AutoURL)
			}
			if how == "paste" {
				must(t, login.Paste(context.Background(), "authcode#state"))
			} else {
				auto, _ := url.Parse(view.AutoURL)
				callback := auto.Query().Get("redirect_uri") + "?code=fixture"
				if err := login.Paste(context.Background(), "http://localhost:1/callback?code=x"); err == nil {
					t.Fatal("a callback to another port was replayed")
				}
				must(t, login.Paste(context.Background(), callback))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			view, err = login.Wait(ctx)
			must(t, err)
			mustEqual(t, "state", view.State, "done")
			if ok, _ := SignedIn(context.Background(), def, launch); !ok {
				t.Fatal("still signed out")
			}
		})
	}
	t.Run("failure", func(t *testing.T) {
		def := definition(t, claudeRoute)
		launch := fakeLaunch(t, "fake-claude-login.mjs", "--fail")
		launch.Account = &Account{ID: "work", Home: filepath.Join(t.TempDir(), "home")}
		login, err := StartLogin(def, launch, LoginMethods(def)[0])
		must(t, err)
		_, err = login.Wait(context.Background())
		if err == nil {
			t.Fatal("a failed sign-in succeeded")
		}
		view := login.View()
		mustEqual(t, "state", view.State, "failed")
		if strings.Contains(view.Detail, "secret-state") || strings.Contains(view.Detail, "ABCD-EFGH12") || !strings.Contains(view.Detail, "<link>") {
			t.Fatalf("the detail leaks the link or code: %q", view.Detail)
		}
	})
}

// fake-codex-login.mjs prints a device link and one-time code like Codex 0.171.
func TestCodexDeviceSignIn(t *testing.T) {
	for _, fail := range []bool{false, true} {
		home := filepath.Join(t.TempDir(), "home")
		def := definition(t, codexRoute)
		def.SignedIn = &SignedInCheck{File: []string{".codex", "auth.json"}}
		launch := fakeLaunch(t, "fake-codex-login.mjs")
		launch.Account = &Account{ID: "work", Home: home}
		launch.Env = map[string]string{"FAKE_SIGNED_IN": filepath.Join(home, ".codex", "auth.json"), "FAKE_DEVICE_DELAY": "300"}
		if fail {
			launch.Env["FAKE_DEVICE_FAIL"] = "1"
		}
		login, err := StartLogin(def, launch, LoginMethods(def)[0])
		must(t, err)
		view := waitView(t, login, func(v LoginView) bool { return v.Code != "" })
		mustEqual(t, "code", view.Code, "WXYZ-12345")
		mustEqual(t, "link", view.URL, "https://auth.openai.com/codex/device")
		view, err = login.Wait(context.Background())
		if fail {
			if err == nil || view.State != "failed" || !strings.Contains(view.Detail, "device code authorization is disabled") {
				t.Fatalf("failure %+v %v", view, err)
			}
			continue
		}
		must(t, err)
		mustEqual(t, "state", view.State, "done")
	}
}

// fake-gemini-login.mjs is an interactive sign-in screen that stays open; its
// credential file under the account's home says it worked.
func TestTerminalSignIn(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	def := definition(t, "local-gemini-cli")
	launch := fakeLaunch(t, "fake-gemini-login.mjs")
	launch.Account = &Account{ID: "work", Home: home}
	methods := LoginMethods(def)
	mustEqual(t, "method", methods[0].ID, "terminal")
	login, err := StartLogin(def, launch, methods[0])
	must(t, err)
	defer login.Cancel()
	view := waitView(t, login, func(v LoginView) bool { return v.URL != "" })
	mustEqual(t, "link", view.URL, "https://accounts.google.example/o/oauth2/auth?state=fixture")
	if ok, known := SignedIn(context.Background(), def, launch); ok || !known {
		t.Fatal("signed in before the code")
	}
	must(t, login.Paste(context.Background(), "fixture-code"))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if ok, _ := SignedIn(context.Background(), def, launch); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the typed code did not sign the CLI in")
		}
		time.Sleep(30 * time.Millisecond)
	}
}
