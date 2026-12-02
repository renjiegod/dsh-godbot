// Gate G2 on the Go host (scripts/e2e.mjs --host go, docs/go-rewrite/g2-e2e-map.md §3).
//
// A case with scope "full" runs its frozen file unchanged. A case with scope
// "g2" runs the G2 part of a frozen case (test/e2e/go/<id>.mjs): the frozen
// case's team channel actions and assertions in its order, where the frozen case
// types into the Web composer the team channel request the composer sends. `rest`
// lists what the unchanged frozen file checks beyond G2, file:line, and the step
// that owns it; its first entry is where the frozen file stops on the Go host
// (`--go-frozen` runs the frozen files to show it).
//
// --replay-golden compares model requests (`model`): "full", the whole recorded
// case; "prefix", every session the G2 part drives matches the start of a recorded
// session; "blocks", every request's model and tool names and each content block
// it sends were in the recording (for a recorded session that begins with a later
// step's work); "none" when the recorded sessions are a later step's
// (`modelReason`).
export const goCases = {
  'BOT-RESTART-RESUME': { file: 'cases/BOT-RESTART-RESUME.mjs', scope: 'full', frozen: 'cases/BOT-RESTART-RESUME.mjs' },
  'G2-STEER': { file: 'cases/G2-STEER.mjs', scope: 'full', frozen: 'cases/G2-STEER.mjs' },
  E0: {
    file: 'go/E0.mjs', scope: 'g2', frozen: 'cases/E0.mjs', model: 'prefix',
    rest: [
      "E0.mjs:16 (first stop) verifySidebarPaint clicks the DSH shell's own sidebar (sidebar-paint.mjs:116), which the standalone Go host does not have (P7)",
      'E0.mjs:26-50 the Web composer sends the message and [data-chat-flow] draws the reply (P2.7)',
      'E0.mjs:63-71 the About page shows the candidate version and no old project links (P2.7)',
      'E0.mjs:74-90 a second Host installed by the DSH plugin manager with auto-installed peers (P7)',
      "E0.mjs:93-178 verifyBotModelHeader: the header's model badge and effort drawer after update-bot (P2.7), a group's header after create-room (P4)",
    ],
  },
  'CONVERSATION-TOOLS': {
    file: 'go/CONVERSATION-TOOLS.mjs', scope: 'g2', frozen: 'cases/CONVERSATION-TOOLS.mjs', model: 'prefix',
    rest: [
      'CONVERSATION-TOOLS.mjs:21 (first stop) the Web composer, [data-composer-card] [role=textbox] (P2.7)',
      "CONVERSATION-TOOLS.mjs:23-61 the last reply's toolbar inside [data-conversation-scroll] and above the composer at two widths (P2.7)",
    ],
  },
  'DRAFT-ATTACHMENTS': {
    file: 'go/DRAFT-ATTACHMENTS.mjs', scope: 'g2', frozen: 'cases/DRAFT-ATTACHMENTS.mjs', model: 'none',
    modelReason: "the recorded image went out through the DSH composer: the image before the text, its handle naming the draft file in the DSH attachment store; the team channel's send puts the text first and the Go host keeps attachments in its own store",
    rest: [
      "DRAFT-ATTACHMENTS.mjs:32 (first stop) the composer's file input; each chat keeps its draft's image and text when another chat opens; Enter sends both (P2.7)",
    ],
  },
  'NEW-SESSION': {
    file: 'go/NEW-SESSION.mjs', scope: 'g2', frozen: 'cases/NEW-SESSION.mjs', model: 'prefix',
    rest: [
      "NEW-SESSION.mjs:48 (first stop) the top bar's New session button and its states (P2.7)",
      'NEW-SESSION.mjs:58-80 the fresh part line, no earlier session drawn, the session menu (P2.7)',
      'NEW-SESSION.mjs:97-391 the details panel and sidebar buttons, session rows named by their first question, bot-open-part, background parts while the Bot works (P2.7)',
    ],
  },
  'WORKSPACE-CAPABILITIES': {
    file: 'go/WORKSPACE-CAPABILITIES.mjs', scope: 'g2', frozen: 'cases/WORKSPACE-CAPABILITIES.mjs', model: 'blocks',
    rest: [
      'WORKSPACE-CAPABILITIES.mjs:331 (first stop) ciTeam (automation-client.mjs:18): update-bot (P2.7), the task board and the owner dispatch API (P4)',
      'WORKSPACE-CAPABILITIES.mjs:63-90 business components and show_component (P4)',
      'WORKSPACE-CAPABILITIES.mjs:92-185 the Bot browser demonstration and its skill proposal (P4)',
      'WORKSPACE-CAPABILITIES.mjs:186-262 execution policies over scheduled and automated turns (P4)',
      'WORKSPACE-CAPABILITIES.mjs:263-330 remote agent answers and the board review (P4)',
    ],
  },
  'DELEGATED-TOOL-DETAILS': {
    file: 'go/DELEGATED-TOOL-DETAILS.mjs', scope: 'g2', frozen: 'cases/DELEGATED-TOOL-DETAILS.mjs', model: 'none',
    modelReason: "the recorded tool calls are the Codex CLI Bot's (P3)",
    rest: [
      "DELEGATED-TOOL-DETAILS.mjs:23 (first stop) the receiving Bot runs on local-codex-cli (P3); the delegated scope of its calls is the Bot inbox's (P4)",
      'DELEGATED-TOOL-DETAILS.mjs:48-109 the delegated progress banner and tool details dialog (P2.7), the Android app (outside G2)',
    ],
  },
  'BOT-DELIVERY-INBOX': {
    file: 'go/BOT-DELIVERY-INBOX.mjs', scope: 'g2', frozen: 'cases/BOT-DELIVERY-INBOX.mjs', model: 'none',
    modelReason: "the recorded list_bots results list a Codex recipient's inbox deliveries (P3, P4)",
    rest: [
      'BOT-DELIVERY-INBOX.mjs:29 (first stop) the recipient runs on local-codex-cli (P3)',
      'BOT-DELIVERY-INBOX.mjs:30-213 message_bot, the persistent Bot inbox and its delivery receipts, native CLI steering (P3, P4)',
    ],
  },
  E4: {
    file: 'go/E4.mjs', scope: 'g2', frozen: 'cases/E4.mjs', model: 'none',
    modelReason: 'the recorded reviewer session is an automation task (P4) reviewed through the tickets MCP connector',
    rest: [
      "E4.mjs:11 ticketEnvironment's tickets MCP connector runs (P6): the Go driver turns its approval policy (tickets.mjs:56) into the approval-policy file",
      'E4.mjs:16 (first stop) → automation-client.mjs:25 ciTeam opens the task board; E4.mjs:15-76 automation run/wait/export and task review (P4)',
    ],
  },
  'BOT-USER-FOLLOWUP': {
    file: 'go/BOT-USER-FOLLOWUP.mjs', scope: 'g2', frozen: 'cases/BOT-USER-FOLLOWUP.mjs', model: 'none',
    modelReason: "the recorded steered turn is the Codex CLI Bot's (P3)",
    rest: [
      'BOT-USER-FOLLOWUP.mjs:23 (first stop) the worker runs on local-codex-cli (P3); message_bot delegation and its progress (P4)',
      'BOT-USER-FOLLOWUP.mjs:58-61 the "Steer queued message" button (P2.7); the G2 part sends its session/updateQueue',
      'BOT-USER-FOLLOWUP.mjs:42-57, 96-143 delivery history, the Android app and the legacy exchangeTurns marker (P4, outside G2)',
    ],
  },
  E5: {
    file: 'go/E5.mjs', scope: 'g2', frozen: 'cases/E5.mjs', model: 'none',
    modelReason: "the recorded crash session is an automation task's (P4)",
    rest: [
      'E5.mjs:10 (first stop) ciTeam (automation-client.mjs:18): update-bot (P2.7), the task board and the automation CLI (P4)',
      'E5.mjs:11-64 the receipt probe, automation run/wait and task records across the SIGKILL (P4)',
    ],
  },
}

