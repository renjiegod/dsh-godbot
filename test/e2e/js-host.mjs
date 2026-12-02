import { execFile, execFileSync, spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { constants, existsSync, realpathSync } from 'node:fs'
import { cp, mkdir, mkdtemp, readdir, readFile, rename, rm, symlink, writeFile } from 'node:fs/promises'
import { createServer } from 'node:net'
import { homedir } from 'node:os'
import { basename, delimiter, dirname, join, sep } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { promisify } from 'node:util'
import { chromium } from 'playwright-core'
import { findExecutable } from '../../src/drivers/external/discover.js'
import { satisfiesDshRange, verifiedDshVersion } from '../../src/host/dsh-compatibility.js'
import { hostPeerSpecs } from '../../scripts/host-peers.mjs'
import { startModel } from './model.mjs'
import { clientRegistrations } from './artifacts.mjs'
import { pollIteration } from './golden.mjs'
import { fetchObserved, openFeed, postJson, tapBrowser } from './trace-http.mjs'

const run = promisify(execFile)
const dsh = findExecutable('dsh')
const peerCache = new Map()
const dshVersions = new Map()

// DSH's plugin manager (pnpm) takes 10-25 s per install, mostly resolving the
// dependencies against the registry, and a release suite installs more than
// 50 times. So it runs for real once per suite for each distinct install: the
// same DSH executable, archive and host-peer links into an empty DSH home. That
// home is kept as the plugin manager left it, and a later empty home gets a
// copy-on-write clone. Every Host is a sibling directory of the suite scratch
// and every profile names the archive by one suite-wide path, so the clone's
// relative links and lockfiles match what the plugin manager would write there.
// Installing over an existing profile, such as an upgrade, always runs it.
const installs = new Map()
const clone = { recursive: true, verbatimSymlinks: true, mode: constants.COPYFILE_FICLONE, preserveTimestamps: true, errorOnExist: true, force: false }

async function copyInto(from, to) {
  for (const entry of await readdir(from)) await cp(join(from, entry), join(to, entry), clone)
}

// pnpm records each project by its real path. That key is the only difference
// between installs into two empty homes.
async function relocate(home, old) {
  const now = realpathSync(home)
  const profiles = join(home, 'profiles')
  for (const profile of existsSync(profiles) ? await readdir(profiles) : []) {
    const file = join(profiles, profile, 'node_modules', '.pnpm-workspace-state-v1.json')
    if (!existsSync(file)) continue
    const text = await readFile(file, 'utf8')
    const state = JSON.parse(text)
    state.projects = Object.fromEntries(Object.entries(state.projects ?? {})
      .map(([dir, value]) => [dir === old || dir.startsWith(old + sep) ? now + dir.slice(old.length) : dir, value]))
    await writeFile(file, JSON.stringify(state, null, 2) + (text.endsWith('\n') ? '\n' : ''))
  }
}

async function suiteArchive(scratch, artifact) {
  const dir = join(scratch, 'archives')
  await mkdir(dir, { recursive: true, mode: 0o700 })
  const link = join(dir, 'godbot-' + artifact.sha256 + '.tgz')
  try { await symlink(artifact.path, link) } catch (error) { if (error.code !== 'EEXIST') throw error }
  return link
}

function dshVersion(executable) {
  if (!dshVersions.has(executable)) dshVersions.set(executable, execFileSync(executable, ['--version'], { encoding: 'utf8' }).trim())
  return dshVersions.get(executable)
}

export const redact = value => String(value).replace(/([?&]token=)[^\s&#]+/giu, '$1[redacted]')
  .replace(/(Bearer\s+)[A-Za-z0-9+/=_-]+/giu, '$1[redacted]')
  .replace(/(\b(?:set-cookie|cookie):\s*)[^\r\n]+/giu, '$1[redacted]')
export async function until(check, explanation, timeout = 30_000) {
  const end = Date.now() + timeout
  let error
  while (Date.now() < end) {
    try {
      const iteration = { matched: false }
      const value = await pollIteration.run(iteration, check)
      if (value) {
        iteration.matched = true
        return value
      }
    } catch (cause) { error = cause }
    await delay(120)
  }
  throw new Error('Timed out waiting for ' + explanation + (error ? ': ' + redact(error.message) : ''))
}

// DSH web takes its port as an argument, so the port is picked here and let go
// before DSH binds it a second or two later. Cases run side by side, so in that
// gap another Host's fixtures may listen(0): ports therefore come from below the
// systems' ephemeral ranges (49152 and up on macOS, 32768 and up on Linux), where
// listen(0) never lands, and a port handed to one Host is never handed to another.
const handedOut = new Set()
async function freePort() {
  for (let tries = 0; tries < 200; tries++) {
    const port = 20_000 + Math.floor(Math.random() * 12_000)
    if (handedOut.has(port)) continue
    const server = createServer()
    const bound = await new Promise(resolve => server.once('error', () => resolve(false)).listen(port, '127.0.0.1', () => resolve(true)))
    if (!bound) continue
    await new Promise(resolve => server.close(resolve))
    handedOut.add(port)
    return port
  }
  throw new EnvironmentError('No free local port below the ephemeral range for DSH web')
}

export class EnvironmentError extends Error {}

// npm never changes a published version, so each baseline DSH is installed once
// per machine and later suites reuse it instead of reaching the registry again.
export const baselineDshCache = () => process.env.GODBOT_E2E_DSH_CACHE || join(homedir(), '.cache', 'dsh-godbot', 'e2e')
const dshIn = prefix => join(prefix, 'node_modules', '.bin', process.platform === 'win32' ? 'dsh.cmd' : 'dsh')
function runsAs(prefix, version) {
  try { return execFileSync(dshIn(prefix), ['--version'], { encoding: 'utf8', timeout: 30_000 }).trim().split('\n')[0].trim() === version } catch { return false }
}

export async function dshForPreviousArchive(archive) {
  const current = execFileSync(dsh, ['--version'], { encoding: 'utf8' }).trim()
  if (satisfiesDshRange(current, archive.pkg.engines?.dsh)) return dsh
  if (process.env.GODBOT_E2E_PREVIOUS_DSH) return process.env.GODBOT_E2E_PREVIOUS_DSH
  const version = verifiedDshVersion(archive.pkg)
  if (!version) throw new EnvironmentError('The upgrade baseline must declare a verified DSH version')
  const cache = baselineDshCache()
  const kept = join(cache, 'dsh-' + version)
  if (runsAs(kept, version)) return dshIn(kept)
  const npm = findExecutable('npm')
  if (!npm) throw new EnvironmentError('npm is needed to install DSH ' + version + ' for the upgrade baseline')
  await mkdir(cache, { recursive: true, mode: 0o700 })
  const staging = await mkdtemp(join(cache, '.dsh-' + version + '-'))
  try {
    await run(npm, ['install', '--prefix', staging, '--no-audit', '--no-fund', '@deepseek-ai/dsh@' + version],
      { timeout: 180_000, env: { ...process.env, CI: '1' } })
    if (!runsAs(staging, version)) throw new Error('the installed dsh does not report ' + version)
    // A broken copy is replaced; a suite that kept the same version meanwhile wins.
    if (existsSync(kept) && !runsAs(kept, version)) await rm(kept, { recursive: true, force: true })
    await rename(staging, kept).catch(error => { if (!runsAs(kept, version)) throw error })
  } catch (error) {
    throw new EnvironmentError('Could not install baseline DSH ' + version + ': ' + redact(error.stderr || error.message))
  } finally {
    await rm(staging, { recursive: true, force: true })
  }
  if (!runsAs(kept, version)) throw new EnvironmentError('The kept baseline DSH ' + version + ' does not run')
  return dshIn(kept)
}

export async function openBrowser() {
  try {
    const override = process.env.GODBOT_E2E_CHROMIUM
    const bundled = chromium.executablePath()
    const executablePath = override || (existsSync(bundled) ? bundled : undefined)
    const source = override ? 'GODBOT_E2E_CHROMIUM' : executablePath ? 'Playwright Chromium' : 'installed Chrome channel'
    const browser = await chromium.launch(executablePath ? { executablePath } : { channel: 'chrome' })
    return { browser, source }
  } catch (error) {
    throw new EnvironmentError('Could not launch Chromium. Run npx --no-install playwright-core install --no-shell chromium or set GODBOT_E2E_CHROMIUM. ' + redact(error.message))
  }
}

export async function stopGroup(child, signal, exited) {
  try { process.kill(-child.pid, signal) }
  catch (error) {
    if (error.code === 'ESRCH') return
    if (error.code !== 'EPERM') throw error
    // Darwin may see the group leader tearing down before libuv delivers its exit.
    await Promise.race([exited, delay(1000, undefined, { ref: false })])
    if (child.exitCode === null && child.signalCode === null) throw error
  }
}

async function createJsHost({ scratch, browser, reportDir, note, trace }, options = {}) {
  if (!dsh) throw new EnvironmentError('dsh CLI is unavailable on PATH')
  const root = await mkdtemp(join(scratch, 'host-'))
  trace?.path(root)
  const home = join(root, 'dsh')
  const account = join(root, 'account')
  const bin = join(root, 'bin')
  const workspace = join(root, 'work')
  await Promise.all([root, home, account, bin, workspace].map(dir => mkdir(dir, { recursive: true, mode: 0o700 })))
  await symlink(process.execPath, join(bin, 'node'))
  const git = findExecutable('git')
  if (!git) throw new EnvironmentError('git is required to prepare the isolated test workspace')
  await run(git, ['init', '-q', workspace])
  await run(git, ['-C', workspace, '-c', 'user.name=Godbot E2E', '-c', 'user.email=fixture@localhost',
    '-c', 'commit.gpgSign=false', 'commit', '-q', '--allow-empty', '-m', 'fixture workspace'])
  const port = await freePort()
  const model = await startModel(trace?.model)
  const url = 'http://127.0.0.1:' + port
  let context, page
  try {
    context = await browser.newContext({ viewport: { width: 1440, height: 900 }, locale: 'zh-CN' })
    if (trace) tapBrowser(context, url, trace)
    page = await context.newPage()
    page.setDefaultTimeout(20_000)
    const notice = page.getByRole('dialog', { name: /预览版说明|Preview Notice/u })
    await page.addLocatorHandler(notice, () => notice.getByRole('button', { name: /继续|Continue/u }).click())
    const later = page.getByRole('button', { name: /稍后配置|Set up later/u })
    await page.addLocatorHandler(later, () => later.click())
  } catch (error) {
    try { await context?.close() } finally { await model.close() }
    throw error
  }
  let boot
  const pendingSources = new Set()
  const wrongSources = []
  page.on('response', res => {
    if (!boot || !res.url().includes('/plugins/') || !res.ok()) return
    const active = boot
    const read = res.text().then(source => {
      const hashes = clientRegistrations(source)
      if (!hashes.length) return
      active.matches.push(...hashes)
      if (hashes.length !== 1 || hashes[0] !== active.clientSha256) wrongSources.push({ expected: active.clientSha256, received: hashes })
    }).catch(error => {
      if (res.url().includes('dsh-godbot/client.js') && active === boot) active.failure = error.message
    })
    pendingSources.add(read)
    read.finally(() => pendingSources.delete(read))
  })
  const warnings = []
  page.on('pageerror', error => warnings.push(redact(error.stack || error.message).slice(0, 2600)))
  let child, exited, output = '', secretUrl
  let startupMarker
  let closeFeed
  const host = {
    root, home, bin, page, model, workspace, url, reportDir, trace,
    fetch: (target, init) => fetchObserved(target, init, trace),
    post: (path, data, options) => postJson(context, url, path, data, options, trace),
    patch: options.patch ?? [], env: options.env ?? {}, artifact: undefined, executable: dsh,
    async install(artifact, executable = dsh) {
      if (child) throw new Error('Stop Host before replacing its package')
      let peers = []
      if (options.linkHostPeers !== false) {
        const key = JSON.stringify([executable, artifact.pkg.engines?.dsh, artifact.pkg.peerDependencies])
        if (!peerCache.has(key)) peerCache.set(key, hostPeerSpecs(artifact.pkg, executable))
        peers = peerCache.get(key)
      }
      const packaged = await suiteArchive(scratch, artifact)
      const started = performance.now()
      const key = JSON.stringify([scratch, executable, artifact.sha256, peers])
      const empty = (await readdir(home)).length === 0
      const kept = empty ? await installs.get(key)?.catch(() => undefined) : undefined
      let via
      if (kept && dirname(kept.root) === dirname(root)) {
        try {
          await copyInto(kept.home, home)
          await relocate(home, kept.real)
        } catch (error) { throw new EnvironmentError('Cloning the installed test artifact failed: ' + error.message) }
        via = { via: 'clone', cloneOf: basename(kept.root) }
      } else {
        let keep
        if (empty && !installs.has(key)) {
          const pending = new Promise((resolve, reject) => { keep = { resolve, reject } })
          pending.catch(() => {})
          installs.set(key, pending)
        }
        try {
          await run(executable, ['plugin', '--profile', 'web', 'add', '--save-exact', packaged, ...peers], {
            cwd: root, env: { ...process.env, DSH_HOME: home, CI: '1' }, timeout: 180_000, maxBuffer: 8_000_000,
          })
        } catch (error) {
          if (keep) { installs.delete(key); keep.reject(error) }
          throw new EnvironmentError('Installing the test artifact failed: ' + redact(error.stderr || error.message))
        }
        if (keep) {
          // Kept before this Host first starts: nothing but the plugin manager wrote here.
          try {
            const copy = join(await mkdtemp(join(scratch, 'install-')), 'dsh')
            await mkdir(copy, { mode: 0o700 })
            await copyInto(home, copy)
            keep.resolve({ root, home: copy, real: realpathSync(home) })
          } catch (error) { installs.delete(key); keep.reject(error) }
        }
        via = { via: 'plugin-manager' }
      }
      host.artifact = artifact
      host.executable = executable
      note('installed', { archive: artifact.sha256, expectedBuild: artifact.buildId, profile: 'web',
        dshVersion: dshVersion(executable), ...via, ms: Math.round(performance.now() - started) })
    },
    async start({ expectedPluginFailure } = {}) {
      if (child || !host.artifact) throw new Error('Install an artifact into a stopped Host first')
      const overlay = join(root, 'overrides.yml')
      await writeFile(overlay, JSON.stringify([
        { id: 'llm-deepseek', config: { baseURL: model.url + '/' } },
        { id: 'godbot', config: { importWorkspaceParent: join(root, 'imports'), drivers: { dsh: { provider: 'deepseek-official', model: 'deepseek-flash' } } } },
        ...host.patch,
      ]))
      // No interactive user's model keys or native CLI homes enter the running server.
      const env = {
        HOME: account, PATH: [bin, '/usr/bin', '/bin', '/usr/sbin', '/sbin'].join(delimiter), SHELL: '/bin/false',
        LANG: 'en_US.UTF-8', TMPDIR: root, DSH_HOME: home, DEEPSEEK_BASE_URL: model.url,
        DEEPSEEK_API_KEY: 'local-fixture-key',
        // The release under test must stay installed: no update check reaches GitHub.
        GODBOT_UPDATE_CHECK: '0', ...host.env,
      }
      const args = ['--profile', 'web', '--patch', overlay, '--no-open', '--port', String(port)]
      output = ''
      secretUrl = undefined
      startupMarker = undefined
      child = spawn(host.executable, args, { env, cwd: workspace, detached: true, stdio: ['ignore', 'pipe', 'pipe'] })
      const collect = chunk => {
        output = (output + chunk).slice(-192_000)
        secretUrl ??= output.match(new RegExp('http://127\\.0\\.0\\.1:' + port + '/\\?token=[^\\s\\x1b]+'))?.[0]
        if (expectedPluginFailure && output.includes(expectedPluginFailure)) startupMarker = expectedPluginFailure
      }
      child.stdout.on('data', collect)
      child.stderr.on('data', collect)
      exited = new Promise(resolve => { child.once('error', error => { collect(error.message); resolve() }); child.once('exit', resolve) })
      try {
        await until(() => {
          if (startupMarker) return true
          if (child.exitCode !== null || child.signalCode !== null) return true
          return !!secretUrl
        }, 'the isolated DSH web listener', 50_000)
        if (expectedPluginFailure) {
          await until(() => startupMarker, 'the injected startup diagnostic', 12_000)
          const snapshot = await host.snapshot().catch(() => undefined)
          if (snapshot) throw new Error('Faulty Host still accepts Godbot operations')
          return
        }
        if (!secretUrl) throw new Error('DSH exited before it could open its browser session')
        boot = { clientSha256: host.artifact.clientSha256, matches: [] }
        await page.goto(secretUrl, { waitUntil: 'domcontentloaded' })
        const snapshot = await until(async () => {
          const value = await host.snapshot()
          if (value.workspaceRuntime?.mode === 'embedded') return value
          if (value.workspaceRuntime?.message) throw new Error(value.workspaceRuntime.message)
        }, 'the embedded Godbot Remote', 45_000)
        if (snapshot.buildId !== host.artifact.buildId) throw new Error('Loaded Host build ' + snapshot.buildId + ', expected ' + host.artifact.buildId)
        await until(() => boot.matches.length || boot.failure, 'client registration from the packaged browser plugin', 30_000)
        if (boot.failure || wrongSources.length || boot.matches.some(digest => digest !== host.artifact.clientSha256)) {
          throw new Error('Served Godbot client differs from the installed archive: ' + JSON.stringify({ expected: host.artifact.clientSha256, received: boot.matches, failure: boot.failure }))
        }
        // The retired two-roster package used dsBot RPC and predates the team SSE route.
        if (trace && !host.artifact.pkg.dependencies?.['ds-bot']) closeFeed = await openFeed(context, url, trace)
        note('started', { buildId: snapshot.buildId, clientSha256: host.artifact.clientSha256, workspaceMode: snapshot.workspaceRuntime.mode, workspaceVersion: snapshot.workspaceRuntime.version })
      } catch (error) { throw new Error(redact(error.message) + '\n' + redact(output.slice(-3500))) }
    },
    async rpc(method, args = {}, { timeout = 12_000 } = {}) {
      const endpoint = method.includes('/') ? method : 'godbot/' + method
      const rpcId = randomUUID()
      const request = { type: 'client-request', rpcId, method: endpoint, payload: { args } }
      const res = await host.post('/api/' + endpoint, request, { timeout })
      if (!res.ok()) throw new Error('DSH RPC ' + endpoint + ' returned HTTP ' + res.status())
      const frame = await res.json()
      if (frame.rpcId !== rpcId || !frame.result?.ok) throw new Error('DSH RPC ' + endpoint + ': ' + (frame.result?.error?.message ?? 'invalid response'))
      return frame.result.value
    },
    snapshot: () => host.rpc('godbot/snapshot'),
    async bot(endpoint, payload = {}) {
      // The upgrade scenario also drives the RPC shipped in the older test archive.
      const method = host.artifact.pkg.dependencies?.['ds-bot'] ? 'dsBot/call' : 'godbotTeam/call'
      const started = performance.now()
      const result = await host.rpc(method, { endpoint, payload }).catch(error => {
        if (error.name === 'TimeoutError' || /Timeout \d+ms exceeded/u.test(error.message))
          note('bot-rpc-timeout', { endpoint, elapsedMs: Math.round(performance.now() - started) })
        throw error
      })
      if (!result?.ok) throw new Error('Bot ' + endpoint + ': ' + (result?.error?.message ?? 'invalid response'))
      return result.value
    },
    async stop(signal = 'SIGTERM') {
      await closeFeed?.()
      closeFeed = undefined
      if (!child) return
      const owned = child
      if (owned.exitCode === null && owned.signalCode === null) {
        await stopGroup(owned, signal, exited)
        await Promise.race([exited, delay(4500, undefined, { ref: false })])
        if (owned.exitCode === null && owned.signalCode === null) {
          await stopGroup(owned, 'SIGKILL', exited)
          await exited
        }
      }
      child = undefined
    },
    async restart() { await host.stop(); await host.start() },
    diagnostics() {
      return redact(output).split('\n').filter(line => /godbot|error|invalid|sqlite/iu.test(line)).slice(-25).join('\n').slice(-4500)
    },
    async capture(name) {
      const path = join(reportDir, name + '.png')
      const secrets = page.locator('pre, input, textarea, [data-sensitive], [data-secret], [role=status]:has-text("仅显示一次"), [role=status]:has-text("邀请链接")')
      await page.screenshot({ path, mask: [secrets] })
      note('screenshot', { file: name + '.png' })
    },
    async close() {
      try { await host.stop() } finally {
        try { await context.close() } finally { await model.close() }
      }
      await Promise.allSettled([...pendingSources])
      if (warnings.length) note('page-errors', { errors: warnings.slice(-8) })
      if (wrongSources.length) throw new Error('Detected a different browser client registration: ' + JSON.stringify(wrongSources))
    },
  }
  return host
}

export const jsHostDriver = { createHost: createJsHost }

export function installedVersions() {
  const version = command => {
    try { return execFileSync(command, ['--version'], { encoding: 'utf8', timeout: 10_000 }).trim().split('\n')[0] }
    catch { return null }
  }
  return { dsh: dsh && version(dsh), node: process.version, pnpm: version('pnpm') }
}
