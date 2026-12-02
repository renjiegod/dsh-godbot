// Plan P4 item 5 on the Go host (scripts/e2e.mjs --host go --case <id>): the
// godbot command line (run, wait, inspect, export, mcp) and the workspace backup.
// Each frozen case runs its file unchanged (scope "full"), with the Go build's
// command where the JS install kept bin/godbot.mjs (test/e2e/go-host.mjs). `rest`
// names where a frozen file stops on the Go host, file:line, and the step that
// owns it (docs/go-rewrite/commands.md §4). E8-WORKSPACE (scope "p4.5") runs E8
// without its Bot assignment, the part of the frozen case this step owns.
export const p45Cases = {
  E4: {
    file: 'cases/E4.mjs', scope: 'full', frozen: 'cases/E4.mjs', model: 'none',
    modelReason: 'the recorded reviewer session is an automation task reviewed through the tickets MCP connector (P4)',
  },
  'E4-FULL': {
    file: 'cases/E4-FULL.mjs', scope: 'full', frozen: 'cases/E4-FULL.mjs', model: 'none',
    modelReason: 'the recorded sessions are automation tasks through the tickets MCP connector (P4)',
    rest: ['E4-FULL.mjs:64 (first stop) `godbot run` with a grant bound to a Bot answers 503: full-team CI runs (full-team-runs.js, automation.fullReview, the board\'s run cards) are not on the Go host yet',
      'E4-FULL.mjs:121-165 group-bound runs need the round and ledger receipts of those runs'],
  },
  E5: {
    file: 'cases/E5.mjs', scope: 'full', frozen: 'cases/E5.mjs', model: 'none',
    modelReason: "the recorded crash session is an automation task's (P4)",

  },
  E6: {
    file: 'cases/E6.mjs', scope: 'full', frozen: 'cases/E6.mjs', model: 'none',
    modelReason: 'the recorded sessions are webhook-started automation tasks (P4.4)',

  },
  E8: {
    file: 'cases/E8.mjs', scope: 'full', frozen: 'cases/E8.mjs', model: 'none',
    modelReason: 'the recorded worker session is an assigned task (P4 tasks)',
  },
  'E8-WORKSPACE': {
    file: 'go/E8.mjs', scope: 'p4.5', frozen: 'cases/E8.mjs', model: 'none',
    modelReason: 'E8 without its Bot assignment: the worker answers in its own chat',
    rest: ['E8.mjs:18-21 the Bot assignment and its evidence through task.create (P4 tasks)'],
  },
  E10: {
    file: 'cases/E10.mjs', scope: 'full', frozen: 'cases/E10.mjs', model: 'none',
    modelReason: 'the Bot browser through the model (P4, P6)',
    rest: ['E10.mjs:204 (first stop) the dsh-godbot-browser:1 Docker image is not built on this machine (environment); the case uses no command line: the Bot browser, takeover and container providers are P4 and P6'],
  },
  E11: {
    file: 'cases/E11.mjs', scope: 'full', frozen: 'cases/E11.mjs', model: 'none',
    modelReason: 'shared workspace members through the tickets MCP connector (P4.6)',
    rest: ['E11.mjs:34 (first stop) the 多人共享与审计 invitation on the task board page: shared workspaces and members (automation.people.*, P4.6)',
      'E11.mjs:35-160 member sharing, invitations and the shared export route (P4.6)'],
  },
  E17: {
    file: 'cases/E17.mjs', scope: 'full', frozen: 'cases/E17.mjs', model: 'none',
    modelReason: 'the recorded sessions are workflow runs (P4.3, P4.4)',

  },
  'WORKSPACE-CAPABILITIES': {
    file: 'cases/WORKSPACE-CAPABILITIES.mjs', scope: 'full', frozen: 'cases/WORKSPACE-CAPABILITIES.mjs', model: 'none',
    modelReason: 'business components, the Bot browser and execution policies (P4)',
    rest: ['WORKSPACE-CAPABILITIES.mjs:333 → :95 (first stop) configureCard: 保存草稿 stays disabled, business components (components.*) are not on the Go host yet',
      'WORKSPACE-CAPABILITIES.mjs:334-356 browser, governance policies and remote agents (P4)'],
  },
}
