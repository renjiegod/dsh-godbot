package godbot

import _ "embed"

// Use the same guest protocol and credential probe as the Node host.
//
//go:embed src/drivers/external/sandbox-guest.py
var SandboxGuestProgram string

//go:embed src/host/sandbox-ssh.sh
var SandboxSSHLauncher string

//go:embed src/host/provider-accounts-probe.py
var SandboxAccountProbe string

//go:embed src/drivers/external/sandbox-mcp.py
var SandboxMCPProgram string

//go:embed src/host/provider-usage-probe.py
var SandboxUsageProbe string

//go:embed src/host/provider-usage-claude.py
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
