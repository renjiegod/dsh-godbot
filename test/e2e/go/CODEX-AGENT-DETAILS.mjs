import assert from 'node:assert/strict'
import { unlink, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { openBotChat, openFullTeam } from '../native-ui.mjs'
import { greeted, idle, replied, send } from './g2.mjs'

export default async function codexAgentDetails({ makeHost, candidate, reportDir }) {
  const host = await makeHost()
  const fixture = new URL('../../external/fixtures/fake-codex.mjs', import.meta.url)
  await writeFile(join(host.bin, 'codex'), `#!/usr/bin/env node
process.env.GODBOT_E2E_GATE_DIR = ${JSON.stringify(host.workspace)}
if (process.argv.includes('--version')) console.log('codex-cli 0.173.0 fixture')
else if (process.argv.includes('status')) console.log('Logged in using ChatGPT')
else await import(${JSON.stringify(fixture.href)})
`, { mode: 0o700 })
  const gate = join(host.workspace, 'finish-subagents')
  const finishTurn = join(host.workspace, 'finish-subagent-turn')
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)

  const { page } = host
  const result = 'The test plan covers both cases.'
  for (const version of ['modern', 'legacy', 'modern-late']) {
    const modern = version !== 'legacy'
    const late = version === 'modern-late'
    const bot = await host.bot('create-bot', { name: 'Codex ' + version, model: 'local-codex-cli/gpt-5.1-codex' })
    await greeted(host, bot)
    await openBotChat(host, bot)
    await send(host, bot.sessionId ?? bot.id, 'GODBOT-CODEX-SUBAGENTS ' + version)
    const launch = page.locator('details[data-gb-execution-tool="launch-agent"]')
    const summary = launch.locator('summary')
    await summary.click()
    const body = launch.locator('.gb-execution-body')
    const prompt = body.getByText('Review the test plan. Check live updates and reload.', { exact: true })
    await prompt.waitFor()
    await body.locator('[data-agent-status="running"]').waitFor()
    if (modern) await body.getByText('/root/reviewer', { exact: true }).waitFor()
    else await prompt.click()
    if (late) {
      await writeFile(finishTurn, '')
      await replied(host, bot, 'Agent review finished.')
      await idle(host, bot.sessionId ?? bot.id)
    }
    await writeFile(gate, '')

    if (modern) {
      await body.locator('[data-agent-status="completed"]').waitFor()
      await body.getByText(result, { exact: true }).waitFor()
      assert.equal(await page.locator('details[data-gb-tool-kind="agent"]').count(), 1, 'one receipt throughout the child lifecycle')
      assert.equal(await page.locator('.gb-execution-agent-message').filter({ hasText: result }).count(), 1)
      assert.equal(await page.getByText(result, { exact: true }).count(), 1, 'child output stays inside its tool receipt')
      if (!late) await launch.screenshot({ path: join(reportDir, 'codex-agent-details.png') })
    } else {
      const wait = page.locator('details[data-gb-execution-tool="wait-agent"]')
      await wait.locator('summary').click()
      await wait.locator('[data-agent-status="completed"]').waitFor()
      await wait.getByText(result, { exact: true }).waitFor()
      assert.match(await wait.locator('summary').innerText(), /等待 Agent|Wait for agents/u)
    }
    if (!late) {
      assert.equal(await page.getByText('Agent review finished.', { exact: true }).count(), 0, 'agent details are visible before the parent turn ends')
      await writeFile(finishTurn, '')
      await replied(host, bot, 'Agent review finished.')
    }
    if (modern) {
      await page.reload()
      await openBotChat(host, bot)
      await summary.click()
      await prompt.waitFor()
      await body.getByText(result, { exact: true }).waitFor()
    }
    await unlink(gate)
    await unlink(finishTurn)
  }
}
