import assert from 'node:assert/strict'
import { test } from 'node:test'
import { install } from '../../src/host/team-runtime/core/schedules.js'
import { botPrompt } from '../../src/host/team-runtime/core/prompt.js'
import { TEAM_TOOLS } from '../../src/host/team-runtime/core/constants.js'
import { CLAUDE_SCHEDULING_TOOLS, claudeSchedulingDenial } from '../../src/drivers/external/native-schedulers.js'

const hourly = { kind: 'interval', minutes: 60 }
const item = (id, botId, extra = {}) => ({
  source: 'message', id, title: `task ${id}`, target: { kind: 'message', id: botId },
  trigger: { kind: 'schedule', when: hourly }, status: 'scheduled', checkOnly: false,
  nextAt: '2026-11-28T15:07:00.000Z', sessionId: `chat-${botId}`, updatedAt: `u-${id}`, ...extra,
})

const plainBots = { ada: { id: 'ada', name: 'Ada' }, bo: { id: 'bo', name: 'Bo' } }
const plainSelves = { 'chat-ada': 'ada', 'group-ada': 'ada', 'chat-bo': 'bo' }

// A team of Ada (the caller) and Bo, whose automations go through a recorded automationSetup.
function harness({ available = true, items = [], bots = plainBots, selves = plainSelves } = {}) {
  const calls = []
  const rt = {
    ctx: {},
    teamTools: [],
    load: async () => {},
    selfOf: sessionId => selves[sessionId],
    botOf: id => bots[id],
    automationSetup: async (request) => {
      calls.push(request)
      if (request.action === 'automation.setup.view') return { version: 1, available, items }
      if (request.action === 'automation.setup.create') {
        // The host keeps it in the conversation named (team-schedules.js); recorded as named.
        const at = request.target.sessionId === undefined ? {} : { sessionId: request.target.sessionId }
        items.push(item('s-new', request.target.id, { title: request.title, checkOnly: request.checkOnly, ...at }))
        return { version: 1, mode: 'messages', id: 's-new' }
      }
      return {}
    },
  }
  install(rt)
  const tool = rt.teamTools.find(def => def.name === 'automation')
  const run = (args, sessionId = 'chat-ada', callId = 'call-1') => tool.execute(args, { agent: { id: sessionId }, callId })
  return { calls, run, tool, items }
}

test('every Bot gets one automation tool, listed with the team tools', () => {
  const { tool } = harness()
  assert.ok(tool, 'schedules.js adds the automation tool')
  assert.ok(TEAM_TOOLS.includes('automation'))
  assert.match(tool.description, /own chat/)
  assert.deepEqual(tool.parameters.required, ['action'])
  assert.deepEqual(tool.parameters.properties.action.enum, ['create', 'list', 'update', 'pause', 'resume', 'run', 'delete'])
})

test('create schedules the instructions in the caller\'s own chat through the Automation page\'s path', async () => {
  const { calls, run } = harness()
  const reply = await run({ action: 'create', title: 'SOL stop check', instructions: 'Read the task and report.', every_minutes: 60, check_only: true }, 'chat-ada', 'toolu_01:abc')
  const create = calls.find(call => call.action === 'automation.setup.create')
  assert.deepEqual(create, {
    action: 'automation.setup.create', requestId: 'toolu_01_abc',
    target: { kind: 'message', id: 'ada' }, trigger: { kind: 'schedule', when: { kind: 'every', minutes: 60 } },
    title: 'SOL stop check', instructions: 'Read the task and report.', checkOnly: true,
  })
  assert.match(reply, /^Created: s-new · "SOL stop check" · every 1 hour · scheduled · next .+ · check only\. It runs in your own chat/)
})

test('a Bot speaking in a group still schedules in its own chat', async () => {
  const { calls, run } = harness()
  await run({ action: 'create', title: 'Daily', instructions: 'Report.', time: '09:00', weekdays: [1, 5], time_zone: 'Asia/Shanghai' }, 'group-ada')
  const create = calls.find(call => call.action === 'automation.setup.create')
  assert.deepEqual(create.target, { kind: 'message', id: 'ada' })
  assert.deepEqual(create.trigger.when, { kind: 'weekly', time: '09:00', timeZone: 'Asia/Shanghai', weekdays: [1, 5] })
})

test('list shows only the caller\'s automations; another chat\'s cannot be changed', async () => {
  const { calls, run } = harness({ items: [item('a1', 'ada'), item('b1', 'bo'), { ...item('r1', 'ada'), source: 'routine', target: { kind: 'task', id: 'ada' } }] })
  const listed = await run({ action: 'list' })
  assert.match(listed, /a1/)
  assert.doesNotMatch(listed, /b1|r1/)
  await assert.rejects(run({ action: 'pause', id: 'b1' }), /another chat/)
  await assert.rejects(run({ action: 'delete', id: 'missing' }), /No automation missing/)
  assert.equal(calls.some(call => call.action === 'automation.setup.change'), false)

  await run({ action: 'pause', id: 'a1' })
  assert.deepEqual(calls.at(-2), { action: 'automation.setup.change', source: 'message', operation: 'pause', id: 'a1', sessionId: 'chat-ada', updatedAt: 'u-a1' })
  await run({ action: 'update', id: 'a1', cron: '7 * * * *', time_zone: 'Asia/Shanghai' })
  const update = calls.findLast(call => call.action === 'automation.setup.change')
  assert.deepEqual(update.when, { kind: 'cron', expression: '7 * * * *', timeZone: 'Asia/Shanghai' })
  assert.equal(update.operation, 'update')
})

