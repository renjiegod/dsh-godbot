#!/usr/bin/env node
// Exercise the actual macOS LaunchAgent for the standalone terminal.
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { createHash, randomUUID } from 'node:crypto'
import { existsSync } from 'node:fs'
import { mkdir, mkdtemp, readFile, realpath, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { parseArgs } from 'node:util'
import { createHost, openBrowser, until } from '../../test/e2e/host.mjs'
import { goHostDriver } from '../../test/e2e/go-host.mjs'
import { startRelay } from '../../test/e2e/phone-relay.mjs'
import { localRequest } from '../../computer-host/local.js'
import { verifyHostManifest } from './host-artifact.mjs'

const { values } = parseArgs({ options: {
  candidate: { type: 'string' }, 'go-publisher-key': { type: 'string' }, output: { type: 'string' },
} })
const { candidate: manifest, 'go-publisher-key': publisher, output } = values
if (!manifest || !publisher || !output)
  throw new Error('Usage: smoke-managed-computer.mjs --candidate candidate.json --go-publisher-key FILE --output FILE')
if (process.platform !== 'darwin') throw new Error('This check needs a macOS GUI login with launchd')
if (!process.env.GODBOT_RELAY_BIN) throw new Error('Set GODBOT_RELAY_BIN to an isolated relay binary')
execFileSync('/bin/launchctl', ['print', 'gui/' + process.getuid()], { stdio: 'ignore' })

const scratch = await realpath(await mkdtemp(join(tmpdir(), 'godbot-managed-launchd-')))
const account = join(scratch, 'account')
await mkdir(account, { mode: 0o700 })

let service
function launchJob() {
  if (!service) return null
  try {
    const status = execFileSync('/bin/launchctl', ['print', service], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] })
    const match = status.match(/^\s*pid = (\d+)$/um)
    return { pid: match ? Number(match[1]) : 0 }
  } catch (err) {
    if (String(err.stderr).includes('Could not find service')) return null
    throw err
  }
}

