import { execFile, spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { existsSync } from 'node:fs'
import { copyFile, mkdir, mkdtemp, readFile, rename, rm, symlink, writeFile } from 'node:fs/promises'
import { createServer } from 'node:net'
import { delimiter, join } from 'node:path'
import { createInterface } from 'node:readline'
import { setTimeout as delay } from 'node:timers/promises'
import { promisify } from 'node:util'
import { DatabaseSync } from 'node:sqlite'
import { findExecutable } from '../../src/drivers/external/discover.js'
import { repository, sha256 } from './artifacts.mjs'
import { startModel } from './model.mjs'
import { EnvironmentError, redact, stopGroup, until } from './js-host.mjs'
import { fetchObserved, openFeed, postJson, tapBrowser } from './trace-http.mjs'
import { embeddedClientSha256 } from '../../scripts/go-rewrite/host-artifact.mjs'

// The Go host as a HostDriver (test/e2e/host.mjs): `godbot serve --writable` on a
// fresh GODBOT_HOME, its official DeepSeek route on the frozen fixture model
// (DEEPSEEK_BASE_URL, as dsh-llm-deepseek reads it), driven over the same team
// channel, RPC and SSE routes the Go Web shell uses:
//
//   host.bot(endpoint, payload)  POST /api/godbot/team {endpoint, payload}
//   host.rpc(method, args)       POST /api/godbot/rpc/<method> (godbot/snapshot,
//                                godbotTeam/call, session/events, session/prompt, …)
//
// Two JS host surfaces the frozen cases read directly keep their meaning here:
//
// - snapshot().workspaceRuntime.mode: the Go host is standalone; the driver maps
//   it to "embedded" (the team runtime runs in this host) and keeps the raw mode
//   as rawMode, exactly as the Go Web shell's transport does for the shared client
//   (web/src/transport/http-client.js).
// - <home>/godbot/web/team-workspace/inflight.json: the Go host keeps the inflight
//   document in godbot.db (settings.inflight, docs/go-rewrite/turns.md §13.4). The
//   driver keeps that file as a view of the row while the host runs, and a file a
//   case wrote while the host was stopped goes into the row before the next start.
// - <home>/godbot/web/team-workspace/state.json: the Go host keeps the team's
//   fields in godbot.db. The driver projects them when the host stops. Sandbox
//   fixtures also observe actual native records while it runs, and edit Bot rows
//   and switch marks while it is stopped to reproduce a legacy restart.
//
// - <home>/profiles/web/node_modules/dsh-godbot/bin/godbot.mjs: the frozen cases run
//   the installed `godbot` command from the JS install (automation-client.mjs, E8).
//   install() puts a launcher there that runs the Go build's own command with the
//   same arguments, stdin, output and exit code; `workspace … --home <home>` names
//   the Go home, which this driver keeps where JS kept the team directory.
//
// The Go host has no dsh plugins. A case's dsh patch (host.patch) that installs
// the ticket approval policy (tickets.mjs installTicketPolicy,
// fixtures/ticket-policy.mjs) becomes the same rules in the GODBOT_TEST
// approval-policy file (docs/go-rewrite/tools.md §6); other patch entries are
// dsh configuration and are noted, not applied.

// fixtures/ticket-policy.mjs as approval-policy rules.
const ticketPolicy = { rules: [
  { tool: 'mcp__tickets__write', reason: 'Confirm the test ticket update' },
  { tool: 'godbot_report_result', argPrefix: { evidence: 'E4-initial-' }, reason: 'Confirm the test ticket update' },
] }

const run = promisify(execFile)

/** Builds the Go host once per suite: the binary, its build ID and the embedded Web shell's digest. */
export async function buildGoHost(destination, { publisherKey, version: requestedVersion, buildId: requestedBuildId } = {}) {
  const go = findExecutable('go')
  if (!go) throw new EnvironmentError('go is required to build the Go host')
  const head = (await run('git', ['rev-parse', 'HEAD'], { cwd: repository })).stdout.trim()
  const dirty = (await run('git', ['status', '--porcelain', '--', 'cmd', 'internal', 'go.mod', 'go.sum'], { cwd: repository })).stdout.trim() !== ''
  const buildId = requestedBuildId ?? ('go-' + head.slice(0, 12) + (dirty ? '-' + randomUUID().slice(0, 8) : ''))
  const version = requestedVersion ?? ('1.0.0-g2.' + head.slice(0, 7))
  const dir = await mkdtemp(join(destination, 'go-build-'))
  const path = join(dir, 'godbot')
  try {
    await run(go, ['build', '-trimpath', '-o', path, '-ldflags',
      '-X main.version=' + version + ' -X github.com/renjiegod/godbot/internal/app.revision=' + buildId
        + (publisherKey ? ' -X github.com/renjiegod/godbot/internal/update.publisherKeys=' + publisherKey : ''), './cmd/godbot'],
    { cwd: repository, timeout: 600_000, maxBuffer: 8_000_000 })
  } catch (error) {
    throw new EnvironmentError('Building the Go host failed: ' + redact(error.stderr || error.message))
  }
  return { kind: 'go', path, version, buildId, clientSha256: await embeddedClientSha256(join(repository, 'internal', 'httpapi', 'web')),
    sha256: sha256(await readFile(path)) }
}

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
  throw new EnvironmentError('No free local port below the ephemeral range for the Go host')
}

