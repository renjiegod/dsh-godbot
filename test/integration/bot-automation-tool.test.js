import test from 'node:test'
import assert from 'node:assert/strict'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { GodbotService } from '../../src/host/service.js'
import { install } from '../../src/host/team-runtime/core/schedules.js'
import { checkOnlyScheduleMarker } from '../../src/host/run-origin.js'

// DSH's Host-wide schedule service, kept in memory: what the Automation page and a Bot's
// automation tool both reach through automationSetup.
function fakeScheduler() {
  const tasks = new Map()
  let next = 0
  const stamp = () => new Date(Date.UTC(2026, 10, 28, 14, 0, ++next)).toISOString()
  return {
    tasks,
    async catalog() { return [...tasks.values()] },
    async create({ title, prompt, timing, target }) {
      const id = `schedule-${++next}`
      const everySeconds = timing.every_seconds
      const entry = { id, title, prompt, target, kind: timing.kind, everySeconds, status: 'active',
        scheduledAt: new Date(Date.now() + everySeconds * 1000).toISOString(), updatedAt: stamp() }
      tasks.set(id, entry)
      return entry
    },
    async edit({ id, action, patch, expectedUpdatedAt }) {
      const entry = tasks.get(id)
      if (!entry) return { code: 'schedule_not_found' }
      if (expectedUpdatedAt !== undefined && expectedUpdatedAt !== null && expectedUpdatedAt !== entry.updatedAt) return { code: 'schedule_conflict' }
      if (action === 'delete') { tasks.delete(id); return entry }
      if (patch.active !== undefined) entry.status = patch.active ? 'active' : 'paused'
      if (patch.title !== undefined) entry.title = patch.title
      if (patch.prompt !== undefined) entry.prompt = patch.prompt
      if (patch.target !== undefined) entry.target = patch.target
      if (patch.timing !== undefined) Object.assign(entry, { kind: patch.timing.kind, everySeconds: patch.timing.every_seconds })
      entry.updatedAt = stamp()
      return entry
    },
    async run({ id }) { return tasks.get(id) },
    async history() { return { records: [] } },
  }
}