const notes = []
const note = (event, data) => {
  if (event === 'started') notes.push({ event, buildId: data.buildId, binarySha256: data.binarySha256 })
}
const title = (english, chinese) => new RegExp('^(?:' + english + '|' + chinese + ')$', 'u')
async function openLocalPanel(host) {
  await host.page.goto(host.url + '/#/godbot')
  await host.page.getByRole('button', { name: title('Remote computers', '远程电脑') }).click()
  const panel = host.page.getByRole('dialog', { name: title('Remote computers', '远程电脑') })
  await panel.getByRole('button', { name: title('This computer', '本机') }).click()
  return panel.getByRole('region', { name: title('This computer', '本机') })
}
async function requestDisable(host, setup) {
  await setup.getByRole('button', { name: title('Turn off remote access', '关闭远程访问') }).click()
  await host.page.getByRole('alertdialog').getByRole('button', { name: title('Continue', '继续') }).click()
  await setup.getByRole('button', { name: title('Cancel request', '取消请求') }).waitFor()
}
let relay, browser, managing, controller, renew
try {
  const platform = process.platform + '-' + (process.arch === 'x64' ? 'amd64' : process.arch)
  const { artifact } = await verifyHostManifest(manifest, await readFile(publisher, 'utf8'), { destination: scratch, platform })
  browser = (await openBrowser()).browser
  relay = await startRelay(scratch, () => {})
  managing = await createHost({ scratch, browser, reportDir: scratch, note }, {
    env: { HOME: account },
  }, goHostDriver)
  const target = join(managing.godbotHome, 'computer-host')
  const label = 'io.github.renjiegod.godbot.computer.' + createHash('sha256').update(target).digest('hex').slice(0, 16)
  service = 'gui/' + process.getuid() + '/' + label
  const plist = join(account, 'Library', 'LaunchAgents', label + '.plist')
  assert.equal(launchJob(), null)
  assert.equal(existsSync(plist), false)
  controller = await createHost({ scratch, browser, reportDir: scratch, note }, {}, goHostDriver)
  await managing.install(artifact)
  await controller.install(artifact)
  await managing.start()
  await controller.start()
  const manage = (action, more = {}) => managing.rpc('godbot/machineHost', { request: { action, ...more } })
  const before = await manage('status')
  assert.ok(before.supported && before.headlessManage && !before.enabled && !before.running)
  assert.equal(existsSync(plist), false)
  assert.equal(existsSync(target), false)
  const anon = await fetch(managing.url + '/api/godbot/rpc/godbot/machineHost', {
    method: 'POST', headers: { 'content-type': 'application/json', Origin: managing.url },
    body: JSON.stringify({ request: { action: 'enable', relay: relay.url } }),
  })
  assert.equal(anon.status, 401)
  assert.equal(existsSync(plist), false)
  assert.equal(existsSync(target), false)
  let setup = await openLocalPanel(managing)
  await setup.getByLabel(title('Relay server', '中继服务器')).fill(relay.url)
  await setup.getByRole('button', { name: title('Enable remote access', '开启远程访问') }).click()
  const info = await until(async () => {
    const state = await manage('status')
    return state.enabled && state.managed && state.running && state.online && state
  }, 'isolated LaunchAgent is online')
  const initialPid = launchJob()?.pid
  assert.ok(initialPid > 0 && existsSync(plist))
  const environmentHome = execFileSync('/usr/bin/plutil', ['-extract', 'EnvironmentVariables.HOME', 'raw', '-o', '-', plist], { encoding: 'utf8' }).trim()
  assert.equal(environmentHome, account)
  const viewId = randomUUID()
  const remote = request => controller.rpc('godbot/machine', { request: { viewId, ...request } })
  const pairing = await manage('pair')
  const enrolled = await remote({ action: 'pair', offer: pairing.offer.uri })
  assert.ok(enrolled.hello.terminal && !enrolled.hello.desktop)
  const machineID = enrolled.machine.id
  assert.equal(typeof machineID, 'string')
  const call = (method, params) => remote({ action: 'rpc', id: machineID, method, params })
  const opened = await call('session.open', { mode: 'terminal', requestId: randomUUID() })
  assert.equal(opened.state, 'pending')
  await localRequest(target, 'approve', [opened.sessionId])
  const params = { sessionId: opened.sessionId }
  renew = setInterval(() => call('session.renew', params).catch(() => {}), 1500)
  await call('terminal.open', { ...params, cols: 80, rows: 24 })
  const quote = value => "'" + value.replaceAll("'", "'\\''") + "'"
  const proof = async seq => {
    const path = join(scratch, 'pty-proof-' + seq)
    const marker = randomUUID()
    const data = Buffer.from('printf %s ' + quote(marker) + ' > ' + quote(path) + '\r').toString('base64')
    const answer = await call('terminal.write', { ...params, seq, data })
    assert.equal(answer.ack, seq)
    await until(async () => (await readFile(path, 'utf8').catch(() => '')) === marker, 'the isolated PTY executed a local proof')
  }
  await proof(1)
  await requestDisable(managing, setup)
  const held = await manage('status')
  assert.equal(held.pendingAction, 'disable')
  assert.equal(launchJob()?.pid, initialPid)
  await managing.restart()
  const after = await manage('status')
  assert.equal(after.pendingAction, 'disable')
  assert.equal(after.fingerprint, info.fingerprint)
  assert.equal(launchJob()?.pid, initialPid)
  await proof(2)
  setup = await openLocalPanel(managing)
  const cancel = setup.getByRole('button', { name: title('Cancel request', '取消请求') })
  await cancel.click()
  await cancel.waitFor({ state: 'hidden' })
  const cancelled = await manage('status')
  assert.ok(cancelled.enabled && cancelled.running && !cancelled.pendingAction)
  assert.equal((await localRequest(target, 'controllers')).length, 1)
  await requestDisable(managing, setup)
  const queued = await manage('status')
  assert.equal(queued.pendingAction, 'disable')
  clearInterval(renew)
  await call('session.close', params)
  await until(async () => {
    const now = await manage('status')
    return !now.enabled && !now.managed && !now.running && launchJob() === null && !existsSync(plist)
  }, 'isolated LaunchAgent stops after the PTY is released')
  assert.equal(existsSync(join(target, 'identity.json')), true)
  await writeFile(output, JSON.stringify({ passed: true, version: artifact.version, buildId: artifact.buildId,
    binarySha256: artifact.sha256, archiveSha256: artifact.archiveSha256, runningBuilds: notes, authenticatedOwner: true, browserControls: true, realLaunchAgent: true,
    isolatedHome: true, ptyWroteBeforeAndAfterWebRestart: true, busyStopPersisted: true,
    cancelKeptPID: true, pairingPreserved: true, idleAutomaticallyStopped: true, stoppedLauncherRemoved: true }, null, 2) + '\n',
  { flag: 'wx', mode: 0o600 })
} finally {
  clearInterval(renew)
  for (const host of [controller, managing]) await host?.close().catch(() => {})
  try {
    if (launchJob()) execFileSync('/bin/launchctl', ['bootout', service], { stdio: 'ignore' })
    assert.equal(launchJob(), null, 'the isolated service must be gone before removing its test home')
    await rm(scratch, { recursive: true, force: true })
  } finally {
    await Promise.allSettled([relay?.close(), browser?.close()])
  }
}
