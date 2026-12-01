import assert from 'node:assert/strict'
import { openFullTeam } from '../native-ui.mjs'
import { idle, lastUser, replied, send } from './g2.mjs'

const humanText = 'HUMAN-CHECK-FIXTURE'
const tool = (name, input) => [{ type: 'tool_use', name, input }]

// WORKSPACE-CAPABILITIES' G2 part (cases/WORKSPACE-CAPABILITIES.mjs): a model-routed
// Bot calls a team tool (remember) in a direct turn; the tool timeline and the
// tool's result read back, and the memory panel shows the entry.
export default async function capabilities({ makeHost, candidate, note }) {
  const host = await makeHost()
  const invoked = new Set()
  host.model.reply = body => {
    const latest = lastUser(body)
    if (latest.includes(humanText)) {
      if (invoked.has(humanText)) return humanText + '-REPORT'
      invoked.add(humanText)
      return tool('remember', { text: humanText + ' prefers concise answers.' })
    }
    if (JSON.stringify(body.messages).includes(humanText)) return humanText + '-REPORT'
    return 'Fixture answer'
  }
  await host.install(candidate)
  await host.start()
  const member = await openFullTeam(host)
  const part = (await host.bot('state')).bots.find(row => row.id === member).sessionId
  await send(host, member, humanText)
  const report = await replied(host, member, humanText + '-REPORT')
  await idle(host, part)
  const saved = 'Saved to your memory, in MEMORY.md (MEMORY.md: 44 of 8000 characters). Your other conversations see it at their next step; recall finds it now.'
  const results = host.model.calls.filter(call => call.sessionId === part).flatMap(call => call.body.messages)
    .flatMap(message => Array.isArray(message.content) ? message.content : []).filter(block => block.type === 'tool_result')
  assert.equal(JSON.stringify(results.at(-1)?.content), JSON.stringify([{ type: 'text', text: saved }]), 'the model read the tool result')

  const { items } = await host.bot('chat', { botId: member, sessionId: part, inlineTools: true })
  const row = items.find(item => item.kind === 'tool' && item.turn === report.turn)
  assert.ok(row?.toolId, 'the tool timeline shows the call')
  const detail = await host.bot('chat-tool', { botId: member, sessionId: part, turn: report.turn, toolId: row.toolId })
  assert.match(JSON.stringify(detail.output), /Saved to your memory/u)
  assert.match(JSON.stringify(detail.input), /HUMAN-CHECK-FIXTURE prefers concise answers/u)
  const process = await host.bot('turn-process', { botId: member, sessionId: part, turn: report.turn })
  assert.ok(process.events.some(event => (event.name ?? event.tool) === 'remember' || JSON.stringify(event).includes('remember')), 'the turn process lists the call')
  const memory = await host.bot('memory-view', { botId: member })
  assert.ok(JSON.stringify(memory).includes(humanText + ' prefers concise answers.'), 'the memory panel shows the entry')
  note('g2-team-tool', { botId: member, turn: report.turn, toolId: row.toolId })
}
