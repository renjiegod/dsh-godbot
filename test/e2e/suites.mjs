// The scenarios each e2e suite runs (scripts/e2e.mjs). A release candidate must
// pass the whole release suite: scripts/release-candidate.mjs checks a report
// against this list before it vouches for the archive.
export const release = [
  'WORK-BOARD', 'WORK-BOARD-LIFECYCLE', 'WORK-BOARD-DISCUSSION', 'WORK-BOARD-MANAGEMENT', 'WORK-BOARD-COMMENT-CONTROLS', 'WORK-BOARD-TOOL-DETAILS',
  'WORKSPACE-CAPABILITIES', 'BOT-MANAGEMENT', 'BOT-SKILLS', 'BOT-FAILOVER-SECTIONS', 'COMMAND-QUIET', 'NEW-SESSION', 'DRAFT-ATTACHMENTS',
  'BACKGROUND-REPLY', 'BOT-MESSAGE-ROUTING', 'BOT-HANDOFF-ROUTING', 'BOT-CONVERSATION-REFERENCE', 'BOT-DELIVERY-INBOX', 'CONVERSATION-TOOLS', 'CONVERSATION-SCHEDULES', 'DELEGATED-TOOL-DETAILS', 'E0', 'E1', 'E2', 'E4', 'E4-FULL', 'E5',
  'E8', 'E12', 'UPGRADE-PREVIOUS', 'E13', 'E15', 'E16', 'E17', 'LOCAL-SIGNIN', 'UPDATE', 'PHONE', 'PHONE-PAGES', 'REMOTE-COMPUTERS',
  'BUNDLED-COMPUTER-HOST', 'TURN-OUTCOMES', 'BOT-USER-FOLLOWUP', 'BOT-RESTART-RESUME', 'NEW-SESSION-HANDOFF', 'SANDBOX-ACCOUNT-SWITCH', 'BOT-GOALS', 'AGENT-MODEL-OPTIONS',
  // Added for gate G2 of the Go rewrite (1.0): steering a model-routed private chat.
  'G2-STEER',
]

export const all = [
  'WORK-BOARD-COMPARE',
  'WORK-BOARD-SCALE',
  'WORK-BOARD', 'WORK-BOARD-LIFECYCLE', 'WORK-BOARD-DISCUSSION', 'WORK-BOARD-MANAGEMENT', 'WORK-BOARD-COMMENT-CONTROLS', 'WORK-BOARD-TOOL-DETAILS',
  'WORKSPACE-CAPABILITIES', 'BOT-MANAGEMENT', 'BOT-SKILLS', 'BOT-FAILOVER-SECTIONS', 'COMMAND-QUIET', 'NEW-SESSION', 'DRAFT-ATTACHMENTS',
  'BACKGROUND-REPLY', 'BOT-MESSAGE-ROUTING', 'BOT-HANDOFF-ROUTING', 'BOT-CONVERSATION-REFERENCE', 'BOT-DELIVERY-INBOX', 'CONVERSATION-TOOLS', 'CONVERSATION-SCHEDULES', 'DELEGATED-TOOL-DETAILS', 'LOCAL-SIGNIN',
  ...Array.from({ length: 18 }, (_, i) => 'E' + i).filter(id => id !== 'E3').flatMap(id => id === 'E4' ? [id, 'E4-FULL'] : [id]),
  'UPGRADE-PREVIOUS', 'UPDATE', 'PHONE', 'PHONE-PAGES', 'REMOTE-COMPUTERS', 'BUNDLED-COMPUTER-HOST', 'TURN-OUTCOMES', 'BOT-USER-FOLLOWUP', 'BOT-RESTART-RESUME', 'NEW-SESSION-HANDOFF', 'SANDBOX-ACCOUNT-SWITCH', 'BOT-GOALS',
  'AGENT-MODEL-OPTIONS', 'G2-STEER', 'MIGRATE-TO-GO', 'MIGRATION-PREVIEW',
]

export const connectorCases = ['L-CLAUDE', 'L-CODEX']
export const routineFiles = { 'L-TEAM-ROUTINES': 'live-team-routines.mjs', 'L-BOT-WORKFLOW': 'live-bot-workflow.mjs' }
export const androidCases = ['PHONE-ANDROID', 'PHONE-TOOLS', 'PHONE-MEMBER-WORK', 'PHONE-AUTOMATION', 'PHONE-BOT-GOALS', 'PHONE-MODEL-OPTIONS', 'PHONE-WORK-BOARD', 'PHONE-WORK-BOARD-LIFECYCLE', 'PHONE-WORK-BOARD-MANAGEMENT', 'PHONE-WORK-BOARD-SCALE', 'PHONE-WORK-BOARD-DISCUSSION', 'PHONE-BOT-DELIVERIES']
export const live = [...connectorCases, ...Object.keys(routineFiles), 'L-SANDBOX', 'SANDBOX-SETUP']
export const suites = { release, all, 'live-connectors': connectorCases, 'live-routines': Object.keys(routineFiles) }

// Cases that cannot run without a godbot-relay binary (GODBOT_RELAY_BIN).
export const needsRelay = id => id.startsWith('PHONE') || id === 'REMOTE-COMPUTERS' || id === 'BUNDLED-COMPUTER-HOST'

// The release cases that take longest (about 30-115 s each on an M-series Mac in
// 0.2.60), longest first. When cases run side by side (scripts/e2e.mjs --jobs)
// these start first, so none of them starts last and stretches the run; the rest
// keep the suite order.
export const longestFirst = ['UPDATE', 'WORK-BOARD', 'NEW-SESSION', 'BACKGROUND-REPLY', 'E13', 'BOT-FAILOVER-SECTIONS', 'WORKSPACE-CAPABILITIES', 'E0', 'E12', 'E1']

// Suites whose cases may run side by side: every case is its own Host (its own
// directory, DSH home, port, model fixture and browser context). The live suites
// share real accounts and devices and run one case at a time.
export const sideBySide = new Set(['release', 'all'])
