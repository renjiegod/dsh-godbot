import assert from 'node:assert/strict'
import test from 'node:test'
import { createElement as h } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { QueueDock } from '../../src/client/team-ui/queue-dock.js'
import { createSource, EMPTY_ROSTER, indexRoster } from '../../src/client/team-ui/sources.js'
import {
  approvalsFor,
  bytesToBase64,
  composerMode,
  composerTarget,
  createDraftStore,
  draftEmpty,
  enterSends,
  isRunning,
  MAX_STAGE_BYTES,
  mentionMenu,
  mentionPattern,
  mentionRuns,
  menuKey,
  queueProjection,
  scaledSize,
  sendPayload,
  settleSubmissions,
  goalInvocation,
  goalSurface,
  slashMenu,
  submission,
  triggerAt,
} from '../src/shell/composer-model.js'
import { createLiveSession } from '../src/shell/live-session.js'
import { createStandaloneContext, createStoreHook } from '../src/shell/cordis-shim.js'
import { ReadOnlyComposer, WritableComposer } from '../src/shell/Composer.js'
import { SessionView, streamLanded } from '../src/shell/SessionView.js'
import { matchesSessionMessage } from '../src/shell/session-helpers.js'

const team = (extra = {}) => ({
  ...indexRoster({
    revision: 3,
    mainBotId: 'bot-lead',
    mainBotIds: ['bot-lead'],
    bots: [
      { id: 'bot-lead', name: 'Lead', sessionId: 'bot-lead', model: 'deepseek-official/deepseek-flash' },
      { id: 'bot-helper', name: 'Helper', role: 'Reviews changes', sessionId: 'bot-helper', model: 'deepseek-official/deepseek-flash' },
    ],
    rooms: [{ id: 'room-1', name: 'Crew', sessionId: 'room-1', members: ['bot-lead', 'bot-helper'] }],
    agents: [],
    questions: {},
    prefs: {},
  }),
  readOnly: null,
  ...extra,
})

const botTarget = { kind: 'bot', botId: 'bot-lead', sessionId: 'bot-lead', activePartId: 'bot-lead', isArchivedPart: false }

test('composerMode keeps the read-only badge on a read-only host and writes on a writable one', () => {
  assert.equal(composerMode(EMPTY_ROSTER, botTarget), 'none')
  assert.equal(composerMode(team({ readOnly: 'This Godbot workspace is open read-only.' }), botTarget), 'read-only')
  assert.equal(composerMode(team(), botTarget), 'writable')
  assert.equal(composerMode(team(), { ...botTarget, sessionId: 'part-old', isArchivedPart: true }), 'archived')
  assert.equal(composerMode(team(), { kind: 'agent', agentId: 'a1', sessionId: 's1' }), 'agent')
  assert.equal(composerMode(team(), { kind: 'room', roomId: 'room-1', sessionId: 'room-1' }), 'writable')
  assert.deepEqual(composerTarget(botTarget), { kind: 'bot', sessionId: 'bot-lead', botId: 'bot-lead', ownerId: 'bot-lead' })
  assert.deepEqual(composerTarget({ kind: 'room', roomId: 'room-1', sessionId: 'room-1' }), { kind: 'room', sessionId: 'room-1', roomId: 'room-1', ownerId: 'room-1' })
})

test('isRunning and approvalsFor read the host\'s live state for one conversation', () => {
  const target = composerTarget(botTarget)
  assert.equal(isRunning(team(), {}, target), false)
  assert.equal(isRunning(team({ partsRunning: { earlier: true } }), { turns: { earlier: 4 } }, target), false)
  assert.equal(isRunning(team({ partsRunning: { 'bot-lead': true } }), {}, target), true)
  assert.equal(isRunning(team(), { turns: { 'bot-lead': 1 } }, target), true)
  const room = composerTarget({ kind: 'room', roomId: 'room-1', sessionId: 'room-1' })
  assert.equal(isRunning(team(), { rooms: { 'room-1': [] } }, room), false)
  assert.equal(isRunning(team(), { rooms: { 'room-1': [{ botId: 'bot-lead' }] } }, room), true)

  const work = {
    approvals: [
      { id: 'a1', sessionId: 'bot-lead', botId: 'bot-lead', tool: 'bash' },
      { id: 'a2', sessionId: 'bot-helper', botId: 'bot-helper', tool: 'bash' },
      { id: 'a3', sessionId: 'room-member', botId: 'bot-lead', roomId: 'room-1', tool: 'write' },
    ],
  }
  assert.deepEqual(approvalsFor(work, target).map(entry => entry.id), ['a1'])
  assert.deepEqual(approvalsFor(work, room).map(entry => entry.id), ['a3'])
  assert.deepEqual(approvalsFor({}, target), [])
})

