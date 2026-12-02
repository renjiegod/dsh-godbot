import { spawn } from 'node:child_process'
import { createHash } from 'node:crypto'
import { mkdtemp, readFile, rm, stat, writeFile } from 'node:fs/promises'
import { homedir, tmpdir } from 'node:os'
import { dirname, isAbsolute, join, resolve } from 'node:path'
import { createInterface } from 'node:readline'

const MAX_BINARY = 256 * 1024 * 1024
const MAX_PREVIEW_PREPARE_MS = 10 * 60_000
const environment = ['PATH', 'LANG', 'LC_ALL', 'LC_CTYPE', 'SHELL', 'USER', 'LOGNAME', 'TERM']

// Preview executes a locally provisioned binary whose bytes the host operator
// has pinned. The browser cannot choose the candidate, its paths or its args.
export function migrationPreview(rt, exportReadings) {
  const candidate = process.env.GODBOT_MIGRATION_PREVIEW_BIN ?? ''
  const sha256 = (process.env.GODBOT_MIGRATION_PREVIEW_SHA256 ?? '').toLowerCase()
  const profile = rt.ctx.get('profileContext')
  const available = isAbsolute(candidate) && /^[a-f0-9]{64}$/u.test(sha256)
    && typeof profile?.name === 'string' && isAbsolute(profile.home ?? '')
    && dirname(rt.home) === resolve(profile.home, 'godbot', profile.name)
  let active, state = { phase: 'idle' }
  const status = () => ({ available, ...state })

  const afterClose = async job => {
    clearTimeout(job.timeout)
    if (job.dir) await rm(job.dir, { recursive: true, force: true })
  }

  async function prepare(job) {
    try {
      const size = (await stat(candidate)).size
      if (size <= 0 || size > MAX_BINARY) throw new Error('candidate size')
      const bytes = await readFile(candidate)
      if (bytes.length !== size || createHash('sha256').update(bytes).digest('hex') !== sha256) throw new Error('candidate digest')
      job.controller.signal.throwIfAborted()
      job.dir = await mkdtemp(join(tmpdir(), 'godbot-migration-preview-'))
      const executable = join(job.dir, 'godbot')
      await writeFile(executable, bytes, { mode: 0o700, flag: 'wx', signal: job.controller.signal })
      await exportReadings(job.controller.signal)
      job.controller.signal.throwIfAborted()
      const env = Object.fromEntries(environment.filter(key => process.env[key] !== undefined).map(key => [key, process.env[key]]))
      const child = spawn(executable, ['migrate', 'preview', '--close-with-stdin', '--out', join(job.dir, 'preview'),
        '--dsh-home', profile.home, '--profile', profile.name, '--share-home', join(homedir(), '.local', 'share', 'dsh-godbot')], {
        cwd: job.dir,
        env: { ...env, HOME: job.dir, TMPDIR: job.dir, GODBOT_UPDATE_CHECK: '0' },
        stdio: ['pipe', 'pipe', 'pipe'],
      })
      job.child = child
      // Its stderr can contain troubleshooting data from the staged copy.
      // Keep it out of the DSH logs and browser status.
      child.stderr.resume()
      child.stdin.on('error', () => {})
      const lines = createInterface({ input: child.stdout })
      let receipt
      lines.on('line', line => {
        if (job.controller.signal.aborted) return
        if (line.startsWith('{')) {
          try {
            const result = JSON.parse(line)
            if (result.type === 'migration-preview') receipt = result.verification
          } catch { /* other process output is not a receipt */ }
          return
        }
        const url = line.match(/^Godbot listening at (http:\/\/127\.0\.0\.1:[1-9]\d{0,4}\/\?token=[A-Za-z0-9_-]{43})$/u)?.[1]
        if (!url || !Number.isInteger(receipt?.checks?.bridgeReadings) || receipt.checks.bridgeReadings < 1
          || !Array.isArray(receipt.blocking) || receipt.blocking.length || !Array.isArray(receipt.warnings)) return
        clearTimeout(job.timeout)
        state = { phase: 'ready', url, checks: receipt.checks.bridgeReadings, warnings: receipt.warnings.length }
      })
      await new Promise(done => {
        child.once('error', () => {}) // close follows spawn errors too
        child.once('close', done)
      })
      lines.close()
      if (!job.controller.signal.aborted) state = { phase: 'failed', reason: receipt?.blocking?.length ? 'verification' : 'preview' }
    } catch (error) {
      if (!job.controller.signal.aborted) state = { phase: 'failed', reason: error?.code === 'bot/migration-busy' ? 'busy' : 'prepare' }
    } finally {
      await afterClose(job).catch(() => {})
      if (active === job) {
        active = undefined
        if (state.phase === 'closing') state = { phase: 'idle' }
      }
    }
  }

  function stop(timedOut = false) {
    const job = active
    if (!job) {
      state = { phase: 'idle' }
      return status()
    }
    job.controller.abort()
    job.child?.stdin.end()
    if (job.child) {
      const kill = setTimeout(() => job.child.kill('SIGKILL'), 7000)
      kill.unref()
      job.done.finally(() => clearTimeout(kill))
    }
    state = timedOut ? { phase: 'failed', reason: 'timeout' } : { phase: 'closing' }
    return status()
  }

  return {
    status,
    start() {
      if (!available || active) return status()
      const job = { controller: new AbortController() }
      active = job
      state = { phase: 'preparing' }
      job.timeout = setTimeout(() => stop(true), MAX_PREVIEW_PREPARE_MS)
      job.timeout.unref()
      job.done = prepare(job)
      return status()
    },
    stop,
    async dispose() {
      const job = active
      stop()
      await job?.done
    },
  }
}
