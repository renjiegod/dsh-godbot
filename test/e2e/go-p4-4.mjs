// Plan step P4.4 on the Go host (scripts/e2e.mjs --host go --suite p4-4): the one
// scheduler (conversation schedules, routines, GitHub event polls), webhooks and the
// automation API. Every case runs its frozen file unchanged (scope "full"); `rest`
// names, file:line, where a frozen file still stops on the Go host and the step that
// owns what it needs there (docs/go-rewrite/p4-4-schedule.md).
export const p44Cases = {
  'CONVERSATION-SCHEDULES': {
    file: 'cases/CONVERSATION-SCHEDULES.mjs', scope: 'full', frozen: 'cases/CONVERSATION-SCHEDULES.mjs', model: 'none',
    modelReason: 'the recorded sessions hold a group chat (P4.1)',
    rest: ['CONVERSATION-SCHEDULES.mjs:25 (first stop) create-room: group chats are P4.1'],
  },
  E14: {
    file: 'cases/E14.mjs', scope: 'full', frozen: 'cases/E14.mjs', model: 'none',
    modelReason: 'the recorded sessions include a group chat (P4.1) and a routine\'s Bot task (P4.3)',
    rest: ['E14.mjs:17 (first stop, after full-team-routines.mjs passes) create-room: group chats are P4.1',
      'E14.mjs:64-84 the routine\'s manual and scheduled runs assign Bot tasks (P4.3 task runs)'],
  },
  E6: {
    file: 'cases/E6.mjs', scope: 'full', frozen: 'cases/E6.mjs', model: 'none',
    modelReason: 'the recorded sessions review the webhook\'s Bot task (P4.3)',
    rest: [],
  },
  E5: {
    file: 'cases/E5.mjs', scope: 'full', frozen: 'cases/E5.mjs', model: 'none',
    modelReason: 'the recorded sessions work the CLI\'s Bot tasks (P4.3)',
    rest: [],
  },
  E4: {
    file: 'cases/E4.mjs', scope: 'full', frozen: 'cases/E4.mjs', model: 'none',
    modelReason: 'the recorded sessions read the tickets MCP connector (P4) for a Bot task (P4.3)',
    rest: [],
  },
}

export const p44Suite = Object.keys(p44Cases)
