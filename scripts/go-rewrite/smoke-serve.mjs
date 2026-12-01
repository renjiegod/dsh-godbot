import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { mkdtemp, readFile, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { setTimeout as delay } from 'node:timers/promises'

const binary = process.argv[2]
if (!binary) throw new Error('Usage: node scripts/go-rewrite/smoke-serve.mjs /path/to/godbot')

const home = await mkdtemp(join(tmpdir(), 'godbot-p1-serve-'))
const children = new Set()
const args = ['serve', '--listen', '127.0.0.1:0', '--no-open', '--read-only',
  '--automation-listen', '127.0.0.1:0', '--share-listen', '127.0.0.1:0']
const deadline = (promise, message, ms = 6000) => Promise.race([
  promise,
  delay(ms, null, { ref: false }).then(() => { throw new Error(message) }),
])

function launch() {
  const child = spawn(binary, args, {
    env: { HOME: home, GODBOT_HOME: home, PATH: process.env.PATH },
    stdio: ['ignore', 'pipe', 'pipe'],
  })
  children.add(child)
  child.stderr.setEncoding('utf8')
  let stderr = ''
  child.stderr.on('data', data => { stderr += data })
  const done = once(child, 'exit').then(([code, signal]) => {
    children.delete(child)
    return { code, signal, stderr }
  })
  const lines = createInterface({ input: child.stdout })
  const ready = Promise.race([
    once(lines, 'line').then(([line]) => {
      const match = /^Godbot listening at (http:\/\/127\.0\.0\.1:\d+\/\?token=[A-Za-z0-9_-]+)$/u.exec(line)
      if (!match) throw new Error('Missing standalone readiness line')
      return new URL(match[1])
    }),
    done.then(() => null),
  ])
  return { child, done, ready, logs: () => stderr }
}

try {
  const p = launch()
  const login = await deadline(p.ready, 'the first host did not start')
  assert.ok(login)
  const firstLock = await readFile(join(home, 'godbot.lock'))
  const duplicate = launch()
  const second = await deadline(duplicate.done, 'the single-instance lock did not refuse a duplicate')
  assert.equal(second.code, 1)
  assert.match(second.stderr, /another Godbot process/u)
  assert.doesNotMatch(second.stderr, /token=/u)

  const start = await fetch(login, { redirect: 'manual' })
  await start.body.cancel()
  assert.equal(start.status, 303)
  assert.equal(start.headers.get('location'), '/')
  const cookieHeader = start.headers.getSetCookie()[0]
  assert.match(cookieHeader, /HttpOnly/u)
  assert.match(cookieHeader, /SameSite=Strict/u)
  const cookie = cookieHeader.split(';')[0]
  const reused = await fetch(login, { redirect: 'manual' })
  await reused.body.cancel()
  assert.equal(reused.status, 401)

  const origin = login.origin
  const route = origin + '/api/godbot/team'
  const query = (endpoint, headers = {}) => fetch(route, {
    method: 'POST',
    headers: { 'content-type': 'application/json', origin, ...headers },
    body: JSON.stringify({ endpoint, payload: {} }),
  })
  const unauth = await query('state')
  await unauth.body.cancel()
  assert.equal(unauth.status, 401)
  const foreign = await query('state', { cookie, origin: 'https://elsewhere.example' })
  await foreign.body.cancel()
  assert.equal(foreign.status, 403)
  const state = await query('state', { cookie }).then(res => res.json())
  assert.deepEqual(state.value.bots, [])
  assert.equal(state.ok, true)
  const board = await query('board-view', { cookie }).then(res => res.json())
  assert.equal(board.ok, true)
  assert.ok(board.value.columns.length > 0)
  assert.ok(board.value.columns.every(column => column.items.length === 0))
  const write = await query('create-bot', { cookie }).then(res => res.json())
  assert.equal(write.error.code, 'bot/read-only')
  let auxiliary = []
  for (let wait = 0; wait < 50 && auxiliary.length < 2; wait++) {
    auxiliary = p.logs().split('\n').slice(0, -1).map(line => JSON.parse(line)).filter(row => row.service)
    if (auxiliary.length < 2) await delay(20)
  }
  const aux = Object.fromEntries(auxiliary.map(row => [row.service, 'http://' + row.address]))
  assert.match(aux.automation, /^http:\/\/127\.0\.0\.1:\d+$/u)
  assert.match(aux.share, /^http:\/\/127\.0\.0\.1:\d+$/u)
  assert.equal(new Set([origin, aux.automation, aux.share]).size, 3)
  for (const [address, path, other] of [[aux.automation, '/runs', '/share'], [aux.share, '/share', '/runs']]) {
    const unavailable = await fetch(address + path, { headers: { cookie } })
    assert.equal(unavailable.status, 503)
    const denied = await unavailable.json()
    assert.equal(denied.error.code, 'bot/unavailable')
    const unmapped = await fetch(address + other, { headers: { cookie } })
    await unmapped.body.cancel()
    assert.equal(unmapped.status, 404)
    const ownerOnly = await fetch(address + '/api/godbot/session', { headers: { cookie } })
    await ownerOnly.body.cancel()
    assert.equal(ownerOnly.status, 404)
  }
  const rpc = await fetch(origin + '/api/godbot/rpc/godbot/snapshot', {
    method: 'POST', headers: { 'content-type': 'application/json', origin, cookie }, body: '{}',
  }).then(res => res.json())
  assert.match(rpc.value.clientSha256, /^[a-f0-9]{64}$/u)
  assert.equal(rpc.value.workspaceRuntime.mode, 'standalone')
  const index = await fetch(origin, { headers: { cookie } }).then(res => res.text())
  assert.match(index, /<title>Godbot/u)
  const feed = await fetch(origin + '/api/godbot/team/feed', { headers: { cookie } })
  assert.equal(feed.status, 200)
  const reader = feed.body.getReader()
  const beginning = await deadline(reader.read(), 'no SSE hello')
  assert.match(new TextDecoder().decode(beginning.value), /^event: hello\ndata: \{"revision":0,"api":1,/u)

  let started = performance.now()
  p.child.kill('SIGTERM')
  const stopped = await deadline(p.done, 'SIGTERM did not finish with an open SSE feed')
  assert.equal(stopped.code, 0)
  assert.doesNotMatch(stopped.stderr, /token=/u)
  assert.ok(performance.now() - started < 5500)
  await reader.cancel().catch(() => {})
  const killed = launch()
  await deadline(killed.ready, 'could not restart after SIGTERM')
  killed.child.kill('SIGKILL')
  assert.equal((await deadline(killed.done, 'SIGKILL did not finish')).signal, 'SIGKILL')
  const recovered = launch()
  await deadline(recovered.ready, 'could not restart after SIGKILL')
  assert.deepEqual(await readFile(join(home, 'godbot.lock')), firstLock)
  recovered.child.kill('SIGTERM')
  assert.equal((await deadline(recovered.done, 'restarted process did not stop')).code, 0)

  console.log('serve smoke: loopback, one-time login, HttpOnly Cookie, Origin, team and empty board, RPC, UI, SSE, independent API listeners, single instance, SIGTERM and SIGKILL recovery passed')
} finally {
  for (const child of children) {
    const exited = once(child, 'exit').catch(() => {})
    child.kill('SIGKILL')
    await exited
  }
  await rm(home, { recursive: true, force: true })
}
