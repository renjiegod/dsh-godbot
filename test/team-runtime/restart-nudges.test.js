import assert from 'node:assert/strict'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { BACKGROUND_ROLE, SOURCE_KIND } from '../../src/host/team-runtime/core/constants.js'
import { install, staleNudge } from '../../src/host/team-runtime/core/resume.js'

// resume.js with nothing but its journal: deliveries are noted, turns claim and end them.
async function journal(t) {
  const home = await mkdtemp(join(tmpdir(), 'godbot-nudges-'))
  const handlers = new Map()
  const ctx = {
    on: (name, handler) => handlers.set(name, [...(handlers.get(name) ?? []), handler]),
    effect() {},
    root: { fiber: { state: 1 } },
  }
  const sent = []
  const rt = {
    ctx, home, readOnly: () => undefined, warn() {}, noteFailure() {},
    deliver: async args => { sent.push(args) },
    isBotSession: () => true, chatOf: id => id, botOf: id => ({ id }), live: new Map(),
    groupOwners: new Map(), chatOwners: new Map(),
  }
  install(rt)
  // The journal writes in the background: let it finish before its folder goes.
  t.after(async () => {
    await rt.flushRestartNotes().catch(() => {})
    await rm(home, { recursive: true, force: true })
  })
  const emit = (name, ...args) => { for (const handler of handlers.get(name) ?? []) handler(...args) }
  const claim = (sessionId, exchangeId, turn) => emit('agent/inbox/claimed', {
    agent: { id: sessionId }, message: { id: `message-${exchangeId}`, source: { kind: SOURCE_KIND, exchangeId } }, turn,
  })
  const end = (sessionId, turn, reason) => emit('session/event', { id: sessionId }, { type: 'turn/end', data: { turn, reason } })
  const saved = async () => {
    await rt.flushRestartNotes()
    return JSON.parse(await readFile(join(home, 'inflight.json'), 'utf8')).queued
  }
  return { rt, claim, end, saved, sent, emit }
}

const nudge = { toId: 'bot', sessionId: 'part', role: 'resume', resumeOf: 'part:3', exchangeId: 'nudge', text: 'Picking up after a restart' }

test('a delivery a failed turn took up is settled when that turn ends', async t => {
  const { rt, claim, end, saved } = await journal(t)
  await rt.deliver(nudge)
  assert.deepEqual(rt.unreadOf('part').map(args => args.exchangeId), ['nudge'])
  // The step fails before it writes the message, so no user/message ever names it.
  claim('part', 'nudge', 4)
  end('part', 4, { kind: 'error', error: { code: 'UNSUPPORTED_REASONING_EFFORT', message: 'no max effort' } })
  assert.deepEqual(rt.unreadOf('part'), [])
  assert.deepEqual(await saved(), {})
})

test('a delivery stays noted when a restart cut the turn that took it', async t => {
  const { rt, claim, end, saved } = await journal(t)
  await rt.deliver(nudge)
  claim('part', 'nudge', 4)
  end('part', 4, { kind: 'aborted', reason: { kind: 'disposed' } })
  assert.deepEqual(rt.unreadOf('part').map(args => args.exchangeId), ['nudge'])
  const [item] = (await saved()).part
  assert.deepEqual(item.claimed, { sessionId: 'part', turn: 4 })
})

test('only the turn that claimed a delivery settles it', async t => {
  const { rt, claim, end } = await journal(t)
  await rt.deliver(nudge)
  await rt.deliver({ ...nudge, role: 'request', exchangeId: 'request', resumeOf: undefined })
  claim('part', 'nudge', 4)
  end('part', 3, { kind: 'completed' })
  end('other', 4, { kind: 'completed' })
  assert.deepEqual(rt.unreadOf('part').map(args => args.exchangeId), ['nudge', 'request'])
  end('part', 4, { kind: 'aborted', reason: { kind: 'user' } })
  assert.deepEqual(rt.unreadOf('part').map(args => args.exchangeId), ['request'])
})

test('a native background turn keeps its recovery note until it finishes or is stopped', async t => {
  const { rt, emit, end } = await journal(t)
  for (const [id, reason, recoverable] of [
    ['restart', { kind: 'aborted', reason: { kind: 'disposed' } }, true],
    ['finished', { kind: 'completed' }, false],
    ['stopped', { kind: 'aborted', reason: { kind: 'user' } }, false],
  ]) {
    emit('session/event', { id }, { type: 'turn/start', data: { turn: 4 } })
    emit('session/event', { id }, { type: 'user/message', data: { source: { kind: SOURCE_KIND, role: BACKGROUND_ROLE, background: id } } })
    assert.deepEqual(rt.restartTurnContext(id, 4), {}, id + ' has a note while running')
    end(id, 4, reason)
    assert.deepEqual(rt.restartTurnContext(id, 4), recoverable ? {} : undefined)
  }
  await rt.flushRestartNotes()
  const saved = JSON.parse(await readFile(join(rt.home, 'inflight.json'), 'utf8'))
  assert.deepEqual(Object.keys(saved.turns), ['restart'])
})

