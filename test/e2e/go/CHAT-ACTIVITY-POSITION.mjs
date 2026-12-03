import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { openFullTeam } from '../native-ui.mjs'

export default async function chatActivityPosition({ makeHost, candidate }) {
  const host = await makeHost()
  const showTool = Promise.withResolvers()
  const finish = Promise.withResolvers()
  const prompt = 'List the team members'
  const reply = 'Here is the team.'
  let firstCall = true
  host.model.reply = async () => {
    if (firstCall) {
      firstCall = false
      await showTool.promise
      return [{ type: 'tool_use', name: 'list_bots', input: {} }]
    }
    await finish.promise
    return reply
  }
  try {
    await host.install(candidate)
    await host.start()
    const botId = await openFullTeam(host)
    const { sessionId } = (await host.bot('state')).bots.find(bot => bot.id === botId)
    await host.bot('send', { sessionId, text: prompt, requestId: randomUUID() })
    const page = host.page
    const activity = page.locator('[data-chat-flow] .bt-typing')
    await page.getByText(prompt, { exact: true }).waitFor()
    await activity.waitFor()

    // The indicator already exists when the tool row enters the transcript.
    showTool.resolve()
    const toolSelector = '[data-gb-tool-count="1"]'
    const tool = page.locator(`[data-chat-flow] ${toolSelector}`)
    await tool.waitFor()
    assert.ok(await activity.evaluate((row, selector) => {
      const toolRow = row.closest('[data-chat-flow]')?.querySelector(selector)
      return Boolean(toolRow && toolRow.compareDocumentPosition(row) & Node.DOCUMENT_POSITION_FOLLOWING)
    }, toolSelector), 'the running indicator follows live tool rows')

    finish.resolve()
    await page.getByText(reply, { exact: true }).waitFor()
    await activity.waitFor({ state: 'detached' })
  } finally {
    showTool.resolve()
    finish.resolve()
  }
}
