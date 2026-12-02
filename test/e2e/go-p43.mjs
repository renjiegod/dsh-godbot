// P4.3 on the Go host (the work board and workflows): the frozen board and
// workflow cases, each run whole from its unchanged file (scope "full") on
// `godbot serve --writable`. `rest` names what a case needs beyond P4.3 where it is
// known to stop there. WORKSPACE-CAPABILITIES keeps its G2 part in the G2 suite and
// BOT-FAILOVER-SECTIONS stays in the P4.1 suite; both use the board's endpoints.
export const goP43Cases = {
  'WORK-BOARD': { file: 'cases/WORK-BOARD.mjs', scope: 'full', frozen: 'cases/WORK-BOARD.mjs', model: 'none',
    modelReason: 'P4.3 compares the board receipts the case asserts, not the recorded prompts' },
  'WORK-BOARD-LIFECYCLE': { file: 'cases/WORK-BOARD-LIFECYCLE.mjs', scope: 'full', frozen: 'cases/WORK-BOARD-LIFECYCLE.mjs', model: 'none',
    modelReason: 'P4.3 compares the lifecycle the case asserts, not the recorded prompts' },
  'WORK-BOARD-DISCUSSION': { file: 'cases/WORK-BOARD-DISCUSSION.mjs', scope: 'full', frozen: 'cases/WORK-BOARD-DISCUSSION.mjs', model: 'none',
    modelReason: 'P4.3 compares the discussion the case asserts, not the recorded prompts' },
  'WORK-BOARD-MANAGEMENT': { file: 'cases/WORK-BOARD-MANAGEMENT.mjs', scope: 'full', frozen: 'cases/WORK-BOARD-MANAGEMENT.mjs', model: 'none',
    modelReason: 'P4.3 compares the board management the case asserts, not the recorded prompts' },
  'WORK-BOARD-COMMENT-CONTROLS': { file: 'cases/WORK-BOARD-COMMENT-CONTROLS.mjs', scope: 'full', frozen: 'cases/WORK-BOARD-COMMENT-CONTROLS.mjs', model: 'none',
    modelReason: 'P4.3 compares the comment runs the case asserts, not the recorded prompts' },
  'WORK-BOARD-TOOL-DETAILS': { file: 'cases/WORK-BOARD-TOOL-DETAILS.mjs', scope: 'full', frozen: 'cases/WORK-BOARD-TOOL-DETAILS.mjs', model: 'none',
    modelReason: 'the recorded delegation runs through a Codex CLI Bot and the Bot inbox (P3, P4.1)' },
  'WORK-BOARD-SCALE': { file: 'cases/WORK-BOARD-SCALE.mjs', scope: 'full', frozen: 'cases/WORK-BOARD-SCALE.mjs', model: 'none',
    modelReason: 'a timing case: the fixture model only gates the workers' },
  E2: { file: 'cases/E2.mjs', scope: 'full', frozen: 'cases/E2.mjs', model: 'none',
    modelReason: 'the recorded sessions read the tickets MCP connector (P6)' },
  E16: { file: 'cases/E16.mjs', scope: 'full', frozen: 'cases/E16.mjs', model: 'none',
    modelReason: 'P4.3 compares the workflow runs the case asserts, not the recorded prompts' },
}

export const goP43Suite = Object.keys(goP43Cases)
