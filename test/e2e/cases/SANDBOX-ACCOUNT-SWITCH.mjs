import assert from 'node:assert/strict'
import { mkdir, readFile, realpath, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { until } from '../host.mjs'
import { openBotChat, openFullTeam } from '../native-ui.mjs'

export default async function sandboxAccountSwitch({ makeHost, candidate, note }) {
  const host = await makeHost()
  const workDir = await realpath(host.workspace)
  const account = 'fixture-antigravity'
  const registry = join(host.root, 'sandbox-registry')
  const launcher = join(host.root, 'fixture-sandbox.mjs')
  const acp = new URL('../../external/fixtures/fake-acp.mjs', import.meta.url)
  host.env.GODBOT_SANDBOX_ACCOUNTS_DIR = registry
  await mkdir(registry, { mode: 0o700 })
  await writeFile(join(registry, account + '.json'), JSON.stringify({
    id: account, name: 'Fixture sandbox', machineId: 'a'.repeat(32), uid: 1000,
    programs: { antigravity: '/guest/bin/agy' }, ssh: [process.execPath, launcher], start: ['/usr/bin/true'],
    workspaces: [{ hostPath: workDir, guestPath: '/guest/work', filesystem: 'virtiofs', source: 'fixture', readOnly: false }],
  }), { mode: 0o600 })
  await writeFile(launcher, `
const action = process.argv[process.argv.indexOf('-c') + 2]
if (action === 'check') console.log('ready')
else if (action === 'stdio') {
  process.argv.push('--agy-modes', '--uuid-sessions')
  await import(${JSON.stringify(acp.href)})
} else if (action === 'terminal' || process.argv.includes('-R')) {
  console.log('ready')
  process.stdin.resume()
} else if (action !== 'stop') process.exitCode = 1
`, { mode: 0o600 })
  await writeFile(join(host.bin, 'agy'), `#!/usr/bin/env node
if (process.argv.includes('--version')) console.log('agy 1.0.0 fixture')
else {
  process.argv.push('--agy-modes', '--uuid-sessions')
  import(${JSON.stringify(acp.href)}).catch(error => { console.error(error); process.exitCode = 1 })
}
`, { mode: 0o700 })

  const owner = request => host.rpc('godbot/dispatch', { request })
  await host.install(candidate)
  await host.start()
  await owner({ action: 'sandbox-settings-set', enabled: true })
  await openFullTeam(host)
  const bot = await host.bot('create-bot', { name: 'Sandbox switch tester', model: `local-sandbox-antigravity-${account}/default`, workDir })
  const first = bot.sessionId ?? bot.id
  const chat = body => host.bot('chat', { botId: bot.id, ...body })
  const state = () => host.bot('state')
  const stateFile = join(host.home, 'godbot/web/team-workspace/state.json')
  const readState = async () => JSON.parse(await readFile(stateFile, 'utf8'))
  const readNative = async part => (await readState()).localAgents?.sessions?.[part]
  const previousText = 'Fixture message on the sandbox account'
  await host.bot('send', { sessionId: first, text: previousText })
  const sandboxBinding = await until(async () => {
    const [current, live, record] = await Promise.all([chat(), state(), readNative(first)])
    return current.items.some(item => item.kind === 'user' && item.text === previousText) &&
      current.items.at(-1)?.kind === 'bot' && !live.partsRunning?.[first] && record?.cliSessionId && record
  }, 'the sandbox answered and saved its native session')
  assert.equal(sandboxBinding.accountProfileId, account)

  // Returning the terminal closes the chat process but leaves its sandbox adapter
  // and saved native binding in place, just as when the chat process times out idle.
  await host.bot('update-bot', { id: bot.id, permission: 'workspace-write' })
  const terminal = await host.rpc('godbot/terminalOpen', { request: { botId: bot.id, sessionId: first, agent: 'local-antigravity' } })
  assert.equal(terminal.nativeId, sandboxBinding.cliSessionId)
  await host.rpc('godbot/terminalClose', { request: { terminalId: terminal.terminalId } })
  assert.match(await host.bot('diagnostics-log'), /terminal-handoff/u)

  await openBotChat(host, bot)
  const picked = await owner({ action: 'sandbox-bot-bind', botId: bot.id, accountProfileId: null, kind: 'antigravity' })
  assert.equal(picked.model, 'local-antigravity/default')
  const text = 'Fixture message after switching to the local account'
  const box = host.page.locator('[data-composer-card]').first().locator('[role=textbox][contenteditable=true]')
  await box.fill(text)
  await box.press('Enter')
  const continued = await until(async () => {
    const current = await chat()
    const input = current.items.findIndex(item => item.kind === 'user' && item.text === text)
    return current.sessionId !== first && input >= 0 && current.items.slice(input + 1).some(item => item.kind === 'bot') && current
  }, 'the new native session answered the composer message', 15_000).catch(async error => {
    const log = await host.bot('diagnostics-log')
    const switchLog = log.split('\n').filter(line => line.includes(first) || line.includes(bot.name)).slice(-10)
    throw new Error(error.message + '\n' + switchLog.join('\n'))
  })
  assert.equal(continued.items.filter(item => item.kind === 'user' && item.text === text).length, 1)
  const native = await readNative(continued.sessionId)
  assert.equal(native.route, 'local-antigravity')
  assert.equal(native.accountProfileId, undefined)
  assert.notEqual(native.cliSessionId, sandboxBinding.cliSessionId)
  assert.equal((await readNative(first)).accountProfileId, account)
  const conversation = (await state()).bots.find(entry => entry.id === bot.id).conversations.find(entry => entry.id === first)
  assert.deepEqual(conversation.parts, [first, continued.sessionId])
  assert.ok(continued.cursor)
  assert.ok((await chat({ cursor: continued.cursor })).items.some(item => item.kind === 'user' && item.text === previousText))
  note('sandbox-account-switch', { conversationId: first, newPart: continued.sessionId, reply: true, priorHistory: true, messagesDelivered: 1 })

  const stalled = await host.bot('create-bot', { name: 'Interrupted account switch tester', model: `local-sandbox-antigravity-${account}/default`, workDir })
  const stalePart = stalled.sessionId ?? stalled.id
  const stalledChat = body => host.bot('chat', { botId: stalled.id, ...body })
  await host.bot('send', { sessionId: stalePart, text: previousText })
  await until(async () => {
    const [current, live, record] = await Promise.all([stalledChat(), state(), readNative(stalePart)])
    const input = current.items.findIndex(item => item.kind === 'user' && item.text === previousText)
    return input >= 0 && current.items.slice(input + 1).some(item => item.kind === 'bot') &&
      !live.partsRunning?.[stalePart] && record?.accountProfileId === account
  }, 'the second sandbox chat finished before simulating an interrupted switch')

  // The released Host could save the new Bot account and the switch marker before
  // failing to move the old Session. Reopen that persisted state in an isolated Host.
  await host.stop()
  const saved = await readState()
  const staleBot = saved.bots[stalled.id]
  staleBot.model = staleBot.appliedModel = 'local-antigravity/default'
  delete staleBot.accountProfileId
  delete staleBot.sandboxKind
  delete staleBot.sandboxBinding
  saved.switching[stalePart] = { botId: stalled.id }
  await writeFile(stateFile, JSON.stringify(saved))
  await host.start()
  const recovered = await until(async () => {
    const current = await stalledChat()
    return current.sessionId !== stalePart && !(await readState()).switching[stalePart] && current
  }, 'startup repaired the previous account switch without opening a new conversation')
  await host.bot('send', { sessionId: stalePart, text })
  await until(async () => {
    const current = await stalledChat()
    const input = current.items.findIndex(item => item.kind === 'user' && item.text === text)
    return current.sessionId === recovered.sessionId && input >= 0 && current.items.slice(input + 1).some(item => item.kind === 'bot')
  }, 'sending by the original part ID reached the recovered Antigravity session')
  const reopened = (await state()).bots.find(entry => entry.id === stalled.id).conversations.find(entry => entry.id === stalePart)
  assert.deepEqual(reopened.parts, [stalePart, recovered.sessionId])
  assert.ok((await stalledChat({ cursor: recovered.cursor })).items.some(item => item.kind === 'user' && item.text === previousText))
  note('interrupted-sandbox-switch-recovered', { conversationId: stalePart, newPart: recovered.sessionId, priorHistory: true })
}
