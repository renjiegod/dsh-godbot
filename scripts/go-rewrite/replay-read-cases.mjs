import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { createHash } from 'node:crypto'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { createInterface } from 'node:readline'
import { setTimeout as delay } from 'node:timers/promises'
import { parseArgs } from 'node:util'

const { values } = parseArgs({ options: {
  binary: { type: 'string' }, home: { type: 'string' }, samples: { type: 'string' },
  report: { type: 'string' }, only: { type: 'string', multiple: true },
  'test-env': { type: 'string' },
} })
for (const key of ['binary', 'home', 'samples', 'report']) {
  assert.ok(values[key], 'Usage: node scripts/go-rewrite/replay-read-cases.mjs --binary PATH --home STAGED_HOME --samples RAW_CAPTURE.json --report PATH [--only CASE ...] [--test-env FIXTURE.json]')
}

const keep = new Set(values.only)
const parsed = JSON.parse(await readFile(values.samples, 'utf8'))
const fixtures = Array.isArray(parsed) ? parsed : parsed.samples
const cases = fixtures.filter(row => keep.size === 0 || keep.has(row.id))
assert.ok(cases.length > 0 && (keep.size === 0 || cases.length === keep.size), 'missing source cases')
assert.equal(new Set(cases.map(row => row.id)).size, cases.length, 'duplicate sample IDs')
const fixtureEnv = values['test-env'] ? JSON.parse(await readFile(values['test-env'], 'utf8')) : {}
for (const name of Object.keys(fixtureEnv)) {
  assert.match(name, /^GODBOT_TEST_(?:BROWSER|REPO_STARS_URL|WORKSPACE_FROM|WORKSPACE_TO)$/u)
}
const scratch = await mkdtemp(join(tmpdir(), 'godbot-g1-reads-'))
const child = spawn(resolve(values.binary), ['serve', '--read-only', '--no-open', '--listen', '127.0.0.1:0'], {
  cwd: scratch, env: {
    PATH: process.env.PATH, HOME: scratch, GODBOT_HOME: resolve(values.home),
    ...(values['test-env'] ? { GODBOT_TEST: '1', ...fixtureEnv } : {}),
  },
  stdio: ['ignore', 'pipe', 'pipe'],
})
child.stderr.resume()
const exit = once(child, 'exit')
const lines = createInterface({ input: child.stdout })
const bounded = (promise, ms) => Promise.race([
  promise, delay(ms, null, { ref: false }).then(() => { throw new Error('timed out') }),
])

// Compare every body value except the JS prose for errors, which is removed by
// the frozen normalizer, and the machine coordinates of an open file version.
function comparable(endpoint, response) {
  const copy = structuredClone(response)
  if (copy.body?.error) delete copy.body.error.message
  if (endpoint === 'file-download' && typeof copy.body?.value?.version === 'string') {
    copy.body.value.version = copy.body.value.version.replace(/^\d+:\d+:(\d+):\d+(?:\.\d+)?$/u, '<device>:<inode>:$1:<mtime>')
  }
  return copy
}

function differences(expected, actual, path, keys) {
  if (Object.is(expected, actual)) return
  if (Array.isArray(expected) && Array.isArray(actual)) {
    if (expected.length !== actual.length) keys.push({ path, kind: 'length', expected: expected.length, actual: actual.length })
    for (let at = 0; at < Math.min(expected.length, actual.length); at++) differences(expected[at], actual[at], path + '[' + at + ']', keys)
  } else if (expected && actual && typeof expected === 'object' && typeof actual === 'object' && !Array.isArray(expected) && !Array.isArray(actual)) {
    for (const key of [...new Set([...Object.keys(expected), ...Object.keys(actual)])].sort()) {
      const where = path + '.' + key
      if (!Object.hasOwn(expected, key)) keys.push({ path: where, kind: 'added' })
      else if (!Object.hasOwn(actual, key)) keys.push({ path: where, kind: 'missing' })
      else differences(expected[key], actual[key], where, keys)
    }
  } else {
    keys.push({ path, kind: 'value' })
  }
}

const reports = []
try {
  const login = await bounded(Promise.race([
    once(lines, 'line').then(([line]) => new URL(line.split(/\s+/u).at(-1))),
    exit.then(([code]) => { throw new Error('Go host exited before login with status ' + code) }),
  ]), 10_000)
  assert.equal(login.hostname, '127.0.0.1')
  const authorization = await fetch(login, { redirect: 'manual', signal: AbortSignal.timeout(5000) })
  assert.equal(authorization.status, 303)
  const cookie = authorization.headers.getSetCookie()[0].split(';')[0]
  await authorization.body.cancel()
  for (const source of cases) {
    const row = { id: source.id, endpoint: source.endpoint }
    try {
      const response = await fetch(login.origin + '/api/godbot/team', {
        method: 'POST', headers: { 'Content-Type': 'application/json', Cookie: cookie, Origin: login.origin },
        body: JSON.stringify({ endpoint: source.endpoint, payload: source.request.payload }),
        signal: AbortSignal.timeout(26_000),
      })
      const actual = { status: response.status, body: await response.json() }
      const expected = source.response
      row.expected = { status: expected.status, ok: expected.body?.ok, code: expected.body?.error?.code }
      row.actual = { status: actual.status, ok: actual.body?.ok, code: actual.body?.error?.code }
      row.differences = []
      differences(comparable(source.endpoint, expected), comparable(source.endpoint, actual), '$', row.differences)
      row.match = row.differences.length === 0
      // Keep byte-level receipts for audit without copying provider keys or content.
      row.goSHA256 = createHash('sha256').update(JSON.stringify(actual)).digest('hex')
    } catch (error) {
      row.error = error?.name ?? 'Error'
      row.match = false
    }
    reports.push(row)
  }
} finally {
  lines.close()
  if (child.exitCode === null && child.signalCode === null) child.kill('SIGTERM')
  try { await bounded(exit, 7000) } catch { child.kill('SIGKILL'); await exit }
  await rm(scratch, { recursive: true, force: true })
}
const matched = reports.filter(row => row.match).length
const endpoints = new Set(reports.map(row => row.endpoint))
const allMatched = [...endpoints].filter(key => reports.filter(row => row.endpoint === key).every(row => row.match)).length
await writeFile(values.report, JSON.stringify({ cases: reports.length, matched, failed: reports.length - matched,
  endpoints: endpoints.size, allSamplesMatched: allMatched, samples: reports }, null, 2) + '\n', { mode: 0o600 })
console.log(`Team HTTP JSON: ${matched}/${reports.length} samples, ${allMatched}/${endpoints.size} endpoints with all samples matching`)
if (matched !== reports.length) process.exitCode = 1