test('a message feed event stays with the part that produced it', () => {
  const target = { ...botTarget, sessionId: 'new' }
  assert.equal(matchesSessionMessage(target, { botId: target.botId, sessionId: 'earlier' }), false)
  assert.equal(matchesSessionMessage(target, { botId: target.botId, sessionId: 'new' }), true)
  assert.equal(matchesSessionMessage(target, { botId: target.botId }), true)
  assert.equal(matchesSessionMessage({ sessionId: 'room' }, {}), false)
})

test('the draft store keeps one draft per conversation and forgets empty ones', () => {
  const drafts = createDraftStore()
  let notified = 0
  const off = drafts.subscribe(() => { notified += 1 })
  assert.equal(draftEmpty(drafts.get('a')), true)
  drafts.set('a', { text: 'Hello' })
  drafts.set('a', prev => ({ images: [...prev.images, { key: 'img-1' }] }))
  drafts.set('b', { text: 'Other' })
  assert.deepEqual(drafts.get('a'), { text: 'Hello', images: [{ key: 'img-1' }] })
  assert.equal(drafts.get('b').text, 'Other')
  drafts.set('b', { text: '' })
  assert.equal(drafts.get('b').text, '')
  drafts.clear('a')
  assert.equal(draftEmpty(drafts.get('a')), true)
  off()
  drafts.set('a', { text: 'late' })
  assert.equal(notified, 5)
})

test('triggerAt finds an "@" being typed and a draft that is only a "/command"', () => {
  assert.deepEqual(triggerAt('Ask @He', 'Ask @He'), { trigger: '@', query: 'He', length: 3 })
  assert.deepEqual(triggerAt('@', '@'), { trigger: '@', query: '', length: 1 })
  assert.equal(triggerAt('mail me@ex', 'mail me@ex'), null)
  assert.equal(triggerAt('Ask @Helper ', 'Ask @Helper '), null)
  assert.deepEqual(triggerAt('/sch', '/sch'), { trigger: '/', query: 'sch' })
  assert.equal(triggerAt('/side what', '/side what'), null)
  assert.equal(triggerAt('say /side', 'say /side'), null)
})

test('the "@" menu offers the other Bots, and a group adds Everyone', () => {
  const roster = team()
  const rows = mentionMenu(roster, 'bot-lead', '')
  assert.deepEqual(rows.map(row => [row.label, row.insert]), [['Helper', '@Helper ']])
  assert.equal(rows[0].description, 'Reviews changes')
  assert.deepEqual(mentionMenu(roster, 'bot-lead', 'zz'), [])
  const room = mentionMenu(roster, 'room-1', '')
  assert.deepEqual(room.map(row => row.key), ['bot:bot-lead', 'bot:bot-helper', 'everyone'])
})

test('the "/" menu lists Godbot\'s own actions for the conversation', () => {
  const roster = createSource(team())
  const opened = []
  const actions = {
    openSettings: (page, focus) => opened.push(['settings', page, focus]),
    composeGoal: roomId => opened.push(['goal', roomId]),
  }
  const rows = slashMenu({ roster, actions, sessionId: 'bot-lead', query: '' })
  // The Bot conversation's goal leads; picking it puts the goal command in the composer.
  assert.deepEqual(rows.map(row => row.label), ['Goal', '/side', '/scheduled-task'])
  assert.equal(rows[0].command, 'goal')
  assert.equal(rows[1].insert, '/side ')
  rows[2].run()
  assert.deepEqual(opened.at(-1), ['settings', 'schedules', 'bot:bot-lead'])
  assert.deepEqual(slashMenu({ roster, actions, sessionId: 'bot-lead', query: 'sc' }).map(row => row.label), ['/scheduled-task'])
  assert.deepEqual(slashMenu({ roster, actions, sessionId: 'bot-lead', query: 'go' }).map(row => row.label), ['Goal'])
  const room = slashMenu({ roster, actions, sessionId: 'room-1', query: '' })
  assert.deepEqual(room.map(row => row.label), ['/scheduled-task', '/goal'])
  room[1].run()
  assert.deepEqual(opened.at(-1), ['goal', 'room-1'])
})

