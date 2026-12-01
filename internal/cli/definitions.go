// Ported from src/host/team-runtime/core/local-agents/engines.js, which adapts DS
// Bot's local agent list (Apache-2.0). See THIRD_PARTY_NOTICES.

package cli

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Kind is the wire protocol a CLI speaks.
type Kind string

const (
	KindClaude Kind = "claude" // Claude Code stream-json
	KindCodex  Kind = "codex"  // codex app-server JSON-RPC
	KindACP    Kind = "acp"    // Agent Client Protocol over stdio
)

// Preset is the permission preset Godbot gives a Bot.
type Preset string

const (
	ReadOnly         Preset = "read-only"
	WorkspaceWrite   Preset = "workspace-write"
	DangerFullAccess Preset = "danger-full-access"
)

// SignedInCheck says how to tell whether a CLI is signed in: a command whose exit
// status says it, or a credential file under the home folder.
type SignedInCheck struct {
	Args     []string
	File     []string // path elements under HOME
	Fallback *SignedInCheck
}

// LoginMethod is a sign-in Godbot runs on pipes for the page: its arguments,
// whether the CLI prints a device code, and what the user may paste back ("code"
// for an authorization code or a callback address, "callback" for a callback
// address).
type LoginMethod struct {
	ID    string
	Args  []string
	Code  bool
	Paste string
}

// Definition is a CLI an agent can run on.
type Definition struct {
	ID       string // the CLI's name without the route prefix, e.g. "codex-cli"
	Name     string
	Kind     Kind
	Command  string
	Commands []string // other program names it installs as
	Args     []string // the arguments that start its protocol, run verbatim
	Version  []string
	SignIn   string // the command a user runs to sign in
	SignedIn *SignedInCheck
	Login    []LoginMethod
	// Env merges over the minimal environment (env.go).
	Env map[string]string
	// CwdPerProcess: the CLI pins its shell commands to its process cwd, so it runs
	// one process per workspace folder.
	CwdPerProcess bool
	// Modes maps a preset to the agent's own mode ids, overriding ACPModes.
	Modes  map[Preset][]string
	Custom bool
}

// Route is the definition's route id, e.g. "local-codex-cli".
func (d Definition) Route() string {
	if d.Custom {
		return CustomPrefix + d.ID
	}
	return RoutePrefix + d.ID
}

// RoutePrefix starts every local agent route; CustomPrefix a custom ACP agent's.
const (
	RoutePrefix  = "local-"
	CustomPrefix = RoutePrefix + "acp-"
)

