import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { channel, withAndroidBotChat } from '../android-chat.mjs'
import { until } from '../host.mjs'
import { openBotChat, openFullTeam } from '../native-ui.mjs'

export default async function delegatedTools(context, { fromWorkBoard = false } = {}) {
  const { makeHost, candidate, note, reportDir } = context
  const host = await makeHost()
  const fixture = new URL('../../external/fixtures/fake-codex.mjs', import.meta.url)
  await writeFile(join(host.bin, 'codex'), `#!/usr/bin/env node
process.env.GODBOT_E2E_GATE_DIR = ${JSON.stringify(host.workspace)}
if (process.argv.includes('--version')) console.log('codex-cli 0.172.0 fixture')
else if (process.argv.includes('status')) console.log('Logged in using ChatGPT')
else await import(${JSON.stringify(fixture.href)})
`, { mode: 0o700 })
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const sender = await host.bot('create-bot', { name: 'Tool Requester', model: 'deepseek-official/deepseek-flash' })
  const worker = await host.bot('create-bot', { name: 'Tool Receiver', model: 'local-codex-cli/gpt-5.1-codex' })
  let sessionId = worker.sessionId ?? worker.id
  const state = () => host.bot('state')
  const chat = () => host.bot('chat', { botId: worker.id, partId: sessionId, inlineTools: true, turnStatuses: true })
  for (const bot of [sender, worker]) {
    await until(async () => (await host.bot('chat', { botId: bot.id })).items.some(row => row.kind === 'bot') &&
      !(await state()).partsRunning?.[bot.sessionId ?? bot.id], bot.name + ' finished greeting')
  }
  const message = 'GODBOT-CODEX-EXECUTION-TRACE ' + randomUUID() + ' GODBOT-DELEGATED-TOOL-DETAILS'
  let boardRun
  if (fromWorkBoard) {
    const { id } = await channel(host, 'board-action', { op: 'create', title: 'Tool details fixture', requestId: randomUUID() })
    const { commentId } = await channel(host, 'board-comment', {
      id, op: 'post', body: '@' + worker.name + ' ' + message, targets: [worker.id], requestId: randomUUID(),
    })
    boardRun = async () => (await channel(host, 'board-discussion', { id })).entries.find(entry => entry.id === commentId)?.runs[0]
    sessionId = await until(async () => (await boardRun())?.sessionId, 'the comment opened its execution conversation')
    await host.bot('bot-open-part', { botId: worker.id, sessionId })
  } else {
    const request = 'Delegate the tool details fixture'
    host.model.reply = body => JSON.stringify(body.messages?.at(-1)?.content ?? '').includes(request)
      ? [{ type: 'tool_use', name: 'message_bot', input: { to: worker.name, conversation: sessionId, when: 'queue', message } }]
      : 'Fixture acknowledged.'
    await host.bot('send', { sessionId: sender.sessionId ?? sender.id, text: request })
  }
  await openBotChat(host, worker)
  const live = await until(async () => {
    const work = (await state()).work.delegated?.[sessionId]
    return work?.canInspect && work.tool === 'Shell' ? work : undefined
  }, 'a Shell command is running in the receiving chat')
  const ref = { botId: worker.id, sessionId, turn: live.turn, scope: 'delegated' }
  await assert.rejects(host.bot('turn-process', { ...ref, scope: undefined }), /unavailable/u)
  await assert.rejects(channel(host, 'turn-process', { ...ref, botId: sender.id }), /unavailable/u)
  await assert.rejects(channel(host, 'turn-process', { ...ref, turn: live.turn - 1 }), /unavailable/u)
  const { page } = host
  const label = /^(View tool details|查看工具详情)$/u
  const dialog = page.getByRole('dialog', { name: /^(Tool details|工具详情)$/u })
  const current = dialog.locator('details[open]')
  const checkDetail = async output => {
    await current.locator('pre').filter({ hasText: 'cat fixture-trace.txt' }).waitFor()
    await current.locator('pre').filter({ hasText: output }).waitFor()
    assert.equal(await dialog.locator('.gb-execution-tool').count(), 1)
    assert.doesNotMatch(await dialog.innerText(), /GODBOT-CODEX-EXECUTION-TRACE|TRACE_COMPLETE/u)
  }
  await page.locator('.bt-delegated-progress').getByRole('button', { name: label }).click()
  await checkDetail('Live fixture output')
  assert.equal(await current.getAttribute('data-status'), 'running')
  await dialog.screenshot({ path: join(reportDir, 'web-live-delegated-shell.png') })
  const finish = async () => {
    await writeFile(join(host.workspace, 'codex-execution-trace-release'), '')
    await checkDetail('Codex fixture command output')
    await dialog.getByText(/^(This turn has ended|这一轮已结束)$/u).waitFor()
    assert.equal(await current.getAttribute('data-status'), 'completed')
  }
  let checkedAndroid = false
  await withAndroidBotChat(context, host, worker, async ui => {
    const open = async (id, why) => ui.tap(await ui.waitFor(nodes => nodes.find(node => node.id === id), why))
    await open('delegated-tools-live', 'Android opens the current Shell call from its progress banner')
    await ui.waitFor(nodes => nodes.some(node => node.text.includes('cat fixture-trace.txt')) &&
      nodes.some(node => node.text.includes('Live fixture output')), 'Android receives input and partial output')
    await writeFile(join(reportDir, 'android-live-delegated-shell.png'), ui.adb(['exec-out', 'screencap', '-p'], { binary: true }))
    await finish()
    await ui.waitFor(nodes => ui.find(nodes, 'This turn has ended', '这一轮已结束') &&
      nodes.some(node => node.text.includes('Codex fixture command output')), 'Android settles the same expanded call')
    ui.shell('input keyevent 4')
    await open('delegated-tools-history', 'Android reopens the archived tool call from the chat')
    await ui.waitFor(nodes => nodes.some(node => node.text.includes('Codex fixture command output')), 'Android reopens saved output')
    await writeFile(join(reportDir, 'android-saved-delegated-shell.png'), ui.adb(['exec-out', 'screencap', '-p'], { binary: true }))
    checkedAndroid = true
  })
  if (!checkedAndroid) await finish()
  if (boardRun) await until(async () => (await boardRun())?.state === 'answered', 'the reply reached the Work Board comment')
  const pageItems = (await chat()).items.filter(row => row.turn === live.turn)
  assert.equal(pageItems.filter(row => row.delegatedTools?.turn === ref.turn).length, 1)
  assert.ok(pageItems.every(row => row.kind !== 'tool' && row.kind !== 'bot'))
  await page.keyboard.press('Escape')
  const saved = page.locator(`.gb-turn-duration [data-gb-delegated-turn="${ref.turn}"]`)
  await saved.click()
  await checkDetail('Codex fixture command output')
  await host.restart()
  await openFullTeam(host)
  await openBotChat(host, worker)
  await saved.click()
  await checkDetail('Codex fixture command output')
  await dialog.screenshot({ path: join(reportDir, 'web-saved-delegated-shell.png') })
  note('delegated-shell-details', { sessionId, turn: ref.turn, fromWorkBoard, liveOutput: true, recoveredAfterRestart: true, checkedAndroid })
}
