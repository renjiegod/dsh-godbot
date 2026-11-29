// A work item's turn can end while its part still works in the background (a CLI's task, a
// DSH subagent). The board holds the item for that work only while some part still runs it:
// once the conversation moves on to a new part, the work ends without a reply or the host
// restarts, the item waits for its Bot's update, and a restart block with nothing left to
// resume goes back to the Bot too.
import test from 'node:test'
import assert from 'node:assert/strict'
import { mkdtempSync, rmSync } from 'node:fs'
import { join } from 'node:path'
import { tmpdir } from 'node:os'
import { Store } from '../../src/host/store.js'
import { BotTaskWorkspace } from '../../src/host/bot-task-workspace.js'
import { WorkBoard } from '../../src/host/work-board.js'
import { FullTeamRuns } from '../../src/host/full-team-runs.js'

const FIRST = 'part-1'
const SECOND = 'part-2'
const criteria = { title: 'Watch the release train', criteria: 'Report the train result with its version.' }

function setup(t) {
  const dir = mkdtempSync(join(tmpdir(), 'work-board-background-'))
  const database = new Store(dir)
  const background = new Set()
  const recovering = new Set()
  const rt = {
    state: { bots: { b: { id: 'b', name: 'Worker' }, c: { id: 'c', name: 'Other' } }, rooms: {}, questions: {} },
    live: new Map(),
    chatOwners: new Map([[FIRST, 'b'], [SECOND, 'b'], ['session-c', 'c']]),
    readOnly: () => false,
    botOf: id => rt.state.bots[id],
    chatOf: id => (id === 'b' ? SECOND : 'session-' + id),
    workOf: info => info?.exchangeId,
    openWork() {},
    deliver: async () => {},
    newBotConversation: async () => SECOND,
    openBotConversation: async (_bot, id) => id,
    onSaved: () => () => {},
    feedTap: () => () => {},
    save: async () => {},
    backgroundWork: id => background.has(id),
    recoveringSession: id => recovering.has(id),
  }
  const botTasks = new BotTaskWorkspace(database, rt)
  const service = { database, store: botTasks.store, runtime: rt, botTasks }
  service.automation = { full: new FullTeamRuns(service) }
  service.automation.full.rt = rt
  const ctx = { rt, background, recovering, board: new WorkBoard(service) }
  // The host stops and starts again on the same workspace: what ran is gone.
  ctx.restart = () => {
    ctx.board.close()
    rt.live.clear()
    background.clear()
    ctx.board = new WorkBoard(service)
    return ctx.board
  }
  t.after(() => {
    ctx.board.close()
    botTasks.dispose()
    database.close()
    rmSync(dir, { recursive: true, force: true })
  })
  return ctx
}

function begin(ctx, part, turn, text, source = { kind: 'user', rpcId: `${part}-${turn}` }) {
  const { lifecycle } = ctx.board
  ctx.rt.live.set(part, { turn })
  const message = { id: `message-${part}-${turn}`, source, content: [{ type: 'text', text }] }
  const decision = lifecycle.prepareStep({ agent: { id: part }, turn, step: 1 }, { messages: [message] })
  const prepared = decision.messages[0] ?? message
  lifecycle.observe({ id: part }, { type: 'user/message', seq: turn * 10, data: { id: 'context-' + turn, source: { kind: 'runtime-context' } } })
  lifecycle.observe({ id: part }, { type: 'user/message', seq: turn * 10 + 1, data: prepared })
  return prepared
}

function end(ctx, part, turn, text = 'The train is still running.') {
  const { lifecycle } = ctx.board
  lifecycle.observe({ id: part }, { type: 'assistant/message', data: { message: { content: [{ type: 'text', text }] } } })
  lifecycle.observe({ id: part }, { type: 'turn/end', data: { turn, reason: { kind: 'completed' } } })
  ctx.rt.live.delete(part)
}

const number = id => Number(id.slice(3))
const workOf = (ctx, id) => JSON.parse(ctx.board.byNumber.get(number(id)).meta).work
const turnsOf = (ctx, id) => Object.fromEntries(ctx.board.db
  .prepare('SELECT session_id, turn_id, status FROM board_work_turns WHERE number=?').all(number(id))
  .map(row => [`${row.session_id}:${row.turn_id}`, row.status]))

