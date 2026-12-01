import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { greeted, replied, send } from './g2.mjs'

// CONVERSATION-TOOLS' G2 part (cases/CONVERSATION-TOOLS.mjs): a message to a model
// Bot gets its long reply, which reads back whole in the chat.
export default async function conversationTools({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await host.bot('set-prefs', { layout: 'conversation' })
  await openFullTeam(host)
  const bot = await host.bot('create-bot', { name: 'Toolbar Tester', model: 'deepseek-official/deepseek-flash' })
  await until(async () => (await host.bot('chat', { botId: bot.id })).items?.some(item => item.kind === 'bot'), 'the Bot finished its greeting')
  await greeted(host, bot)
  const marker = 'Toolbar reply ' + randomUUID()
  const answer = marker + '\n\n' + Array.from({ length: 25 }, (_, i) => `Line ${i + 1}: This reply fills the scroll area.`).join('\n\n')
  host.model.reply = () => answer
  await send(host, bot.id, 'Check the last reply toolbar')
  const message = await replied(host, bot, answer)
  assert.ok(message.text.endsWith('Line 25: This reply fills the scroll area.'))
  note('g2-long-reply', { botId: bot.id, turn: message.turn, length: message.text.length })
}