export const goSuite = Object.keys(goCases)

// P4.1 on the Go host (group chats and Bot-to-Bot delivery): the frozen cases about
// groups and handoffs, each run whole from its unchanged file. `rest` names what a
// case needs beyond P4.1 when it is known to stop there. BOT-DELIVERY-INBOX stays
// in the G2 suite (its G2 part); `--go-frozen --case BOT-DELIVERY-INBOX` runs its
// frozen file, which needs a Codex CLI Bot (P3).
export const goP41Cases = {
  'BOT-HANDOFF-ROUTING': { file: 'cases/BOT-HANDOFF-ROUTING.mjs', scope: 'full', frozen: 'cases/BOT-HANDOFF-ROUTING.mjs', model: 'none',
    modelReason: 'P4.1 compares the routing the case asserts, not the recorded prompts' },
  'BOT-CONVERSATION-REFERENCE': { file: 'cases/BOT-CONVERSATION-REFERENCE.mjs', scope: 'full', frozen: 'cases/BOT-CONVERSATION-REFERENCE.mjs', model: 'none',
    modelReason: 'P4.1 compares the routing the case asserts, not the recorded prompts' },
  'BOT-MESSAGE-ROUTING': { file: 'cases/BOT-MESSAGE-ROUTING.mjs', scope: 'full', frozen: 'cases/BOT-MESSAGE-ROUTING.mjs', model: 'none',
    modelReason: 'P4.1 compares the routing the case asserts, not the recorded prompts' },
  E9: { file: 'cases/E9.mjs', scope: 'full', frozen: 'cases/E9.mjs', model: 'none',
    modelReason: 'P4.1 compares the group replies the case asserts, not the recorded prompts' },
  'BOT-FAILOVER-SECTIONS': { file: 'cases/BOT-FAILOVER-SECTIONS.mjs', scope: 'full', frozen: 'cases/BOT-FAILOVER-SECTIONS.mjs', model: 'none',
    modelReason: 'the recorded group task runs through the work board (P4.3)',
    rest: ["BOT-FAILOVER-SECTIONS.mjs:275 (first stop) a local Claude Code Bot whose sign-in expired (LOCAL_AGENT_SIGNIN) does not fail over to its backup model Agent yet (P3 failover)"] },
}