var builtin = []Definition{
	{ID: "devin-cli", Name: "Devin CLI", Kind: KindACP, Command: "devin", Args: []string{"acp"}, SignIn: "devin auth login", SignedIn: &SignedInCheck{Args: []string{"auth", "status"}}},
	{ID: "claude-code", Name: "Claude Code", Kind: KindClaude, Command: "claude", SignIn: "claude auth login",
		SignedIn: &SignedInCheck{Args: []string{"auth", "status"}, Fallback: &SignedInCheck{File: []string{".claude", ".credentials.json"}}},
		Login:    []LoginMethod{{ID: "browser", Args: []string{"auth", "login", "--claudeai"}, Paste: "code"}}},
	{ID: "codex-cli", Name: "Codex CLI", Kind: KindCodex, Command: "codex", Args: []string{"app-server", "--listen", "stdio://"}, SignIn: "codex login --device-auth",
		SignedIn: &SignedInCheck{Args: []string{"login", "status"}},
		Login:    []LoginMethod{{ID: "device", Args: []string{"login", "--device-auth"}, Code: true}, {ID: "browser", Args: []string{"login"}, Paste: "callback"}}},
	{ID: "cursor-cli", Name: "Cursor CLI", Kind: KindACP, Command: "cursor-agent", Args: []string{"acp"}, SignIn: "cursor-agent login", SignedIn: &SignedInCheck{Args: []string{"status"}}},
	{ID: "copilot-cli", Name: "GitHub Copilot", Kind: KindACP, Command: "copilot", Args: []string{"--acp"}, SignIn: "copilot"},
	{ID: "gemini-cli", Name: "Gemini CLI", Kind: KindACP, Command: "gemini", Args: []string{"--acp"}, SignIn: "gemini", SignedIn: &SignedInCheck{File: []string{".gemini", "oauth_creds.json"}}},
	{ID: "antigravity", Name: "Antigravity", Kind: KindACP, Command: "agy", Args: []string{"acp"}, SignIn: "agy acp --login", CwdPerProcess: true,
		Modes: map[Preset][]string{ReadOnly: {"default"}, WorkspaceWrite: {"accept-edits"}, DangerFullAccess: {"auto"}}},
	{ID: "opencode", Name: "OpenCode", Kind: KindACP, Command: "opencode", Args: []string{"acp"}, SignIn: "opencode auth login"},
	{ID: "cline", Name: "Cline", Kind: KindACP, Command: "cline", Args: []string{"--acp"}, SignIn: "cline auth", Env: map[string]string{"CLINE_SESSION_BACKEND_MODE": "local"}},
	{ID: "kilo", Name: "Kilo CLI", Kind: KindACP, Command: "kilo", Commands: []string{"kilo", "kilocode"}, Args: []string{"acp"}, SignIn: "kilo auth"},
	{ID: "goose", Name: "Goose", Kind: KindACP, Command: "goose", Args: []string{"acp"}, SignIn: "goose configure"},
	{ID: "grok-cli", Name: "Grok CLI", Kind: KindACP, Command: "grok", Args: []string{"agent", "stdio"}, SignIn: "grok"},
	{ID: "kimi-cli", Name: "Kimi CLI", Kind: KindACP, Command: "kimi", Args: []string{"acp"}, SignIn: "kimi login"},
	{ID: "qwen-code", Name: "Qwen Code", Kind: KindACP, Command: "qwen", Args: []string{"--acp"}, SignIn: "qwen", SignedIn: &SignedInCheck{File: []string{".qwen", "oauth_creds.json"}}},
	{ID: "codebuddy", Name: "CodeBuddy Code", Kind: KindACP, Command: "codebuddy", Commands: []string{"codebuddy", "codebuddy-code"}, Args: []string{"--acp"}, SignIn: "codebuddy login"},
	{ID: "qoder", Name: "Qoder CLI", Kind: KindACP, Command: "qodercli", Commands: []string{"qodercli", "qoder"}, Args: []string{"--acp"}, SignIn: "qodercli"},
	{ID: "minimax-code", Name: "MiniMax Code", Kind: KindACP, Command: "mcode", Args: []string{"acp"}, SignIn: "mcode"},
	{ID: "glm-cli", Name: "GLM Agent", Kind: KindACP, Command: "glm-acp-agent", SignIn: "glm-acp-agent --setup"},
	{ID: "kiro-cli", Name: "Kiro CLI", Kind: KindACP, Command: "kiro-cli", Args: []string{"acp"}, SignIn: "kiro-cli login"},
	{ID: "factory-droid", Name: "Factory Droid", Kind: KindACP, Command: "droid", Args: []string{"exec", "--output-format", "acp-daemon"}, SignIn: "droid"},
	{ID: "auggie", Name: "Auggie CLI", Kind: KindACP, Command: "auggie", Args: []string{"--acp"}, SignIn: "auggie login"},
	{ID: "mistral-vibe", Name: "Mistral Vibe", Kind: KindACP, Command: "vibe-acp", SignIn: "vibe"},
	{ID: "junie", Name: "Junie", Kind: KindACP, Command: "junie", Args: []string{"--acp=true"}, SignIn: "junie"},
	{ID: "iflow", Name: "iFlow CLI", Kind: KindACP, Command: "iflow", Args: []string{"--experimental-acp"}, SignIn: "iflow"},
}

func init() {
	for i := range builtin {
		if builtin[i].Version == nil {
			builtin[i].Version = []string{"--version"}
		}
	}
}

// Builtin returns the built-in definitions in display order: Claude Code, Codex and
// the 22 ACP agents.
func Builtin() []Definition {
	out := make([]Definition, len(builtin))
	for i, def := range builtin {
		out[i] = def.clone()
	}
	return out
}

func (d Definition) clone() Definition {
	d.Commands = slices.Clone(d.Commands)
	d.Args = slices.Clone(d.Args)
	d.Version = slices.Clone(d.Version)
	if d.Env != nil {
		env := make(map[string]string, len(d.Env))
		for key, value := range d.Env {
			env[key] = value
		}
		d.Env = env
	}
	return d
}

