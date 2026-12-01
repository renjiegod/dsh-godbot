import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { createServer } from 'node:http'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'

// A user steers a model-routed Bot's private chat (G2, contracts/semantics:
// SEM-CANCEL-008, SEM-CANCEL-009, SEM-TURN-003). The steer goes in through the
// session controller (session/prompt, mode steer), as the composer sends it.
//  - While the model call runs, a steer cuts it: no reply goes out for the cut
//    turn, and the next turn carries the first message and the steer.
//  - While a tool runs, a steer does not cut it: two steers join the next step
//    of the same turn, in order, after the tool's result.
//  - stop-chat after a steered turn leaves the Bot idle and the turn stopped.
const cutStart = 'STEER-CUT-FIXTURE prepare the inventory report'
const cutSteer = 'STEER-CUT-FIXTURE-2 include the warehouse totals'
const cutDone = 'Prepared the report with the warehouse totals.'
const stepStart = 'STEER-STEP-FIXTURE check the shipping status page'
const stepFirst = 'STEER-STEP-FIXTURE-2 also note the carrier'
const stepSecond = 'STEER-STEP-FIXTURE-3 and the expected date'
const stepDone = 'Checked the status page with the carrier and the expected date.'
const stopStart = 'STEER-STOP-FIXTURE start the long audit'
const stopSteer = 'STEER-STOP-FIXTURE-2 only the first shelf'
const lastUser = body => JSON.stringify(body.messages.findLast(message => message.role === 'user')?.content ?? '')
const sent = body => JSON.stringify(body.messages)

async function statusPage() {
  const held = Promise.withResolvers()
  let requests = 0
  const server = createServer(async (req, res) => {
    if (req.url !== '/status') {
      res.writeHead(404)
      return res.end()
    }
    requests++
    await held.promise
    res.writeHead(200, { 'content-type': 'text/plain; charset=utf-8' })
    res.end('Shipment STEER-STATUS is in transit.')
  })
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
  return {
    url: 'http://127.0.0.1:' + server.address().port + '/status',
    requests: () => requests,
    release: () => held.resolve(),
    close: () => { held.resolve(); server.closeAllConnections(); server.close() },
  }
}