// Turn 1 of the first part opens the item and ends while the part works in the background.
async function leaveBackgroundWork(ctx) {
  begin(ctx, FIRST, 1, 'Watch the release train and tell me when it ends.')
  const { workItemId: id } = await ctx.board.lifecycle.tool(FIRST, 'open', criteria, 'open-train')
  ctx.background.add(FIRST)
  end(ctx, FIRST, 1)
  assert.equal(workOf(ctx, id).state, 'waiting')
  assert.deepEqual(Object.keys(workOf(ctx, id).waits), ['background'])
  assert.deepEqual(turnsOf(ctx, id), { [`${FIRST}:1`]: 'background' })
  return id
}

async function reportFrom(ctx, part, turn, id) {
  begin(ctx, part, turn, 'Is the release train done?')
  assert.equal((await ctx.board.lifecycle.tool(part, 'link', { id })).workAttempt, 1)
  assert.equal(workOf(ctx, id).state, 'running')
  const verdict = 'Web 0.2.58 and Android 0.1.45 were released.'
  await ctx.board.lifecycle.tool(part, 'submit', { id, requirements_revision: 1, summary: verdict })
  end(ctx, part, turn, verdict)
  const item = await ctx.board.item({ id })
  assert.equal(item.lifecycleState, 'review')
  assert.equal(item.evidence, verdict)
}

test('background work holds its item only while its part still runs it, across parts', async t => {
  const ctx = setup(t)
  const id = await leaveBackgroundWork(ctx)

  // The work still runs in the first part: the item is not the Bot's to take up elsewhere.
  begin(ctx, SECOND, 1, 'Is the release train done?')
  await assert.rejects(ctx.board.lifecycle.tool(SECOND, 'link', { id }), /planned work item or one awaiting your update/)
  end(ctx, SECOND, 1, 'Still waiting.')

  // The conversation moved on: the first part closed, and its task with it.
  ctx.background.delete(FIRST)
  await reportFrom(ctx, SECOND, 2, id)
  assert.equal(turnsOf(ctx, id)[`${FIRST}:1`], 'completed')
})

test('the reply a background task owes still binds to its item', async t => {
  const ctx = setup(t)
  const id = await leaveBackgroundWork(ctx)
  // The task ended and the CLI answers by itself: the part shows that reply in a turn of its own.
  const reply = begin(ctx, FIRST, 2, 'The release train finished.', { kind: 'bot', role: 'background', background: 'background-1' })
  assert.equal(ctx.board.lifecycle.messageWorkId(FIRST, reply), id)
  ctx.background.delete(FIRST)
  await ctx.board.lifecycle.tool(FIRST, 'submit', { id, requirements_revision: 1, summary: 'Web 0.2.58 was released.' })
  end(ctx, FIRST, 2, 'Web 0.2.58 was released.')
  assert.equal((await ctx.board.item({ id })).lifecycleState, 'review')
  assert.deepEqual(turnsOf(ctx, id), { [`${FIRST}:1`]: 'completed', [`${FIRST}:2`]: 'completed' })
})

test('work whose background work ended with no reply waits for its Bot once the part stays quiet', async t => {
  const ctx = setup(t)
  const id = await leaveBackgroundWork(ctx)
  const { lifecycle } = ctx.board
  lifecycle.claimGraceMs = 1000
  ctx.background.delete(FIRST)

  lifecycle.sweep(10_000)
  lifecycle.sweep(10_999)
  assert.deepEqual(Object.keys(workOf(ctx, id).waits), ['background'])
  // A turn of the part restarts the wait: the reply may be on its way.
  ctx.rt.live.set(FIRST, { turn: 2 })
  lifecycle.sweep(11_000)
  ctx.rt.live.delete(FIRST)
  lifecycle.sweep(11_500)
  lifecycle.sweep(12_499)
  assert.deepEqual(Object.keys(workOf(ctx, id).waits), ['background'])
  assert.equal(turnsOf(ctx, id)[`${FIRST}:1`], 'background')

  lifecycle.sweep(12_500)
  const work = workOf(ctx, id)
  assert.equal(work.state, 'waiting')
  assert.deepEqual(Object.values(work.waits).map(wait => wait.reason), ['Waiting for the Bot’s evidence.'])
  assert.equal(turnsOf(ctx, id)[`${FIRST}:1`], 'completed')
  const item = await ctx.board.item({ id })
  assert.equal(item.events.at(-1).kind, 'background-ended')
  assert.equal(item.actions.includes('retry'), true)
  await reportFrom(ctx, SECOND, 1, id)
})