// CustomAgent is an ACP agent the user typed in.
type CustomAgent struct {
	ID      string
	Name    string
	Command string
	Args    []string
}

// Lookup resolves a route to its definition: a built-in one, or a custom ACP agent
// by its list id.
func Lookup(route string, custom []CustomAgent) (Definition, bool) {
	if strings.HasPrefix(route, CustomPrefix) {
		id := strings.TrimPrefix(route, CustomPrefix)
		for _, agent := range custom {
			if agent.ID == id {
				return Definition{ID: id, Name: agent.Name, Kind: KindACP, Command: agent.Command, Args: slices.Clone(agent.Args),
					Version: []string{"--version"}, Custom: true}, true
			}
		}
	}
	for _, def := range builtin {
		if RoutePrefix+def.ID == route {
			return def.clone(), true
		}
	}
	return Definition{}, false
}

// IsRoute reports whether a model route names a local agent.
func IsRoute(route string) bool {
	if strings.HasPrefix(route, CustomPrefix) {
		return true
	}
	_, ok := Lookup(route, nil)
	return ok
}

var (
	plainCommand   = regexp.MustCompile(`^[\w.-]+$`)
	windowsCommand = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// ValidateCustom checks a custom agent as the user typed it: a bare program name,
// an absolute path or a ~/path, and arguments without NUL or newlines (they would
// smuggle extra arguments).
func ValidateCustom(name, command string, args []string) (CustomAgent, error) {
	clean := CustomAgent{Name: strings.TrimSpace(name), Command: strings.TrimSpace(command)}
	if runes := []rune(clean.Name); len(runes) > 40 {
		clean.Name = string(runes[:40])
	}
	for _, arg := range args {
		if arg = strings.TrimSpace(arg); arg != "" {
			clean.Args = append(clean.Args, arg)
		}
	}
	if clean.Name == "" {
		return CustomAgent{}, errors.New("name is required")
	}
	c := clean.Command
	if c == "" || strings.ContainsAny(c, " \t\r\n") ||
		!(strings.HasPrefix(c, "/") || strings.HasPrefix(c, "~/") || windowsCommand.MatchString(c) || plainCommand.MatchString(c)) {
		return CustomAgent{}, errors.New("command must be a program name, an absolute path, or a ~/path")
	}
	for _, arg := range clean.Args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return CustomAgent{}, errors.New("arguments must not contain newlines")
		}
	}
	return clean, nil
}

// ACPModes are the mode ids an ACP agent may use for each preset, in preference
// order.
var ACPModes = map[Preset][]string{
	ReadOnly:         {"ask", "plan", "read-only", "readonly"},
	WorkspaceWrite:   {"accept-edits", "accept_edits", "acceptEdits"},
	DangerFullAccess: {"bypass", "bypassPermissions", "bypass-permissions", "yolo", "full-access", "auto-approve"},
}

// NativeMode is the fixed mode Claude Code (--permission-mode) or Codex (sandbox)
// takes for a preset; ACP agents map the preset once their session lists modes.
func NativeMode(kind Kind, preset Preset) string {
	switch kind {
	case KindClaude:
		return map[Preset]string{ReadOnly: "plan", WorkspaceWrite: "acceptEdits", DangerFullAccess: "bypassPermissions"}[preset]
	case KindCodex:
		return map[Preset]string{ReadOnly: "read-only", WorkspaceWrite: "workspace-write", DangerFullAccess: "danger-full-access"}[preset]
	}
	return ""
}

// ACPMode picks the agent's mode for a preset from the modes it advertised. An
// agent that lists none gets the first wanted id; one that lists modes but none of
// the wanted ones keeps its own ("").
func ACPMode(preset Preset, advertised []string, modes map[Preset][]string) string {
	wanted := modes[preset]
	if wanted == nil {
		wanted = ACPModes[preset]
	}
	if len(advertised) == 0 {
		if len(wanted) == 0 {
			return ""
		}
		return wanted[0]
	}
	for _, id := range wanted {
		if slices.Contains(advertised, id) {
			return id
		}
	}
	return ""
}
