package godbot

import _ "embed"

// Use the same guest protocol and credential probe as the Node host.
//
//go:embed src/drivers/external/sandbox-guest.py
var SandboxGuestProgram string

//go:embed src/host/provider-accounts-probe.py
var SandboxAccountProbe string

//go:embed src/drivers/external/sandbox-mcp.py
var SandboxMCPProgram string