// P4.2 on the Go host (goals, memory, learning and skills): the frozen cases about
// Bot goals, /goal, the memory library, section memory and Bot skills, each run
// whole from its unchanged file. `rest` names what a case needs beyond P4.2 where
// it is known to stop there; BOT-FAILOVER-SECTIONS stays in the P4.1 list.
export const goP42Cases = {
  'BOT-GOALS': { file: 'cases/BOT-GOALS.mjs', scope: 'full', frozen: 'cases/BOT-GOALS.mjs', model: 'none',
    modelReason: 'P4.2 compares the goal lifecycle the case asserts, not the recorded prompts' },
  'BOT-SKILLS': { file: 'cases/BOT-SKILLS.mjs', scope: 'full', frozen: 'cases/BOT-SKILLS.mjs', model: 'none',
    modelReason: 'P4.2 compares the skill catalog and reads the case asserts, not the recorded prompts' },
  'COMMAND-QUIET': { file: 'cases/COMMAND-QUIET.mjs', scope: 'full', frozen: 'cases/COMMAND-QUIET.mjs', model: 'none',
    modelReason: 'P4.2 compares the commands and requests the case counts, not the recorded prompts' },
  'BOT-MANAGEMENT': { file: 'cases/BOT-MANAGEMENT.mjs', scope: 'full', frozen: 'cases/BOT-MANAGEMENT.mjs', model: 'none',
    modelReason: 'the recorded assignments run through the work board (P4.3)',
    rest: [
      'BOT-MANAGEMENT.mjs:98 (first stop) the usage page\'s 保存用量策略: usage limits and fallback models (P4 其余)',
      'BOT-MANAGEMENT.mjs:99-157 the task board, its assignment form and workflows (P4.3)',
      'BOT-MANAGEMENT.mjs:10-80 checkBotCapabilities (capability-save, bot-capability: P4.2) runs after them; its MCP server reaches ready through the connector client (P6)',
    ] },
  'BOT-FAILOVER-SECTIONS': { file: 'cases/BOT-FAILOVER-SECTIONS.mjs', scope: 'full', frozen: 'cases/BOT-FAILOVER-SECTIONS.mjs', model: 'none',
    modelReason: 'the recorded group task runs through the work board (P4.3)',
    rest: [
      "BOT-FAILOVER-SECTIONS.mjs:275 (first stop) a local Claude Code Bot whose sign-in expired (LOCAL_AGENT_SIGNIN) does not fail over to its backup model Agent yet (P3 failover)",
      'BOT-FAILOVER-SECTIONS.mjs:286-315 the section context in the narrow dark drawer (runs after it)',
    ] },
}
