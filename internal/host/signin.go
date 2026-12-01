// Signing a local agent CLI in from the page, adapted from Godbot 0.2.71
// src/host/team-runtime/core/local-agents/sign-in.js. See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/turns"
)

const (
	loginTimeout   = 10 * time.Minute
	loginWaitMax   = 20 * time.Second
	loginKeep      = 5 * time.Minute
	terminalChecks = 3 * time.Second
)

// pastedCode is what Claude Code's code page shows: the code and the state, joined
// by '#'.
var pastedCode = regexp.MustCompile(`^[A-Za-z0-9_.~-]+#[A-Za-z0-9_.~-]+$`)

// localLogin is one sign-in the page runs: the CLI's own login command on pipes
// (Claude Code, Codex) or its sign-in screen in a pseudo-terminal (other CLIs).
// The CLI keeps the credential it gets; Godbot never reads it.
type localLogin struct {
	id      string
	route   string
	name    string
	method  string
	methods []string
	kind    string // pipe or terminal
	paste   string

	mu       sync.Mutex
	state    string
	version  int
	errInfo  object
	verified *bool
	wake     chan struct{}
	pipe     *cli.Login
	term     *cli.Terminal
	cols     int
	rows     int
	running  bool
	stopOnce sync.Once
	stop     chan struct{}
}

func (g *localLogin) view() object {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.viewLocked()
}

func (g *localLogin) viewLocked() object {
	out := object{"loginId": g.id, "route": g.route, "name": g.name, "method": g.method, "methods": anys(g.methods), "kind": g.kind,
		"state": g.state, "version": g.version}
	if g.pipe != nil {
		v := g.pipe.View()
		if v.URL != "" {
			out["url"] = v.URL
		}
		if v.AutoURL != "" {
			out["autoUrl"] = v.AutoURL
		}
		if v.Code != "" {
			out["code"] = v.Code
		}
	}
	if g.paste != "" {
		out["paste"] = g.paste
	}
	if g.errInfo != nil {
		out["error"] = g.errInfo
	}
	if g.verified != nil {
		out["verified"] = *g.verified
	}
	if g.term != nil {
		out["terminal"] = object{"cols": g.cols, "rows": g.rows}
	}
	return out
}

func (g *localLogin) changedLocked() {
	g.version++
	close(g.wake)
	g.wake = make(chan struct{})
}

func (g *localLogin) finished() bool {
	return g.state == "done" || g.state == "failed" || g.state == "canceled"
}

// end settles a sign-in.
func (g *localLogin) end(state string, info object) {
	g.mu.Lock()
	if g.finished() {
		g.mu.Unlock()
		return
	}
	g.state = state
	if info != nil {
		g.errInfo = info
	}
	g.changedLocked()
	g.mu.Unlock()
	g.cancel()
}

// cancel stops what the sign-in runs.
func (g *localLogin) cancel() {
	g.stopOnce.Do(func() {
		close(g.stop)
		if g.pipe != nil {
			g.pipe.Cancel()
		}
		if g.term != nil {
			g.term.Close()
		}
	})
	g.mu.Lock()
	if !g.finished() {
		g.state = "canceled"
		g.changedLocked()
	}
	g.mu.Unlock()
}

