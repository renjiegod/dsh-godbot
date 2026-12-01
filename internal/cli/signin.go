// Ported from src/host/team-runtime/core/local-agents/sign-in.js (the pipe
// sign-in) and probeSignIn. See THIRD_PARTY_NOTICES.

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LoginMethods are the ways Godbot can sign a CLI in for the page: its pipe
// sign-ins, or its sign-in command run as a terminal (the page shows that one in a
// pseudo-terminal; here it runs on pipes, which a CLI that reads lines accepts).
func LoginMethods(def Definition) []LoginMethod {
	if len(def.Login) > 0 {
		return def.Login
	}
	words := strings.Fields(def.SignIn)
	if len(words) == 0 {
		return nil
	}
	return []LoginMethod{{ID: "terminal", Args: words[1:], Paste: "code"}}
}

// LoginView is what the page shows of a sign-in under way.
type LoginView struct {
	State   string // starting, waiting, done, failed, canceled
	URL     string // the link the CLI printed
	AutoURL string // the link it tried to open in a browser
	Code    string // a device code it printed
	Detail  string // its last words, without links or codes
}

// Login is one sign-in: Godbot runs the CLI's own login command and hands its link,
// code and prompts to the page. The CLI keeps the credential it gets; Godbot never
// reads it.
type Login struct {
	def    Definition
	launch Launch
	method LoginMethod
	proc   *process
	dir    string
	done   chan struct{}

	mu       sync.Mutex
	view     LoginView
	output   string
	port     int
	exitCode int
}

var (
	loginURL      = regexp.MustCompile(`https://[^\s"'<>` + "`" + `]+`)
	deviceCode    = regexp.MustCompile(`\b[A-Z0-9]{4,}(?:-[A-Z0-9]{4,})+\b`)
	codeWord      = regexp.MustCompile(`(?i)\bcode\b`)
	trailingPunct = regexp.MustCompile(`[.,;:)\]}>'"]+$`)
	ansiText      = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|\x1b[()][0-9A-B]|\x1b[=>]")
)

// readLoginOutput finds the first https link of a CLI's output and the device code
// after the word "code".
func readLoginOutput(text string) (link, code string) {
	link = trailingPunct.ReplaceAllString(loginURL.FindString(text), "")
	if at := codeWord.FindStringIndex(text); at != nil {
		code = deviceCode.FindString(loginURL.ReplaceAllString(text[at[0]:], " "))
	}
	return link, code
}

// callbackPort is the loopback port a sign-in link sends the browser back to.
func callbackPort(link string) int {
	u, err := url.Parse(link)
	if err != nil {
		return 0
	}
	redirect, err := url.Parse(u.Query().Get("redirect_uri"))
	if err != nil || redirect.Scheme != "http" || !isLoopback(redirect.Hostname()) {
		return 0
	}
	port, _ := strconv.Atoi(redirect.Port())
	return port
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func redactLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	last = regexp.MustCompile(`(?i)^Paste code here if prompted\s*>\s*`).ReplaceAllString(last, "")
	last = regexp.MustCompile(`https?://\S+`).ReplaceAllString(last, "<link>")
	last = deviceCode.ReplaceAllString(last, "<code>")
	last = regexp.MustCompile(`[A-Za-z0-9_.~-]{20,}#[A-Za-z0-9_.~-]+`).ReplaceAllString(last, "<code>")
	if len(last) > 300 {
		last = last[:300]
	}
	return last
}

const browserScript = "#!/bin/sh\nprintf '%s\\n' \"$1\" >> \"$GODBOT_LOGIN_OPENED\"\n"

