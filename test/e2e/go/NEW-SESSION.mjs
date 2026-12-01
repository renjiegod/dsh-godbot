import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { setTimeout as delay } from 'node:timers/promises'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { greeted } from './g2.mjs'

// NEW-SESSION's G2 part (cases/NEW-SESSION.mjs): New session in a Bot's own chat
// starts one fresh part; a part nobody has talked in yet (a greeting, or a New
// session just made) gets no second one; the fresh part's first request opens with
// one opening and carries nothing of the part it left.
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

  const calls = host.model.calls.length
  await talk('Second question ' + tag)
  const sent = host.model.calls.slice(calls).filter(call => (call.body.tools ?? []).length > 0).map(call => JSON.stringify(call.body.messages))
  const handoffs = sent.map(text => (text.match(/\[Handoff · new conversation\]/gu) ?? []).length)
  assert.ok(handoffs.length > 0 && handoffs.every(count => count === 1), 'each request of the fresh part opens with one opening: ' + JSON.stringify(handoffs))
  assert.ok(sent.every(text => !text.includes('First question ' + tag) && !/\[Handoff · part \d+\]/u.test(text)), 'nothing of the session it left came over')
  note('g2-new-session', { first: first.current, second: second.current })
}
