import assert from 'node:assert/strict'
import { existsSync } from 'node:fs'
import { readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { randomUUID } from 'node:crypto'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { afterTool, greeted, idle, lastUser, replied, send } from './g2.mjs'

// E4's G2 part (cases/E4.mjs): a model-routed reviewer Bot's tool call that the
// approval policy makes ask shows an approval card; allow runs it exactly once,
// reject never. The Go host has no dsh plugins, so the policy the frozen case
// installs (fixtures/ticket-policy.mjs) is the GODBOT_TEST approval-policy file;
// the upstream write is a Shell append instead of the tickets MCP connector (P4).
export default async function E4({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  await writeFile(join(host.godbotHome, 'test-approval-policy.json'), JSON.stringify({ rules: [
    { tool: 'bash', argPrefix: { command: 'echo E4-TICKET' }, reason: 'Confirm the test ticket update' },
  ] }))
  const reviewer = await host.bot('create-bot', { name: 'Reviewer', model: 'deepseek-official/deepseek-flash', workDir: host.workspace })
  await greeted(host, reviewer)
  const tickets = join(host.workspace, 'tickets.log')
  const writes = async () => existsSync(tickets) ? (await readFile(tickets, 'utf8')).split('\n').filter(Boolean) : []
  const titles = ['Review build ' + randomUUID(), 'Review build ' + randomUUID()]
  host.model.reply = body => {
    const latest = lastUser(body)
    const n = titles.findIndex(title => latest.includes(title))
    if (n >= 0) return [{ type: 'tool_use', name: 'bash', input: { command: 'echo E4-TICKET-' + (n + 1) + ' >> tickets.log && echo written', description: 'Write the review ticket' } }]
    if (!afterTool(body)) return 'Fixture ready.'
    return latest.includes('rejected') ? 'The ticket was not written.' : 'Review recorded.'
  }
  const card = () => until(async () => (await host.bot('state')).work.approvals.find(item => item.botId === reviewer.id), 'the approval card')

  await send(host, reviewer.id, titles[0])
  const first = await card()
  assert.equal(first.tool, 'bash')
  assert.equal(first.reason, 'Confirm the test ticket update')
  assert.deepEqual(await writes(), [], 'nothing is written before the answer')
  assert.equal(await host.bot('approval-answer', { id: first.id, choice: 'allow' }), true)
  await replied(host, reviewer, 'Review recorded.')
  await idle(host, reviewer.id)
  assert.deepEqual(await writes(), ['E4-TICKET-1'], 'allow wrote exactly once')
  await assert.rejects(host.bot('approval-answer', { id: first.id, choice: 'allow' }), /no longer open/u)

  await send(host, reviewer.id, titles[1])
  const second = await card()
  assert.notEqual(second.id, first.id)
  assert.equal(await host.bot('approval-answer', { id: second.id, choice: 'reject' }), true)
  await replied(host, reviewer, 'The ticket was not written.')
  await idle(host, reviewer.id)
  assert.deepEqual(await writes(), ['E4-TICKET-1'], 'reject wrote nothing')
  assert.equal((await host.bot('state')).work.approvals.length, 0)
  note('g2-approval', { reviewer: reviewer.id, writes: (await writes()).length })
}
