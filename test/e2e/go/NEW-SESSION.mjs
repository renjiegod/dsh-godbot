import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { setTimeout as delay } from 'node:timers/promises'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { greeted } from './g2.mjs'

// NEW-SESSION's G2 part (cases/NEW-SESSION.mjs): New session in a Bot's own chat
// starts one fresh part; a part nobody has talked in yet (a greeting, or a New
// session just made) gets no second one. The new part stays idle until the first
// message, and its first model request carries nothing of the part it left.
export default async function newSession({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const tag = randomUUID().slice(0, 8)
  host.model.reply = body => 'Fixture reply ' + tag + ' #' + body.messages.length
  const bot = await host.bot('create-bot', { name: 'Session Tester', model: 'deepseek-official/deepseek-flash' })
  await until(async () => (await host.bot('chat', { botId: bot.id })).items?.some(item => item.kind === 'bot'), 'the Bot greeted the user')
  await greeted(host, bot)
  const partsOf = async () => {
    const value = (await host.bot('state')).bots.find(entry => entry.id === bot.id)
    return { current: value.sessionId ?? value.id, earlier: value.parts ?? [] }
  }
  const talk = async (text) => {
    await host.bot('send', { sessionId: bot.id, text, requestId: randomUUID() })
    await until(async () => (await host.bot('chat', { botId: bot.id })).items?.some(item => item.kind === 'user' && item.text?.includes(text)), 'the message reached the current part')
    await until(async () => !(await host.bot('state')).partsRunning?.[(await partsOf()).current], 'the Bot answered')
  }
  const staysAt = async (parts, why) => {
    await delay(2500)
    assert.deepEqual(await partsOf(), parts, why)
  }

  const first = await partsOf()
  assert.equal(await host.bot('bot-new-part', { botId: bot.id }), false, 'the host turns a New session on a greeting-only part away')
  await staysAt(first, 'a greeting-only part got no New session')

  await talk('First question ' + tag)
  assert.equal(await host.bot('bot-new-part', { botId: bot.id }), true)
  const second = await until(async () => {
    const parts = await partsOf()
    return parts.earlier.length === 1 && parts.current !== first.current ? parts : undefined
  }, 'New session started a fresh part')
  assert.equal(await host.bot('bot-new-part', { botId: bot.id }), false, 'the host turns a New session on an empty part away')
  await staysAt(second, 'an empty part got no second New session')
  const secondChat = await host.bot('chat', { botId: bot.id, partId: second.current, includePartStart: true })
  assert.ok(secondChat.partStart?.time, 'the fresh conversation exposes its start before the first message')
  assert.ok(!(await host.bot('state')).partsRunning?.[second.current], 'an empty part is idle')
  const requests = () => host.model.calls.filter(call => call.sessionId === second.current && (call.body.tools ?? []).length > 0)
  assert.equal(requests().length, 0, 'opening a conversation sends no model request')

  await talk('Second question ' + tag)
  const sent = requests().map(call => JSON.stringify(call.body.messages))
  assert.equal(sent.length, 1, 'the first real message starts one inference')
  assert.ok(sent[0].includes('Second question ' + tag), 'the inference contains the first real message')
  assert.ok(!sent[0].includes('First question ' + tag) && !/\[Handoff · part \d+\]/u.test(sent[0]), 'nothing of the session it left came over')
  note('g2-new-session', { first: first.current, second: second.current })
}
