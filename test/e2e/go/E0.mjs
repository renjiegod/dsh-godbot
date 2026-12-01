import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { greeted, replied, send } from './g2.mjs'

// E0's G2 part (cases/E0.mjs): a deepseek-official/deepseek-flash Bot is created and
// greets; a message reaches its model and the reply reads back in its chat; a
// restart keeps the Bot's session and history; the model catalog offers both
// fixture models with their reasoning levels.
export default async function E0({ makeHost, candidate, note }) {
  const a = await makeHost()
  a.model.models = ['deepseek-flash', 'deepseek-v4-pro']
  await a.install(candidate)
  await a.start()
  const godbot = await openFullTeam(a)
  const marker = 'E0-' + randomUUID()
  const bot = await a.bot('create-bot', { name: 'E0 Worker', model: 'deepseek-official/deepseek-flash' })
  await until(async () => (await a.bot('chat', { botId: bot.id })).items.some(item => item.kind === 'bot'), 'initial Bot greeting')
  await greeted(a, bot)
  const response = 'receipt-' + randomUUID()
  a.model.reply = body => JSON.stringify(body.messages).includes(marker) ? response : 'Acknowledged.'
  await send(a, bot.id, marker)
  await replied(a, bot, response)
  assert.ok(a.model.calls.some(call => JSON.stringify(call.body.messages).includes(marker)))
  const before = await a.bot('chat', { botId: bot.id })
  const turn = before.items.find(item => item.kind === 'bot' && item.text === response)
  assert.ok(turn)
  await a.restart()
  const after = await a.snapshot()
  assert.ok(after.bots.some(row => row.id === bot.id && row.sessionId === before.sessionId))
  const restored = await a.bot('chat', { botId: bot.id })
  assert.equal(restored.sessionId, before.sessionId)
  assert.ok(restored.items.some(row => row.kind === 'bot' && row.turn === turn.turn && row.text === response))
  assert.equal(await openFullTeam(a), godbot)

  // The model header reads the catalog: both fixture models, several reasoning levels.
  const ref = 'deepseek-official/deepseek-flash'
  const { models } = await a.bot('state')
  assert.ok(models.find(entry => entry.ref === ref) && models.find(entry => entry.ref === 'deepseek-official/deepseek-v4-pro'), 'both fixture models are available')
  const { efforts, defaultEffort } = await a.bot('efforts', { ref })
  assert.ok(efforts.length > 1, 'fixture model offers multiple reasoning levels')
  assert.ok(efforts.some(effort => effort.id !== defaultEffort), 'fixture has an alternative reasoning level')
  note('g2-chat-and-restart', { botId: bot.id, sessionId: before.sessionId, turn: turn.turn, fixtureModelCalls: a.model.calls.length, efforts: efforts.length })
}