test('a user acts on an item whose background work ended without its part saying so', async t => {
  const ctx = setup(t)
  const id = await leaveBackgroundWork(ctx)
  ctx.background.delete(FIRST)
  const before = await ctx.board.item({ id })
  const cancelled = await ctx.board.action({ op: 'cancel', id, version: before.version, requestId: 'cancel-train' })
  assert.equal(cancelled.lifecycleState, 'cancelled')
})

test('a restart releases work that only waited for background work', async t => {
  const ctx = setup(t)
  const id = await leaveBackgroundWork(ctx)
  ctx.restart()

  const work = workOf(ctx, id)
  assert.equal(work.state, 'waiting')
  assert.equal(work.blockerCode, undefined)
  assert.deepEqual(Object.values(work.waits).map(wait => wait.reason), ['Waiting for the Bot’s evidence.'])
  assert.equal(turnsOf(ctx, id)[`${FIRST}:1`], 'interrupted')
  const item = await ctx.board.item({ id })
  assert.deepEqual(['retry', 'transfer'].filter(action => item.actions.includes(action)), ['retry', 'transfer'])
  await reportFrom(ctx, SECOND, 1, id)
})

test('a restart block waits for its continuation, then goes back to its Bot when none comes', async t => {
  const ctx = setup(t)
  begin(ctx, FIRST, 1, 'Watch the release train and tell me when it ends.')
  const { workItemId: id } = await ctx.board.lifecycle.tool(FIRST, 'open', criteria, 'open-train')
  // The host stops while the turn runs; the next host resumes what that part left.
  ctx.restart()
  ctx.recovering.add(FIRST)
  assert.equal(workOf(ctx, id).state, 'blocked')
  assert.equal(workOf(ctx, id).blockerCode, 'restart')
  const blocked = await ctx.board.item({ id })
  assert.deepEqual(['retry', 'transfer', 'cancel'].filter(action => blocked.actions.includes(action)), ['cancel'])

  const { lifecycle } = ctx.board
  lifecycle.claimGraceMs = 1000
  lifecycle.sweep(10_000)
  lifecycle.sweep(20_000)
  assert.equal(workOf(ctx, id).state, 'blocked')
  begin(ctx, SECOND, 1, 'Is the release train done?')
  await assert.rejects(lifecycle.tool(SECOND, 'link', { id }), /planned work item or one awaiting your update/)
  end(ctx, SECOND, 1, 'Still waiting.')

  // The part recovered and no continuation came for the item.
  ctx.recovering.delete(FIRST)
  lifecycle.sweep(30_000)
  assert.equal(workOf(ctx, id).state, 'blocked')
  lifecycle.sweep(31_000)
  const work = workOf(ctx, id)
  assert.equal(work.state, 'waiting')
  assert.equal(work.blocker, undefined)
  assert.equal((await ctx.board.item({ id })).events.at(-1).kind, 'restart-settled')
  await reportFrom(ctx, SECOND, 2, id)
})

test('a restart block an earlier host left for background work goes back to its Bot', async t => {
  const ctx = setup(t)
  const id = await leaveBackgroundWork(ctx)
  // Hosts before this change blocked such work at a restart, and it stayed blocked.
  ctx.background.delete(FIRST)
  const row = ctx.board.byNumber.get(number(id))
  const meta = JSON.parse(row.meta)
  Object.assign(meta.work, { state: 'blocked', blockerCode: 'restart',
    blocker: 'The host restarted. Waiting for an attributable continuation or delivery receipt.',
    waits: { report: { type: 'report', reason: 'Waiting for the Bot’s evidence.', actor: 'b' } } })
  ctx.board.db.prepare('UPDATE board_cards SET meta=? WHERE number=?').run(JSON.stringify(meta), number(id))
  ctx.board.db.prepare("UPDATE board_work_turns SET status='interrupted' WHERE number=?").run(number(id))
  ctx.restart()
  assert.equal(workOf(ctx, id).state, 'blocked')

  // Its Bot takes it up without waiting for the sweep.
  await reportFrom(ctx, SECOND, 1, id)
  const settled = await ctx.board.item({ id })
  assert.equal(settled.events.some(event => event.kind === 'restart-settled'), true)
})