test('a Bot\'s automation goes through the Automation page\'s path into its own chat', async t => {
  const stateDir = await mkdtemp(join(tmpdir(), 'godbot-bot-automation-'))
  const scheduler = fakeScheduler()
  const bots = { ada: { id: 'ada', name: 'Ada' }, bo: { id: 'bo', name: 'Bo' } }
  const rt = {
    ctx: { get: key => (key === 'schedule' ? scheduler : undefined), effect: () => {} },
    teamTools: [],
    state: { bots, rooms: {} },
    load: async () => {},
    save: async () => {},
    readOnly: () => false,
    botOf: id => bots[id],
    selfOf: sessionId => ({ 'ada-part-2': 'ada', 'bo-part-1': 'bo' })[sessionId],
    chatOf: id => ({ ada: 'ada-part-2', bo: 'bo-part-1' })[id],
    chatOwners: new Map([['ada-part-2', 'ada'], ['bo-part-1', 'bo']]),
    groupOwners: new Map(),
    pastOwners: new Map(),
    roomOf: () => undefined,
    sessionOfRoom: () => undefined,
    openWork() {},
    async deliver() {},
  }
  install(rt)
  const service = new GodbotService({ stateDir, runtime: rt })
  t.after(async () => { await service.close(); await rm(stateDir, { recursive: true, force: true }) })
  rt.automationSetup = request => service.dispatch(request)
  const tool = rt.teamTools.find(def => def.name === 'automation')
  const as = (sessionId, args, callId = 'call') => tool.execute(args, { agent: { id: sessionId }, callId })

  const created = await as('ada-part-2', { action: 'create', title: 'SOL stop check', instructions: 'Read the stop rule and report.', every_minutes: 60, check_only: true }, 'call-1')
  assert.match(created, /^Created: schedule-\d+ · "SOL stop check" · every 1 hour · scheduled · next .+ · check only\./)
  const [entry] = scheduler.tasks.values()
  assert.deepEqual(entry.target, { kind: 'session', sessionId: 'ada-part-2' }, 'it delivers to the Bot\'s current chat')
  assert.equal(entry.everySeconds, 3600)
  assert.ok(entry.prompt.startsWith(checkOnlyScheduleMarker), 'a check-only run is read-only when it comes due')
  assert.match(entry.prompt, /Leave external systems and files unchanged\.\n\nRead the stop rule and report\./)

  // A retried call does not make a second automation.
  await as('ada-part-2', { action: 'create', title: 'SOL stop check', instructions: 'Read the stop rule and report.', every_minutes: 60, check_only: true }, 'call-1')
  assert.equal(scheduler.tasks.size, 1)

  // The Automation page sees the same automation, with the Bot as its target.
  const page = await service.dispatch({ action: 'automation.setup.view' })
  assert.deepEqual(page.items.map(item => [item.id, item.target, item.checkOnly]), [[entry.id, { kind: 'message', id: 'ada' }, true]])

  // Another Bot neither lists nor changes it.
  assert.equal(await as('bo-part-1', { action: 'list' }), 'You have no automations.')
  await assert.rejects(as('bo-part-1', { action: 'delete', id: entry.id }), /another chat/)
  assert.equal(scheduler.tasks.size, 1)

  assert.match(await as('ada-part-2', { action: 'list' }), new RegExp(`${entry.id} · "SOL stop check"`))
  assert.match(await as('ada-part-2', { action: 'pause', id: entry.id }), /^Paused: .+ · paused · /)
  assert.equal(entry.status, 'paused')
  assert.match(await as('ada-part-2', { action: 'update', id: entry.id, every_minutes: 120, title: 'SOL stop check (2h)' }), /every 2 hours/)
  assert.ok(entry.prompt.startsWith(checkOnlyScheduleMarker), 'an update keeps it check-only')
  assert.match(await as('ada-part-2', { action: 'resume', id: entry.id }), /· scheduled · /)
  assert.equal(await as('ada-part-2', { action: 'delete', id: entry.id }), `Deleted ${entry.id}.`)
  assert.equal(scheduler.tasks.size, 0)
})

