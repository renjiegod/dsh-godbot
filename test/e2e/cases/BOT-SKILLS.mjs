import assert from 'node:assert/strict'
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import { dirname, join } from 'node:path'
import { until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'

const name = 'verify'
const builtIn = 'deepseek-official/deepseek-flash'
const markdown = (description, body) => `---\nname: ${name}\ndescription: ${description}\n---\n${body}\n`

export default async function botSkills({ makeHost, candidate, note }) {
  const host = await makeHost()
  const fixture = new URL('../../external/fixtures/fake-codex.mjs', import.meta.url)
  const record = join(host.root, 'codex-skills.jsonl')
  await writeFile(join(host.bin, 'codex'), `#!/usr/bin/env node
process.env.GODBOT_E2E_GATE_DIR = ${JSON.stringify(host.workspace)}
if (process.argv.includes('--version')) console.log('codex-cli 0.172.0 fixture')
else if (process.argv.includes('status')) console.log('Logged in using ChatGPT')
else {
  process.argv.push('--record', ${JSON.stringify(record)})
  await import(${JSON.stringify(fixture.href)})
}
`, { mode: 0o700 })
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)

  const create = (label, model = builtIn) => host.bot('create-bot', { name: label, model, workDir: host.workspace })
  const first = await create('First verifier')
  const second = await create('Second verifier')
  const native = await create('CLI verifier', 'local-codex-cli/gpt-5.1-codex')
  const chat = (bot, sessionId = bot.id) => host.bot('chat', { botId: bot.id, sessionId })
  const state = () => host.bot('state')
  const waitReply = (bot, result, sessionId = bot.id) => until(async () => {
    const items = (await chat(bot, sessionId)).items
    return items.some(row => row.kind === 'bot' && row.text?.includes(result)) &&
      !(await state()).partsRunning?.[sessionId]
  }, result)
  for (const bot of [first, second, native]) {
    await until(async () => (await chat(bot)).items.some(row => row.kind === 'bot') &&
      !(await state()).partsRunning?.[bot.id], bot.name + ' finished greeting')
  }
  const fileFor = bot => join(host.home, 'godbot', 'web', 'team-workspace', 'skills', 'bots', bot.id, name, 'SKILL.md')
  const firstBody = markdown('Check the first workflow.', 'FIRST_VERIFICATION_RESULT')
  const secondBody = markdown('Check the second workflow.', 'SECOND_VERIFICATION_RESULT')
  const nativeBody = markdown('Check the CLI workflow.', 'NATIVE_VERIFICATION_RESULT')
  for (const [bot, body] of [[second, secondBody], [native, nativeBody]]) {
    const file = fileFor(bot)
    await mkdir(dirname(file), { recursive: true })
    await writeFile(file, body)
  }
  await host.bot('capability-save', { name: 'shared-review', kind: 'skill', description: 'Shared review guidance.', content: 'Check the shared report.' })
  await host.bot('bot-capability', { botId: first.id, name: 'shared-review', attached: true })

  const toolTurn = async ({ bot, sessionId = bot.id, task, tool, input, expected, includes = [], excludes = [] }) => {
    let called = false
    const finished = 'Verified ' + task
    host.model.reply = (body, request) => {
      if (request.sessionId !== sessionId) return 'Fixture acknowledged.'
      const latest = JSON.stringify(body.messages.at(-1)?.content ?? '')
      if (called && latest.includes('"tool_result"')) {
        assert.ok(latest.includes(expected), latest)
        return finished
      }
      if (!latest.includes(task)) return 'Fixture acknowledged.'
      assert.ok(body.tools.some(entry => entry.name === tool), tool)
      const messages = JSON.stringify(body.messages)
      const catalog = body.messages.flatMap(message => message.content ?? [])
        .findLast(block => block.text?.includes('Skills for this Bot.'))?.text ?? ''
      for (const marker of includes) assert.ok(messages.includes(marker), marker)
      for (const marker of excludes) assert.ok(!catalog.includes(marker), marker)
      called = true
      return [{ type: 'tool_use', name: tool, input }]
    }
    await host.bot('send', { sessionId, text: task })
    await waitReply(bot, finished, sessionId)
  }

  await toolTurn({ bot: first, task: 'Save this personal workflow.', tool: 'save_bot_skill',
    input: { name, content: firstBody }, expected: 'Saved ' })
  assert.equal(await readFile(fileFor(first), 'utf8'), firstBody)
  await toolTurn({ bot: first, task: 'Check the verification procedure.', tool: 'read_bot_skill', input: { name },
    expected: 'FIRST_VERIFICATION_RESULT', includes: ['Check the first workflow.', 'Shared review guidance.'],
    excludes: ['Check the second workflow.', 'FIRST_VERIFICATION_RESULT'] })
  await toolTurn({ bot: second, task: 'Check the second verification procedure.', tool: 'read_bot_skill', input: { name },
    expected: 'SECOND_VERIFICATION_RESULT', includes: ['Check the second workflow.'],
    excludes: ['Check the first workflow.', 'SECOND_VERIFICATION_RESULT'] })

  await writeFile(fileFor(first), markdown('Check the updated workflow.', 'UPDATED_VERIFICATION_RESULT'))
  await toolTurn({ bot: first, task: 'Verify with the latest steps.', tool: 'read_bot_skill', input: { name },
    expected: 'UPDATED_VERIFICATION_RESULT', includes: ['Check the updated workflow.'], excludes: ['UPDATED_VERIFICATION_RESULT'] })
  assert.ok(await host.bot('bot-new-part', { botId: first.id }))
  const sessionId = await until(async () => {
    const current = (await state()).bots.find(bot => bot.id === first.id)?.sessionId
    return current && current !== first.id && current
  }, 'first Bot switched to a new conversation')
  await toolTurn({ bot: first, sessionId, task: 'Verify in the new conversation.', tool: 'read_bot_skill', input: { name },
    expected: 'UPDATED_VERIFICATION_RESULT', includes: ['Check the updated workflow.'], excludes: ['UPDATED_VERIFICATION_RESULT'] })

  await host.bot('send', { sessionId: native.id, text: 'GODBOT-READ-OWN-SKILL verify' })
  await waitReply(native, 'NATIVE_VERIFICATION_RESULT')
  const trace = (await readFile(record, 'utf8')).trim().split('\n').map(line => JSON.parse(line))
  const nativePrompts = JSON.stringify(trace.filter(row => row.method === 'turn/start'))
  assert.match(nativePrompts, /Check the CLI workflow\./)
  assert.doesNotMatch(nativePrompts, /Check the (first|second|updated) workflow\.|NATIVE_VERIFICATION_RESULT/)
  note('bot-skills', { separateSameNameSkills: true, sharedSkill: true, newSession: true, editedInPlace: true, nativeMcpRead: true })
}
