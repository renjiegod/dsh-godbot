import assert from 'node:assert/strict'
import { test } from 'node:test'
import { backgroundRunning, botSessions, cardOrigin, conversationOfPart, conversationTitle, documentTitle, lastActivity, ownPartIds, sessionLabel, sessionMeta, shortList, useBotSessionRows, worksInBackground } from '../../src/client/team-ui/bot-sessions.js'

// The Codex Bot from the report as the host lists it: p4 current and running, p5 a
// busy-time part nobody talked in, p6 another one still running in the background with
// an earlier part of its own.
const bot = {
  id: 'p1', name: 'Codex', sessionId: 'p4', parts: ['p1', 'p2', 'p3'],
  openParts: [{ sessionId: 'p5', parts: [] }, { sessionId: 'p6', parts: ['p0'] }],
  partOrder: ['p1', 'p0', 'p2', 'p3', 'p4', 'p5', 'p6'],
}
const roster = {
  emptyParts: { p1: ['p5'] },
  partsRunning: { p4: true, p6: true },
  questions: { p3: { callId: 'c' } },
  partTitles: { p1: "what's your model name", p3: 'issues/2025 fix', p4: 'continue working on issues/2020' },
  newSessions: {},
}

test('every session of the chat is listed newest first, background chains included', () => {
  const entries = botSessions(bot, roster)
  assert.deepEqual(entries.map(entry => entry.id), ['p6', 'p4', 'p3', 'p2', 'p0', 'p1'], 'the empty busy-time part is left out')
  assert.deepEqual(entries.find(entry => entry.id === 'p4'), { id: 'p4', head: 'p4', parts: ['p4'], number: 5, current: true, background: false, running: true, waiting: false, title: 'continue working on issues/2020' })
  assert.equal(entries.find(entry => entry.id === 'p6').background, true)
  assert.equal(entries.find(entry => entry.id === 'p3').waiting, true)
  assert.equal(entries.find(entry => entry.id === 'p0').number, 2)
})

// The report: Godbot moved the chat on to a fresh part (eec) while the user read the
// first one (7ec). The host lists them as one conversation, so the list shows one session
// named after the first prompt, its ID stays the first part's, and it opens at eec.
test('a conversation Godbot moved on to a fresh part is one session with its first ID', () => {
  const moved = {
    id: 'bot', name: 'Codex', sessionId: 'eec', parts: ['old', '7ec'], partOrder: ['old', '7ec', 'eec'],
    conversations: [
      { id: '7ec', head: 'eec', parts: ['7ec', 'eec'], current: true },
      { id: 'old', head: 'old', parts: ['old'] },
    ],
  }
  const titles = { partTitles: { old: 'earlier chat', '7ec': 'integrate the work board', eec: 'is publish finished' }, partsRunning: { eec: true }, questions: { eec: { callId: 'c' } } }
  const entries = botSessions(moved, titles)
  assert.deepEqual(entries.map(({ id, head, number, current, running, waiting, title }) => [id, head, number, current, running, waiting, title]), [
    ['7ec', 'eec', 2, true, true, true, 'integrate the work board'],
    ['old', 'old', 1, false, false, false, 'earlier chat'],
  ])
  assert.equal(conversationOfPart(moved, 'eec').id, '7ec', 'the ID to copy is the conversation\'s')
  assert.equal(conversationOfPart(moved, '7ec').head, 'eec', 'any part opens the conversation at its head')
  assert.equal(conversationOfPart(moved, 'nowhere'), undefined)
  assert.equal(conversationTitle('eec', { bot: moved, roster: titles }), 'integrate the work board')
  const byId = { '7ec': { title: 'Release check', updatedAt: 100 }, eec: { title: 'Codex', updatedAt: 300 }, old: { updatedAt: 50 } }
  const rows = useBotSessionRows(moved, titles, select => select({ byId }))
  assert.deepEqual(rows.map(({ id, rowTitle, at }) => [id, rowTitle, at]), [['7ec', 'Release check', 300], ['old', undefined, 50]])
})

test('a session is named by its first prompt, else by its own title, else New session or its number', () => {
  const [p6, p4, p3, p2] = botSessions(bot, roster)
  assert.equal(sessionLabel(p4, { bot, roster }), 'continue working on issues/2020')
  assert.equal(sessionLabel(p3, { bot, roster, rowTitle: 'Codex' }), 'issues/2025 fix')
  assert.equal(sessionLabel(p2, { bot, roster, rowTitle: 'Codex' }), 'Session 3', 'a part titled by the Bot\'s name is numbered')
  assert.equal(sessionLabel(p6, { bot, roster, rowTitle: 'Release notes' }), 'Release notes')
  const fresh = { ...bot, sessionId: 'p7' }
  const [current] = botSessions(fresh, { ...roster, newSessions: { p1: 'empty' } })
  assert.equal(current.id, 'p7')
  assert.equal(sessionLabel(current, { bot: fresh, roster: { ...roster, newSessions: { p1: 'empty' } } }), 'New session')
})