test('a typed /goal in a Bot conversation is the goal command', () => {
  assert.equal(goalInvocation('/goal Ship the fixture'), 'Ship the fixture')
  assert.equal(goalInvocation('/goal'), '')
  assert.equal(goalInvocation('  /goal pause '), 'pause')
  assert.equal(goalInvocation('/goals'), null)
  assert.equal(goalInvocation('please /goal x'), null)
  assert.equal(goalSurface({ byId: { b: {} }, roomsById: {} }, 'b'), true)
  assert.equal(goalSurface({ byId: {}, roomsById: { r: {} } }, 'r'), false)
})

test('menu and Enter keys follow the composer rules', () => {
  const key = (k, extra = {}) => ({ key: k, shiftKey: false, altKey: false, ctrlKey: false, metaKey: false, isComposing: false, keyCode: 0, ...extra })
  assert.equal(menuKey(key('ArrowDown'), 2), 'next')
  assert.equal(menuKey(key('ArrowUp'), 2), 'previous')
  assert.equal(menuKey(key('Enter'), 2), 'pick')
  assert.equal(menuKey(key('Tab'), 2), 'pick')
  assert.equal(menuKey(key('Escape'), 0), 'dismiss')
  assert.equal(menuKey(key('Enter'), 0), null)
  assert.equal(menuKey(key('Enter', { isComposing: true }), 2), null)
  assert.equal(enterSends(key('Enter'), {}), true)
  assert.equal(enterSends(key('Enter', { shiftKey: true }), {}), false)
  assert.equal(enterSends(key('Enter', { keyCode: 229 }), {}), false)
  assert.equal(enterSends(key('Enter'), { enterToSend: false }), false)
})

test('submission turns a draft into a send, a side question or nothing', () => {
  assert.deepEqual(submission({ text: '  \n', images: [] }, { sessionId: 's1', running: false }), { kind: 'empty' })
  assert.deepEqual(submission({ text: 'Hello  \n', images: [] }, { sessionId: 's1', running: false }),
    { kind: 'send', sessionId: 's1', text: 'Hello', images: [], placement: 'transcript' })
  const photo = { key: 'p1', mediaType: 'image/png', data: 'AA==' }
  assert.equal(submission({ text: '', images: [photo] }, { sessionId: 's1', running: true }).placement, 'queued')
  assert.deepEqual(submission({ text: '/side how far along?', images: [] }, { sessionId: 's1', running: true }),
    { kind: 'side', sessionId: 's1', args: 'how far along?', attachments: [] })
  assert.deepEqual(sendPayload({ sessionId: 's1', text: 'Hi', requestId: 'r1' }), { sessionId: 's1', text: 'Hi', requestId: 'r1' })
  assert.deepEqual(sendPayload({ sessionId: 's1', text: '', requestId: 'r2' }, ['img-1']), { sessionId: 's1', text: '', requestId: 'r2', images: ['img-1'] })
})

test('the queue projection and pending sends follow session/state and the chat', () => {
  const state = {
    sessionId: 's1',
    status: 'running',
    queue: {
      nextStep: [],
      nextTurn: [{ id: 'q1', role: 'user', content: [{ type: 'text', text: 'later' }], source: { kind: 'user', rpcId: 'r1' } }],
    },
  }
  const inbox = queueProjection(state)
  assert.deepEqual(inbox['next-turn'].map(row => row.id), ['q1'])
  assert.deepEqual(queueProjection({})['next-turn'], [])
  const pending = [
    { requestId: 'r0', text: 'not yet sent', sent: false, at: 1000 },
    { requestId: 'r1', text: 'later', sent: true, at: 1000, placement: 'queued' },
    { requestId: 'r2', text: 'shown', sent: true, at: 1000, placement: 'transcript' },
    { requestId: 'r3', text: 'waiting', sent: true, at: 1000, placement: 'transcript' },
  ]
  const left = settleSubmissions(pending, { queue: inbox['next-turn'], items: [{ kind: 'user', text: 'shown', time: 2000 }] })
  assert.deepEqual(left.map(entry => entry.requestId), ['r0', 'r3'])
})