// login serves the sign-in endpoints.
func (l *localAgents) login(ctx context.Context, endpoint string, body map[string]any) (any, error) {
	if endpoint == "local-agent-login-start" {
		return l.startLogin(ctx, str(body["route"]), str(body["method"]), intOr(body["cols"], 100), intOr(body["rows"], 30))
	}
	l.mu.Lock()
	g := l.logins[str(body["loginId"])]
	l.mu.Unlock()
	if g == nil {
		if endpoint == "local-agent-login-cancel" {
			return nil, nil
		}
		return nil, refused("This sign-in has ended. Start it again.")
	}
	switch endpoint {
	case "local-agent-login-wait":
		version := -1
		if n, ok := integer(body["version"]); ok {
			version = int(n)
		}
		wait := loginWaitMax
		if n, ok := integer(body["waitMs"]); ok && time.Duration(n)*time.Millisecond < wait {
			wait = max(0, time.Duration(n)*time.Millisecond)
		}
		g.mu.Lock()
		if g.version <= version && !g.finished() {
			wake := g.wake
			g.mu.Unlock()
			select {
			case <-wake:
			case <-time.After(wait):
			case <-ctx.Done():
			}
		} else {
			g.mu.Unlock()
		}
		return g.view(), nil
	case "local-agent-login-input":
		return l.loginInput(ctx, g, str(body["text"]))
	case "local-agent-login-check":
		g.mu.Lock()
		done := g.finished()
		g.mu.Unlock()
		if done {
			return g.view(), nil
		}
		if signedIn, known := l.signedIn(ctx, g.route); known && !signedIn {
			return nil, refused("The CLI still says it is not signed in.")
		}
		l.succeed(g, true)
		return g.view(), nil
	case "local-agent-login-cancel":
		g.end("canceled", nil)
		return g.view(), nil
	case "local-agent-login-term-read", "local-agent-login-term-write", "local-agent-login-term-resize":
		if g.term == nil {
			return nil, refused("This sign-in has no terminal.")
		}
		switch endpoint {
		case "local-agent-login-term-read":
			cursor := intOr(body["cursor"], 0)
			wait := time.Duration(min(intOr(body["waitMs"], 0), 5000)) * time.Millisecond
			return g.term.Read(ctx, g.id, cursor, wait), nil
		case "local-agent-login-term-write":
			if err := g.term.Write(str(body["data"])); err != nil {
				return nil, refused(err.Error())
			}
			return true, nil
		default:
			if err := g.term.Resize(intOr(body["cols"], 0), intOr(body["rows"], 0)); err != nil {
				return nil, refused(err.Error())
			}
			g.mu.Lock()
			g.cols, g.rows = intOr(body["cols"], 0), intOr(body["rows"], 0)
			g.mu.Unlock()
			return true, nil
		}
	}
	return nil, refused("Unknown endpoint " + endpoint)
}

func intOr(value any, fallback int) int {
	if n, ok := integer(value); ok {
		return int(n)
	}
	return fallback
}

func (l *localAgents) startLogin(ctx context.Context, route, method string, cols, rows int) (any, error) {
	l.scan()
	l.mu.Lock()
	found := l.found[route]
	l.mu.Unlock()
	if found == nil {
		if _, ok := cli.Lookup(route, nil); !ok {
			return nil, refused("This agent has no sign-in Godbot can run. Sign in the way its documentation describes.")
		}
		return nil, refused("This agent CLI is not installed on this computer.")
	}
	methods := cli.LoginMethods(found.def)
	if len(methods) == 0 {
		return nil, refused("This agent has no sign-in Godbot can run. Sign in the way its documentation describes.")
	}
	ids := make([]string, 0, len(methods))
	for _, m := range methods {
		ids = append(ids, m.ID)
	}
	chosen := methods[0]
	if method != "" {
		ok := false
		for _, m := range methods {
			if m.ID == method {
				chosen, ok = m, true
			}
		}
		if !ok {
			return nil, refused("Unknown sign-in method")
		}
	}
	// A sign-in under way for the same CLI gives way.
	l.mu.Lock()
	for _, other := range l.logins {
		if other.route == route {
			go other.end("canceled", nil)
		}
	}
	l.mu.Unlock()
	g := &localLogin{id: uuid.NewString(), route: route, name: found.def.Name, method: chosen.ID, methods: ids, paste: chosen.Paste,
		state: "starting", wake: make(chan struct{}), stop: make(chan struct{})}
	terminal := len(found.def.Login) == 0
	if terminal {
		g.kind = "terminal"
		g.paste = ""
		g.cols, g.rows = min(max(cols, 40), 300), min(max(rows, 10), 120)
	} else {
		g.kind = "pipe"
	}
	l.mu.Lock()
	l.logins[g.id] = g
	l.mu.Unlock()
	go func() {
		select {
		case <-time.After(loginTimeout):
			g.end("failed", object{"reason": "timeout"})
		case <-g.stop:
		}
		time.Sleep(loginKeep)
		l.mu.Lock()
		delete(l.logins, g.id)
		l.mu.Unlock()
	}()
	if terminal {
		term, err := cli.StartTerminal(found.def, l.launch(), chosen.Args, g.cols, g.rows)
		if err != nil {
			g.end("failed", object{"reason": "spawn"})
			return g.view(), nil
		}
		g.mu.Lock()
		g.term, g.running, g.state = term, true, "waiting"
		g.changedLocked()
		g.mu.Unlock()
		go l.followTerminal(g, found.def.SignedIn != nil)
		return g.view(), nil
	}
	pipe, err := cli.StartLogin(found.def, l.launch(), chosen)
	if err != nil {
		g.end("failed", object{"reason": "spawn"})
		return g.view(), nil
	}
	g.mu.Lock()
	g.pipe, g.running = pipe, true
	g.mu.Unlock()
	go l.followPipe(g)
	return g.view(), nil
}

