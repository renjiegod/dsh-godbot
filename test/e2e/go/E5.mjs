import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { greeted, lastUser, replied } from './g2.mjs'

const recovery = 'DeepSeek Harness restarted while you were working on this'

// E5's G2 part (cases/E5.mjs): the same request id twice is one message; after a
// SIGKILL in the middle of the Bot's turn the next start resumes it once and the
// model receives the continuation; the request id still answers once.
export default async function E5({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const worker = await host.bot('create-bot', { name: 'Commit-before', model: 'deepseek-official/deepseek-flash' })
  await greeted(host, worker)
  const id = randomUUID()
  const marker = 'E5-' + id
  const seen = new Set()
  const gate = Promise.withResolvers()
  host.model.reply = async (body, call) => {
    const latest = lastUser(body)
    if (latest.includes(recovery)) return 'Finished'
    if (latest.includes(marker)) {
      seen.add(call.id)
      await gate.promise
      return 'Finished'
    }
    return 'Fixture ready.'
  }
  const sendOnce = () => host.bot('send', { sessionId: worker.id, text: 'Record a receipt for ' + marker, requestId: id })
  const [a, b] = await Promise.all([sendOnce(), sendOnce()])
  assert.equal(a, true)
  assert.deepEqual(b, a)
  try {
    await until(() => seen.size === 1, 'the Bot session entered its turn')
    await host.stop('SIGKILL')
  } finally {
    gate.resolve()
  }
  await host.start()
  assert.equal(await sendOnce(), true)
  await replied(host, worker, 'Finished')
  const continued = () => host.model.calls.filter(call => call.sessionId === worker.id && lastUser(call.body).includes(recovery))
  await until(() => continued().length === 1, 'the model received the continuation')
  const prompts = (await host.rpc('session/events', { request: { address: { kind: 'session', sessionId: worker.id } } }))
    .records.map(record => record.event).filter(event => event.type === 'user/message' && event.data.source?.kind === 'user')
    .map(event => JSON.stringify(event.data.content))
  assert.equal(prompts.filter(line => line.includes(marker)).length, 1, 'one message for the request id')
  assert.equal(seen.size, 1)
  assert.equal(continued().length, 1)
  note('g2-resumed-after-crash', { fixtureSubmissions: seen.size, continuations: continued().length })
}