test('a row says a question waits, a turn runs, or how long ago it was active', () => {
  const [p6, , p3, p2] = botSessions(bot, roster)
  assert.equal(sessionMeta(p3, 0).tone, 'wait')
  assert.equal(sessionMeta(p6, 0).tone, 'run')
  assert.equal(sessionMeta(p2, Date.now() - 5 * 60_000).tone, undefined)
  assert.notEqual(sessionMeta(p2, Date.now() - 5 * 60_000).text, '')
  assert.equal(sessionMeta(p2, undefined).text, '')
})

test('running rows come first, and the displayed timestamp orders each set of rows', () => {
  const byId = {
    p1: { title: 'Old chat', updatedAt: 200, createdAt: 10 },
    p2: { updatedAt: 100 },
    p3: { updatedAt: 100 },
    p4: { createdAt: 100 },
    p6: { updatedAt: 80 },
  }
  const selectRows = select => select({ byId })
  const rows = useBotSessionRows(bot, { ...roster, partsRunning: { ...roster.partsRunning, p3: true } }, selectRows)
  assert.deepEqual(rows.map(({ id, number, at }) => [id, number, at]), [
    ['p4', 5, 100], ['p6', 7, 80], ['p1', 1, 200], ['p3', 4, 100], ['p2', 3, 100], ['p0', 2, 0],
  ])
  assert.equal(rows[0].current, true)
  assert.equal(rows[2].rowTitle, 'Old chat')
  assert.equal(rows[3].waiting, true)
  const idle = useBotSessionRows(bot, { ...roster, partsRunning: {} }, selectRows)
  assert.deepEqual(idle.map(row => row.id), ['p1', 'p4', 'p3', 'p2', 'p6', 'p0'])
})

// The report: the current part's turn ended while its CLI waits on a background task
// (p4), and p6 runs beside it. The session list marks both Running, so the sidebar
// counts both, not only the one beside it.
test('a part whose turn ended while its background work goes on runs in the background', () => {
  const turns = { p6: 100 }
  assert.equal(worksInBackground(roster, turns, 'p4'), true, 'no turn runs in p4, yet it works')
  assert.equal(worksInBackground(roster, turns, 'p6'), false, 'a turn runs in p6')
  assert.equal(worksInBackground(roster, turns, 'p2'), false, 'p2 does not work at all')
  assert.equal(backgroundRunning(bot, roster, turns), 2, 'p6 beside it and p4 itself')
  assert.equal(botSessions(bot, roster).filter(entry => entry.running).length, 2, 'the same two the session list marks Running')
  // A turn running in the current part is DSH's to show; only the part beside it counts.
  assert.equal(backgroundRunning(bot, roster, { p4: 200, p6: 100 }), 1)
  assert.equal(backgroundRunning(bot, { ...roster, partsRunning: { p6: true } }, { p6: 100 }), 1)
  assert.equal(backgroundRunning(bot, { ...roster, partsRunning: {} }, {}), 0)
  // An older host with no partsRunning reads as nothing running; with no turns, a part
  // that runs may run a turn, so only the parts beside the current one count.
  assert.equal(backgroundRunning(bot, { ...roster, partsRunning: undefined }, undefined), 0)
  assert.equal(worksInBackground(roster, undefined, 'p4'), false)
  assert.equal(backgroundRunning(bot, roster, undefined), 1)
})

test('a short list keeps the current, running and waiting sessions, then the newest', () => {
  const entries = botSessions(bot, roster)
  assert.deepEqual(shortList(entries, 3).map(entry => entry.id), ['p6', 'p4', 'p3'])
  assert.deepEqual(shortList(entries, 4).map(entry => entry.id), ['p6', 'p4', 'p3', 'p2'])
  const quiet = botSessions(bot, { ...roster, partsRunning: {}, questions: {} })
  assert.deepEqual(shortList(quiet, 2).map(entry => entry.id), ['p6', 'p4'])
  const old = botSessions({ ...bot, sessionId: 'p0', parts: ['p1', 'p2', 'p3', 'p4'], openParts: [{ sessionId: 'p6', parts: [] }] }, { ...roster, partsRunning: {}, questions: {} })
  assert.deepEqual(shortList(old, 2).map(entry => entry.id), ['p6', 'p0'], 'the current session stays in even when it is old')
})

