import assert from 'node:assert/strict'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { greeted, idle, lastUser, send } from './g2.mjs'

// BOT-USER-FOLLOWUP's G2 part (cases/BOT-USER-FOLLOWUP.mjs), on a model-routed Bot
// instead of the Codex CLI Bot (P3): the user's follow-up waits in the queue
// while the Bot works; steering it (session/updateQueue, kind steer, what the
// composer's "Steer queued message" sends) runs it in the next turn; stop-chat
// then stops that turn and the chat reads it back.
export default async function botUserFollowup({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const worker = await host.bot('create-bot', { name: 'Release Assistant', model: 'deepseek-official/deepseek-flash' })
  await greeted(host, worker)
  const request = 'Run the release verification for this fixture.'
  const followup = 'GODBOT-USER-FOLLOWUP Why so long?'
  const working = Promise.withResolvers()
  const answering = Promise.withResolvers()
  host.model.reply = async body => {
    const latest = lastUser(body)
    if (latest.includes(followup)) { await answering.promise; return 'This answer belongs to the stopped turn.' }
    if (latest.includes(request)) { await working.promise; return 'This reply belongs to the steered-away call.' }
    return 'Fixture acknowledged.'
  }
  const chat = () => host.bot('chat', { botId: worker.id, inlineTools: true, turnStatuses: true })
  try {
    await send(host, worker.id, request)
    await until(() => host.model.calls.some(call => lastUser(call.body).includes(request)), 'the Bot is working')
    const requestTurn = (await chat()).items.find(row => row.kind === 'user' && row.text === request).turn
    await send(host, worker.id, followup)
    const queued = await until(async () => {
      const state = await host.rpc('session/state', { request: { sessionId: worker.id } })
      return state.queue.nextTurn.find(item => JSON.stringify(item.content).includes(followup))
    }, 'the follow-up waits in the queue')
    await host.rpc('session/updateQueue', { request: { sessionId: worker.id, itemId: queued.id, action: { kind: 'steer' } } })
    await until(() => host.model.calls.some(call => lastUser(call.body).includes(followup)), 'the steered follow-up reached the model')
    const rows = async () => {
      const { items } = await chat()
      const turn = items.find(row => row.kind === 'user' && row.text === followup)?.turn
      return items.filter(row => turn !== undefined && row.turn === turn)
    }
    const followupTurn = (await until(async () => (await rows()).length && rows(), 'the follow-up has its turn'))[0].turn
    assert.equal(followupTurn, requestTurn + 1, 'the steered follow-up runs in the next turn')
    assert.equal(await host.bot('stop-chat', { botId: worker.id, sessionId: worker.id }), true)
    answering.resolve()
    working.resolve()
    await idle(host, worker.id)
    const stopped = await until(async () => (await rows()).find(row => row.kind === 'turn-status'), 'the chat reads the stop')
    assert.equal(stopped.status, 'stopped')
    assert.deepEqual((await rows()).map(row => row.kind === 'tool' ? row.name : row.text ?? row.status), [followup, 'stopped'])
    assert.ok(!(await chat()).items.some(row => row.kind === 'bot' && /belongs to the/u.test(row.text ?? '')), 'neither cut call replied')
    note('g2-steered-followup', { requestTurn, followupTurn })
  } finally {
    working.resolve()
    answering.resolve()
  }
}
