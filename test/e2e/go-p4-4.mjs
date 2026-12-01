// Plan step P4.4 on the Go host (scripts/e2e.mjs --host go --suite p4-4): the one
// scheduler (conversation schedules, routines, GitHub event polls), webhooks and the
// automation API. Every case runs its frozen file unchanged (scope "full"); `rest`
// names, file:line, where a frozen file still stops on the Go host and the step that
// owns what it needs there (docs/go-rewrite/p4-4-schedule.md).
export const p44Cases = {
  'CONVERSATION-SCHEDULES': {
    file: 'cases/CONVERSATION-SCHEDULES.mjs', scope: 'full', frozen: 'cases/CONVERSATION-SCHEDULES.mjs', model: 'none',
    modelReason: 'the recorded sessions hold a group chat (P4.1)',
    rest: ['CONVERSATION-SCHEDULES.mjs:25 (first stop) create-room: group chats are P4.1; on this branch merged with go-p4-1-groups the whole file passes'],
  },
  E14: {
    file: 'cases/E14.mjs', scope: 'full', frozen: 'cases/E14.mjs', model: 'none',
    modelReason: 'the recorded sessions include a group chat (P4.1) and a routine\'s Bot task (P4.3)',
    rest: ['E14.mjs:16 (first stop, after full-team-routines.mjs passes) create-room: group chats are P4.1',
      'E14.mjs:64 (first stop with P4.1 merged) Run now: the routine assigns a Bot task, and task runs are the work board step (P4.3)'],
  },
  E6: {
    file: 'cases/E6.mjs', scope: 'full', frozen: 'cases/E6.mjs', model: 'none',
    modelReason: 'the recorded sessions review the webhook\'s Bot task (P4.3)',
    rest: ['E6.mjs:32 (first stop) a signed delivery answers 503: it starts a Bot task run, and task runs are P4.3',
      'E6.mjs:36-42 inspect and the crash probe need those runs; E6.mjs:79 is E4\'s journey (MCP connectors, task review)'],
  },
  E5: {
    file: 'cases/E5.mjs', scope: 'full', frozen: 'cases/E5.mjs', model: 'none',
    modelReason: 'the recorded sessions work the CLI\'s Bot tasks (P4.3)',
    rest: ['E5.mjs:13 → receipt-probe.mjs:20 (first stop) `godbot run` answers 503 before any commit: Bot task runs are P4.3, so the commit gate never fires'],
  },
  E4: {
    file: 'cases/E4.mjs', scope: 'full', frozen: 'cases/E4.mjs', model: 'none',
    modelReason: 'the recorded sessions read the tickets MCP connector (P4) for a Bot task (P4.3)',
    rest: ['E4.mjs:11 → tickets.mjs:84 (first stop) connector-add: the MCP connector client is a later P4 step; the journey then needs Bot task runs (P4.3)'],
  },
}

export const p44Suite = Object.keys(p44Cases)