// followPipe moves the page along as the CLI prints its link and code, and
// settles the sign-in when the CLI ends (startPipe).
func (l *localAgents) followPipe(g *localLogin) {
	done := make(chan struct{})
	var waitErr error
	go func() {
		_, waitErr = g.pipe.Wait(context.Background())
		close(done)
	}()
	last := cli.LoginView{}
	for {
		select {
		case <-done:
			g.mu.Lock()
			g.running = false
			g.mu.Unlock()
			view := g.pipe.View()
			if waitErr != nil {
				detail := view.Detail
				info := object{"reason": "exit"}
				if strings.Contains(waitErr.Error(), "still signed out") {
					info = object{"reason": "still-signed-out"}
				} else if detail != "" {
					info["detail"] = detail
				}
				g.end("failed", info)
				return
			}
			l.succeed(g, true)
			return
		case <-g.stop:
			return
		case <-time.After(150 * time.Millisecond):
		}
		view := g.pipe.View()
		if view.URL != last.URL || view.AutoURL != last.AutoURL || view.Code != last.Code || view.State != last.State {
			last = view
			g.mu.Lock()
			if g.state == "starting" && (view.URL != "" || view.AutoURL != "" || view.Code != "") {
				g.state = "waiting"
			}
			g.changedLocked()
			g.mu.Unlock()
		}
	}
}

// followTerminal checks a terminal sign-in while its screen runs: the user may
// sign in and leave it open (startTerminal).
func (l *localAgents) followTerminal(g *localLogin, checks bool) {
	for {
		select {
		case <-g.stop:
			return
		case <-time.After(terminalChecks):
		}
		if g.term.Exited() {
			if signedIn, known := l.signedIn(context.Background(), g.route); known && signedIn {
				l.succeed(g, true)
			} else {
				g.mu.Lock()
				g.running = false
				if !g.finished() {
					g.state = "exited"
					g.changedLocked()
				}
				g.mu.Unlock()
			}
			return
		}
		if !checks {
			continue
		}
		if signedIn, known := l.signedIn(context.Background(), g.route); known && signedIn {
			l.succeed(g, true)
			return
		}
	}
}

// loginInput hands the CLI what the user pasted from the browser.
func (l *localAgents) loginInput(ctx context.Context, g *localLogin, text string) (any, error) {
	g.mu.Lock()
	ok := !g.finished() && g.kind == "pipe" && g.paste != "" && g.running
	g.mu.Unlock()
	if !ok {
		return nil, refused("This sign-in is not waiting for a code.")
	}
	value := strings.TrimSpace(text)
	if value == "" || len(value) > 4096 {
		return nil, refused("Paste the code or the address the browser shows.")
	}
	if pastedCode.MatchString(value) && g.paste != "code" {
		return nil, refused("Paste the code or the address the browser shows.")
	}
	if !pastedCode.MatchString(value) && !strings.HasPrefix(value, "http://") {
		return nil, refused("Paste the code or the address the browser shows.")
	}
	if err := g.pipe.Paste(ctx, value); err != nil {
		return nil, refused(err.Error())
	}
	return g.view(), nil
}

// signedIn asks a CLI's own sign-in check and keeps the answer for the list.
func (l *localAgents) signedIn(ctx context.Context, route string) (signedIn, known bool) {
	l.mu.Lock()
	entry := l.found[route]
	l.mu.Unlock()
	if entry == nil {
		return false, false
	}
	result := l.checkSignIn(ctx, entry)
	l.publish()
	if result == nil {
		return false, false
	}
	return *result, true
}

// succeed: signed in. What the sign-in changes (the CLI's idle processes, which
// may hold the old credential, closed; its Bots unblocked) is done before the page
// hears of it, so a turn the page then runs finds the new sign-in.
func (l *localAgents) succeed(g *localLogin, verified bool) {
	g.mu.Lock()
	if g.finished() {
		g.mu.Unlock()
		return
	}
	g.verified = &verified
	g.mu.Unlock()
	l.signedIn(context.Background(), g.route)
	l.r.engine.UnblockBots(turns.Fix{LocalSignedIn: g.route})
	g.end("done", nil)
}
