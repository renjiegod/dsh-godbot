import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { existsSync, mkdirSync, mkdtempSync, rmSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import readline from 'node:readline'
import { fileURLToPath } from 'node:url'
import { createRequire } from 'node:module'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const webDir = path.resolve(__dirname, '..')
const repoRoot = path.resolve(webDir, '..')
const builtWebDir = path.join(repoRoot, 'internal', 'httpapi', 'web')
const e2eHostDir = path.join(__dirname, 'e2e-host')

const rootRequire = createRequire(path.join(repoRoot, 'package.json'))
const { chromium } = rootRequire('playwright-core')

function resolveChromiumExe() {
  const override = process.env.GODBOT_E2E_CHROMIUM
  if (override && existsSync(override)) return override
  const bundled = chromium.executablePath()
  if (bundled && existsSync(bundled)) return bundled
  return undefined
}

async function startGoHarness(tempRoot, godbotHome) {
  const binPath = path.join(tempRoot, 'e2e-host-bin')
  execFileSync('go', ['build', '-o', binPath, '.'], { cwd: e2eHostDir, stdio: 'pipe' })
  const child = spawn(
    binPath,
    ['--web-dir', builtWebDir, '--godbot-home', godbotHome, '--version', '1.0.0-p1.6-e2e', '--build-id', 'go-p1-6-verify'],
    { cwd: e2eHostDir, stdio: ['ignore', 'pipe', 'pipe'] },
  )
  let stderr = ''
  child.stderr.on('data', (chunk) => {
    stderr += chunk.toString()
  })
  const rl = readline.createInterface({ input: child.stdout })
  const info = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      reject(new Error(`Timed out waiting for Go harness. stderr=${stderr}`))
    }, 30000)
    rl.once('line', (line) => {
      clearTimeout(timer)
      try {
        resolve(JSON.parse(line))
      } catch (err) {
        reject(new Error(`Invalid JSON from Go harness (${line}): ${err.message}; stderr=${stderr}`))
      }
    })
    child.once('exit', (code) => {
      clearTimeout(timer)
      reject(new Error(`Go harness exited early (${code}): ${stderr}`))
    })
  })
  const stop = () => new Promise((resolve) => {
    if (child.killed || child.exitCode !== null) {
      resolve()
      return
    }
    child.once('exit', () => resolve())
    child.kill('SIGTERM')
    setTimeout(() => {
      try { child.kill('SIGKILL') } catch { /* ignore */ }
      resolve()
    }, 3000)
  })
  return { info, stop }
}