// StartLogin runs one of a CLI's sign-ins on pipes. A link the CLI would open in a
// browser is caught through BROWSER, a script that writes it to a file.
func StartLogin(def Definition, launch Launch, method LoginMethod) (*Login, error) {
	bin, args := launch.Command, append([]string{}, launch.Args...)
	if bin == "" {
		for _, name := range append([]string{def.Command}, def.Commands...) {
			if bin = FindExecutable(name); bin != "" {
				break
			}
		}
	} else {
		bin = FindExecutable(bin)
	}
	if bin == "" {
		return nil, coded(CodeMissing, def.Name+" is not installed")
	}
	dir, err := os.MkdirTemp("", "godbot-login-")
	if err != nil {
		return nil, err
	}
	browser := filepath.Join(dir, "browser")
	if err := os.WriteFile(browser, []byte(browserScript), 0o700); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	extra := map[string]string{"NO_COLOR": "1", "BROWSER": browser, "GODBOT_LOGIN_OPENED": filepath.Join(dir, "opened")}
	for key, value := range launch.Env {
		extra[key] = value
	}
	env, err := Environment(def.Kind, def.Env, extra, launch.Account)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	home := ""
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "HOME="); ok {
			home = value
		}
	}
	proc, err := startProcess(procSpec{Path: bin, Args: append(args, method.Args...), Env: env, Dir: home})
	if err != nil {
		os.RemoveAll(dir)
		return nil, coded(CodeExit, def.Name+" could not start its sign-in: "+err.Error())
	}
	l := &Login{def: def, launch: launch, method: method, proc: proc, dir: dir, done: make(chan struct{}), view: LoginView{State: "starting"}}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); l.read(proc.stdout) }()
	go func() { defer wg.Done(); l.readStderr() }()
	go l.watchBrowser()
	go func() {
		<-proc.done
		wg.Wait()
		l.mu.Lock()
		l.exitCode = proc.state.ExitCode()
		l.mu.Unlock()
		os.RemoveAll(dir)
		close(l.done)
	}()
	return l, nil
}

func (l *Login) read(file *os.File) {
	scanner := bufio.NewScanner(file)
	scanner.Split(scanAny)
	for scanner.Scan() {
		l.note(scanner.Text())
	}
}

