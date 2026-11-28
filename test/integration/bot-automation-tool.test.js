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
