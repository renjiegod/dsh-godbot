// Plan P4 item 5 on the Go host (scripts/e2e.mjs --host go --case <id>): the
// godbot command line (run, wait, inspect, export, mcp) and the workspace backup.
// Each frozen case runs its file unchanged (scope "full"), with the Go build's
// command where the JS install kept bin/godbot.mjs (test/e2e/go-host.mjs). `rest`
// names where a frozen file stops on the Go host, file:line, and the step that
// owns it (docs/go-rewrite/commands.md §4). E8-WORKSPACE (scope "p4.5") runs E8
// without its Bot assignment, the part of the frozen case this step owns.
const board = 'automation-client.mjs:25 → native-ui.mjs:40 openTaskBoard: the task board settings page ("分配任务") and its CI credentials (P4.3, P4.4)'
const tickets = 'tickets.mjs:84 connector-add: the MCP connector client (P4, P6)'
const cli = 'the godbot command line these cases then use is in place (internal/runs, compared with bin/godbot.mjs); the /runs automation API, CI grants and tasks it calls are P4.4 and the P4 tasks'
export const p45Cases = {
  E4: {
    file: 'cases/E4.mjs', scope: 'full', frozen: 'cases/E4.mjs', model: 'none',
    modelReason: 'the recorded reviewer session is an automation task reviewed through the tickets MCP connector (P4)',
    rest: ['E4.mjs:11 (first stop) ticketEnvironment → ' + tickets, 'E4.mjs:15-76 ciTeam, run/wait/export: ' + cli],
  },
  'E4-FULL': {
    file: 'cases/E4-FULL.mjs', scope: 'full', frozen: 'cases/E4-FULL.mjs', model: 'none',
    modelReason: 'the recorded sessions are automation tasks through the tickets MCP connector (P4)',
    rest: ['E4-FULL.mjs:9 (first stop) ticketEnvironment → ' + tickets, 'E4-FULL.mjs:60-170 run/inspect/wait: ' + cli],
  },
  E5: {
    file: 'cases/E5.mjs', scope: 'full', frozen: 'cases/E5.mjs', model: 'none',
    modelReason: "the recorded crash session is an automation task's (P4)",
    rest: ['E5.mjs:10 (first stop) ciTeam → ' + board, 'E5.mjs:11-64 run/wait across a SIGKILL: ' + cli],
  },
  E6: {
    file: 'cases/E6.mjs', scope: 'full', frozen: 'cases/E6.mjs', model: 'none',
    modelReason: 'the recorded sessions are webhook-started automation tasks (P4.4)',
    rest: ['E6.mjs:12 (first stop) ciTeam → ' + board, 'E6.mjs:13-80 webhooks and inspect: ' + cli],
  },
  E8: {
    file: 'cases/E8.mjs', scope: 'full', frozen: 'cases/E8.mjs', model: 'none',
    modelReason: 'the recorded worker session is an assigned task (P4 tasks)',
    rest: ['E8.mjs:18 (first stop) dispatch task.create: the owner task API (P4 tasks); E8-WORKSPACE runs the backup, restore and rollback that follow'],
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
    rest: ['E11.mjs:34 (first stop, with P6 connectors and the task board merged) 创建个人邀请: automation.people.invite answers that shared workspaces are not available; members, invitations, the /share/ site and OIDC are P4.6 (not done)',
      'E11.mjs:79 task.create and the reported task the shared review answers (P4 tasks)'],
  },
  E17: {
    file: 'cases/E17.mjs', scope: 'full', frozen: 'cases/E17.mjs', model: 'none',
    modelReason: 'the recorded sessions are workflow runs (P4.3, P4.4)',
    rest: ['E17.mjs:79 (first stop) ciTeam → ' + board, 'E17.mjs:80-136 routines, workflow runs, run --workflow and the MCP run_workflow: ' + cli],
  },
  'WORKSPACE-CAPABILITIES': {
    file: 'cases/WORKSPACE-CAPABILITIES.mjs', scope: 'full', frozen: 'cases/WORKSPACE-CAPABILITIES.mjs', model: 'none',
    modelReason: 'business components, the Bot browser and execution policies (P4)',
    rest: ['WORKSPACE-CAPABILITIES.mjs:331 (first stop) ciTeam → ' + board, 'WORKSPACE-CAPABILITIES.mjs:332-356 components, browser, policies and remote agents (P4)'],
  },
}
