// The private home per account is patterned on LoopForge's
// internal/runtime/command_binding.go (MIT, Copyright (C) 2026 Tencent, commit
// d458451); the search folders follow src/drivers/external/discover.js. See
// THIRD_PARTY_NOTICES.

package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Account is the identity a CLI runs as. A CLI keeps its own sign-in under its
// home folder, so each account gets a HOME of its own: two accounts of one CLI
// never read each other's credentials, and neither reads the user's.
type Account struct {
	ID string
	// Home is the account's private HOME. Empty runs the CLI in the user's own home.
	Home string
}

// keptEnv is everything a CLI inherits from the host: what finds programs and
// files, the user's identity and locale. Credentials, tokens and the host's own
// settings never pass (the workspace rule that the host environment does not reach
// a Bot); a CLI signs in by itself, under its home.
var keptEnv = []string{"HOME", "USER", "LOGNAME", "SHELL", "TERM", "TMPDIR", "TZ", "LANG", "LANGUAGE"}

// Environment is the environment a CLI starts with: the kept host variables, a
// PATH with the usual install folders, the account's HOME, the definition's own
// variables and the host-owned launch extras, in that order of precedence.
func Environment(kind Kind, def map[string]string, extra map[string]string, account *Account) ([]string, error) {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if slices.Contains(keptEnv, key) || strings.HasPrefix(key, "LC_") {
			env[key] = value
		}
	}
	env["PATH"] = strings.Join(SearchDirs(), string(os.PathListSeparator))
	if env["HOME"] == "" {
		if home, err := os.UserHomeDir(); err == nil {
			env["HOME"] = home
		}
	}
	if account != nil && account.Home != "" {
		dirs, err := PrivateHome(kind, account.Home)
		if err != nil {
			return nil, err
		}
		for key, value := range dirs {
			env[key] = value
		}
	}
	for _, source := range []map[string]string{def, extra} {
		for key, value := range source {
			if key == "" || strings.ContainsAny(key, "=\x00") || strings.Contains(value, "\x00") {
				return nil, fmt.Errorf("invalid environment variable %q", key)
			}
			env[key] = value
		}
	}
	if account != nil && account.Home != "" {
		// The account's home wins over anything a launch setting says.
		dirs, _ := PrivateHome(kind, account.Home)
		for key, value := range dirs {
			env[key] = value
		}
	}
	out := make([]string, 0, len(env))
	for key, value := range env {
		out = append(out, key+"="+value)
	}
	slices.Sort(out)
	return out, nil
}

// PrivateHome creates an account's home (0700) and returns the variables that
// point the CLI at it: HOME, and for Claude Code and Codex the configuration
// folder each reads first (CLAUDE_CONFIG_DIR, CODEX_HOME).
func PrivateHome(kind Kind, home string) (map[string]string, error) {
	if !filepath.IsAbs(home) {
		return nil, errors.New("an account home must be an absolute path")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("create the account home: %w", err)
	}
	if info, err := os.Lstat(home); err != nil || !info.IsDir() {
		return nil, errors.New("the account home is not a folder")
	}
	vars := map[string]string{"HOME": home}
	var dir, key string
	switch kind {
	case KindClaude:
		dir, key = ".claude", "CLAUDE_CONFIG_DIR"
	case KindCodex:
		dir, key = ".codex", "CODEX_HOME"
	}
	if key != "" {
		path := filepath.Join(home, dir)
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, fmt.Errorf("create the account configuration folder: %w", err)
		}
		vars[key] = path
	}
	return vars, nil
}

// SearchDirs is every folder a CLI may be installed in, in lookup order: the
// host's PATH, then the folders installers use when the host was started with a
// sparse PATH (a launchd agent, a desktop icon).
func SearchDirs() []string {
	var dirs []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	home, _ := os.UserHomeDir()
	extra := []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"}
	if home != "" {
		pnpm := filepath.Join(home, ".local", "share", "pnpm")
		if runtime.GOOS == "darwin" {
			pnpm = filepath.Join(home, "Library", "pnpm")
		}
		extra = append([]string{
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".local", "share", "devin", "cli", "_versions", "current", "bin"),
			filepath.Join(home, ".opencode", "bin"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			pnpm,
			filepath.Join(home, "bin"),
		}, extra...)
	}
	for _, dir := range extra {
		if slices.Contains(dirs, dir) {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// FindExecutable returns the full path of a program, or "" when it is not
// installed. A name with a slash is a path (~/ expands to the user's home).
func FindExecutable(name string) string {
	if name == "" {
		return ""
	}
	if strings.ContainsRune(name, '/') {
		if strings.HasPrefix(name, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return ""
			}
			name = filepath.Join(home, name[2:])
		}
		if isExecutable(name) {
			return name
		}
		return ""
	}
	for _, dir := range SearchDirs() {
		if path := filepath.Join(dir, name); isExecutable(path) {
			return path
		}
	}
	return ""
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}
