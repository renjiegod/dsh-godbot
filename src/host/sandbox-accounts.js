import { execFile, spawn } from 'node:child_process'
import { createHash, randomUUID } from 'node:crypto'
import { accessSync, constants, linkSync, mkdirSync, readFileSync, readdirSync, realpathSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { homedir } from 'node:os'
import { basename, delimiter, isAbsolute, join, normalize, relative, sep } from 'node:path'
import { promisify } from 'node:util'
import { usageProbeSources } from './provider-usage-sources.js'
import { assertSandboxCanBind, claimSandboxUse, managedAccountRecord, owned, sandboxRegistry } from './sandbox-state.js'

export { owned, sandboxRegistry } from './sandbox-state.js'

const exec = promisify(execFile)
const kinds = new Set(['antigravity', 'claude', 'codex'])
const filesystems = new Set(['virtiofs', '9p'])
const accountName = /^[a-z][a-z0-9-]{0,62}$/
const starts = new Map()
let guestProgram
let guestMcp
const identityProgram = new URL('../shared/sandbox/provider-accounts-probe.py', import.meta.url)

const fault = message => new Error('Sandbox account: ' + message)
const childEnv = () => ({
  HOME: homedir(), PATH: ['/usr/bin', '/bin', '/usr/sbin', '/sbin', '/usr/local/bin'].join(delimiter),
  LANG: 'C.UTF-8', TERM: 'xterm-256color',
})

function pathString(value) {
  if (typeof value !== 'string' || !isAbsolute(value) || /[\0\r\n]/u.test(value) || normalize(value) !== value)
    throw fault('expected an absolute canonical path')
  return value
}

export function trustedCommand(argv) {
  if (!Array.isArray(argv) || argv.length === 0 || argv.some(arg => typeof arg !== 'string' || /[\0\r\n]/u.test(arg)))
    throw fault('invalid launcher argv')
  const file = pathString(argv[0])
  const stat = statSync(file)
  if (!stat.isFile() || (stat.uid !== 0 && stat.uid !== process.getuid()) || (stat.mode & 0o022))
    throw fault('launcher must be an owner-controlled executable')
  accessSync(file, constants.X_OK)
  return argv
}

export function readSandboxAccount(id) {
  if (typeof id !== 'string' || !accountName.test(id)) throw fault('invalid account identifier')
  const base = sandboxRegistry()
  owned(base, true)
  const file = join(base, id + '.json')
  if (owned(file).size > 131072) throw fault('manifest is too large')
  return validateAccount(id, JSON.parse(readFileSync(file, 'utf8')))
}

function validateAccount(id, data) {
  if (data.id !== id || typeof data.name !== 'string' || !data.name.trim() || !Array.isArray(data.workspaces) || !data.workspaces.length)
    throw fault('invalid account metadata')
  if (!/^[a-f0-9]{32}$/u.test(data.machineId) || !Number.isSafeInteger(data.uid) || data.uid < 1)
    throw fault('missing non-root guest identity pin')
  if (!data.programs || !Object.keys(data.programs).length) throw fault('missing registered native agents')
  for (const [kind, program] of Object.entries(data.programs)) {
    if (!kinds.has(kind)) throw fault('unsupported native protocol')
    pathString(program)
  }
  trustedCommand(data.ssh)
  trustedCommand(data.start)
  const hostRoots = new Set()
  const guestRoots = new Set()
  for (const ws of data.workspaces) {
    pathString(ws.hostPath)
    pathString(ws.guestPath)
    if (ws.hostPath === '/' || ws.guestPath === '/' || typeof ws.readOnly !== 'boolean' ||
        !filesystems.has(ws.filesystem) || !/^[a-zA-Z0-9_.:-]{1,128}$/u.test(ws.source))
      throw fault('invalid workspace export')
    if (hostRoots.has(ws.hostPath) || guestRoots.has(ws.guestPath)) throw fault('ambiguous workspace export')
    hostRoots.add(ws.hostPath)
    guestRoots.add(ws.guestPath)
  }
  return data
}

export function listSandboxManifests() {
  const dir = sandboxRegistry()
  try { owned(dir, true) } catch (error) {
    if (error.code === 'ENOENT') return []
    throw error
  }
  return readdirSync(dir).filter(name => name.endsWith('.json')).sort().map(name => readSandboxAccount(basename(name, '.json')))
}

export function sandboxAccountSummary(account) {
  return {
    id: account.id, name: account.name, kinds: Object.keys(account.programs),
    workspaces: account.workspaces.map(({ hostPath, guestPath, readOnly }) => ({ hostPath, guestPath, readOnly })),
  }
}

export const listSandboxAccounts = () => listSandboxManifests().map(sandboxAccountSummary)

export function unregisterManagedSandbox(id, expected) {
  let account
  try { account = readSandboxAccount(id) }
  catch (error) { if (error.code === 'ENOENT') return; throw error }
  if (!expected || account.machineId !== expected.machineId || !managedAccountRecord(account))
    throw fault('sandbox registration has changed during deletion')
  rmSync(join(sandboxRegistry(), id + '.json'))
}

export function registerSandboxAccount(account) {
  if (!accountName.test(account.id)) throw fault('invalid account identifier')
  validateAccount(account.id, account)
  const dir = sandboxRegistry()
  mkdirSync(dir, { recursive: true, mode: 0o700 })
  owned(dir, true)
  const tmp = join(dir, '.' + randomUUID())
  try {
    writeFileSync(tmp, JSON.stringify(account, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
    linkSync(tmp, join(dir, account.id + '.json'))
  } finally { rmSync(tmp, { force: true }) }
}

// Identity belongs to a CLI/user/guest, independently of its workspace list or display name.
export function sandboxProviderBinding(accountId, kind) {
  const account = readSandboxAccount(accountId)
  if (!Object.hasOwn(account.programs, kind)) throw fault('this CLI is unavailable for the selected account')
  return createHash('sha256').update(JSON.stringify([kind, account.id, account.machineId, account.uid,
    account.ssh, account.programs[kind]])).digest('hex')
}

async function readProvider(accountId, kind, action, sources) {
  const account = readSandboxAccount(accountId)
  const { spec } = workspaceFor(account, kind, account.workspaces[0].hostPath)
  guestProgram ??= readFileSync(new URL('../shared/sandbox/sandbox-guest.py', import.meta.url), 'utf8')
  const release = claimSandboxUse(account)
  try {
    await start(account)
    const output = await run([...account.ssh, '-T', '--', '/usr/bin/python3', '-I', '-c', guestProgram, action,
      JSON.stringify(spec), kind, ...sources], 45000, 'provider ' + action + ' unavailable')
    return JSON.parse(output)
  } finally { release() }
}

export function checkSandboxProviderIdentity(accountId, kind) {
  return readProvider(accountId, kind, 'identity', [readFileSync(identityProgram, 'utf8')])
}

export function checkSandboxProviderUsage(accountId, kind) {
  return readProvider(accountId, kind, 'usage', usageProbeSources(kind))
}

function workspaceFor(account, kind, cwd) {
  if (!kinds.has(kind) || !Object.hasOwn(account.programs, kind)) throw fault('this CLI is unavailable for the selected account')
  const hostCwd = realpathSync(pathString(cwd))
  if (!statSync(hostCwd).isDirectory()) throw fault('a workspace directory is required')
  const eligible = account.workspaces.filter(ws => {
    // Never follow a configured export that was replaced by a link. Child links
    // may resolve within an admitted root, with the resolved target used at both ends.
    const root = ws.hostPath
    return (root === hostCwd || hostCwd.startsWith(root + sep)) && realpathSync(root) === root
  }).sort((a, b) => b.hostPath.length - a.hostPath.length)
  const ws = eligible[0]
  if (!ws) throw fault('workspace is outside the registered mounts')
  const guestCwd = join(ws.guestPath, relative(ws.hostPath, hostCwd))
  const bindingId = createHash('sha256').update(JSON.stringify([account.id, kind, account.ssh, account.machineId,
    account.uid, account.programs[kind], ws.hostPath, ws.guestPath, ws.filesystem, ws.source, ws.readOnly])).digest('hex')
  return {
    workspace: { accountId: account.id, kind, hostPath: ws.hostPath, guestPath: ws.guestPath,
      hostCwd, guestCwd, readOnly: ws.readOnly, bindingId },
    spec: { machineId: account.machineId, uid: account.uid, guestPath: ws.guestPath, guestCwd,
      filesystem: ws.filesystem, source: ws.source, readOnly: ws.readOnly, program: account.programs[kind] },
  }
}

export function getSandboxWorkspace({ accountId, kind, cwd }) {
  const account = readSandboxAccount(accountId)
  assertSandboxCanBind(account.id)
  return workspaceFor(account, kind, cwd).workspace
}

async function run(argv, timeout, label) {
  try {
    const result = await exec(argv[0], argv.slice(1), { env: childEnv(), cwd: '/', timeout, maxBuffer: 256 * 1024 })
    return result.stdout.trim()
  } catch (error) {
    // Provider stderr may contain login URLs or credentials. Only expose our
    // own fixed diagnostic strings, excluding any provider or shell output.
    const reason = String(error.stderr ?? '').split('\n').find(line => /^GODBOT_SANDBOX: [a-z -]+$/u.test(line))
    throw fault(reason ? reason.slice(16) : label)
  }
}

function start(account) {
  const key = JSON.stringify([account.id, account.ssh, account.start])
  let request = starts.get(key)
  if (!request) {
    request = run(account.start, 120000, 'could not start or unlock guest')
      .finally(() => { if (starts.get(key) === request) starts.delete(key) })
    starts.set(key, request)
  }
  return request
}

function guestArgs(action, spec, args = []) {
  guestProgram ??= readFileSync(new URL('../shared/sandbox/sandbox-guest.py', import.meta.url), 'utf8')
  return ['/usr/bin/python3', '-I', '-c', guestProgram, action, JSON.stringify(spec), ...args]
}

async function checkGuest(account, spec) {
  if (await run([...account.ssh, '-T', '--', ...guestArgs('check', spec)], 12000, 'guest check failed') !== 'ready')
    throw fault('unexpected guest readiness response')
}

export function checkProvisionedSandbox(account, kind) {
  const { spec } = workspaceFor(account, kind, account.workspaces[0].hostPath)
  return checkGuest(account, spec)
}

function bridge(mcp) {
  if (!mcp) return {}
  const url = new URL(mcp.url)
  if (url.protocol !== 'http:' || url.hostname !== '127.0.0.1' || !url.port || url.pathname !== '/mcp' ||
      url.search || url.hash || url.username || url.password || !mcp.token) throw fault('expected the private session MCP endpoint')
  guestMcp ??= readFileSync(new URL('../shared/sandbox/sandbox-mcp.py', import.meta.url), 'utf8')
  return { forward: '127.0.0.1:' + url.port + ':127.0.0.1:' + url.port,
    server: { ...mcp, sandboxStdio: { name: mcp.name ?? 'godbot', command: '/usr/bin/python3', args: ['-I', '-c', guestMcp],
      env: [{ name: 'GODBOT_MCP_URL', value: url.href }, { name: 'GODBOT_MCP_TOKEN', value: mcp.token }] } } }
}

// One tunnel belongs to the MCP session. Catalog probes and replacement workers
// must not compete with the live agent to bind the same guest loopback port.
async function openTunnel(account, forward) {
  const hold = 'import sys; print("ready", flush=True); sys.stdin.buffer.read(1)'
  const channel = spawn(account.ssh[0], [...account.ssh.slice(1), '-T', '-R', forward, '--', '/usr/bin/python3', '-I', '-c', hold], {
    env: childEnv(), cwd: '/', stdio: ['pipe', 'pipe', 'ignore'],
  })
  let alive = true
  const ended = new Promise(resolve => channel.once('close', () => { alive = false; resolve() }))
  channel.stdin.on('error', () => {})
  const close = async () => {
    channel.stdin.end()
    const kill = setTimeout(() => channel.kill('SIGKILL'), 2000)
    try { await ended } finally { clearTimeout(kill) }
  }
  try {
    await new Promise((resolve, reject) => {
      const fail = () => reject(fault('could not establish the session MCP tunnel'))
      const timeout = setTimeout(fail, 10000)
      ended.then(() => { clearTimeout(timeout); fail() })
      channel.once('error', fail)
      let text = ''
      channel.stdout.on('data', chunk => {
        text += chunk
        if (text === 'ready\n') { clearTimeout(timeout); resolve() }
        else if (text.length >= 6) fail()
      })
    })
  } catch (error) {
    await close()
    throw error
  }
  return { close, alive: () => alive }
}

/** The service supplies account metadata and session MCP. Agent/tool inputs never become launch settings. */
export async function resolveSandboxLaunch({ accountId, kind, cwd, mcp }) {
  const account = readSandboxAccount(accountId)
  const { workspace, spec } = workspaceFor(account, kind, cwd)
  const { forward, server } = bridge(mcp)
  const units = new Set()
  let closed = false
  let closing
  const control = (action, args, timeout) => run([...account.ssh, '-T', '--', ...guestArgs(action, spec, args)], timeout, 'guest ' + action + ' failed')
  const release = claimSandboxUse(account)
  let tunnel
  try {
    await start(account)
    await checkGuest(account, spec)
    if (forward) tunnel = await openTunnel(account, forward)
  } catch (error) {
    release()
    throw error
  }

  function launchArgs(args, terminal) {
    if (closed) throw fault('account execution has closed')
    if (tunnel && !tunnel.alive()) throw fault('session MCP tunnel disconnected')
    if (!Array.isArray(args) || args.some(arg => typeof arg !== 'string' || arg.includes('\0'))) throw fault('invalid native CLI arguments')
    const unit = 'godbot-agent-' + randomUUID() + '.service'
    units.add(unit)
    return [...account.ssh.slice(1), terminal ? '-tt' : '-T', '--',
      ...guestArgs(terminal ? 'terminal' : 'stdio', spec, [unit, ...args])]
  }
  return {
    ...workspace, command: account.ssh[0], mcp: server,
    spawn(_executable, args, options = {}) {
      return spawn(account.ssh[0], launchArgs(args, false), {
        cwd: '/', env: childEnv(), stdio: options.stdio ?? ['pipe', 'pipe', 'pipe'], detached: options.detached === true,
        ...(options.signal ? { signal: options.signal } : {}),
      })
    },
    terminal(args) {
      return { file: account.ssh[0], args: launchArgs(args, true), cwd: workspace.hostCwd, env: {
        ...Object.fromEntries(Object.keys(process.env).map(key => [key, undefined])), ...childEnv()
      } }
    },
    async close() {
      closed = true
      closing ??= (async () => {
        try {
          if (units.size) await control('stop', [...units], 15000 + units.size * 10000)
          units.clear()
        } finally {
          await tunnel?.close()
        }
        release()
      })().catch(error => { closing = undefined; throw error })
      return closing
    },
  }
}