test('a confirmed send only reconciles the matching request even when the text is identical', () => {
  const earlier = { requestId: 'r1', text: 'repeat', sent: true, at: 1000, placement: 'transcript' }
  const later = { ...earlier, requestId: 'r2', at: 1001 }
  const items = [{ kind: 'user', requestId: 'r1', text: 'repeat', time: 1002 }]
  assert.deepEqual(settleSubmissions([earlier, later], { items }), [later])
  assert.deepEqual(settleSubmissions([later], { items }), [later])
  items.push({ ...items[0], requestId: 'r2', time: 1003 })
  assert.deepEqual(settleSubmissions([later], { items }), [])
})

function renderQueueRow(kind, text, running) {
  return renderToStaticMarkup(h(QueueDock, {
    useSession: select => select({ running, pendingSubmissions: [] }),
    useProjection: () => ({
      'next-turn': [{ id: 'q1', source: { kind }, content: [{ type: 'text', text }] }],
    }),
  }))
}

const cardReply = JSON.stringify({
  kind: 'answer_to_pending_question',
  questions: [{ id: 'q1', question: 'Which checks should run?' }],
  answers: [
    { id: 'elsewhere', selected: ['Another question'] },
    { id: 'q1', selected: ['Unit tests', 'Browser test'], custom: 'Check mobile too' },
  ],
})

test('a queued question reply previews the submitted choices and has no text editor', () => {
  const html = renderQueueRow('user-question-reply', cardReply, true)
  assert.match(html, /Unit tests · Browser test · Check mobile too/)
  assert.match(html, /Which checks should run\?/)
  assert.match(html, /Waiting for the current turn/)
  assert.doesNotMatch(html, /answer_to_pending_question|Another question|Edit queued message/)
  assert.match(html, /Delete queued message/)
  assert.match(html, /Steer queued message/)
})

test('the queue only interprets card replies identified by the host', () => {
  const html = renderQueueRow('user', cardReply, true)
  assert.match(html, /answer_to_pending_question/)
  assert.match(html, /Edit queued message/)
  assert.doesNotMatch(html, /bt-queue-answer/)
})

test('a malformed stored card reply falls back to a queue label', () => {
  const html = renderQueueRow('user-question-reply', '{broken reply', false)
  assert.match(html, /Queued answer/)
  assert.doesNotMatch(html, /broken reply|Edit queued message/)
})

test('createLiveSession reads the queue and changes it through the session controller methods', async () => {
  const calls = []
  const rpc = async (method, body) => {
    calls.push([method, body])
    if (method === 'session/state') {
      return { ok: true, value: { status: 'running', queue: { nextStep: [], nextTurn: [{ id: 'q1', content: [{ type: 'text', text: 'later' }], source: { kind: 'user', rpcId: 'r1' } }] } } }
    }
    return { ok: false, error: { code: 'session/steer-unavailable', message: 'gone' } }
  }
  const live = createLiveSession('s1', { rpc })
  live.addPending({ requestId: 'r1', text: 'later', placement: 'queued', sent: false, at: Date.now(), attachments: [] })
  live.markSent('r1')
  await live.refresh()
  assert.deepEqual(live.store.getSnapshot().inbox['next-turn'].map(row => row.id), ['q1'])
  assert.deepEqual(live.store.getSnapshot().pendingSubmissions, [])
  const result = await live.updateQueue('q1', { kind: 'steer' })
  assert.equal(result.error.code, 'session/steer-unavailable')
  assert.deepEqual(calls[0], ['session/state', { request: { sessionId: 's1' } }])
  assert.deepEqual(calls[1], ['session/updateQueue', { request: { sessionId: 's1', itemId: 'q1', action: { kind: 'steer' } } }])
  live.setRunning(true)
  assert.equal(live.store.getSnapshot().running, true)
  live.close()
  const before = calls.length
  await live.refresh()
  assert.equal(calls.length, before, 'a closed session reads nothing')
  const readOnly = createLiveSession('s2', { rpc, writable: false })
  await readOnly.refresh()
  assert.equal(calls.length, before)
})

test('photos are scaled under the stage limit and encoded in chunks', () => {
  assert.deepEqual(scaledSize(800, 600, 200_000), { width: 800, height: 600 })
  const big = scaledSize(4000, 3000, MAX_STAGE_BYTES * 4)
  assert.ok(big.width <= 2048 && big.height <= 1536)
  assert.ok(big.width * big.height <= 4000 * 3000 / 4)
  const bytes = new Uint8Array(70_000).map((_, i) => i % 251)
  assert.equal(bytesToBase64(bytes), Buffer.from(bytes).toString('base64'))
})

