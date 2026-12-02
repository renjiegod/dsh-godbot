// Plan step P4.6 on the Go host (scripts/e2e.mjs --host go --suite p4-6): usage and
// budgets, the local agent quota probes, shared workspaces with OIDC sign-in, and the
// diagnostics log. Every case runs its frozen file unchanged (scope "full"); `rest`
// names, file:line, where a frozen file still stops on the Go host and the step that
// owns what it needs there (docs/go-rewrite/p4-6-usage.md). BOT-MANAGEMENT stays in
// the P4.2 list (test/e2e/go-g2.mjs goP42Cases) and E11 in the P4.5 list
// (test/e2e/go-p45.mjs); the p4-6 suite runs them by name.
export const p46Cases = {
  E7: {
    file: 'cases/E7.mjs', scope: 'full', frozen: 'cases/E7.mjs', model: 'none',
    modelReason: 'P4.6 compares the budget holds and releases the case asserts, not the recorded prompts',
  },
  E15: {
    file: 'cases/E15.mjs', scope: 'full', frozen: 'cases/E15.mjs', model: 'none',
    modelReason: 'the case meters local agent CLIs; the recorded sessions are sandbox accounts (P6)',
    rest: ['E15.mjs:69 (first stop) dispatch local-provider-usage: the local agent usage view, local-agent-usage, local-agent-add and the quota probes (P4.6, not done)',
      'E15.mjs:74-75 sandbox-settings-set, provider-account-save: sandbox accounts (P6)'],
  },
  'NEW-SESSION-HANDOFF': {
    file: 'cases/NEW-SESSION-HANDOFF.mjs', scope: 'full', frozen: 'cases/NEW-SESSION-HANDOFF.mjs', model: 'none',
    modelReason: 'the case runs a Codex CLI Bot: no model request',
    rest: ['NEW-SESSION-HANDOFF.mjs:44 (first stop) grow:430000 past the hard line does not move a CLI part on: the steward, note and handoff of a part on a local agent CLI (parts.js checkLocal, localAgentAsk, localAgentNote) are not in internal/agent custodian.go checkLocal (P3/G3)'],
  },
  'TURN-OUTCOMES': {
    file: 'cases/TURN-OUTCOMES.mjs', scope: 'full', frozen: 'cases/TURN-OUTCOMES.mjs', model: 'none',
    modelReason: 'the case runs a Claude Code CLI Bot: no model request',
    rest: ['TURN-OUTCOMES.mjs:82 (first stop) no interrupted outcome row: a Claude Code turn whose result arrives with a tool still open (claude-bot-timeline.js tool-result-missing, LOCAL_AGENT_INTERRUPTED, the late result and its diagnostics lines) is not in internal/cli (P3/G3)'],
  },
}

export const p46Suite = ['E7', 'E15', 'BOT-MANAGEMENT', 'E11', 'NEW-SESSION-HANDOFF', 'TURN-OUTCOMES']