test('a Bot\'s automation runs in the conversation it was made in and stays with it', async t => {
  const stateDir = await mkdtemp(join(tmpdir(), 'godbot-bot-automation-conversation-'))
  const scheduler = fakeScheduler()
  // Ada's own chat: the conversation on screen (front) and one going on beside it (side).
  const ada = { id: 'ada', name: 'Ada', sessionId: 'ada-front', segments: [], openParts: [{ sessionId: 'ada-side-1', segments: [] }] }
  const bots = { ada, bo: { id: 'bo', name: 'Bo', sessionId: 'bo-front', segments: [] } }
  const rt = {
    ctx: { get: key => (key === 'schedule' ? scheduler : undefined), effect: () => {} },
    teamTools: [],
    state: { bots, rooms: {} },
    load: async () => {},
    save: async () => {},
    readOnly: () => false,
    botOf: id => bots[id],
    selfOf: sessionId => sessionId.split('-')[0] in bots ? sessionId.split('-')[0] : undefined,
    chatOf: id => bots[id]?.sessionId ?? id,
    // Each live head of a Bot's own chat speaks for it (store.js), as Ada's threads are now.
    get chatOwners() {
      return new Map(Object.values(bots).flatMap(bot => [bot.sessionId, ...(bot.openParts ?? []).map(part => part.sessionId)].map(id => [id, bot.id])))
    },
    groupOwners: new Map([['ada-group', { botId: 'ada' }]]),
    pastOwners: new Map(),
    roomOf: () => undefined,
    sessionOfRoom: () => undefined,
    openWork() {},
    async deliver() {},
  }
  install(rt)
  const service = new GodbotService({ stateDir, runtime: rt })
  t.after(async () => { await service.close(); await rm(stateDir, { recursive: true, force: true }) })
  rt.automationSetup = request => service.dispatch(request)
  const tool = rt.teamTools.find(def => def.name === 'automation')
  const as = (sessionId, args, callId) => tool.execute(args, { agent: { id: sessionId }, callId })
  const targetOf = id => scheduler.tasks.get(id).target.sessionId
  const idOf = reply => /^Created: (schedule-\d+)/.exec(reply)[1]

  // Made in the conversation beside the one on screen, it runs there.
  const sideReply = await as('ada-side-1', { action: 'create', title: 'Side check', instructions: 'Report the side work.', every_minutes: 60 }, 'call-side')
  assert.match(sideReply, /It runs in this conversation/)
  const side = idOf(sideReply)
  assert.equal(targetOf(side), 'ada-side-1', 'not the conversation on screen')
  const front = idOf(await as('ada-front', { action: 'create', title: 'Front check', instructions: 'Report.', every_minutes: 30 }, 'call-front'))
  assert.equal(targetOf(front), 'ada-front')
  const listed = await as('ada-side-1', { action: 'list' })
  assert.match(listed, new RegExp(`${side} · "Side check" .+ · runs in this conversation$`, 'm'))
  assert.match(listed, new RegExp(`${front} · "Front check" .+ · runs in conversation ada-front$`, 'm'))

  // An edit on the Automation page names the Bot again; the automation keeps its conversation.
  const item = (await service.dispatch({ action: 'automation.setup.view' })).items.find(entry => entry.id === side)
  await service.dispatch({
    action: 'automation.setup.change', source: 'message', operation: 'update', id: side, sessionId: item.sessionId, updatedAt: item.updatedAt,
    title: 'Side check (2h)', instructions: 'Report the side work.', target: { kind: 'message', id: 'ada' }, when: { kind: 'interval', minutes: 120 },
  })
  assert.equal(targetOf(side), 'ada-side-1')
  assert.equal(scheduler.tasks.get(side).everySeconds, 7200)

  // A handoff moves the side conversation on to a fresh part; its automation goes along,
  // and the conversation keeps its first part's ID.
  ada.openParts = [{ sessionId: 'ada-side-2', segments: [{ sessionId: 'ada-side-1' }] }]
  await rt.moveSchedules('ada-side-1', 'ada-side-2')
  assert.equal(targetOf(side), 'ada-side-2')
  assert.match(await as('ada-side-2', { action: 'list' }), new RegExp(`${side} · .+ · runs in this conversation$`, 'm'))
  assert.match(await as('ada-front', { action: 'list' }), new RegExp(`${side} · .+ · runs in conversation ada-side-1$`, 'm'))

  // A call that began in the part just handed off still lands in that conversation's live part.
  const late = idOf(await as('ada-side-1', { action: 'create', title: 'Late check', instructions: 'Report.', every_minutes: 45 }, 'call-late'))
  assert.equal(targetOf(late), 'ada-side-2')

  // From a group Session, it runs in the Bot's current conversation, as before.
  const groupReply = await as('ada-group', { action: 'create', title: 'Group check', instructions: 'Report.', every_minutes: 15 }, 'call-group')
  assert.match(groupReply, /It runs in your own chat/)
  assert.equal(targetOf(idOf(groupReply)), 'ada-front')

  // Given to another Bot on the page, it moves to that Bot's current conversation.
  const moved = (await service.dispatch({ action: 'automation.setup.view' })).items.find(entry => entry.id === front)
  await service.dispatch({
    action: 'automation.setup.change', source: 'message', operation: 'update', id: front, sessionId: moved.sessionId, updatedAt: moved.updatedAt,
    title: 'Front check', instructions: 'Report.', target: { kind: 'message', id: 'bo' },
  })
  assert.equal(targetOf(front), 'bo-front')
})