test('the standalone shell reports a running turn in its session status', () => {
  const ctx = createStandaloneContext({ connection: { rpc: { call: async () => ({ ok: true, value: null }) } } })
  ctx.sessions.syncFromSnapshot([{ id: 'b1', sessionId: 's1' }, { id: 'b2', sessionId: 's2' }], [])
  const before = ctx.sessions.statusMap.getSnapshot()
  ctx.sessions.syncRunning({ s1: 1000 })
  const after = ctx.sessions.statusMap.getSnapshot()
  assert.notEqual(after, before)
  assert.equal(after.get('s1').running, true)
  assert.equal(after.get('s2').running, false)
  ctx.sessions.syncRunning({ s1: 1000 })
  assert.equal(ctx.sessions.statusMap.getSnapshot(), after, 'no change, no new status')
  ctx.sessions.syncRunning({})
  assert.equal(ctx.sessions.statusMap.getSnapshot().get('s1').running, false)
})

test('a streamed reply gives way once the chat holds it', () => {
  assert.equal(streamLanded([{ kind: 'bot', text: 'Hello there' }], 'Hello there'), true)
  assert.equal(streamLanded([{ kind: 'user', text: 'Hello there' }], 'Hello there'), false)
  assert.equal(streamLanded([], ''), true)
})

function writableProps(overrides = {}) {
  const roster = createSource(team(overrides.roster))
  const work = createSource(overrides.work ?? { bots: {}, approvals: [], turns: {} })
  const live = createLiveSession('bot-lead', { rpc: async () => ({ ok: false }) })
  if (overrides.running) live.setRunning(true)
  return {
    target: composerTarget(botTarget),
    roster: roster.getSnapshot(),
    rosterStore: roster,
    actions: { reportError: () => {}, noteHeldCard: () => {} },
    useRoster: createStoreHook(roster),
    useWork: createStoreHook(work),
    useCards: createStoreHook(createSource({})),
    useHeldCards: createStoreHook(createSource({})),
    drafts: createDraftStore(),
    live,
  }
}

test('WritableComposer draws the card, the photo input and the approval card', () => {
  const idle = renderToStaticMarkup(h(WritableComposer, writableProps()))
  assert.match(idle, /data-composer-card=""/)
  assert.match(idle, /role="textbox"/)
  assert.match(idle, /contenteditable="true"/i)
  assert.match(idle, /type="file"/)
  assert.match(idle, /accept="image\/jpeg,image\/png,image\/webp,image\/gif"/)
  assert.match(idle, /Message Lead/)
  assert.doesNotMatch(idle, /data-gb-stop/)
  assert.doesNotMatch(idle, /gb-sv-readonly-badge/)

  const busy = renderToStaticMarkup(h(WritableComposer, writableProps({
    running: true,
    work: {
      bots: {},
      turns: { 'bot-lead': 1 },
      approvals: [{ id: 'a1', sessionId: 'bot-lead', botId: 'bot-lead', tool: 'bash', reason: 'Run a shell command', detail: { code: 'echo hi' }, at: 1, answerable: true }],
    },
  })))
  assert.match(busy, /data-gb-stop=""/)
  assert.match(busy, /data-approval-dock=""/)
  assert.match(busy, /bash/)
  assert.match(busy, /Allow once/)
  assert.match(busy, /Reject/)
  assert.doesNotMatch(busy, /Open Lead/, 'an own-chat approval is answered in place')
})

