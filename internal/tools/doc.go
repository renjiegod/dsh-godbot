// Package tools is the tools and approvals of the Go host (P2.5): dsh's built-in
// tools under their own names and argument shapes, the Godbot team tools' names
// and schemas (their effects belong to the host, through Team), approval cards
// with competing answers, the permission presets, the workspace execution
// policies, an optional OS sandbox (macOS Seatbelt, Linux bwrap), background
// jobs, outbound redaction with $DSH_SECRET_<NAME> placeholders, and the
// GODBOT_TEST=1 approval-policy file.
//
// The references are frozen: dsh 0.2.2-rc.5 (the tool plugins, dsh-user-approval,
// dsh-permission-presets, dsh-sandbox*, dsh-jobs*) and Godbot 0.2.71
// (src/host/team-runtime). Semantics are in contracts/semantics/approvals.md and
// subagents.md; docs/go-rewrite/tools.md says how this package maps them.
//
// A Set is the agent.Toolset the built-in loop (internal/agent) reads: it picks
// a session's tools by what the session is (a Bot's, a group's own, or a plain
// session) and wraps every call in the pipeline dsh and Godbot ran around a tool
// body: the pre-execute gate, the approval it may ask, the execution policies,
// argument validation, and the redaction of stored secret values.
package tools