const emptyJournal = () => ({ turns: {}, queued: {}, inputs: {} })

// The inflight row of a stopped or running host, read straight from godbot.db.
function readInflight(db) {
  if (!existsSync(db)) return undefined
  let handle
  try {
    handle = new DatabaseSync(db, { readOnly: true })
    handle.exec('PRAGMA busy_timeout = 2000')
    const row = handle.prepare('SELECT data FROM settings WHERE name = ?').get('inflight')
    return row ? JSON.parse(row.data) : emptyJournal()
  } catch {
    return undefined
  } finally {
    handle?.close()
  }
}

function writeInflight(db, doc) {
  const handle = new DatabaseSync(db)
  try {
    handle.exec('PRAGMA busy_timeout = 2000')
    handle.prepare('INSERT INTO settings(name, data) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET data = excluded.data')
      .run('inflight', JSON.stringify(doc))
  } finally {
    handle.close()
  }
}

// Project durable rows in state.json's spelling. The frozen sandbox switch fixture
// edits existing Bot rows in addition to plain team fields.
function readTeamFields(db, includeBots = false) {
  if (!existsSync(db)) return undefined
  let handle
  try {
    handle = new DatabaseSync(db, { readOnly: true })
    handle.exec('PRAGMA busy_timeout = 2000')
    handle.exec('BEGIN')
    const fields = Object.fromEntries(handle.prepare('SELECT name, value FROM team_fields ORDER BY name').all()
      .map(row => [row.name, JSON.parse(row.value)]))
    if (includeBots) {
      fields.bots = Object.fromEntries(handle.prepare("SELECT id, data FROM entities WHERE kind = 'bots' ORDER BY position").all()
        .map(row => [row.id, JSON.parse(row.data)]))
    }
    return fields
  } catch {
    return undefined
  } finally {
    handle?.close()
  }
}

function writeTeamFields(db, fields, includeBots = false) {
  const handle = new DatabaseSync(db)
  try {
    handle.exec('PRAGMA busy_timeout = 2000')
    handle.exec('BEGIN IMMEDIATE')
    const write = handle.prepare('INSERT INTO team_fields(name, value) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET value = excluded.value')
    const updateBot = handle.prepare("UPDATE entities SET data = ? WHERE kind = 'bots' AND id = ?")
    for (const [name, value] of Object.entries(fields)) {
      if (name === 'bots' && includeBots) {
        for (const [id, bot] of Object.entries(value)) {
          if (updateBot.run(JSON.stringify(bot), id).changes !== 1) throw new Error('Sandbox fixture edited an unknown Bot')
        }
      } else {
        write.run(name, JSON.stringify(value))
      }
    }
    handle.exec('COMMIT')
  } finally {
    handle.close()
  }
}

