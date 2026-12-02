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
    modelReason: 'the recorded model session of the DSH member goes on into the delegations (P4)',
    rest: [
      'E1.mjs:59 → E1.mjs:182 (first stop) the Web shell asks no tool receipts (dispatch onlyTools) when the delegated Claude chat opens; the tickets MCP connector part (E1.mjs:10-58, P6) and the Codex delegation through message_bot (G3 closeout) pass',
    ],
  },
  'DELEGATED-TOOL-DETAILS': {
    file: 'cases/DELEGATED-TOOL-DETAILS.mjs', scope: 'full', frozen: 'cases/DELEGATED-TOOL-DETAILS.mjs', model: 'none',
    modelReason: 'the model only starts the delegation (message_bot); what the case checks runs on the Codex CLI fixture',
  },
  'BOT-DELIVERY-INBOX': {
    file: 'cases/BOT-DELIVERY-INBOX.mjs', scope: 'full', frozen: 'cases/BOT-DELIVERY-INBOX.mjs', model: 'none',
    modelReason: 'the model only sends the deliveries (message_bot, list_bots); what the case checks runs on the Codex CLI fixture',
  },
  'BOT-USER-FOLLOWUP': {
    file: 'cases/BOT-USER-FOLLOWUP.mjs', scope: 'full', frozen: 'cases/BOT-USER-FOLLOWUP.mjs', model: 'none',
    modelReason: 'the model only starts the delegation (message_bot); what the case checks runs on the Codex CLI fixture',
  },
  'TURN-OUTCOMES': {
    file: 'cases/TURN-OUTCOMES.mjs', scope: 'full', frozen: 'cases/TURN-OUTCOMES.mjs', model: 'none', followup: true,
    modelReason: 'the outcomes come from the Claude Code CLI fixture',
  },
  'NEW-SESSION-HANDOFF': {
    file: 'cases/NEW-SESSION-HANDOFF.mjs', scope: 'full', frozen: 'cases/NEW-SESSION-HANDOFF.mjs', model: 'none', followup: true,
    modelReason: 'the parts and handoff come from the Codex CLI fixture',
  },
  // The real-CLI smoke (live suite): the user's own signed-in Claude Code and Codex
  // read and write the tickets MCP connector. Never part of --suite g3.
  'L-CLAUDE': {
    file: 'live-connectors.mjs', scope: 'full', frozen: 'live-connectors.mjs', model: 'none', live: true,
    modelReason: 'a live case: the real CLI calls its own model',
    rest: ['not run on the Go host: needs the user\'s signed-in Claude Code; its connector stage uses the path E1 runs (P6)'],
  },
  'L-CODEX': {
    file: 'live-connectors.mjs', scope: 'full', frozen: 'live-connectors.mjs', model: 'none', live: true,
    modelReason: 'a live case: the real CLI calls its own model',
    rest: ['not run on the Go host: needs the user\'s signed-in Codex; its connector stage uses the path E1 runs (P6)'],
  },
}

export const g3Suite = Object.keys(g3Cases).filter(id => !g3Cases[id].live && !g3Cases[id].followup)
