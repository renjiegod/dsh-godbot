import assert from 'node:assert/strict'
import { readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { until } from '../host.mjs'
import { openBotChat, openFullTeam } from '../native-ui.mjs'

export default async function newSessionAfterHandoff({ makeHost, candidate, note }) {
  const host = await makeHost()
  const fixture = new URL('../../external/fixtures/fake-codex.mjs', import.meta.url)
  const codexLog = join(host.bin, 'fresh-conversation-codex.jsonl')
  await writeFile(join(host.bin, 'codex'), `#!/usr/bin/env node
if (process.argv.includes('--version')) console.log('codex-cli 0.171.0 fixture');
else if (process.argv.includes('status')) console.log('Logged in using ChatGPT');
else {
  process.argv.push('--record', ${JSON.stringify(codexLog)});
  import(${JSON.stringify(fixture.href)}).catch(error => { console.error(error); process.exitCode = 1; });
}
`, { mode: 0o700 })
  const nativeTurns = async () => (await readFile(codexLog, 'utf8')).trim().split('\n')
    .map(line => JSON.parse(line)).filter(row => row.method === 'turn/start').length
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const bot = await host.bot('create-bot', { name: 'Codex handoff tester', model: 'local-codex-cli/default' })
  const chat = cursor => host.bot('chat', { botId: bot.id, cursor })
  const state = () => host.bot('state')
  const first = await until(async () => {
    const current = await chat()
    return current.items.some(item => item.kind === 'bot') && current.sessionId
  }, 'Codex greeted the user')
  const log = () => host.bot('diagnostics-log')

  // The CLI condenses its own context inside a turn and leaves the part far below the
  // check line: it made the room itself, so the conversation stays in its part.
  const replies = async () => (await chat()).items.filter(item => item.kind === 'bot').length
  const answered = await replies()
  await host.bot('send', { sessionId: first, text: 'Keep going on the fixture task self-compact' })
  await until(async () => await replies() > answered && (await state()).partsRunning?.[first] !== true, 'Codex answered after condensing on its own')
  await until(async () => (await log()).includes('The agent CLI condensed the conversation on its own'), 'the CLI compaction is in the diagnostics log')
  await new Promise(resolve => setTimeout(resolve, 1_500))
  assert.equal((await chat()).sessionId, first, 'a conversation the CLI condensed below the check line stays in its part')
  assert.ok(!(await log()).includes('The conversation moved on to a fresh part'))

  // The fixture reports a context size past the hard limit after this turn.
  const prompt = 'Finish the Codex fixture task grow:430000'
  await host.bot('send', { sessionId: first, text: prompt })
  // The fresh part takes its handoff note in a turn of its own, which starts a moment
  // after the chat shows the part: not running alone is also true before that turn, and
  // the restart below would then cut it off.
  const continued = await until(async () => {
    const current = await chat()
    if (current.sessionId === first || !current.items.some(item => item.kind === 'divider')) return
    const stats = await host.bot('run-stats', { botId: bot.id })
    if (!(stats?.sessionStats?.turns >= 1)) return
    const team = await state()
    return team.partsRunning?.[current.sessionId] !== true && (await chat()).sessionId === current.sessionId && current
  }, 'Codex handed off the conversation to another session').catch(async error => {
    const [current, log] = await Promise.all([chat(), host.bot('diagnostics-log')])
    const items = current.items.map(({ kind, text }) => ({ kind, text: text?.slice(0, 200) })).slice(-8)
    const contextLog = log.split('\n').filter(line => /part|Codex|steward|context|compaction/i.test(line)).slice(-12)
    throw new Error(error.message + '\n' + JSON.stringify({ items, contextLog }))
  })
  assert.equal(continued.items.some(item => item.kind === 'user'), false)
  assert.ok(continued.cursor, 'the handoff retained earlier messages in the same conversation')
  assert.ok((await chat(continued.cursor)).items.some(item => item.kind === 'user' && item.text === prompt))
  assert.notEqual((await state()).newSessions?.[bot.id], 'empty', 'the host counts messages before the handoff')
  assert.ok((await log()).includes('The conversation moved on to a fresh part'), 'the move and its reason are in the diagnostics log')
  const conversationOf = async part => (await state()).bots.find(item => item.id === bot.id).conversations.find(item => item.parts.includes(part))
  assert.deepEqual(await conversationOf(continued.sessionId), { id: first, head: continued.sessionId, parts: [first, continued.sessionId], current: true },
    'the handoff keeps one conversation with the first part\'s ID')

  await host.restart()
  await openFullTeam(host)
  await openBotChat(host, bot)
  const { page } = host
  const button = page.locator('.bt-head .bt-new-session')
  await page.getByText(/^上下文已交接/u).waitFor()
  await until(async () => (await button.getAttribute('data-state')) === 'ready', 'New session stays available after the handoff and restart')
  const beforeOpen = await nativeTurns()
  await button.click()

  const fresh = await until(async () => {
    const current = await chat()
    return current.sessionId !== continued.sessionId && (await state()).newSessions?.[bot.id] === 'empty' && current
  }, 'the button opened a fresh conversation')
  assert.equal(fresh.cursor, null, 'the fresh conversation has its own history')
  assert.equal(await host.bot('bot-new-part', { botId: bot.id }), false, 'an unused conversation still blocks a duplicate')
  assert.ok(!(await state()).emptyParts?.[bot.id]?.includes(first), 'the part with the original messages stays in the switcher')
  if (candidate.kind === 'go') {
    await page.locator('.bt-part-fresh').waitFor()
    assert.ok(!(await state()).partsRunning?.[fresh.sessionId], 'the fresh conversation is idle')
    assert.equal(await nativeTurns(), beforeOpen, 'creating a fresh conversation sends no Codex turn')
  }

  // Opening the conversation by its ID opens it whole, at the part it went on in.
  assert.equal(await host.bot('bot-open-part', { botId: bot.id, sessionId: first }), true)
  const reopened = await chat()
  assert.equal(reopened.sessionId, continued.sessionId, 'the conversation opens at its head')
  assert.ok(reopened.cursor, 'its earlier part is still one page up')
  assert.ok((await chat(reopened.cursor)).items.some(item => item.kind === 'user' && item.text === prompt), 'the prior transcript is still readable')
  assert.deepEqual(await conversationOf(first), { id: first, head: continued.sessionId, parts: [first, continued.sessionId], current: true })
  assert.equal(await host.bot('bot-open-part', { botId: bot.id, sessionId: first }), false, 'opening the conversation on screen changes nothing')
  note('new-session-after-handoff', { previous: first, continued: continued.sessionId, fresh: fresh.sessionId })
}
