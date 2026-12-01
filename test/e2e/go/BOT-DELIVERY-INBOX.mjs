import assert from 'node:assert/strict'
import { openFullTeam } from '../native-ui.mjs'
import { afterTool, greeted, idle, lastUser, replied, send } from './g2.mjs'

// BOT-DELIVERY-INBOX's G2 part (cases/BOT-DELIVERY-INBOX.mjs): a model Bot calls
// list_bots, twice in one step, and the results go back in the model's order.
export default async function botDeliveryInbox({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const sender = await host.bot('create-bot', { name: 'Inbox Sender', model: 'deepseek-official/deepseek-flash' })
  const recipient = await host.bot('create-bot', { name: 'Inbox Recipient', model: 'deepseek-official/deepseek-flash' })
  for (const bot of [sender, recipient]) await greeted(host, bot)
  const request = 'OPS-146 check who is on the team'
  host.model.reply = body => lastUser(body).includes(request)
    ? [{ type: 'tool_use', id: 'toolu_g2_first', name: 'list_bots', input: { bot: 'Inbox Recipient' } },
        { type: 'tool_use', id: 'toolu_g2_second', name: 'list_bots', input: {} }]
    : afterTool(body) ? 'Team listed.' : 'Fixture acknowledged.'
  await send(host, sender.id, request)
  await replied(host, sender, 'Team listed.')
  await idle(host, sender.id)
  const next = host.model.calls.filter(call => call.sessionId === sender.id).at(-1)
  const results = next.body.messages.flatMap(message => Array.isArray(message.content) ? message.content : []).filter(block => block.type === 'tool_result')
  assert.deepEqual(results.map(block => block.tool_use_id), ['toolu_g2_first', 'toolu_g2_second'], 'results in the model\'s order')
  const text = block => block.content.map(part => part.text).join('')
  assert.equal(text(results[0]), 'Bots:\n- Inbox Recipient (model deepseek-official/deepseek-flash)\n  now: idle\n\nGroup chats: Inbox Recipient is in none you can see.')
  assert.match(text(results[1]), /^Bots:\n- GodBot \(Team Lead, Main Bot\)\n {2}now: idle\n- Inbox Sender \(model deepseek-official\/deepseek-flash, you\)\n- Inbox Recipient/u)
  note('g2-list-bots', { senderId: sender.id, results: results.length })
}