export default async function g2Steer({ makeHost, candidate, note }) {
  const host = await makeHost()
  const page = await statusPage()
  const cutGate = Promise.withResolvers()
  const stopGate = Promise.withResolvers()
  try {
    host.model.reply = async body => {
      const latest = lastUser(body)
      const all = sent(body)
      if (latest.includes(cutSteer)) return cutDone
      if (latest.includes(cutStart)) {
        await cutGate.promise
        return 'This reply belongs to the cut model call.'
      }
      if (latest.includes(stepSecond)) return stepDone
      if (latest.includes(stepStart)) return [{ type: 'tool_use', name: 'web_fetch', input: { url: page.url } }]
      if (latest.includes(stopSteer) || latest.includes(stopStart)) {
        await stopGate.promise
        return 'This reply belongs to the stopped turn.'
      }
      if (all.includes(stepStart)) return 'Waiting for the status page.'
      return 'Fixture ready.'
    }
    await host.install(candidate)
    await host.start()
    const bot = await openFullTeam(host)
    const part = (await host.bot('state')).bots.find(row => row.id === bot).sessionId
    const calls = text => host.model.calls.filter(call => call.sessionId === part && sent(call.body).includes(text))
    const idle = () => until(async () => !(await host.bot('state')).partsRunning?.[part], 'the Bot is idle')
    const chat = () => host.bot('chat', { botId: bot, sessionId: part, turnStatuses: true })
    const steer = text => host.rpc('session/prompt', {
      request: { requestId: randomUUID(), sessionId: part, mode: 'steer', content: [{ type: 'text', text }] },
    })
    const reply = text => until(async () => (await chat()).items.find(item => item.kind === 'bot' && item.text === text),
      'the conversation shows ' + text)
    const userTurn = async text => (await chat()).items.find(item => item.kind === 'user' && item.text === text)?.turn
    await idle()

    // 1. A steer during the model call cuts it and the next turn carries both messages.
    await host.bot('send', { sessionId: part, text: cutStart, requestId: randomUUID() })
    await until(() => calls(cutStart).length === 1, 'the first model call is running')
    await steer(cutSteer)
    const carried = await reply(cutDone)
    cutGate.resolve()
    await idle()
    assert.equal(calls(cutStart).length, 2, 'the cut call and the carried turn')
    const carriedCall = calls(cutSteer)
    assert.equal(carriedCall.length, 1)
    const carriedText = sent(carriedCall[0].body)
    assert.ok(carriedText.indexOf(cutStart) < carriedText.indexOf(cutSteer), 'the carried turn reads the first message, then the steer')
    assert.doesNotMatch(carriedText, /belongs to the cut model call/u)
    const cutTurn = await userTurn(cutStart)
    assert.equal(carried.turn, cutTurn + 1, 'the steer runs in the next turn')
    assert.ok(!(await chat()).items.some(item => item.kind === 'bot' && /belongs to the cut model call/u.test(item.text ?? '')))

    // 2. A steer while a tool runs joins the next step of the same turn.
    const before = host.model.calls.length
    await host.bot('send', { sessionId: part, text: stepStart, requestId: randomUUID() })
    await until(() => page.requests() === 1, 'the tool is running')
    await steer(stepFirst)
    await steer(stepSecond)
    await delay(1500)
    assert.equal(page.requests(), 1, 'the steers did not cut the running tool')
    page.release()
    const merged = await reply(stepDone)
    await idle()
    const stepCalls = host.model.calls.slice(before).filter(call => call.sessionId === part)
    assert.equal(stepCalls.length, 2, 'one call for the tool, one after it with both steers')
    const nextStep = sent(stepCalls[1].body)
    assert.ok(nextStep.includes('Shipment STEER-STATUS is in transit.'), 'the tool result came back')
    assert.ok(nextStep.indexOf('Shipment STEER-STATUS') < nextStep.indexOf(stepFirst) && nextStep.indexOf(stepFirst) < nextStep.indexOf(stepSecond),
      'both steers follow the tool result, in order')
    assert.equal(merged.turn, await userTurn(stepStart), 'the steers stayed in the same turn')

    // 3. stop-chat after a steer: the Bot is idle and the turn reads stopped.
    await host.bot('send', { sessionId: part, text: stopStart, requestId: randomUUID() })
    await until(() => calls(stopStart).length === 1, 'the audit turn is running')
    await steer(stopSteer)
    await until(() => calls(stopSteer).length === 1, 'the steered audit turn is running')
    assert.equal(await host.bot('stop-chat', { botId: bot, sessionId: part }), true)
    stopGate.resolve()
    await idle()
    const stoppedTurn = (await userTurn(stopStart)) + 1
    const status = await until(async () => (await chat()).items.find(item => item.kind === 'turn-status' && item.turn === stoppedTurn),
      'the steered turn reads stopped')
    assert.equal(status.status, 'stopped')
    assert.ok(!(await chat()).items.some(item => item.kind === 'bot' && /belongs to the stopped turn/u.test(item.text ?? '')))

    const events = (await host.rpc('session/events', { request: { address: { kind: 'session', sessionId: part }, maxMessages: 80 } }))
      .records.map(record => record.event).filter(event => event.type === 'user/message' && event.data.source?.kind === 'user')
      .map(event => JSON.stringify(event.data.content))
    for (const text of [cutStart, cutSteer, stepStart, stepFirst, stepSecond, stopStart, stopSteer]) {
      assert.equal(events.filter(line => line.includes(text)).length, 1, text + ' is in the log once')
    }
    note('steered-model-chat', { cutTurn, carriedTurn: carried.turn, stepTurn: merged.turn, stoppedTurn, fixtureModelCalls: host.model.calls.length })
  } finally {
    cutGate.resolve()
    stopGate.resolve()
    page.close()
  }
}

const delay = ms => new Promise(resolve => setTimeout(resolve, ms))