async function main() {
  const tempRoot = mkdtempSync(path.join(os.tmpdir(), 'godbot-p1-6-e2e-'))
  const godbotHome = path.join(tempRoot, 'godbot-home')
  const screenshotDir = process.env.GODBOT_E2E_SCREENSHOTS || path.join(tempRoot, 'screenshots')
  mkdirSync(godbotHome, { recursive: true })
  mkdirSync(screenshotDir, { recursive: true })

  const { info: host, stop } = await startGoHarness(tempRoot, godbotHome)
  let browser
  const pageErrors = []
  const consoleErrors = []
  const serverErrors = []

  let page
  try {
    const executablePath = resolveChromiumExe()
    browser = await chromium.launch({
      ...(executablePath ? { executablePath } : { channel: 'chrome' }),
      headless: true,
      args: ['--no-proxy-server', '--proxy-bypass-list=*'],
    })

    const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: 'light', locale: 'zh-CN' })
    page = await context.newPage()
    page.on('pageerror', (err) => pageErrors.push(String(err?.stack || err)))
    page.on('console', (msg) => {
      if (msg.type() === 'error') {
        const text = msg.text()
        // Ignore intentional 401 probe error log during invalid-token / unauthenticated session checks.
        if (!text.includes('401')) consoleErrors.push(text)
      }
    })
    page.on('response', (res) => {
      if (res.status() >= 500 || (res.status() === 404 && !res.url().includes('favicon'))) {
        serverErrors.push(`${res.status()} ${res.url()}`)
      }
    })

    // 1. Unauthenticated access shows LoginView & session returns 401
    await page.goto(host.origin + '/', { waitUntil: 'domcontentloaded' })
    await page.locator('[data-godbot-login]').waitFor({ state: 'visible', timeout: 10000 })
    const unauthedStatus = await page.evaluate(async () => (await fetch('/api/godbot/session')).status)
    assert.equal(unauthedStatus, 401, 'unauthenticated session probe must return 401')

    // Invalid token shows inline alert without navigating away
    await page.getByLabel('一次性登录链接或令牌').fill('invalid-token-value')
    await page.getByRole('button', { name: '进入工作台' }).click()
    await page.locator('.gb-login-error[role="alert"]').waitFor({ state: 'visible', timeout: 5000 })
    const errText = await page.locator('.gb-login-error[role="alert"]').textContent()
    assert.ok(errText && errText.length > 0)

    // 2. Redeem one-time token via login link form (exercises GET /?token=... -> 303 / -> HttpOnly cookie)
    await page.getByLabel('一次性登录链接或令牌').fill(host.loginUrl)
    await page.getByRole('button', { name: '进入工作台' }).click()
    await page.locator('.gb-sv-root').waitFor({ state: 'visible', timeout: 15000 })
    await page.locator('.bt-side').waitFor({ state: 'visible', timeout: 10000 })
    await page.locator('text=Inspect the Go host contract').waitFor({ state: 'visible', timeout: 10000 })

    // Verify HttpOnly session cookie exists (hidden from document.cookie) and session probe is 204
    const cookies = await context.cookies()
    const sessionCookie = cookies.find(c => c.name.startsWith('godbot_session_'))
    assert.ok(sessionCookie && sessionCookie.httpOnly, 'session cookie must be HttpOnly')
    assert.equal(await page.evaluate(() => document.cookie.includes('godbot_session_')), false)
    assert.equal(await page.evaluate(async () => (await fetch('/api/godbot/session')).status), 204)

    // Reusing one-time token must fail with 401
    const replayStatus = await page.evaluate(async (tok) => (await fetch(`/?token=${encodeURIComponent(tok)}`)).status, host.token)
    assert.equal(replayStatus, 401, 'one-time token must not be reusable')

    // Check host identity exposed in client matches Go host values
    const clientIdentity = await page.evaluate(() => window.__GODBOT_HOST_IDENTITY__)
    assert.equal(clientIdentity.version, host.version)
    assert.equal(clientIdentity.buildId, host.buildId)
    assert.equal(clientIdentity.clientSha256, host.clientSha256)
    assert.equal(clientIdentity.mode, 'standalone')

    // 3. Read-only state, Markdown sanitization and tool disclosures.
    await page.locator('.gb-sv-readonly-badge').waitFor({ state: 'visible' })
    const safeLinkCount = await page.locator('a[href="https://example.com"]').count()
    assert.equal(safeLinkCount, 1)
    const unsafeLinks = await page.locator('a[href^="javascript:"]').count()
    assert.equal(unsafeLinks, 0, 'unsafe javascript: links must be sanitized')

    const toolGroup = page.locator('.gb-execution-inline .gb-tool-group')
    await toolGroup.waitFor()
    assert.equal(await toolGroup.getAttribute('aria-expanded'), 'false')
    assert.match(await toolGroup.textContent(), /2 (?:次工具调用|tool calls)/u)
    assert.ok(await toolGroup.evaluate(button => button.offsetWidth < button.parentElement.offsetWidth))
    const groupedTool = page.locator('[data-gb-execution-tool="tool-list-1"] > summary')
    const loneTool = page.locator('[data-gb-execution-tool="tool-read-1"] > summary')
    assert.equal(await groupedTool.isVisible(), false)
    await loneTool.waitFor()
    await toolGroup.click()
    await groupedTool.waitFor()
    assert.ok(await groupedTool.evaluate(summary => {
      const card = summary.closest('.gb-execution-list')
      const column = summary.closest('.gb-sv-column')
      return card.offsetWidth < column.offsetWidth
    }), 'expanded tool list should be narrower than the desktop transcript')
    await toolGroup.click()
    await groupedTool.waitFor({ state: 'hidden' })
    await loneTool.click()
    await page.getByText('Full tool output from Go chat-tool endpoint', { exact: true }).waitFor()
    assert.equal(await page.locator('.gb-sv-process-btn, .gb-sv-turnprocess-toggle').count(), 0)

    const attempt = page.locator('.gb-turn-attempt')
    const collapsedWidth = await attempt.evaluate(card => card.offsetWidth)
    await attempt.locator(':scope > summary').click()
    await attempt.locator('.gb-execution-process').waitFor()
    const expandedAttemptFits = await attempt.evaluate((card, closedWidth) => {
      const column = card.closest('.gb-sv-column')
      return closedWidth < card.offsetWidth && card.offsetWidth < column.offsetWidth
    }, collapsedWidth)
    assert.ok(expandedAttemptFits, 'interrupted work should grow from its label to a bounded desktop card')

    await page.getByRole('button', { name: '收起侧边栏', exact: true }).click()
    await page.setViewportSize({ width: 390, height: 844 })
    await page.waitForFunction(() => document.querySelector('.gb-sv-column')?.clientWidth > 200)
    const cardsFit = await page.locator('.gb-sv-column :is(.gb-execution-list, .gb-turn-attempt):visible')
      .evaluateAll(cards => cards.length > 0 && cards.every(card => {
        const bounds = card.getBoundingClientRect()
        const column = card.closest('.gb-sv-column').getBoundingClientRect()
        return bounds.left >= column.left && bounds.right <= column.right
      }))
    assert.ok(cardsFit, 'tool and work cards should fit the narrow transcript')
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.getByRole('button', { name: '展开侧边栏', exact: true }).click()

    // 4. Pagination: current part (chat beforeSeq) -> earlier part (earlier endpoint)
    const loadEarlierBtn = page.getByRole('button', { name: /Load earlier|加载更早/ })
    await loadEarlierBtn.click()
    await page.locator('text=Earlier user prompt in current part').waitFor({ state: 'visible', timeout: 5000 })
    // If top-sentinel IntersectionObserver didn't already trigger cross-part loading, click again.
    if (await loadEarlierBtn.isVisible().catch(() => false)) {
      await loadEarlierBtn.click()
    }
    await page.locator('text=Cross-part message from earlier endpoint').waitFor({ state: 'visible', timeout: 5000 })
    // Verify Back-to-bottom floating button works when scrolled up.
    const toBottomBtn = page.locator('.gb_toBottomSlot > button')
    if (await toBottomBtn.isVisible().catch(() => false)) {
      await toBottomBtn.click()
    }

    // 5. Archived part switching via bot-open-part read-only bridge + return to active part
    const archResult = await page.evaluate(async () => {
      const res = await fetch('/api/godbot/team', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ endpoint: 'bot-open-part', payload: { botId: 'bot-main', sessionId: 'part-main-1' } }),
      })
      return res.json()
    })
    assert.equal(archResult.ok, true)
    await page.locator('.gb-sv-archive-banner').waitFor({ state: 'visible', timeout: 5000 })
    await page.locator('text=Archived prompt from part 1').waitFor({ state: 'visible', timeout: 5000 })
    await page.getByRole('button', { name: '返回当前会话' }).click()
    await page.locator('text=Inspect the Go host contract').waitFor({ state: 'visible', timeout: 5000 })
    assert.equal(await page.locator('.gb-sv-archive-banner').count(), 0)

    // 6. SSE live push update on Main Bot session
    const sseResp = await page.evaluate(async () => {
      const res = await fetch('/__test/emit-sse', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ text: 'Live pushed message via Go SSE' }),
      })
      return res.status
    })
    assert.equal(sseResp, 200)
    await page.locator('text=Live pushed message via Go SSE').waitFor({ state: 'visible', timeout: 8000 })

    // The first call settles while the same second call remains at the tail.
    // The grouped disclosure stays open and reflects the live receipt.
    const setToolStatus = status => page.evaluate(async status => {
      const res = await fetch('/__test/live-tools', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ status }),
      })
      if (!res.ok) throw new Error(`Fixture update failed: ${res.status}`)
    }, status)
    await setToolStatus('running')
    const liveTool = page.locator('[data-gb-execution-tool="tool-live-1"]')
    const liveRun = page.locator('.gb-execution-inline').filter({ has: liveTool })
    const liveGroup = liveRun.locator('[data-gb-tool-group]')
    await liveRun.and(page.locator('[data-gb-tool-running="1"]')).waitFor()
    assert.match(await liveGroup.textContent(), /1 (?:项进行中|running)/u)
    await liveGroup.click()
    await liveTool.and(page.locator('[data-status="running"]')).waitFor()
    await setToolStatus('completed')
    await liveTool.and(page.locator('[data-status="completed"]')).waitFor()
    await liveRun.and(page.locator('[data-gb-tool-running="0"]')).waitFor()
    assert.equal(await liveGroup.getAttribute('aria-expanded'), 'true')

    const setReplyStatus = status => page.evaluate(async status => {
      const res = await fetch('/__test/reply-status', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ status }),
      })
      if (!res.ok) throw new Error(`Fixture update failed: ${res.status}`)
    }, status)
    await setReplyStatus('waiting')
    await page.getByRole('status').filter({ hasText: '回复时间比平时更长。' }).waitFor()
    await setReplyStatus('retrying')
    await page.getByRole('status').filter({ hasText: '正在重试回复…' }).waitFor()
    await setReplyStatus('failed')
    await page.getByText('Agent 回复超时。', { exact: true }).waitFor()
    await page.locator('[data-reply-wait]').waitFor({ state: 'hidden' })
    await setReplyStatus('')

    // Desktop light screenshot
    await page.screenshot({ path: path.join(screenshotDir, 'desktop-light.png') })

    // 7. Group Chat switching (`room-chat`)
    await page.locator('.bt-side').getByText('Go Rewrite Group').first().click()
    await page.locator('text=Group reply synced via Go HTTP room-chat').waitFor({ state: 'visible', timeout: 8000 })

    // 8. Settings Modal: Appearance Dark/Light, Language switch, Host Build Identity
    await page.getByRole('button', { name: /Settings|设置/ }).first().click()
    await page.locator(`text=${host.buildId}`).waitFor({ state: 'visible', timeout: 5000 })
    await page.locator(`text=${host.clientSha256.slice(0, 12)}`).waitFor({ state: 'visible', timeout: 5000 })

    const schemeSelect = page.locator('[data-standalone-appearance] select')
    assert.equal(await schemeSelect.getAttribute('aria-label'), '显示模式')
    assert.equal(await schemeSelect.locator('option[value=light]').textContent(), '浅色')
    assert.equal(await page.locator('.bt-set-section').first().locator('.bt-set-card select').first().inputValue(), 'system')

    const assertScheme = async (scheme, token, surface) => {
      await page.waitForFunction(mode => document.body.hasAttribute('data-ds-dark-theme') === (mode === 'dark'), scheme)
      const actual = await page.evaluate(() => ({
        scheme: getComputedStyle(document.documentElement).colorScheme,
        rootToken: getComputedStyle(document.documentElement).getPropertyValue('--dsw-alias-bg-base').trim(),
        bodyToken: getComputedStyle(document.body).getPropertyValue('--dsw-alias-bg-base').trim(),
        surface: getComputedStyle(document.querySelector('.gb_centerCol')).backgroundColor,
      }))
      assert.deepEqual(actual, { scheme, rootToken: token, bodyToken: token, surface })
    }

    await schemeSelect.selectOption('dark')
    await assertScheme('dark', '#101923', 'rgb(16, 25, 35)')
    const phoneNavZh = page.locator('.bt-settings-item', { hasText: '手机' })
    assert.equal((await phoneNavZh.textContent()).trim(), '手机')
    await page.screenshot({ path: path.join(screenshotDir, 'desktop-dark-settings.png') })

    await page.getByLabel('界面语言').selectOption('en')
    await page.getByRole('button', { name: /General/ }).first().waitFor({ state: 'visible', timeout: 5000 })
    const phoneNavEn = page.locator('.bt-settings-item', { hasText: 'Phone' })
    assert.equal((await phoneNavEn.textContent()).trim(), 'Phone')
    await page.getByLabel('Color scheme').waitFor({ state: 'visible' })
    assert.equal(await schemeSelect.locator('option[value=light]').textContent(), 'Light')

    await page.emulateMedia({ colorScheme: 'dark' })
    await schemeSelect.selectOption('light')
    await assertScheme('light', '#fbfcfd', 'rgb(251, 252, 253)')
    await page.getByLabel('界面语言').selectOption('zh')
    await page.reload()
    await page.locator('.gb-sv-root').waitFor({ state: 'visible' })
    await page.getByRole('button', { name: /Settings|设置/ }).first().click()
    assert.equal(await schemeSelect.inputValue(), 'light')
    await assertScheme('light', '#fbfcfd', 'rgb(251, 252, 253)')

    await schemeSelect.selectOption('system')
    await assertScheme('dark', '#101923', 'rgb(16, 25, 35)')
    await page.emulateMedia({ colorScheme: 'light' })
    await assertScheme('light', '#fbfcfd', 'rgb(251, 252, 253)')
    await page.keyboard.press('Escape')

    // 9. Narrow / Mobile viewport check (390x844) + Login view mobile check
    await page.setViewportSize({ width: 390, height: 844 })
    await page.waitForTimeout(200)
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    assert.ok(overflow <= 2, `Narrow viewport horizontal overflow too large: ${overflow}px`)
    await page.screenshot({ path: path.join(screenshotDir, 'mobile-workspace.png') })

    const mobileGuest = await browser.newContext({ viewport: { width: 390, height: 844 }, colorScheme: 'light' })
    const guestPage = await mobileGuest.newPage()
    await guestPage.goto(host.origin + '/login', { waitUntil: 'domcontentloaded' })
    await guestPage.locator('[data-godbot-login]').waitFor({ state: 'visible', timeout: 8000 })
    const loginCard = guestPage.locator('.gb-login-card')
    assert.equal(await loginCard.evaluate(card => getComputedStyle(card).backgroundColor), 'rgb(255, 255, 255)')
    await guestPage.emulateMedia({ colorScheme: 'dark' })
    await guestPage.waitForFunction(() => document.body.hasAttribute('data-ds-dark-theme'))
    assert.equal(await loginCard.evaluate(card => getComputedStyle(card).backgroundColor), 'rgb(31, 31, 31)')
    await guestPage.emulateMedia({ colorScheme: 'light' })
    await guestPage.waitForFunction(() => !document.body.hasAttribute('data-ds-dark-theme'))
    await guestPage.screenshot({ path: path.join(screenshotDir, 'mobile-login.png') })
    await mobileGuest.close()

    assert.deepEqual(pageErrors, [], `Unexpected page errors: ${pageErrors.join('\n')}`)
    assert.deepEqual(consoleErrors, [], `Unexpected console errors: ${consoleErrors.join('\n')}`)
    assert.deepEqual(serverErrors, [], `Unexpected server errors: ${serverErrors.join('\n')}`)

    console.log(JSON.stringify({
      ok: true,
      host: {
        version: host.version,
        buildId: host.buildId,
        clientSha256: host.clientSha256,
        mode: clientIdentity.mode,
      },
      checks: [
        'login-401-and-invalid-token-alert',
        'one-time-token-redemption-and-replay-rejection',
        'httponly-cookie-and-session-204',
        'readonly-mode-and-markdown-sanitization',
        'compact-inline-tools-and-interrupted-process',
        'pagination-chat-beforeSeq-and-earlier-part',
        'archived-partId-switch-and-return',
        'sse-live-message-push',
        'sse-live-tool-count-and-settlement',
        'sse-reply-wait-retry-and-timeout',
        'group-room-chat-view',
        'settings-build-identity-theme-and-locale',
        'mobile-390x844-layout',
      ],
      screenshots: ['desktop-light.png', 'desktop-dark-settings.png', 'mobile-workspace.png', 'mobile-login.png']
        .map(f => path.join(screenshotDir, f)),
    }, null, 2))
  } catch (err) {
    let domSnippet = ''
    try {
      if (page) domSnippet = (await page.locator('#root').innerHTML()).slice(0, 1200)
    } catch { /* ignore */ }
    console.error('E2E diagnostics:', JSON.stringify({ pageErrors, consoleErrors, serverErrors, domSnippet }, null, 2))
    throw err
  } finally {
    if (browser) await browser.close()
    await stop()
    if (!process.env.GODBOT_E2E_SCREENSHOTS) {
      rmSync(tempRoot, { recursive: true, force: true })
    }
  }
}

await main()
