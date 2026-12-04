import assert from 'node:assert/strict'
import { chromium } from 'playwright-core'
import { existsSync } from 'node:fs'
import { mkdir, readFile } from 'node:fs/promises'
import { join } from 'node:path'

const button = (view, name) => view.getByRole('button', { name, exact: true })
const field = (view, name) => view.getByLabel(name, { exact: true })
const select = (view, name) => view.getByRole('combobox', { name, exact: true })
const dialog = (page, name) => page.getByRole('dialog', { name, exact: true })
const screenshots = process.env.GODBOT_E2E_SCREENSHOTS

async function capture(page, name) {
  if (!screenshots) return
  await mkdir(screenshots, { recursive: true })
  await page.screenshot({ path: join(screenshots, name + '.png') })
}

export async function startBrowser() {
  const bundled = chromium.executablePath()
  const executablePath = process.env.GODBOT_E2E_CHROMIUM || (existsSync(bundled) ? bundled : '')
  const browser = await chromium.launch({
    ...(executablePath ? { executablePath } : { channel: 'chrome' }),
    headless: true, args: ['--no-proxy-server', '--proxy-bypass-list=*'],
  })

  async function open(host, width) {
    const context = await browser.newContext({
      viewport: { width, height: width === 390 ? 844 : 900 }, locale: 'en-US',
      permissions: ['clipboard-read', 'clipboard-write'],
    })
    const separator = host.cookie.indexOf('=')
    await context.addCookies([{
      url: host.origin, name: host.cookie.slice(0, separator), value: host.cookie.slice(separator + 1), httpOnly: true,
    }])
    const page = await context.newPage()
    page.setDefaultTimeout(15000)
    await page.goto(host.origin + '/', { waitUntil: 'domcontentloaded' })
    await button(page, 'Computers').click()
    return page
  }

  async function createRemoteCard(controller, title, firstPeerId, secondInvitation) {
    const page = await open(controller, 1440)
    const remote = dialog(page, 'Computers')
    await button(remote, 'Terminal & desktop').click()
    await button(dialog(page, 'Terminal & desktop'), 'Back to computers').click()
    await page.getByRole('button', { name: /^Open workbench:/ }).waitFor()
    await capture(page, 'desktop-computers')
    await page.getByRole('button', { name: /^Open workbench:/ }).click()
    const card = remote.getByRole('button', { name: new RegExp(title + '$') })
    await button(remote, 'Work board').click()
    await field(remote, 'Create work item').fill(title)
    await button(remote, 'Create work item').click()
    await card.waitFor()
    await capture(page, 'desktop-remote-board')
    await button(remote, 'Manage computers').click()
    await remote.locator('summary').filter({ hasText: 'Pair another workbench' }).click()
    const invitation = field(remote, 'Invitation from the other computer')
    await invitation.waitFor()
    await invitation.fill(secondInvitation).catch(() => { throw Error('Could not fill the remote workbench invitation') })
    await button(remote, 'Check invitation').click()
    await button(remote, 'Confirm pairing').click()
    await remote.getByText('No work items yet.', { exact: true }).waitFor()
    await select(remote, 'Switch workbench').selectOption(firstPeerId)
    await card.waitFor()
    await button(remote, 'This computer').click()
    await remote.waitFor({ state: 'hidden' })
    await button(page, 'Computers').waitFor()
    await page.context().close()
    console.log('PASS desktop launcher, terminal back navigation, remote board write, second pairing, direct switch, and local return')
  }

  async function clusterControls(coordinator) {
    const page = await open(coordinator, 390)
    await button(dialog(page, 'Computers'), 'Computer cluster').click()
    const cluster = dialog(page, 'Computer cluster')
    async function checkWidth() {
      assert.ok(await cluster.evaluate(element => {
        const box = element.getBoundingClientRect()
        const body = element.querySelector('.gb-modal-body')
        return box.left >= 0 && box.right <= innerWidth && body.scrollWidth <= body.clientWidth
      }), 'cluster controls must stay within the 390px viewport')
    }
    async function invite(relay) {
      await button(cluster, 'Workers').click()
      const add = button(cluster, 'Add worker')
      if (!await field(cluster, 'Relay address').isVisible()) await add.click()
      await field(cluster, 'Relay address').fill(relay)
      await button(cluster, 'Create invitation').click()
      await button(cluster, 'Copy invitation').click()
      await button(cluster, 'Copied').waitFor()
      const invitation = await page.evaluate(() => navigator.clipboard.readText())
      assert.ok(invitation.startsWith('godbot'), 'clipboard must contain a worker invitation')
      await checkWidth()
      return invitation
    }
    async function grant(name, capability) {
      const worker = cluster.getByRole('article').filter({ has: page.getByText(name, { exact: true }) })
      await button(worker, 'Grant access').click()
      await field(cluster, 'Allowed local actions').fill(capability)
      await button(cluster, 'Save grant').click()
      await button(worker, 'Manage access').waitFor()
    }
    async function queue({ title, parentId, criteria, capability, workerId }) {
      await button(cluster, 'Dispatch').click()
      await field(cluster, 'New card title').fill(title)
      await field(cluster, 'Parent card ID (optional)').fill(parentId)
      await field(cluster, 'Acceptance criteria').fill(criteria)
      await select(cluster, 'Local action').selectOption(capability)
      await select(cluster, 'Worker').selectOption(workerId)
      await checkWidth()
      const [response] = await Promise.all([
        page.waitForResponse(res => res.url().endsWith('/api/godbot/clusterManage') &&
          res.request().postDataJSON()?.request?.action === 'queue'),
        button(cluster, 'Queue task').click(),
      ])
      const reply = await response.json()
      assert.equal(reply.ok, true, reply.error?.message)
      await cluster.getByRole('link', { name: new RegExp(title + '$') }).waitFor()
      return reply.value
    }
    async function verifyResults(jobs) {
      await button(cluster, 'Jobs').click()
      await cluster.getByRole('button', { name: 'Download result.txt', exact: true }).nth(jobs.length - 1).waitFor()
      assert.equal(await cluster.getByRole('button', { name: 'Download result.txt', exact: true }).count(), jobs.length)
      await checkWidth()
      await capture(page, 'narrow-cluster-jobs')
      const [download] = await Promise.all([
        page.waitForEvent('download'), button(cluster, 'Download result.txt').first().click(),
      ])
      assert.equal(download.suggestedFilename(), 'result.txt')
      assert.equal(await readFile(await download.path(), 'utf8'), 'fixture passed\n')
      console.log('PASS narrow cluster controls, clipboard invitation, worker grants, queue and artifact download')
    }
    async function verifyCardDispatch(cardId) {
      await button(cluster, 'Close').click()
      await page.goto(coordinator.origin + '/#/godbot/work/' + cardId)
      await button(dialog(page, 'Work item ' + cardId), 'Dispatch on computer').click()
      assert.equal(await field(cluster, 'Existing card ID').inputValue(), cardId)
      await checkWidth()
      await capture(page, 'narrow-card-dispatch')
      console.log('PASS narrow board card opens computer dispatch with the current card selected')
    }
    return { invite, grant, queue, verifyResults, verifyCardDispatch }
  }

  return { createRemoteCard, clusterControls, close: () => browser.close() }
}