async function createGoHost({ scratch, browser, reportDir, note, trace }, options = {}) {
  const root = await mkdtemp(join(scratch, 'host-'))
  trace?.path(root)
  // home is where the JS host kept its DSH home. The Go home is the folder the JS
  // host kept its team in, so Bots work in the same <home>/godbot/web/team-workspace/workspace
  // and paths in tool results read the same in both traces.
  const home = join(root, 'dsh')
  const godbotHome = join(home, 'godbot', 'web', 'team-workspace')
  const account = join(root, 'account')
  const bin = join(root, 'bin')
  const workspace = join(root, 'work')
  await Promise.all([root, home, godbotHome, account, bin, workspace].map(dir => mkdir(dir, { recursive: true, mode: 0o700 })))
  await symlink(process.execPath, join(bin, 'node'))
  const git = findExecutable('git')
  if (!git) throw new EnvironmentError('git is required to prepare the isolated test workspace')
  await run(git, ['init', '-q', workspace])
  await run(git, ['-C', workspace, '-c', 'user.name=Godbot E2E', '-c', 'user.email=fixture@localhost',
    '-c', 'commit.gpgSign=false', 'commit', '-q', '--allow-empty', '-m', 'fixture workspace'])
  const journalFile = join(godbotHome, 'inflight.json')
  const stateFile = join(godbotHome, 'state.json')
  const mainDb = join(godbotHome, 'godbot.db')
  // The JS host kept its records and board in <home>/godbot/web/godbot.sqlite3; a
  // case that seeds them while the host is stopped (WORK-BOARD-SCALE seedHistory)
  // writes the Go host's godbot.db through this link, the same tables.
  await symlink(mainDb, join(home, 'godbot', 'web', 'godbot.sqlite3'))
  const port = await freePort()
  const model = await startModel(trace?.model)
  const url = 'http://127.0.0.1:' + port
  let context, page
  try {
    context = await browser.newContext({ viewport: { width: 1440, height: 900 }, locale: 'zh-CN' })
    if (trace) tapBrowser(context, url, trace)
    page = await context.newPage()
    page.setDefaultTimeout(20_000)
  } catch (error) {
    try { await context?.close() } finally { await model.close() }
    throw error
  }
  const warnings = []
  page.on('pageerror', error => warnings.push(redact(error.stack || error.message).slice(0, 2600)))
  let child, exited, output = '', closeFeed, loginForBoot
  let boots = [], openedBoot = 0
  let mirrored, mirror, stateMirror, stateView, stateJob, mirroredState
  const sandboxFixture = () => !!host.env.GODBOT_SANDBOX_ACCOUNTS_DIR
  const syncState = () => stateJob ??= (async () => {
    const fields = readTeamFields(mainDb, true)
    if (fields === undefined) return
    const text = JSON.stringify(fields)
    if (text === mirroredState) return
    const temp = stateFile + '.tmp'
    await writeFile(temp, text)
    await rename(temp, stateFile)
    mirroredState = text
  })().finally(() => { stateJob = undefined })
  const syncJournal = async () => {
    const doc = readInflight(mainDb)
    if (doc === undefined) return
    const text = JSON.stringify(doc)
    if (text === mirrored) return
    mirrored = text
    await writeFile(journalFile, text)
  }
  const host = {
    root, home, bin, page, model, workspace, url, reportDir, trace, godbotHome,
    patch: options.patch ?? [], env: options.env ?? {}, artifact: undefined,
    fetch: (target, init) => fetchObserved(target, init, trace),
    post: (path, data, opts) => postJson(context, url, path, data, opts, trace),
    async install(artifact) {
      if (child) throw new Error('Stop Host before replacing its binary')
      if (artifact?.kind !== 'go') throw new EnvironmentError('The Go host driver runs a Go host build (scripts/e2e.mjs --host go)')
      host.artifact = artifact
      await installCommand(home, godbotHome, artifact.path)
      note('installed', { binary: artifact.sha256, expectedBuild: artifact.buildId,
        via: artifact.archiveSha256 ? 'signed-go-archive' : 'go-build', ...(artifact.archiveSha256 ? { archiveSha256: artifact.archiveSha256 } : {}) })
    },
    async start() {
      if (child || !host.artifact) throw new Error('Install a Go host build into a stopped Host first')
      const binarySha256 = host.artifact.archiveSha256 ? sha256(await readFile(host.artifact.path)) : undefined
      if (binarySha256 && binarySha256 !== host.artifact.sha256) throw new Error('Staged Go host differs from the signed archive')
      // Team fields a case changed while the host was stopped go into the store.
      if (stateView !== undefined && existsSync(stateFile) && existsSync(mainDb)) {
        const text = await readFile(stateFile, 'utf8')
        if (text !== stateView.text) {
          const edited = JSON.parse(text)
          writeTeamFields(mainDb, Object.fromEntries(Object.entries(edited)
            .filter(([name, value]) => JSON.stringify(value) !== JSON.stringify(stateView.fields[name]))), sandboxFixture())
        }
      }
      stateView = undefined
      // A journal a case wrote while the host was stopped is what the next start reads.
      if (existsSync(journalFile) && existsSync(mainDb)) {
        const text = await readFile(journalFile, 'utf8')
        if (text !== mirrored) {
          writeInflight(mainDb, JSON.parse(text))
          mirrored = text
        }
      }
      const policy = entry => (entry.insert ?? []).length > 0 && entry.insert.every(item => item.id === 'ticket-policy')
      if (host.patch.some(policy)) await writeFile(join(godbotHome, 'test-approval-policy.json'), JSON.stringify(ticketPolicy))
      const browserSettings = host.patch.find(entry => entry.id === 'godbot' && entry.config?.teamWorkspace?.serverBrowser)
      const remoteSettings = host.patch.find(entry => entry.id === 'godbot' && entry.config?.teamWorkspace?.remoteAgents)
      const remoteOrigins = remoteSettings?.config.teamWorkspace.remoteAgents.allowPrivateOrigins
      const browserConfig = browserSettings?.config.teamWorkspace.serverBrowser
      const leaseMs = Number(browserConfig?.leaseMs)
      const unapplied = host.patch.filter(entry => !policy(entry) && entry !== browserSettings && entry !== remoteSettings)
      if (unapplied.length) note('dsh-patch-not-applied', { entries: unapplied.map(entry => entry.id ?? 'insert') })
      // No interactive user's keys, model accounts or native CLI homes enter the host.
      const env = {
        HOME: account, PATH: [bin, '/usr/bin', '/bin', '/usr/sbin', '/sbin'].join(delimiter), SHELL: '/bin/bash',
        LANG: 'en_US.UTF-8', TMPDIR: root, GODBOT_HOME: godbotHome, GODBOT_TEST: '1',
        GODBOT_VAULT_FILE: join(godbotHome, 'vault.json'), GODBOT_SECRETS_PASSPHRASE: 'e2e-fixture-vault',
        DEEPSEEK_BASE_URL: model.url, DEEPSEEK_API_KEY: 'local-fixture-key', GODBOT_UPDATE_CHECK: '0',
        ...(Array.isArray(remoteOrigins) ? { GODBOT_REMOTE_AGENT_PRIVATE_ORIGINS: remoteOrigins.join(',') } : {}),
        ...(Number.isInteger(leaseMs) && leaseMs > 0 ? { GODBOT_TEST_BROWSER_LEASE_MS: String(leaseMs) } : {}),
        ...(browserConfig?.containerImage ? { GODBOT_BROWSER_CONTAINER_IMAGE: browserConfig.containerImage } : {}),
        ...(process.env.GODBOT_E2E_CHROMIUM ? { GODBOT_BROWSER_EXECUTABLE: process.env.GODBOT_E2E_CHROMIUM } : {}),
        ...(process.env.GODBOT_TEST_SHARE === '1' ? { GODBOT_TEST_SHARE: '1' } : {}),
        ...host.env,
      }
      output = ''
      boots = []
      openedBoot = 0
      loginForBoot = async boot => {
        // Older candidates still include their sign-in link in the startup
        // line. Current managed workers emit only the nonsecret address.
        if (boot !== url + '/') return boot
        const login = (await run(host.artifact.path, ['open', '--wait', '--print-url'], { env, cwd: workspace, timeout: 50_000 })).stdout.trim()
        if (!login.startsWith(url + '/?token=')) throw new Error('The Go owner control did not return a login for the fixture listener')
        return login
      }
      const args = options.managed ? ['service', 'supervise', '--listen', '127.0.0.1:' + port]
        : ['serve', '--writable', '--no-open', '--listen', '127.0.0.1:' + port]
      if (options.shareListen || process.env.GODBOT_E2E_SHARE_LISTEN === '1') {
        if (options.managed) throw new Error('A dedicated fixture share listener requires a foreground Go host')
        args.push('--share-listen', '127.0.0.1:0')
      }
      if (options.phoneRelay) {
        if (options.managed) throw new Error('A fixture phone relay override requires a foreground Go host')
        args.push('--phone-relay', options.phoneRelay)
      }
      child = spawn(host.artifact.path, args, { env, cwd: workspace, detached: true, stdio: ['ignore', 'pipe', 'pipe'] })
      const collect = chunk => {
        output = (output + chunk).slice(-192_000)
      }
      const bootLine = new RegExp('^Godbot listening at (http://127\\.0\\.0\\.1:' + port + '/(?:\\?token=[A-Za-z0-9_-]{43})?)$', 'u')
      createInterface({ input: child.stdout }).on('line', line => {
        const boot = bootLine.exec(line)
        if (boot) boots.push(boot[1])
      })
      child.stdout.on('data', collect)
      child.stderr.on('data', collect)
      exited = new Promise(resolve => { child.once('error', error => { collect(error.message); resolve() }); child.once('exit', resolve) })
      try {
        await until(() => boots[0] || child.exitCode !== null || child.signalCode !== null, 'the Go host listener', 50_000)
        if (!boots[0]) throw new Error('The Go host exited before it reported readiness')
        const loginUrl = await loginForBoot(boots[0])
        await page.goto(loginUrl, { waitUntil: 'domcontentloaded' })
        openedBoot = 1
        const snapshot = await until(async () => {
          const value = await host.snapshot()
          return value.workspaceRuntime?.mode === 'embedded' && value
        }, 'the writable Go host', 45_000)
        if (snapshot.buildId !== host.artifact.buildId) throw new Error('Loaded Go host build ' + snapshot.buildId + ', expected ' + host.artifact.buildId)
        if (snapshot.clientSha256 !== host.artifact.clientSha256) throw new Error('Served Web shell ' + snapshot.clientSha256 + ', expected ' + host.artifact.clientSha256)
        if (snapshot.version !== host.artifact.version) throw new Error('Loaded Go host version ' + snapshot.version + ', expected ' + host.artifact.version)
        if (trace) closeFeed = await openFeed(context, url, trace)
        await syncJournal()
        mirror = setInterval(() => { syncJournal().catch(() => {}) }, 40)
        if (sandboxFixture()) {
          await syncState()
          stateMirror = setInterval(() => { syncState().catch(() => {}) }, 250)
        }
        note('started', { buildId: snapshot.buildId, clientSha256: snapshot.clientSha256, workspaceMode: snapshot.workspaceRuntime.rawMode,
          version: snapshot.version, ...(binarySha256 ? { binarySha256 } : {}) })
      } catch (error) { throw new Error(redact(error.message) + '\n' + redact(output.slice(-3500))) }
    },
    async nextManagedBoot(artifact, { keepBrowser = false } = {}) {
      if (!options.managed || !child) throw new Error('Start a managed Go host first')
      const boot = await until(() => boots[openedBoot], 'the managed worker to reboot', 60_000)
      if (!keepBrowser) await page.goto(await loginForBoot(boot), { waitUntil: 'domcontentloaded' })
      openedBoot++
      const snapshot = await host.snapshot()
      if (snapshot.buildId !== artifact.buildId || snapshot.clientSha256 !== artifact.clientSha256) {
        throw new Error('The rebooted worker did not load the expected build and Web shell')
      }
      note('started', { buildId: snapshot.buildId, clientSha256: snapshot.clientSha256, workspaceMode: snapshot.workspaceRuntime.rawMode,
        version: snapshot.version })
      return snapshot
    },
    async rpc(method, args = {}, { timeout = 12_000 } = {}) {
      const res = await host.post('/api/godbot/rpc/' + method, args, { timeout })
      if (!res.ok() && res.status() !== 200) {
        const body = await res.json().catch(() => undefined)
        throw new Error('Go RPC ' + method + ' returned HTTP ' + res.status() + (body?.error?.message ? ': ' + body.error.message : ''))
      }
      const reply = await res.json()
      if (!reply?.ok) throw new Error('Go RPC ' + method + ': ' + (reply?.error?.message ?? 'invalid response'))
      if (method === 'godbot/snapshot' && reply.value?.workspaceRuntime?.mode === 'standalone') {
        const raw = reply.value.workspaceRuntime
        return { ...reply.value, workspaceRuntime: { ...raw, rawMode: raw.mode, mode: 'embedded' } }
      }
      return reply.value
    },
    snapshot: () => host.rpc('godbot/snapshot'),
    async bot(endpoint, payload = {}) {
      const started = performance.now()
      const res = await host.post('/api/godbot/team', { endpoint, payload }, { timeout: 12_000 }).catch(error => {
        if (error.name === 'TimeoutError' || /Timeout \d+ms exceeded/u.test(error.message))
          note('bot-rpc-timeout', { endpoint, elapsedMs: Math.round(performance.now() - started) })
        throw error
      })
      const reply = await res.json().catch(() => undefined)
      if (!reply?.ok) throw new Error('Bot ' + endpoint + ': ' + (reply?.error?.message ?? 'HTTP ' + res.status()))
      // The frozen fixture reads the native binding immediately after the chat
      // shows a reply. Project the rows committed before that response.
      if (sandboxFixture() && endpoint === 'chat') {
        await stateJob
        await syncState()
      }
      return reply.value
    },
    async stop(signal = 'SIGTERM') {
      await closeFeed?.()
      closeFeed = undefined
      clearInterval(mirror)
      mirror = undefined
      clearInterval(stateMirror)
      stateMirror = undefined
      await stateJob?.catch(() => {})
      if (!child) return
      const owned = child
      if (owned.exitCode === null && owned.signalCode === null) {
        await stopGroup(owned, signal, exited)
        await Promise.race([exited, delay(6000, undefined, { ref: false })])
        if (owned.exitCode === null && owned.signalCode === null) {
          await stopGroup(owned, 'SIGKILL', exited)
          await exited
        }
      }
      child = undefined
      // What the stopped host left is what the case reads until the next start.
      await syncJournal().catch(() => {})
      const fields = readTeamFields(mainDb, sandboxFixture())
      if (fields !== undefined) {
        const text = JSON.stringify(fields)
        await writeFile(stateFile, text).then(() => { stateView = { text, fields } }).catch(() => {})
      }
    },
    async restart() { await host.stop(); await host.start() },
    diagnostics() {
      return redact(output).split('\n').filter(line => /godbot|error|warn|sqlite/iu.test(line)).slice(-25).join('\n').slice(-4500)
    },
    async capture(name) {
      const path = join(reportDir, name + '.png')
      const secrets = page.locator('pre, input, textarea, [data-sensitive], [data-secret]')
      await page.screenshot({ path, mask: [secrets] })
      note('screenshot', { file: name + '.png' })
    },
    async close() {
      try { await host.stop() } finally {
        try { await context.close() } finally { await model.close() }
      }
      if (warnings.length) note('page-errors', { errors: warnings.slice(-8) })
      const log = redact(output).slice(-20_000)
      if (log) await writeFile(join(reportDir, 'go-host-' + basenameOf(root) + '.log'), log).catch(() => {})
      await rm(join(root, 'account'), { recursive: true, force: true }).catch(() => {})
    },
  }
  return host
}

const basenameOf = path => path.split(/[\\/]/u).at(-1)

// installCommand writes the launcher of the Go build's command at the path the
// frozen cases run the installed JS command from.
async function installCommand(home, godbotHome, binary) {
  const dir = join(home, 'profiles', 'web', 'node_modules', 'dsh-godbot', 'bin')
  await mkdir(dir, { recursive: true, mode: 0o700 })
  await writeFile(join(dir, 'godbot.mjs'), `#!/usr/bin/env node
// The Go host's godbot command, launched where the JS install kept bin/godbot.mjs
// (written by test/e2e/go-host.mjs).
import { spawnSync } from 'node:child_process'
const args = process.argv.slice(2)
if (args[0] === 'workspace') {
  for (let i = 1; i + 1 < args.length; i++) if (args[i] === '--home' && args[i + 1] === ${JSON.stringify(home)}) args[i + 1] = ${JSON.stringify(godbotHome)}
}
const result = spawnSync(${JSON.stringify(binary)}, args, { stdio: 'inherit' })
if (result.error) throw result.error
process.exitCode = result.status ?? 1
`, { mode: 0o700 })
}

export const goHostDriver = { createHost: createGoHost }
