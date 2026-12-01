import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { openFullTeam } from '../native-ui.mjs'
import { afterTool, greeted, idle, lastUser, replied, send } from './g2.mjs'

// DELEGATED-TOOL-DETAILS' G2 part (cases/DELEGATED-TOOL-DETAILS.mjs), on a
// model-routed Bot instead of the Codex CLI Bot (P3): a Shell call's input, output
// and working directory read back through turn-process and chat-tool.
export default async function delegatedTools({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  await writeFile(join(host.workspace, 'fixture-trace.txt'), 'Codex fixture command output\n')
  const worker = await host.bot('create-bot', { name: 'Tool Receiver', model: 'deepseek-official/deepseek-flash', workDir: host.workspace })
  await greeted(host, worker)
  const message = 'GODBOT-EXECUTION-TRACE ' + randomUUID() + ' GODBOT-DELEGATED-TOOL-DETAILS'
  host.model.reply = body => lastUser(body).includes(message)
    ? [{ type: 'tool_use', name: 'bash', input: { command: 'cat fixture-trace.txt', description: 'Read the trace' } }]
    : afterTool(body) ? 'Tool details checked.' : 'Fixture ready.'
  await send(host, worker.id, message)
  const done = await replied(host, worker, 'Tool details checked.')
  await idle(host, worker.id)
  const ref = { botId: worker.id, sessionId: worker.id, turn: done.turn }
  const process = await host.bot('turn-process', ref)
  const event = process.events.find(item => item.type === 'tool' && item.name === 'bash')
  assert.ok(event?.toolId, 'turn-process lists the Shell call')
  assert.equal(event.status, 'completed')
  const toolId = event.toolId
  const { items } = await host.bot('chat', { botId: worker.id, inlineTools: true })
  assert.equal(items.find(item => item.kind === 'tool' && item.turn === done.turn)?.toolId, toolId, 'the chat timeline names the same call')
  const detail = await host.bot('chat-tool', { ...ref, toolId })
  assert.match(JSON.stringify(detail.input), /cat fixture-trace\.txt/u)
  assert.match(JSON.stringify(detail.output), /Codex fixture command output/u)
  assert.equal(detail.cwd, host.workspace, 'the call ran in the Bot\'s working directory')
  await assert.rejects(host.bot('chat-tool', { ...ref, turn: done.turn + 5, toolId }), /unavailable|not found|no longer|Unknown/iu)
  note('g2-tool-details', { botId: worker.id, turn: done.turn, toolId })
}
