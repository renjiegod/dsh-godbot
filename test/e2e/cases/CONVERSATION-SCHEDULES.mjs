import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { until } from '../host.mjs'
import { openBotChat, openFullTeam } from '../native-ui.mjs'

export default async function conversationSchedules({ makeHost, candidate, note }) {
  const host = await makeHost()
  const heldMessage = 'Keep this fixture conversation open'
  let release, held = false
  const wait = new Promise(resolve => { release = resolve })
  host.model.reply = async ({ messages }) => {
    const input = messages.findLast(item => item.role === 'user')?.content
    if (JSON.stringify(input ?? '').includes(heldMessage)) {
      held = true
      await wait
    }
    return 'Fixture response.'
  }
  try {
    await host.install(candidate)
    await host.start()
    const mainId = await openFullTeam(host)
    const bot = await host.bot('create-bot', { name: 'Schedule Tester', model: 'deepseek-official/deepseek-flash' })
    const first = { id: bot.id, sessionId: bot.sessionId ?? bot.id }
    const room = await host.bot('create-room', { name: 'Scheduled group', members: [mainId, bot.id] })
    const call = (action, fields = {}) => host.rpc('dispatch', { request: { action: 'automation.setup.' + action, ...fields } })
    const scoped = conversation => call('view', { conversation }).then(view => view.items)
    const start = (conversation, title) => call('create', {
      requestId: randomUUID(), conversation, title, instructions: 'Read the fixture state',
      target: { kind: 'message', id: conversation.id },
      trigger: { kind: 'schedule', when: { kind: 'interval', minutes: 120 } }, checkOnly: true,
    })
    const title = 'Read-only conversation monitor'
    const { id: scheduleId } = await start(first, title)
    await assert.rejects(start({ ...first, sessionId: 'retired-session' }, 'Wrong conversation'), /moved or closed/u)
    const groupTitle = 'Group-only reminder'
    const groupList = await host.bot('schedule-create', { target: room.id, title: groupTitle,
      prompt: 'Group fixture', when: { kind: 'every', minutes: 180 } })
    const group = groupList.tasks.find(task => task.title === groupTitle)
    assert.ok(group)
    assert.deepEqual((await scoped(first)).map(item => item.id), [scheduleId])
    assert.deepEqual((await scoped({ id: room.id, sessionId: group.sessionId })).map(item => item.id), [group.id])

    const { page } = host
    const chip = page.locator('[data-composer-card] .gb-auto-chat-chip')
    const panel = page.getByRole('dialog', { name: /^(会话定时任务|Conversation schedules)$/u })
    const form = panel.getByRole('form', { name: /^(编辑自动化|Edit automation)$/u })
    await openBotChat(host, bot)
    await chip.getByText(title, { exact: true }).waitFor()
    await chip.click()
    const row = panel.getByRole('article', { name: title })
    await row.locator('.gb-auto-row').click()
    await row.getByText(/^(只检查并反馈|Check and report only)$/u).waitFor()
    await row.getByRole('button', { name: /^(编辑|Edit)$/u, exact: true }).click()
    assert.equal(await form.getByLabel(/^(执行对象|Target)$/u).count(), 0)
    const instructions = 'Read the updated fixture'
    const renamed = 'Updated conversation monitor'
    await form.getByLabel(/^(自动化名称|Automation name)$/u).fill(renamed)
    await form.getByLabel(/消息或执行指令|Message or instructions/u).fill(instructions)
    await form.getByLabel(/^(更改执行时间|Change schedule)$/u).check()
    await form.getByLabel(/^(重复间隔|Interval)$/u).fill('3')
    await form.getByRole('button', { name: /^(保存更改|Save changes)$/u }).click()
    const savedRow = panel.getByRole('article', { name: renamed })
    await savedRow.getByText(instructions, { exact: true }).waitFor()
    const [saved] = await scoped(first)
    assert.equal(saved.id, scheduleId)
    assert.equal(saved.checkOnly, true)
    assert.equal(saved.trigger.when.minutes, 180)
    assert.match((await host.bot('schedules')).tasks.find(task => task.id === scheduleId).prompt, /^\[GODBOT CHECK-ONLY\]/u)

    // A concurrent editor cannot overwrite a newer revision with a stale form.
    await savedRow.getByRole('button', { name: /^(编辑|Edit)$/u, exact: true }).click()
    await form.getByLabel(/^(自动化名称|Automation name)$/u).fill('Stale draft')
    await call('change', { source: 'message', operation: 'update', id: scheduleId, sessionId: first.sessionId,
      updatedAt: saved.updatedAt, instructions: 'Newer instructions from settings' })
    await form.getByRole('button', { name: /^(保存更改|Save changes)$/u }).click()
    await panel.getByRole('alert').filter({ hasText: '任务已更改' }).waitFor()
    const [newer] = await scoped(first)
    assert.equal(newer.title, renamed)
    assert.equal(newer.instructions, 'Newer instructions from settings')
    await form.getByRole('button', { name: /^(取消|Cancel)$/u }).click()
    await host.capture('conversation-schedules-web')
    await panel.getByRole('button', { name: /^(关闭|Close)$/u }).click()

    // Keep the first conversation active so the same Bot opens a separate live one.
    await host.bot('send', { sessionId: first.sessionId, text: heldMessage })
    await until(() => held, 'first conversation is working')
    await page.locator('.bt-head .bt-new-session').click()
    const second = await until(async () => {
      const current = (await host.bot('state')).bots.find(item => item.id === bot.id)
      return current?.openParts?.some(part => part.sessionId === first.sessionId) && { id: bot.id, sessionId: current.sessionId }
    }, 'the same Bot has a second conversation')
    await chip.getByText(/^(定时任务|Scheduled task)$/u).waitFor()
    await chip.click()
    await panel.getByText(/这个会话还没有定时任务|No scheduled tasks in this conversation/u).waitFor()
    assert.deepEqual(await scoped(second), [])
    await panel.getByRole('button', { name: /^(关闭|Close)$/u }).click()
    await page.locator('[data-composer-card] .bt-plus').click()
    await page.getByRole('menuitem', { name: /^(定时任务|Scheduled task)$/u }).click()
    const newForm = panel.getByRole('form', { name: /^(新建自动化|New automation)$/u })
    const secondTitle = 'Second conversation reminder'
    await newForm.getByLabel(/^(自动化名称|Automation name)$/u).fill(secondTitle)
    await newForm.getByLabel(/消息或执行指令|Message or instructions/u).fill('Read the second fixture')
    await newForm.getByRole('button', { name: /^(创建自动化|Create automation)$/u }).click()
    await panel.getByRole('article', { name: secondTitle }).waitFor()
    assert.deepEqual((await scoped(second)).map(item => item.title), [secondTitle])
    assert.deepEqual((await scoped(first)).map(item => item.title), [renamed])
    await panel.getByRole('button', { name: /^(关闭|Close)$/u }).click()

    await page.locator('[data-room-id="' + room.id + '"]').click()
    await chip.getByText(groupTitle, { exact: true }).waitFor()
    await chip.click()
    assert.deepEqual(await panel.getByRole('article').all().then(rows => Promise.all(rows.map(row => row.getAttribute('aria-label')))), [groupTitle])
    await host.capture('group-schedules-web')
    note('conversation-scope-and-edit', { scheduleId, first: first.sessionId, second: second.sessionId, group: group.sessionId,
      checkOnlyPreserved: true, staleEditRejected: true })
  } finally {
    release()
  }
}
