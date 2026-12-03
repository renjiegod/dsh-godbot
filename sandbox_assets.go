package godbot

import _ "embed"

// Sandbox launchers and probes are shared by both host implementations.
//
//go:embed src/shared/sandbox/sandbox-guest.py
var SandboxGuestProgram string

//go:embed src/shared/sandbox/sandbox-ssh.sh
var SandboxSSHLauncher string

//go:embed src/shared/sandbox/provider-accounts-probe.py
var SandboxAccountProbe string

//go:embed src/shared/sandbox/sandbox-mcp.py
var SandboxMCPProgram string

//go:embed src/shared/sandbox/provider-usage-probe.py
var SandboxUsageProbe string

//go:embed src/shared/sandbox/provider-usage-claude.py
var SandboxClaudeUsageProbe string

// ProviderUsageSources picks the packaged provider quota probe and its helpers.
func ProviderUsageSources(kind string) []string {
	switch kind {
	case "claude":
		return []string{SandboxClaudeUsageProbe}
	case "antigravity", "codex":
		return []string{SandboxUsageProbe, SandboxAccountProbe}
	default:
		return nil
	}
}
