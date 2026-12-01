// Gate G3 on the Go host (scripts/e2e.mjs --host go --suite g3; plan P3): Bots on
// local agent CLIs as turn executors of their own. Every case runs its frozen file
// unchanged (scope "full"); the fake CLIs are the frozen ones in test/external/fixtures,
// found on the Host's PATH. `rest` names what a frozen file checks beyond G3,
// file:line and the step that owns it, where a case still stops on the Go host.
//
// --replay-golden compares model requests (`model`) as in the G2 suite
// (test/e2e/go-g2.mjs): "full" for a case whose recorded sessions are all G3's,
// "none" when the recorded model sessions belong to a later step (`modelReason`).
export const g3Cases = {
  'BOT-RESTART-RESUME': { file: 'cases/BOT-RESTART-RESUME.mjs', scope: 'full', frozen: 'cases/BOT-RESTART-RESUME.mjs' },
  'AGENT-MODEL-OPTIONS': {
    file: 'cases/AGENT-MODEL-OPTIONS.mjs', scope: 'full', frozen: 'cases/AGENT-MODEL-OPTIONS.mjs', model: 'none',
    modelReason: 'the case calls no model: the Main Bot waits for one and the Codex Bot runs on its CLI',
  },
  'LOCAL-SIGNIN': {
    file: 'cases/LOCAL-SIGNIN.mjs', scope: 'full', frozen: 'cases/LOCAL-SIGNIN.mjs', model: 'none',
    modelReason: 'the recorded model calls are the JS host\'s auxiliary title requests for the Main Bot',
  },
  E1: {
    file: 'cases/E1.mjs', scope: 'full', frozen: 'cases/E1.mjs', model: 'none',
    modelReason: 'the recorded model session is the DSH member reading the tickets MCP connector (P4)',
    rest: [
      'E1.mjs:10 (first stop) ticketEnvironment → tickets.mjs:84 connector-add: the MCP connector client is P4',
      'E1.mjs:51-260 Codex delegates through message_bot and the exchange view (P4 Bot inbox)',
    ],
  },
  'DELEGATED-TOOL-DETAILS': {
    file: 'cases/DELEGATED-TOOL-DETAILS.mjs', scope: 'full', frozen: 'cases/DELEGATED-TOOL-DETAILS.mjs', model: 'none',
    modelReason: 'the recorded requester session delegates through message_bot (P4)',
    rest: ['DELEGATED-TOOL-DETAILS.mjs:49 (first stop) the requester\'s message_bot reaches no receiving chat: the Bot inbox is P4'],
  },
  'BOT-DELIVERY-INBOX': {
    file: 'cases/BOT-DELIVERY-INBOX.mjs', scope: 'full', frozen: 'cases/BOT-DELIVERY-INBOX.mjs', model: 'none',
    modelReason: 'the recorded sessions list a Codex recipient\'s inbox deliveries (P4)',
    rest: ['BOT-DELIVERY-INBOX.mjs:94 (first stop) dispatch: the sender\'s message_bot and the delivery receipts are the Bot inbox (P4)'],
  },
  'BOT-USER-FOLLOWUP': {
    file: 'cases/BOT-USER-FOLLOWUP.mjs', scope: 'full', frozen: 'cases/BOT-USER-FOLLOWUP.mjs', model: 'none',
    modelReason: 'the recorded requester session delegates through message_bot (P4)',
  },
  // The real-CLI smoke (live suite): the user's own signed-in Claude Code and Codex
  // read and write the tickets MCP connector. Never part of --suite g3.
  'L-CLAUDE': {
    file: 'live-connectors.mjs', scope: 'full', frozen: 'live-connectors.mjs', model: 'none', live: true,
    modelReason: 'a live case: the real CLI calls its own model',
    rest: ['live-connectors.mjs:19 (first stop) connector-add: the MCP connector client is P4'],
  },
  'L-CODEX': {
    file: 'live-connectors.mjs', scope: 'full', frozen: 'live-connectors.mjs', model: 'none', live: true,
    modelReason: 'a live case: the real CLI calls its own model',
    rest: ['live-connectors.mjs:19 (first stop) connector-add: the MCP connector client is P4'],
  },
}

export const g3Suite = Object.keys(g3Cases).filter(id => !g3Cases[id].live)