// readStderr reads what the process says on stderr; the tail buffer startProcess
// fills is the only reader, so it is polled until the process ends.
func (l *Login) readStderr() {
	seen := 0
	for {
		text := l.proc.stderr.String()
		if len(text) > seen {
			l.note(text[seen:])
			seen = len(text)
		}
		if l.proc.exited() {
			if text := l.proc.stderr.String(); len(text) > seen {
				l.note(text[seen:])
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// scanAny hands over whatever arrived: a prompt has no newline.
func scanAny(data []byte, atEOF bool) (int, []byte, error) {
	if len(data) == 0 && atEOF {
		return 0, nil, nil
	}
	return len(data), data, nil
}

func (l *Login) note(chunk string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.output) < 64*1024 {
		l.output += strings.ReplaceAll(ansiText.ReplaceAllString(chunk, ""), "\r", "\n")
	}
	l.view.Detail = redactLine(l.output)
	link, code := readLoginOutput(l.output)
	if l.view.URL == "" && link != "" {
		l.view.URL = link
	}
	if l.method.Code && l.view.Code == "" {
		l.view.Code = code
	}
	if l.port == 0 {
		l.port = callbackPort(l.view.URL)
	}
	if l.view.State == "starting" && (l.view.URL != "" || l.view.Code != "") {
		l.view.State = "waiting"
	}
}

func (l *Login) watchBrowser() {
	for {
		select {
		case <-l.done:
			return
		case <-time.After(150 * time.Millisecond):
		}
		raw, err := os.ReadFile(filepath.Join(l.dir, "opened"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "https://") {
				l.mu.Lock()
				if l.view.AutoURL == "" {
					l.view.AutoURL = line
					if port := callbackPort(line); port != 0 {
						l.port = port
					}
					if l.view.State == "starting" {
						l.view.State = "waiting"
					}
				}
				l.mu.Unlock()
				break
			}
		}
	}
}

// View is the sign-in as the page shows it.
func (l *Login) View() LoginView {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.view
}

// Paste hands the CLI what the user pasted: an authorization code on its stdin, or
// a callback address replayed to the CLI's own loopback listener.
func (l *Login) Paste(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 4096 {
		return errors.New("paste the code or the address the sign-in page shows")
	}
	if u, err := url.Parse(text); err == nil && u.Scheme == "http" {
		l.mu.Lock()
		port := l.port
		l.mu.Unlock()
		p, _ := strconv.Atoi(u.Port())
		if !isLoopback(u.Hostname()) || port == 0 || p != port {
			return errors.New("that address is not this sign-in's callback")
		}
		u.Host = "127.0.0.1:" + u.Port()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return err
		}
		return response.Body.Close()
	}
	if l.method.Paste == "callback" {
		return errors.New("paste the address the browser ended on")
	}
	return l.proc.write([]byte(text))
}

// Wait waits until the CLI is done and its own check says whether it is signed
// in now.
func (l *Login) Wait(ctx context.Context) (LoginView, error) {
	select {
	case <-l.done:
	case <-ctx.Done():
		return l.View(), context.Cause(ctx)
	}
	l.mu.Lock()
	code := l.exitCode
	l.mu.Unlock()
	if code != 0 {
		l.finish("failed")
		view := l.View()
		return view, errors.New("the sign-in failed: " + view.Detail)
	}
	signedIn, known := SignedIn(ctx, l.def, l.launch)
	if known && !signedIn {
		l.finish("failed")
		return l.View(), errors.New("the CLI is still signed out")
	}
	l.finish("done")
	return l.View(), nil
}

func (l *Login) finish(state string) {
	l.mu.Lock()
	l.view.State = state
	l.mu.Unlock()
}

// Cancel stops the sign-in.
func (l *Login) Cancel() {
	l.finish("canceled")
	_ = l.proc.stop(false)
}

// SignedIn asks the CLI's own sign-in check: a command whose exit status says it,
// or a credential file under the account's home. known is false when it cannot
// tell.
func SignedIn(ctx context.Context, def Definition, launch Launch) (signedIn, known bool) {
	return checkSignedIn(ctx, def, launch, def.SignedIn)
}

func checkSignedIn(ctx context.Context, def Definition, launch Launch, check *SignedInCheck) (bool, bool) {
	if check == nil {
		return false, false
	}
	env, err := Environment(def.Kind, def.Env, launch.Env, launch.Account)
	if err != nil {
		return false, false
	}
	home := ""
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "HOME="); ok {
			home = value
		}
	}
	if len(check.File) > 0 {
		if home == "" {
			return false, false
		}
		info, err := os.Stat(filepath.Join(append([]string{home}, check.File...)...))
		return err == nil && info.Mode().IsRegular(), true
	}
	bin := launch.Command
	args := append([]string{}, launch.Args...)
	if bin == "" {
		bin = FindExecutable(def.Command)
	}
	if bin == "" {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append(args, check.Args...)...)
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	// What the command says decides before its exit status (discover.js
	// classifySignIn): `claude auth status` answers {"loggedIn": false} and exits 0.
	if said, ok := classifySignIn(stdout.String(), stderr.String()); ok {
		return said, true
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if check.Fallback != nil {
				if ok, known := checkSignedIn(ctx, def, launch, check.Fallback); known {
					return ok, true
				}
			}
			return false, true
		}
		return false, false
	}
	return true, true
}

var (
	signedOutText = regexp.MustCompile(`(?i)not (?:logged|signed) in|not authenticated|unauthenticated|no (?:active )?(?:account|credentials|token)|please (?:log ?in|sign ?in|authenticate)`)
	signedInText  = regexp.MustCompile(`(?i)(?:logged|signed) in`)
	authenticated = regexp.MustCompile(`(?im)^authenticated(?:\s|$|[:.,])`)
	jsonTail      = regexp.MustCompile(`\{[\s\S]*\}$`)
)

// classifySignIn reads a sign-in check's output: a JSON answer, else the words
// CLIs use (discover.js parseJsonSignIn and classifySignIn). ok false when it
// says neither.
func classifySignIn(stdout, stderr string) (signedIn, ok bool) {
	trimmed := strings.TrimSpace(stdout)
	candidate := trimmed
	if !strings.HasPrefix(candidate, "{") {
		candidate = jsonTail.FindString(trimmed)
	}
	if candidate != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(candidate), &parsed) == nil {
			for _, key := range []string{"loggedIn", "logged_in", "authenticated", "signedIn", "signed_in"} {
				if b, isBool := parsed[key].(bool); isBool {
					return b, true
				}
			}
		}
	}
	text := stdout + stderr
	if signedOutText.MatchString(text) {
		return false, true
	}
	if signedInText.MatchString(text) || authenticated.MatchString(text) {
		return true, true
	}
	return false, false
}