test('a start drops nudges a later turn left behind and sends a fresh one', async t => {
  const home = await mkdtemp(join(tmpdir(), 'godbot-nudges-'))
  // What an older run left: a restart nudge and a retry for a part that has moved on
  // since, and a nudge noted after the conversation's last turn.
  const old = { toId: 'bot', sessionId: 'old', role: 'resume', resumeOf: 'old:3', exchangeId: 'stale-resume', text: 'Picking up' }
  await writeFile(join(home, 'inflight.json'), JSON.stringify({
    turns: {},
    queued: {
      old: [
        { at: 1_000, args: old },
        { at: 1_100, args: { toId: 'bot', role: 'continue', exchangeId: 'stale-retry', text: 'Try again' } },
        { at: 9_000, args: { ...old, exchangeId: 'fresh-resume', resumeOf: 'old:9' } },
      ],
    },
    inputs: {},
  }))
  const history = {
    current: [
      { type: 'turn/start', time: 2_000, data: { turn: 7 } },
      { type: 'turn/end', time: 2_500, data: { turn: 7, reason: { kind: 'completed' } } },
    ],
  }
  let effect
  const notes = []
  const sent = []
  const rt = {
    ctx: { on() {}, effect: fn => { effect = fn }, root: { fiber: { state: 1 } }, sessions: { flush: async () => {} } },
    home, readOnly: () => undefined, warn() {}, load: async () => {},
    noteFailure: entry => notes.push(entry), deliver: async args => { sent.push(args) },
    isBotSession: id => id === 'current', chatOf: () => 'current', botOf: id => ({ id }), selfOf: () => 'bot',
    inboxHas: () => false, wakeBotInbox() {}, settleRoomBatches: async () => {}, failoverAtStartup() {}, live: new Map(),
    eventsBackwards: async function* (sessionId) { yield* (history[sessionId] ?? []).toReversed() },
    resolveAgent: async id => ({ id, status: 'idle', inbox: { nextStep: [], nextTurn: [] } }),
  }
  t.mock.timers.enable({ apis: ['setTimeout'] })
  install(rt)
  const stop = effect()
  t.after(async () => {
    await stop()
    await rt.flushRestartNotes().catch(() => {})
    await rm(home, { recursive: true, force: true })
  })
  t.mock.timers.tick(5_000)
  for (let wait = 0; wait < 20 && sent.length === 0; wait += 1) await new Promise(resolve => setImmediate(resolve))
  assert.deepEqual(sent.map(args => args.exchangeId), ['fresh-resume'])
  assert.deepEqual(notes.map(note => note.exchangeId).toSorted(), ['stale-resume', 'stale-retry'])
  assert.deepEqual(rt.unreadOf('old'), [])
})

test('a nudge is stale once its conversation finished a later turn', () => {
  const at = 1_000
  const turn = (number, since, reason) => [
    { type: 'turn/start', time: since, data: { turn: number } },
    { type: 'turn/end', time: since + 10, data: { turn: number, reason } },
  ]
  const resume = { at, args: { role: 'resume', exchangeId: 'nudge' } }
  const retry = { at, args: { role: 'continue', exchangeId: 'retry' } }
  const request = { at, args: { role: 'request', exchangeId: 'request' } }
  const later = [...turn(1, 500, { kind: 'completed' }), ...turn(2, 2_000, { kind: 'error', error: { code: 'X' } })]
  assert.equal(staleNudge(resume, later), true)
  assert.equal(staleNudge(retry, later), true)
  // Another Bot's request is never dropped for a later turn: only nudges go stale.
  assert.equal(staleNudge(request, later), false)
  // A turn before the nudge, a turn still running and a turn the restart cut do not count.
  assert.equal(staleNudge(resume, turn(1, 500, { kind: 'completed' })), false)
  assert.equal(staleNudge(resume, [{ type: 'turn/start', time: 2_000, data: { turn: 2 } }]), false)
  assert.equal(staleNudge(resume, turn(2, 2_000, { kind: 'aborted', reason: { kind: 'disposed' } })), false)
  assert.equal(staleNudge({ args: resume.args }, later), false)
})
