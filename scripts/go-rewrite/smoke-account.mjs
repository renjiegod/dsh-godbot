// Run against built Godbot and relay binaries. The relay, host homes, and
// credentials are disposable. --browser adds the Web UI flow at 390px.
// --companion checks desktop signaling with the JS host and a display fixture.
// --github requires a relay fixture with a test GitHub HTTP transport.
import assert from 'node:assert/strict'
import { execFile, spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { mkdir, mkdtemp, readFile, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { promisify } from 'node:util'
import { openBrowser, until } from '../../test/e2e/host.mjs'
import { startRelay } from '../../test/e2e/phone-relay.mjs'

const [godbotPath, relayPath, ...modes] = process.argv.slice(2)
if (!godbotPath || !relayPath || modes.some(mode => !['--browser', '--companion', '--github'].includes(mode))) {
  throw Error('Usage: smoke-account.mjs GODBOT_BIN RELAY_BIN [--browser] [--companion] [--github]')
}
const godbot = resolve(godbotPath)
process.env.GODBOT_RELAY_BIN = resolve(relayPath)
const root = await mkdtemp(join(tmpdir(), 'godbot-account-'))
const children = new Map()
const exec = promisify(execFile)

function environment(home) {
  return { HOME: home, GODBOT_HOME: home, TMPDIR: root, PATH: process.env.PATH, GODBOT_UPDATE_CHECK: '0', LANG: 'en_US.UTF-8' }
}

function launch(args, home) {
  const child = spawn(godbot, args, { cwd: home, env: environment(home), stdio: ['ignore', 'pipe', 'pipe'] })
  let output = ''
  child.stdout.on('data', data => { output = (output + data).slice(-4096) })
  child.stderr.resume()
  const exited = new Promise(complete => {
    child.once('close', complete)
    child.once('error', () => complete(-1))
  })
  children.set(child, exited)
  return () => {
    if (child.exitCode != null || child.signalCode) throw Error('The isolated Godbot process exited early')
    return output
  }
}

async function startHost(name) {
  const home = join(root, name)
  await mkdir(home, { mode: 0o700 })
  const output = launch(['serve', '--writable', '--listen', '127.0.0.1:0', '--no-open'], home)
  const login = await until(() => output().match(/http:\/\/127\.0\.0\.1:\d+\/\?token=[\w-]+/)?.[0], name + ' login')
  const origin = new URL(login).origin
  const auth = await fetch(login, { redirect: 'manual' })
  assert.equal(auth.status, 303)
  const cookie = auth.headers.getSetCookie()[0].split(';')[0]
  const post = async (path, body) => {
    const response = await fetch(origin + '/api/godbot/' + path, {
      method: 'POST', headers: { origin, cookie, 'content-type': 'application/json' },
      body: JSON.stringify(body), signal: AbortSignal.timeout(15000),
    })
    const result = await response.json()
    if (!response.ok || !result.ok) throw new Error(result.error?.code || 'HTTP ' + response.status)
    return result.value
  }
  const viewId = randomUUID()
  return { home, name, origin, cookie,
    account: (action, fields) => post('rpc/account', { action, ...fields }),
    team: (endpoint, payload = {}) => post('team', { endpoint, payload }),
    workbench: request => post('rpc/workbench', request),
    machine: request => post('machine', { request: { viewId, ...request } }) }
}

const list = host => host.workbench({ action: 'list' })
const open = (host, id) => host.workbench({ action: 'open', id })
const call = (host, id, endpoint, payload = {}) => host.workbench({ action: 'call', id, endpoint, payload })
const cards = board => board.columns.flatMap(column => column.items)
const title = () => 'Account smoke ' + randomUUID()
const button = (view, name) => view.getByRole('button', { name, exact: true })
const browserDeviceName = 'Browser renamed · 远程设备'

function githubCallback(authorizationURL, server, fields) {
  const authorization = new URL(authorizationURL)
  assert.equal(authorization.origin, 'https://github.com')
  assert.equal(authorization.pathname, '/login/oauth/authorize')
  assert.equal(authorization.searchParams.get('code_challenge_method'), 'S256')
  const state = authorization.searchParams.get('state')
  assert.ok(state)
  const callback = new URL('/v1/account/github/callback', server)
  callback.protocol = callback.protocol === 'wss:' ? 'https:' : 'http:'
  callback.search = new URLSearchParams({ state, ...fields }).toString()
  return callback
}

async function githubSignIn(host, server, code) {
  assert.equal((await host.account('providers', { server })).github, true)
  const { flowToken, authorizationURL } = await host.account('github-start', { server, name: host.name })
  const complete = () => host.account('github-complete', { flowToken })
  assert.equal((await complete()).pending, true)
  assert.ok((await fetch(githubCallback(authorizationURL, server, { code }))).ok)
  return until(async () => {
    const view = await complete()
    if (!view.pending) {
      assert.equal(view.provider, 'github')
      return view
    }
  }, 'the GitHub sign-in on ' + host.name)
}

async function githubBrowserSignIn(context, page, account, server, code) {
  let fields = { error: 'access_denied' }
  await context.route('https://github.com/login/oauth/authorize?**', route => {
    const callback = githubCallback(route.request().url(), server, fields)
    const href = callback.href.replaceAll('&', '&amp;').replaceAll('"', '&quot;')
    return route.fulfill({ contentType: 'text/html', body: '<title>GitHub test fixture</title><a href="' + href + '">Finish authorization</a>' })
  })
  const signIn = button(account, 'Sign in with GitHub')
  const nextPopup = async trigger => {
    const expected = page.waitForEvent('popup')
    await trigger()
    return expected
  }
  const finish = popup => popup.getByRole('link', { name: 'Finish authorization', exact: true }).click()
  const denied = await nextPopup(() => signIn.click())
  await finish(denied)
  await account.getByRole('alert').filter({ hasText: /authorization was denied/i }).waitFor()

  const canceled = await nextPopup(() => signIn.click())
  await canceled.waitForURL('https://github.com/login/oauth/authorize?**')
  const abandoned = githubCallback(canceled.url(), server, { code })
  const canceledRequest = page.waitForResponse(response =>
    response.url().endsWith('/api/godbot/rpc/account') && response.request().postDataJSON()?.action === 'github-cancel')
  await button(account, 'Cancel').click()
  await signIn.waitFor()
  assert.ok((await (await canceledRequest).json()).ok)
  assert.equal((await fetch(abandoned)).ok, false)
  if (!canceled.isClosed()) await canceled.close()

  // The same safe authorization URL remains actionable when window.open is blocked.
  await page.evaluate(() => { window.open = () => null })
  fields = { code }
  await signIn.click()
  const fallback = account.getByRole('link', { name: 'Open GitHub sign-in', exact: true })
  assert.equal(await fallback.getAttribute('rel'), 'noopener noreferrer')
  const approved = await nextPopup(() => fallback.click())
  await finish(approved)
  await button(account, 'Sign out').waitFor()
  await approved.close()
  console.log('PASS browser GitHub denial, cancellation, blocked-popup fallback, and approval')
}

async function openWorkbench(browser, host, width) {
  const context = await browser.newContext({ viewport: { width, height: 900 }, locale: 'en-US' })
  try {
    const [name, value] = host.cookie.split('=')
    await context.addCookies([{ url: host.origin, name, value, httpOnly: true }])
    const page = await context.newPage()
    await page.goto(host.origin + '/', { waitUntil: 'domcontentloaded' })
    return { page, context }
  } catch (error) {
    await context.close()
    throw error
  }
}

async function withBrowser(browser, controller, target, credentials) {
  const launcher = page => button(page.locator('.bt-leftcol-foot'), 'Account')
  const checkLauncher = async page => {
    const entry = launcher(page)
    await entry.waitFor()
    assert.equal((await entry.textContent()).trim(), '')
    assert.equal(await entry.getAttribute('title'), 'Account')
    assert.equal(await entry.locator('svg').count(), 1)
  }
  const desktop = await openWorkbench(browser, controller, 1440)
  try {
    await checkLauncher(desktop.page)
  } finally {
    await desktop.context.close()
  }
  const { context, page } = await openWorkbench(browser, controller, 390)
  try {
    await checkLauncher(page)
    await launcher(page).click()
    const dialog = page.getByRole('dialog', { name: 'Account', exact: true })
    const account = dialog.getByRole('region', { name: 'Relay account', exact: true })
    await account.getByLabel('Relay server', { exact: true }).fill(credentials.server)
    if (credentials.githubCode) {
      await githubBrowserSignIn(context, page, account, credentials.server, credentials.githubCode)
    } else {
      await account.getByLabel('Username', { exact: true }).fill(credentials.username)
      await account.getByLabel('Password', { exact: true }).fill(credentials.password)
      await button(account, 'Sign in').click()
    }
    await button(account, 'Sign out').waitFor()
    await account.getByText('Manage devices', { exact: true }).click()
    const rename = button(account, 'Rename device ' + target.name)
    const input = account.getByLabel('Device name', { exact: true })
    const save = button(account, 'Save')
    await rename.click()
    assert.equal(await input.inputValue(), target.name)
    await input.fill('   ')
    assert.ok(await save.isDisabled())
    await button(account, 'Cancel').click()
    await rename.click()
    await input.fill('  ' + browserDeviceName + '  ')
    await save.click()
    await button(account, 'Rename device ' + browserDeviceName).waitFor()
    const relayView = await target.account('status')
    assert.equal(relayView.devices.find(item => item.id === relayView.deviceId)?.name, browserDeviceName)
    assert.ok(await dialog.evaluate(element => {
      const box = element.getBoundingClientRect()
      const body = element.querySelector('.gb-modal-body')
      return box.left >= 0 && box.right <= innerWidth && body.scrollWidth <= body.clientWidth
    }), 'account controls should fit a 390px viewport')
    const screenshotDir = process.env.GODBOT_E2E_SCREENSHOTS
    if (screenshotDir) {
      await mkdir(screenshotDir, { recursive: true })
      await page.screenshot({ path: join(screenshotDir, 'account-sidebar-dialog-390.png') })
    }
    await page.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    await button(page, 'Remote Access').click()
    const remote = page.getByRole('dialog', { name: 'Remote Access', exact: true })
    await button(remote, 'Sign out').waitFor()
    await button(remote, 'Open workbench: ' + browserDeviceName).click()
    await remote.getByRole('heading', { name: browserDeviceName, exact: true }).waitFor()
    const activeName = 'Updated from the other device'
    await target.account('rename', { deviceId: relayView.deviceId, name: activeName })
    await remote.getByRole('heading', { name: activeName, exact: true }).waitFor({ timeout: 18000 })
    await button(remote, 'Work board').click()
    const card = title()
    await remote.getByLabel('Create work item', { exact: true }).fill(card)
    await button(remote, 'Create work item').click()
    await until(async () => cards(await target.team('board-view')).some(item => item.title === card),
      'the browser write on the target workbench')
    console.log('PASS account icon at desktop and 390px, rename and live cross-device refresh, and remote write')
  } finally {
    await context.close()
  }
}

async function connectMachine(controller, targetId) {
  const machine = await until(async () => {
    const status = await controller.account('status')
    const device = status.devices.find(item => item.id === targetId)
    if (device?.machineId && device.machineOnline) {
      return (await controller.machine({ action: 'list' })).find(
        item => item.id === device.machineId && item.account === true && item.online)
    }
  }, 'the same-account Computer Host')
  const hello = await controller.machine({ action: 'connect', id: machine.id })
  const rpc = (method, params) => controller.machine({ action: 'rpc', id: machine.id, method, params })
  return { hello, rpc }
}

async function checkManualMachine(other, targetName, offer) {
  const paired = await other.machine({ action: 'pair', offer })
  const saved = (await other.machine({ action: 'list' })).find(item => item.id === paired.machine.id)
  assert.ok(saved?.account && typeof saved.account === 'string', 'a connected manual device carries an OS account name')
  assert.ok((await other.machine({ action: 'connect', id: saved.id })).terminal)
  await other.machine({ action: 'leave' })
  if (!browser) return
  const { page, context } = await openWorkbench(browser, other, 1440)
  try {
    await button(page, 'Remote Access').click()
    const remote = page.getByRole('dialog', { name: 'Remote Access', exact: true })
    await button(remote, 'Terminal & desktop').click()
    const pane = page.getByRole('dialog', { name: 'Terminal & desktop', exact: true })
    const row = pane.locator('.gb-machine-wide-nav button').filter({ hasText: targetName })
    await row.waitFor()
    assert.ok(await row.isEnabled(), 'a legacy OS account name must not disable a paired terminal')
    await row.click()
    await button(pane, 'Open terminal').waitFor()
    await pane.getByText('Device details', { exact: true }).click()
    await button(pane, 'Forget device').waitFor()
  } finally {
    await context.close()
  }
}

async function startTerminal(controller, target, other, targetId, server) {
  const home = join(target.home, 'computer-host')
  launch(['computer', 'serve', '--headless', '--home', home, '--relay', server, '--name', target.name], target.home)
  const { hello, rpc } = await connectMachine(controller, targetId)
  assert.equal(hello.terminal, true)
  assert.equal(hello.desktop, false)
  const local = async (...args) => JSON.parse((await exec(godbot, ['computer', args[0], '--home', home, ...args.slice(1)], {
    cwd: target.home, env: environment(target.home), signal: AbortSignal.timeout(10000),
  })).stdout)
  await checkManualMachine(other, target.name, (await local('pair')).uri)
  const pending = await rpc('session.open', { mode: 'terminal', requestId: randomUUID() })
  assert.equal(pending.state, 'pending', 'account membership must preserve local terminal approval')
  await local('approve', pending.sessionId)
  const { sessionId } = pending
  await rpc('terminal.open', { sessionId, cols: 80, rows: 24 })
  const marker = randomUUID()
  const output = join(root, 'pty-proof')
  const quote = value => "'" + value.replaceAll("'", "'\\''") + "'"
  const data = Buffer.from('printf %s ' + quote(marker) + ' > ' + quote(output) + '\r').toString('base64')
  const reply = await rpc('terminal.write', { sessionId, seq: 1, data })
  assert.equal(reply.ack, 1)
  await until(async () => await readFile(output, 'utf8').catch(() => '') === marker, 'the approved remote PTY wrote a marker')
  console.log('PASS account terminal discovery, local approval, real PTY execution, and independent manual terminal')
  return { sessionId, rpc }
}

async function startCompanion(controller, target, other, targetId, server) {
  const { startComputerHost } = await import('../../computer-host/runtime.js')
  const { localRequest } = await import('../../computer-host/local.js')
  const { claimComputerInput } = await import('../../src/host/computer-input-lock.js')
  const home = join(target.home, 'computer-host')
  const display = { id: 'fixture-display', name: 'Fixture display', width: 640, height: 480, revision: 1 }
  let closed = false
  let control = false
  const desktop = {
    probe: async () => ({ available: true, control: true }),
    displays: async () => [display],
    start: async ({ onSignal }) => ({
      signal: async (message) => { if (message.type === 'offer') onSignal({ type: 'answer', sdp: 'fixture answer' }) },
      setControl: async (enabled) => { control = enabled },
      close: async () => { closed = true },
    }),
  }
  companion = await startComputerHost({ home, relay: server, desktop, name: target.name, noPrompts: true,
    claimInput: kind => claimComputerInput(kind, join(root, 'safe-input-lock')) })
  const { hello, rpc } = await connectMachine(controller, targetId)
  assert.equal(hello.desktop, true)
  const local = (method, ...args) => localRequest(home, method, args)
  await checkManualMachine(other, target.name, (await local('pair')).uri)
  const pending = await rpc('session.open', { mode: 'desktop', requestId: randomUUID() })
  assert.equal(pending.state, 'pending')
  const { sessionId } = pending
  const params = { sessionId, generation: 1, displayId: display.id, signal: { type: 'offer', sdp: 'fixture offer' } }
  await assert.rejects(() => rpc('desktop.signal', params))
  await local('approve', sessionId)
  assert.deepEqual((await rpc('desktop.displays', { sessionId })).displays, [display])
  await rpc('desktop.signal', params)
  assert.deepEqual((await rpc('desktop.poll', { sessionId, generation: 1, cursor: 0 })).signals,
    [{ type: 'answer', sdp: 'fixture answer' }])
  assert.equal((await rpc('desktop.requestControl', { sessionId })).controlPending, true)
  assert.equal(control, false)
  await local('approve', sessionId)
  assert.equal(control, true)
  console.log('PASS JS Computer Host same-account desktop view and input approval, fixture signaling, and independent manual terminal')
  return { sessionId, rpc, closed: () => closed }
}

let relay, browser, companion
try {
  const usingGithub = modes.includes('--github')
  relay = await startRelay(root, () => {}, usingGithub ? {
    GODBOT_RELAY_GITHUB_CLIENT_ID: 'fixture-client',
    GODBOT_RELAY_GITHUB_CLIENT_SECRET: 'fixture-secret',
    GODBOT_RELAY_GITHUB_CALLBACK_URL: 'https://relay.fixture.test/v1/account/github/callback',
  } : undefined)
  const [a, b, c, d] = await Promise.all(['account-a', 'account-b', 'account-c', 'account-d'].map(startHost))
  await Promise.all([a, b, c, d].map(host => host.team('phone-set', { server: relay.url, on: false })))
  const auth = { server: relay.url, username: 'fixture-' + randomUUID(), password: 'fixture-' + randomUUID() }
  const statusA = usingGithub
    ? await githubSignIn(a, relay.url, 'user-one')
    : await a.account('register', { ...auth, name: a.name })
  if (modes.includes('--browser')) {
    browser = (await openBrowser()).browser
    await withBrowser(browser, b, a, usingGithub ? { server: relay.url, githubCode: 'user-one-renamed' } : auth)
  } else if (usingGithub) {
    await githubSignIn(b, relay.url, 'user-one-renamed')
  } else {
    await b.account('login', { ...auth, name: b.name })
  }
  const statusB = await b.account('status')
  const statusC = usingGithub
    ? await githubSignIn(c, relay.url, 'user-two')
    : await c.account('register', { ...auth, username: 'isolated-' + randomUUID(), name: c.name })
  const statusD = usingGithub
    ? await githubSignIn(d, relay.url, 'user-one')
    : await d.account('login', { ...auth, name: d.name })
  assert.notEqual(statusA.deviceId, statusB.deviceId)
  if (usingGithub) {
    assert.equal(statusB.provider, 'github')
    assert.notEqual(statusB.username, statusA.username, 'GitHub account discovery survives a login rename')
  } else assert.equal(statusB.username, auth.username)
  for (const status of [statusA, statusB, statusC]) {
    assert.ok(!/"(?:password|loginProof|token|accessToken|accountKey)"\s*:/.test(JSON.stringify(status)),
      'the account RPC returned a private credential')
  }

  const accountPeer = (from, deviceId) => until(async () => {
    const status = await from.account('status')
    const remote = status.devices.find(device => device.id === deviceId)
    if (remote?.workbenchId && remote.workbenchOnline) {
      return (await list(from)).find(peer => peer.id === remote.workbenchId && peer.account && peer.online)
    }
  }, 'online account workbench')
  const [remoteB, remoteA] = await Promise.all([accountPeer(a, statusB.deviceId), accountPeer(b, statusA.deviceId)])
  const foreign = await until(async () => (await c.account('status')).devices.find(
    device => device.id === statusC.deviceId && device.workbenchOnline), 'other account own workbench')
  assert.ok(!(await list(a)).some(peer => peer.id === foreign.workbenchId))
  await assert.rejects(() => open(a, foreign.workbenchId))
  await assert.rejects(() => open(c, remoteA.id))
  await Promise.all([open(a, remoteB.id), open(b, remoteA.id)])
  const remoteTitle = title()
  await call(a, remoteB.id, 'board-action', { op: 'create', title: remoteTitle, requestId: randomUUID() })
  assert.ok(cards(await b.team('board-view')).some(card => card.title === remoteTitle))
  assert.ok(!cards(await a.team('board-view')).some(card => card.title === remoteTitle))
  await assert.rejects(() => call(a, remoteB.id, 'phone-pair'))
  const remoteD = await accountPeer(a, statusD.deviceId)
  await open(a, remoteD.id)
  await assert.rejects(() => call(a, remoteB.id, 'state'))
  assert.ok((await call(a, remoteD.id, 'state')).mainBotId)
  await open(a, remoteB.id)
  console.log('PASS reciprocal account workbenches, scoped writes, account isolation, and stale peer poll rejection')

  const nextName = 'Renamed account workbench'
  await assert.rejects(() => c.account('rename', { deviceId: statusB.deviceId, name: 'Other account' }))
  const renamed = await a.account('rename', { deviceId: statusB.deviceId, name: nextName })
  assert.equal(renamed.devices.find(item => item.id === statusB.deviceId)?.name, nextName)
  assert.ok((await call(a, remoteB.id, 'state')).mainBotId)
  assert.equal((await open(a, remoteB.id)).name, nextName)

  await c.team('phone-set', { on: true, server: relay.url })
  const invite = await c.team('phone-pair', { scope: 'workbench' })
  const legacy = await a.workbench({ action: 'pair', offer: invite.pairing.uri })
  assert.ok((await call(a, legacy.id, 'state')).mainBotId)
  await relay.restart()
  await Promise.all([accountPeer(a, statusB.deviceId), accountPeer(b, statusA.deviceId)])
  assert.equal((await accountPeer(a, statusB.deviceId)).name, nextName)
  assert.ok(await until(() => call(a, remoteB.id, 'state'), 'account workbench reconnected'))
  assert.ok(await until(() => call(a, legacy.id, 'state'), 'manual workbench reconnected'))
  console.log('PASS rename persists through relay restart, with account and manual workbenches reconnecting')

  const usingCompanion = modes.includes('--companion')
  const session = await (usingCompanion ? startCompanion : startTerminal)(a, b, c, statusB.deviceId, relay.url)
  try {
    await a.account('revoke', { deviceId: statusB.deviceId })
    const after = await a.account('status')
    assert.ok(!after.devices.some(device => device.id === statusB.deviceId))
    assert.ok(!(await list(a)).some(peer => peer.id === remoteB.id))
    await assert.rejects(() => call(a, remoteB.id, 'state'))
    await assert.rejects(() => call(b, remoteA.id, 'state'))
    await assert.rejects(() => session.rpc('session.renew', { sessionId: session.sessionId }))
    if (session.closed) await until(session.closed, 'revocation closed the desktop fixture media peer')
    assert.ok((await call(a, legacy.id, 'state')).mainBotId)
    console.log('PASS revocation closes account workbench and ' + (usingCompanion ? 'desktop' : 'terminal') +
      ' access while preserving independent manual pairing')
  } finally {
    await a.machine({ action: 'leave' }).catch(() => {})
  }
} finally {
  await browser?.close()
  await companion?.close()
  for (const child of children.keys()) child.kill('SIGTERM')
  await Promise.race([Promise.all(children.values()), delay(5000, undefined, { ref: false })])
  for (const child of children.keys()) child.kill('SIGKILL')
  await Promise.all(children.values())
  await relay?.close()
  await rm(root, { recursive: true, force: true })
}