test('a Bot is as recent as its latest session, whichever one is open', () => {
  assert.deepEqual(ownPartIds(bot), ['p4', 'p5', 'p6', 'p1', 'p2', 'p3', 'p0'])
  const stamps = { p1: 100, p2: 200, p3: 300, p4: 900, p5: 400, p6: 700, p0: 50 }
  assert.equal(lastActivity(bot, stamps), 900)
  // Opening the oldest session makes it current; the Bot is no less recent for it.
  const opened = { ...bot, sessionId: 'p1', parts: ['p2', 'p3'], openParts: [...bot.openParts, { sessionId: 'p4', parts: [] }] }
  assert.equal(lastActivity(opened, stamps), 900)
  assert.equal(lastActivity({ id: 'new', createdAt: 42 }, {}), 42, 'a Bot with no session activity yet sorts by when it was made')
})

test('conversationTitle resolves bot prompts, room topics, and empty states', () => {
  // Before roster loads, avoid flashing a placeholder or duplicate pill label
  assert.equal(conversationTitle('p4', { roster: { ready: false }, title: 'Codex' }), '')
  // Bot with first prompt
  assert.equal(conversationTitle('p4', { bot, roster }), 'continue working on issues/2020')
  // Bot without prompt returns numbered session
  assert.equal(conversationTitle('p2', { bot, roster }), 'Session 3')
  // Bot with empty new session returns New session
  const fresh = { ...bot, sessionId: 'p7' }
  assert.equal(conversationTitle('p7', { bot: fresh, roster: { ...roster, newSessions: { p1: 'empty' } } }), 'New session')
  // Bot with explicit DSH title distinct from bot name
  assert.equal(conversationTitle('p2', { bot, roster, title: 'Custom session title' }), 'Custom session title')
  // Room with custom topic
  const room = { id: 'r1', name: 'Design' }
  assert.equal(conversationTitle('r1', { room, title: 'Release Sprint' }), 'Release Sprint')
  // Room matching group name returns empty so pill isn't duplicated
  assert.equal(conversationTitle('r1', { room, title: 'Design' }), '')
  assert.equal(conversationTitle('r1', { room, title: '' }), '')
  // Standalone chat session puts its title in the pill itself
  assert.equal(conversationTitle('chat1', { title: 'Bug Investigation' }), '')
  assert.equal(conversationTitle('chat2', {}), '')
})

test('documentTitle formats browser titles for goals, bots, rooms, and standalone chats', () => {
  assert.equal(documentTitle({ ready: false, name: 'Codex', title: 'Ignored' }), '')
  assert.equal(documentTitle({ ready: true, showGoal: true, goalTitle: 'Ship v1', name: 'Launch' }), 'Ship v1 · Launch')
  assert.equal(documentTitle({ ready: true, conversationTitle: 'issues/2020', name: 'Codex' }), 'issues/2020 · Codex')
  assert.equal(documentTitle({ ready: true, conversationTitle: '', name: 'Design', title: 'Design' }), 'Design')
  assert.equal(documentTitle({ ready: true, conversationTitle: '', name: '', title: 'Bug Investigation' }), 'Bug Investigation')
  assert.equal(documentTitle({ ready: true, conversationTitle: '', name: '', title: '' }), 'New chat')
})

// The report: a background conversation (bg1, moved on to bg2) asked for a key while the
// user read another one (cur). The card waits in whichever conversation is on screen, so
// it says which one asked and opens it there; the asking one shows it with no word.
test('a docked card names the conversation that asked for it, unless that one is on screen', () => {
  const asking = {
    id: 'bot', name: 'Claude', sessionId: 'cur', parts: ['old'], partOrder: ['old', 'cur', 'bg1', 'bg2'],
    openParts: [{ sessionId: 'bg2', parts: ['bg1'] }],
    conversations: [
      { id: 'cur', head: 'cur', parts: ['cur'], current: true },
      { id: 'bg1', head: 'bg2', parts: ['bg1', 'bg2'], background: true },
      { id: 'old', head: 'old', parts: ['old'] },
    ],
  }
  const titles = { newSessions: {}, partTitles: { bg1: 'GB-95 local release' } }
  assert.deepEqual(cardOrigin(asking, titles, 'bg1', 'cur'), { head: 'bg2', title: 'GB-95 local release' }, 'an earlier part names its conversation, opened at its head')
  assert.deepEqual(cardOrigin(asking, titles, 'bg2', 'cur'), { head: 'bg2', title: 'GB-95 local release' })
  assert.equal(cardOrigin(asking, titles, 'bg1', 'bg2'), undefined, 'on screen in the conversation that asked')
  assert.equal(cardOrigin(asking, titles, 'cur', 'cur'), undefined)
  assert.deepEqual(cardOrigin(asking, titles, 'old', 'cur'), { closed: true }, 'a closed conversation cannot be opened from the card')
  assert.deepEqual(cardOrigin(asking, titles, 'gone', 'cur'), { closed: true })
  assert.equal(cardOrigin(asking, titles, undefined, 'cur'), undefined, 'a card kept before cards named their part')
  assert.equal(cardOrigin({ ...asking, conversations: undefined }, titles, 'bg1', 'cur'), undefined, 'a host that groups no conversations')
})
