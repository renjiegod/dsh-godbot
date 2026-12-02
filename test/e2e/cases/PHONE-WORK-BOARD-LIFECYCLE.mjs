import assert from 'node:assert/strict'
import { join } from 'node:path'
import { writeFile } from 'node:fs/promises'
import { withAndroidBotChat } from '../android-chat.mjs'
import { EnvironmentError, until } from '../host.mjs'
import { openBotChat, openFullTeam } from '../native-ui.mjs'
import { channel } from './WORK-BOARD.mjs'

export default async function check(context) {
  if (!process.env.GODBOT_ANDROID_E2E || !process.env.GODBOT_E2E_APK)
    throw new EnvironmentError('Select a test Android checkout and APK.')
  const host = await context.makeHost()
  await host.install(context.candidate)
  await host.start()
  await openFullTeam(host)
  const bot = await host.bot('create-bot', { name: 'Lifecycle Mobile', model: 'deepseek-official/deepseek-flash' })
  await until(async () => (await host.bot('chat', { botId: bot.id })).items.some(item => item.kind === 'bot'), 'Bot is ready')
  await openBotChat(host, bot)
  const prompt = 'Compare the two sample receipts'
  const milestone = 'I matched the first sample receipt and am checking the second.'
  const beforeMilestone = Promise.withResolvers()
  const beforeEvidence = Promise.withResolvers()
  const beforeOpen = Promise.withResolvers()
  let requested = false, opened = false, reported = false, submitted = false, revised = false
  const firstResult = 'First result: the first sample receipt matches.'
  const revisedResult = 'Revised result: both sample receipts match.'
  host.model.reply = async body => {
    const input = JSON.stringify(body.messages)
    const tool = (name, args) => [{ type: 'tool_use', name, input: args }]
    if (input.includes('Verify the second sample')) {
      if (revised) return revisedResult
      revised = true
      return tool('work_submit', { summary: revisedResult, requirements_revision: 1 })
    }
    if (input.includes(prompt)) {
      if (!opened) {
        requested = true
        opened = true
        await beforeOpen.promise
        return tool('work_open', { title: prompt, criteria: 'Verify the two sample receipts.' })
      }
      if (!reported) {
        reported = true
        await beforeMilestone.promise
        return tool('work_progress', { text: milestone })
      }
      await beforeEvidence.promise
      if (!submitted) {
        submitted = true
        return tool('work_submit', { summary: firstResult, requirements_revision: 1 })
      }
    }
    return firstResult
  }
  const read = id => channel(host, 'board-item', { id })
  await withAndroidBotChat(context, host, bot, async (ui, pairing) => {
    const tap = async (reason, ...labels) => ui.tap(await ui.waitFor(nodes => ui.find(nodes, ...labels), reason))
    const composer = await ui.waitFor(nodes => nodes.find(node => node.cls.endsWith('EditText')), 'Android composer')
    ui.tap(composer)
    ui.typeText(prompt)
    await tap('send the work from Android', 'Send', '发送')
    await until(() => requested, 'Android request reached the Bot before its decision')
    const untracked = (await host.bot('chat', { botId: bot.id })).items.find(row => row.kind === 'user' && row.text === prompt)
    assert.ok(untracked && !untracked.workItemId)
    const initialBoard = await channel(host, 'board-view', { search: prompt })
    assert.equal(initialBoard.columns.flatMap(column => column.items).length, 0)
    beforeOpen.resolve()
    const running = await until(async () => {
      const { items } = await host.bot('chat', { botId: bot.id, steps: true, inlineTools: true })
      const user = items.find(item => item.kind === 'user' && item.text === prompt)
      const tool = items.find(item => item.kind === 'tool' && item.name === 'work_open' && item.workItemId)
      if (!user || !tool) return undefined
      assert.equal(user.workItemId, undefined)
      const card = await read(tool.workItemId)
      return card.lifecycleState === 'running' && card
    }, 'the phone request has an executing work item')
    const { id } = running
    const linkedCard = new RegExp('^(?:Open work item|打开工作项) ' + id + '$')
    const fromAndroidTool = (nodes) => {
      const tool = ui.find(nodes, /^work_open(?:,|$)/)
      return tool && ui.findInRow(nodes, tool, linkedCard)
    }
    await host.page.locator('.gb-execution-work-tool').filter({ hasText: 'work_open' })
      .getByRole('button', { name: linkedCard }).click()
    const androidCard = await ui.waitFor(fromAndroidTool, 'card link beside work_open in Android chat')
    await writeFile(join(context.reportDir, 'android-work-open-link.png'), ui.adb(['exec-out', 'screencap', '-p'], { binary: true }))
    ui.tap(androidCard)
    const detail = host.page.locator('.wb-detail')
    const discussionLabel = /^(Discussion|讨论)$/
    await tap('open Android discussion during execution', discussionLabel)
    const startLabel = /^(Started work|开始执行)$/
    await detail.locator('.wb-comment').getByText(startLabel).waitFor()
    await ui.waitFor(nodes => ui.find(nodes, startLabel), 'both discussions are open before the new milestone')
    beforeMilestone.resolve()
    await detail.locator('.wb-comment').filter({ hasText: milestone }).getByRole(
      'button', { name: /^(Open execution conversation|打开执行会话)$/ },
    ).waitFor()
    await ui.waitFor(nodes => ui.find(nodes, milestone), 'live milestone appears in Android discussion')
    assert.equal((await read(id)).lifecycleState, 'running')
    const { entries } = await channel(host, 'board-discussion', { id })
    const comment = entries.find(entry => entry.body === milestone)
    assert.equal(comment?.author, bot.name)
    assert.deepEqual(comment.conversation, { botId: bot.id, sessionId: running.execution.sessionId, turnId: running.execution.turnId })
    await host.capture('web-board-live-milestone')
    await writeFile(join(context.reportDir, 'android-board-live-milestone.png'), ui.adb(['exec-out', 'screencap', '-p'], { binary: true }))
    await tap('return to Android card details', /^(Details|详情)$/)
    beforeEvidence.resolve()
    const first = await until(async () => {
      const card = await read(id)
      return card.lifecycleState === 'review' && card
    }, 'the phone request produced review evidence')
    await ui.waitFor(nodes => ui.find(nodes, /First result: the first sample receipt matches/), 'first Android evidence')
    await detail.getByRole('button', { name: /Request changes|退回修改/ }).click()
    await host.page.locator('.wb-editor textarea').fill('Verify the second sample')
    await host.page.locator('.wb-editor button[type=submit]').click()
    const updated = await until(async () => {
      const card = await read(first.id)
      return card.lifecycleState === 'review' && card.evidenceRevision === 2 && card
    }, 'Web rework produced the next attempt')
    assert.equal(updated.execution.sessionId, first.execution.sessionId)
    await ui.waitFor(nodes => ui.find(nodes, /Revised result: both sample receipts match/), 'Android receives the new evidence')
    await tap('review the current Android evidence', 'Accept evidence', '验收通过')
    await tap('confirm Android acceptance', 'Confirm', '确认')
    await until(async () => (await read(first.id)).lifecycleState === 'done', 'Android acceptance is visible to Web')
    ui.shell('am force-stop ' + ui.PACKAGE)
    ui.launch()
    await tap('open the team after restarting Android', 'Open team list', '打开团队列表')
    ui.tap(await ui.waitFor(nodes => nodes.find(node => node.clickable && node.desc === bot.name), 'reopen the same Android chat from the team list'))
    ui.tap(await ui.waitFor(nodes => !ui.find(nodes, 'Close team list', '关闭团队列表') && fromAndroidTool(nodes),
      'saved work_open card link after restarting Android'))
    await ui.waitFor(nodes => ui.find(nodes, /Revised result: both sample receipts match/), 'saved work_open link reopens the accepted card')
    await detail.getByText(/Accepted|已验收/).first().waitFor()
    await writeFile(join(context.reportDir, 'android-lifecycle-accepted.png'), ui.adb(['exec-out', 'screencap', '-p'], { binary: true }))
    const originalSession = first.execution.sessionId
    assert.equal(await host.bot('bot-new-part', { botId: bot.id }), true)
    const currentSession = value => value.sessionId ?? value.id
    const newSession = await until(async () => {
      const active = (await host.bot('state')).bots.find(entry => entry.id === bot.id)
      return active && currentSession(active) !== originalSession && currentSession(active)
    }, 'the Bot has a new current conversation')
    const newerChat = await host.bot('chat', { botId: bot.id })
    assert.equal(newerChat.sessionId, newSession)
    assert.ok(newerChat.items.every(item => item.kind !== 'user' || item.text !== prompt))
    const hostId = new URL(pairing.uri).searchParams.get('host')
    ui.openUrl('godbot://work/' + first.id + '/comment/' + comment.id + '?host=' + encodeURIComponent(hostId))
    const openExecution = /^(Open execution conversation|打开执行会话)$/
    ui.tap(await ui.waitFor(nodes => {
      const progress = ui.find(nodes, milestone)
      return progress && nodes.find(node => node.clickable && openExecution.test(node.desc)
        && node.bounds.y1 >= progress.bounds.y2)
    }, 'the execution link below the original milestone'))
    await ui.waitFor(nodes => ui.find(nodes, prompt), 'the Android link opens the executing conversation')
    assert.equal((await host.bot('chat', { botId: bot.id })).sessionId, newSession)
    await writeFile(join(context.reportDir, 'android-board-original-conversation.png'), ui.adb(['exec-out', 'screencap', '-p'], { binary: true }))
    const openBot = /^(Open Lifecycle Mobile conversation|打开 Lifecycle Mobile 的执行会话)$/
    await detail.getByRole('button', { name: openBot }).click()
    await detail.waitFor({ state: 'hidden' })
    await until(async () => (await host.bot('chat', { botId: bot.id })).sessionId === originalSession, 'Web reopened the exact session')
    await host.page.locator('[data-chat-flow]').getByText(prompt, { exact: true }).waitFor()
    context.note('android-work-lifecycle', { id, attempt: updated.attempt, evidenceRevision: 2,
      milestoneComment: comment.id, originalSession, newSession })
  }).finally(() => {
    beforeOpen.resolve()
    beforeMilestone.resolve()
    beforeEvidence.resolve()
  })
}
