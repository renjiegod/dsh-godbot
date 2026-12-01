import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { greeted } from './g2.mjs'

// A 1×1 PNG.
const PIXEL = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==', 'base64')

// DRAFT-ATTACHMENTS' G2 part (cases/DRAFT-ATTACHMENTS.mjs): an image goes out with a
// message, and the model receives it as image input.
export default async function draftAttachments({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const tag = randomUUID().slice(0, 8)
  host.model.reply = () => 'Fixture reply ' + tag
  const first = await host.bot('create-bot', { name: 'Draft Keeper', model: 'deepseek-official/deepseek-flash' })
  const other = await host.bot('create-bot', { name: 'Draft Visitor', model: 'deepseek-official/deepseek-flash' })
  for (const bot of [first, other]) await greeted(host, bot)
  const text = 'Look at this ' + tag
  const before = host.model.calls.length
  const staged = await host.bot('stage-image', { mediaType: 'image/png', data: PIXEL.toString('base64') })
  await host.bot('send', { sessionId: first.id, text, images: [staged.id], requestId: randomUUID() })
  const call = await until(async () => host.model.calls.slice(before).find(entry => JSON.stringify(entry.body.messages).includes(text)), 'the message reached the model')
  const sent = JSON.stringify(call.body.messages)
  assert.ok(/image/u.test(sent) && sent.includes(PIXEL.toString('base64').slice(0, 24)), 'the image went out with the message')
  note('g2-image-input', { botId: first.id })
}
