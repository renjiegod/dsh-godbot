// The Go host's Web shell and chat surface (scripts/e2e.mjs --host go --suite web):
// the frozen cases about the chat's top bar, sessions, composer drafts, the reply
// toolbar, local agent settings, a CLI's background replies and the native
// terminal, each run whole from its unchanged file (scope "full") on
// `godbot serve --writable`. E13-AGENTS (scope "web") runs the parts of E13 that
// need no sandbox account (test/e2e/go/E13-AGENTS.mjs). `rest` names, file:line,
// where a frozen file still stops on the Go host and the step that owns what it
// needs there. E0's Web shell parts stay in the G2 suite's go/E0.mjs: its frozen
// file stops at E0.mjs:16 on the DSH shell's own sidebar (sidebar-paint.mjs:116).
export const webCases = {
  'NEW-SESSION': { file: 'cases/NEW-SESSION.mjs', scope: 'full', frozen: 'cases/NEW-SESSION.mjs', model: 'none',
    modelReason: 'the Web shell compares the sessions the case asserts, not the recorded prompts',
    rest: [
      "NEW-SESSION.mjs:64 (first stop) the fresh part's line .bt-part-line[data-fresh] and .bt-part-fresh: the Go shell's SessionView draws the chat endpoint's rows and has no PartStart (team-ui cells.js) yet (Web shell)",
      'NEW-SESSION.mjs:65-391 the session menu, details panel and sidebar rows, background parts while the Bot works (Web shell)',
    ] },
  'DRAFT-ATTACHMENTS': { file: 'cases/DRAFT-ATTACHMENTS.mjs', scope: 'full', frozen: 'cases/DRAFT-ATTACHMENTS.mjs', model: 'none',
    modelReason: "the recorded image went out through the DSH composer's attachment store",
    rest: [
      'DRAFT-ATTACHMENTS.mjs:47 (first stop) Enter after coming back to the chat does not empty the draft\'s image tile; the file input and the per-chat draft (lines 32-45) pass (Web shell composer)',
    ] },
  'CONVERSATION-TOOLS': { file: 'cases/CONVERSATION-TOOLS.mjs', scope: 'full', frozen: 'cases/CONVERSATION-TOOLS.mjs', model: 'none',
    modelReason: 'the Web shell compares the toolbar geometry the case asserts, not the recorded prompts' },
  E13: { file: 'cases/E13.mjs', scope: 'full', frozen: 'cases/E13.mjs', model: 'none',
    modelReason: 'settings only: the case asserts no model call',
    rest: [
      'E13.mjs:90 (first stop) the add-account notice opens the sandbox settings page and its "启用沙箱多账号" switch (sandbox-settings-set, sandbox-setup): sandbox accounts are P6',
      'E13.mjs:94-119, 135-172, 176-177, 190, 197-239 sandbox accounts per provider (test-alpha, test-beta), their aliases, identity checks, login commands, provider defaults, Bot bindings and removal (P6); E13-AGENTS runs the rest',
    ] },
  'E13-AGENTS': { file: 'go/E13-AGENTS.mjs', scope: 'web', frozen: 'cases/E13.mjs', model: 'none',
    modelReason: 'settings only: the case asserts no model call',
    rest: [
      'E13.mjs:87-106, 109-119 (sandbox accounts beside the host account), 135-172, 174-183, 190, 197-239: sandbox accounts, their provider defaults and Bot bindings (P6)',
    ] },
  'BACKGROUND-REPLY': { file: 'cases/BACKGROUND-REPLY.mjs', scope: 'full', frozen: 'cases/BACKGROUND-REPLY.mjs', model: 'none',
    modelReason: 'the replies are the fake Claude Code CLI\'s',
    rest: [
      'BACKGROUND-REPLY.mjs:58 (first stop) notices: the Go host keeps no notice ring (core/mobile.js addNotice, `notices` answers none), so the phone never hears of the answer',
      'BACKGROUND-REPLY.mjs:59-183 the unread mark, "后台任务有了新消息", the status line and background task dialog in the Go shell (Web shell)',
    ] },
  E2: { file: 'cases/E2.mjs', scope: 'full', frozen: 'cases/E2.mjs', model: 'none',
    modelReason: 'the recorded sessions read the tickets MCP connector (P6)' },
  'SANDBOX-ACCOUNT-SWITCH': { file: 'cases/SANDBOX-ACCOUNT-SWITCH.mjs', scope: 'full', frozen: 'cases/SANDBOX-ACCOUNT-SWITCH.mjs', model: 'none',
    modelReason: 'the replies are the fake Antigravity ACP CLI\'s',
    rest: [
      'SANDBOX-ACCOUNT-SWITCH.mjs:43 (first stop) dispatch sandbox-settings-set: sandbox accounts are P6',
      'SANDBOX-ACCOUNT-SWITCH.mjs:64-66 terminalOpen on a sandbox route: the Go host opens native terminals on host routes only (P6)',
    ] },
}

export const webSuite = Object.keys(webCases)