// Ada's own chat: the conversation on screen (front), and one that goes on beside it and
// was moved on once to a fresh part (side-1 → side-2).
const threadedBots = () => ({
  ada: { id: 'ada', name: 'Ada', sessionId: 'ada-front', segments: [], openParts: [{ sessionId: 'ada-side-2', segments: [{ sessionId: 'ada-side-1' }] }] },
})
const threadedSelves = { 'ada-front': 'ada', 'ada-side-1': 'ada', 'ada-side-2': 'ada', 'group-ada': 'ada' }

test('an automation runs in the conversation it is made in, not the one on screen', async () => {
  const { calls, run, items } = harness({ bots: threadedBots(), selves: threadedSelves })
  const reply = await run({ action: 'create', title: 'Side check', instructions: 'Report.', every_minutes: 60 }, 'ada-side-2')
  const create = calls.find(call => call.action === 'automation.setup.create')
  assert.deepEqual(create.target, { kind: 'message', id: 'ada', sessionId: 'ada-side-2' })
  assert.match(reply, /It runs in this conversation; the user sees it under Automation\.$/)

  // The list says where each runs, naming a conversation by the ID it keeps through its handoffs.
  items.push(item('f1', 'ada', { sessionId: 'ada-front' }))
  const fromSide = await run({ action: 'list' }, 'ada-side-2')
  assert.match(fromSide, /- s-new · "Side check" .+ · runs in this conversation$/m)
  assert.match(fromSide, /- f1 · .+ · runs in conversation ada-front$/m)
  const fromFront = await run({ action: 'list' }, 'ada-front')
  assert.match(fromFront, /- s-new · .+ · runs in conversation ada-side-1$/m)
  assert.match(fromFront, /- f1 · .+ · runs in this conversation$/m)

  // From a group Session, it goes to the Bot's own chat, where the host picks the current conversation.
  const fromGroup = await run({ action: 'create', title: 'Group check', instructions: 'Report.', every_minutes: 30 }, 'group-ada', 'call-2')
  assert.deepEqual(calls.findLast(call => call.action === 'automation.setup.create').target, { kind: 'message', id: 'ada' })
  assert.match(fromGroup, /It runs in your own chat/)
})

test('a create needs one clear timing, and nothing is made when it is wrong', async () => {
  const { calls, run } = harness()
  await assert.rejects(run({ action: 'create', title: 'x', instructions: 'y' }), /Say when it runs/)
  await assert.rejects(run({ action: 'create', title: 'x', instructions: 'y', every_minutes: 60, cron: '* * * * *' }), /one timing/)
  await assert.rejects(run({ action: 'create', title: 'x', instructions: 'y', at: '2020-01-01T00:00:00Z' }), /future/)
  await assert.rejects(run({ action: 'create', instructions: 'y', every_minutes: 5 }), /title/)
  assert.equal(calls.some(call => call.action === 'automation.setup.create'), false)
})

test('the tool says when DSH\'s automation tasks are off, and refuses outside the team', async () => {
  const off = harness({ available: false })
  await assert.rejects(off.run({ action: 'list' }), /Automation tasks are off in DSH/)
  await assert.rejects(off.run({ action: 'create', title: 'x', instructions: 'y', every_minutes: 5 }), /off in DSH/)
  assert.equal(off.calls.some(call => call.action === 'automation.setup.create'), false)
  const { run } = harness()
  assert.match(await run({ action: 'list' }, 'outside'), /Only Bots/)
})

test('the prompt tells every Bot to schedule with automation, and a CLI Bot that its own timers do not last', () => {
  const model = botPrompt({ name: 'Ada' })
  assert.match(model, /<team>[\s\S]*create an automation with the automation tool[\s\S]*<\/team>/)
  const local = botPrompt({ name: 'Ada' }, { localAgent: true })
  assert.match(local, /<local_agent>[\s\S]*cron jobs, loops, wake-ups, cloud schedules[\s\S]*use automation\.[\s\S]*<\/local_agent>/)
})

test('Claude Code starts without its own schedulers', () => {
  assert.deepEqual(claudeSchedulingDenial(), ['--disallowedTools', 'CronCreate,CronDelete,CronList,ScheduleWakeup,RemoteTrigger,Skill(loop),Skill(schedule)'])
  assert.ok(Object.isFrozen(CLAUDE_SCHEDULING_TOOLS))
})