test('a first send shows startup status, while a later send waits for the active turn', async () => {
  const props = writableProps()
  const render = () => renderToStaticMarkup(h(WritableComposer, props))
  const row = { id: 'q1', source: { kind: 'user', rpcId: 'r1' }, content: [{ type: 'text', text: 'Hello' }] }
  let status = 'idle'
  let nextTurn = [row]
  props.live = createLiveSession('bot-lead', { rpc: async () => ({ ok: true, value: { status, queue: { nextTurn } } }) })
  props.live.addPending({ requestId: 'r1', text: 'Hello', placement: 'transcript', sent: false, at: 1000, attachments: [] })
  assert.match(render(), /Sending…/)
  props.live.markSent('r1')
  await props.live.refresh()
  const starting = render()
  assert.match(starting, /Message accepted\. Starting…/)
  assert.doesNotMatch(starting, /Waiting for the current turn|data-queue-dock/)

  status = 'running'
  nextTurn = []
  props.live.setRunning(true)
  props.live.settle([{ kind: 'user', requestId: 'r1', text: 'Hello', time: 1000 }])
  await props.live.refresh()
  assert.doesNotMatch(render(), /Message accepted\. Starting|Waiting for the current turn|data-queue-dock/)

  const second = { ...row, id: 'q2', source: { ...row.source, rpcId: 'r2' }, content: [{ type: 'text', text: 'Follow-up' }] }
  props.live.addPending({ requestId: 'r2', text: 'Follow-up', placement: 'queued', sent: false, at: 1001, attachments: [] })
  props.live.markSent('r2')
  nextTurn = [second]
  await props.live.refresh()
  const waiting = render()
  assert.match(waiting, /Waiting for the current turn/)
  assert.match(waiting, /data-queue-dock/)
  assert.doesNotMatch(waiting, /Message accepted\. Starting/)
})

test('WritableComposer carries the team\'s + and the conversation schedules chip', () => {
  const asked = []
  const props = writableProps()
  props.actions = { ...props.actions, godbot: { conversationSchedules: (args) => {
    asked.push(args)
    return h('button', { type: 'button', className: 'gb-auto-chat-chip' }, 'Scheduled task')
  } } }
  const html = renderToStaticMarkup(h(WritableComposer, props))
  assert.match(html, /class="bt-plus"/)
  assert.match(html, /gb-auto-chat-chip/)
  assert.equal(asked.length, 1)
  assert.deepEqual(asked[0].conversation, { id: 'bot-lead', sessionId: 'bot-lead', readOnly: false })
})

test('ReadOnlyComposer keeps the read-only badge and the host\'s reason', () => {
  const html = renderToStaticMarkup(h(ReadOnlyComposer, { mode: 'read-only', roster: team({ readOnly: 'This Godbot workspace is open read-only.' }) }))
  assert.match(html, /只读模式/)
  assert.match(html, /This Godbot workspace is open read-only\./)
  assert.doesNotMatch(html, /role="textbox"/)
})

test('SessionView picks the composer from the host\'s read-only state', () => {
  const render = (roster, hooks) => renderToStaticMarkup(h(SessionView, {
    roster,
    rosterStore: createSource(roster),
    hooks,
    activeTarget: { sessionId: 'bot-lead', partId: null },
    client: {},
    actions: { reportError: () => {}, noteHeldCard: () => {} },
    useUi: () => ({}),
    feed: null,
  }))
  const readOnly = team({ readOnly: 'This Godbot workspace is open read-only.' })
  const ro = render(readOnly, {})
  assert.match(ro, /data-composer-mode="read-only"/)
  assert.match(ro, /只读模式/)
  assert.doesNotMatch(ro, /role="textbox"/)

  const roster = team()
  const work = createSource({ bots: {}, approvals: [], turns: {} })
  const rw = render(roster, {
    useRoster: createStoreHook(createSource(roster)),
    useWork: createStoreHook(work),
    workStore: work,
    useCards: createStoreHook(createSource({})),
    useHeldCards: createStoreHook(createSource({})),
  })
  assert.match(rw, /data-composer-mode="writable"/)
  assert.match(rw, /role="textbox"/)
  assert.doesNotMatch(rw, /只读模式/)
})

test('a name typed out in full after @ is marked as a mention, the longest name first', () => {
  const pattern = mentionPattern(['Publisher', 'Pub', 'Ed (lead)', ''])
  assert.deepEqual(mentionRuns('@Publisher', pattern), [{ text: '@Publisher', ref: true }])
  assert.deepEqual(mentionRuns('ask @Publisher, then @Pub. @Publ @Ed (lead)', pattern), [
    { text: 'ask ' }, { text: '@Publisher', ref: true }, { text: ', then ' }, { text: '@Pub', ref: true },
    { text: '. @Publ ' }, { text: '@Ed (lead)', ref: true },
  ])
  assert.deepEqual(mentionRuns('mail@Publisherx', pattern), [{ text: 'mail@Publisherx' }])
  assert.deepEqual(mentionRuns('plain', null), [{ text: 'plain' }])
})
