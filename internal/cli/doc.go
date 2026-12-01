// Protocol handling ported from Godbot's JS drivers (src/drivers/external and
// src/host/team-runtime/core/local-agents), which adapt DS Bot's local agents
// (Apache-2.0). See THIRD_PARTY_NOTICES.

// Package cli runs local agent CLIs as Godbot turn executors (P3, plan decision 4):
// Claude Code over its stream-json line protocol, Codex over its app-server JSON-RPC
// and every other agent (Antigravity, Devin, Cursor, Gemini, …) over the Agent Client
// Protocol. A CLI Bot's turn is executed by a driver here directly; it is not
// disguised as a model adapter.
//
// The package has three layers:
//
//   - The protocol engines (claude.go, codex.go, acp.go) speak one wire protocol
//     each. Claude Code runs one process per conversation; a Codex app-server or an
//     ACP agent runs one process that multiplexes conversations (threads, sessions).
//     Each CLI keeps its native approval protocol: Claude Code's can_use_tool
//     control requests, Codex's approval requests and ACP's
//     session/request_permission all surface as Request events.
//   - Session (session.go) is one conversation on one CLI: a turn at a time, steering
//     where the CLI can take it, interrupts, the answers to its requests, and its
//     events normalized into the turn vocabulary of internal/turns (events.go).
//   - Runner (runner.go) keeps a live Session per Godbot conversation the way the
//     turn engine needs it: what the CLI has already read and what it must be
//     replayed when its native session is new or could not be resumed (the last 12
//     messages or 24 KB), permission requests answered from the Bot's preset first,
//     idle processes reaped after 10 minutes (2 hours while background tasks run),
//     stall and timeout limits, and a native session closed when its permissions
//     are tightened.
//
// Processes start in their own process group with a minimal environment and,
// per account, a private HOME (process.go, env.go). Execution history is read back
// from each CLI's own record (history.go).
package cli
