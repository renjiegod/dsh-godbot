import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { execFile } from 'node:child_process'
import { writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { promisify } from 'node:util'
import { greeted, idle, replied, send } from './g2.mjs'

// E8 (cases/E8.mjs) on the Go host without its Bot assignment: the frozen file
// stops at E8.mjs:18, the owner task API (task.create, a later P4 step). Here the
// worker's evidence is a reply in its own chat instead of an assignment receipt;
// the rest is the frozen case's: two hosts, `godbot workspace backup` of A run from
// the installed command, `restore` into B with --map, B reads A's Bot and the same
// session, and `rollback` gives B its own roster back.
const run = promisify(execFile)
export default async function E8({ makeHost, candidate, scratch, note }) {
  const a = await makeHost(), b = await makeHost()
  await Promise.all([a.install(candidate), b.install(candidate)])
  await Promise.all([a.start(), b.start()])
  const initial = await b.snapshot()
  const worker = await a.bot('create-bot', { name: 'Archive Worker', model: 'deepseek-official/deepseek-flash' })
  await greeted(a, worker)
  const evidence = 'archive-' + randomUUID()
  a.model.reply = () => evidence
  const src = await a.bot('chat', { botId: worker.id })
  await send(a, src.sessionId, 'Keep this assignment and return the receipt')
  await replied(a, worker, evidence)
  await idle(a, src.sessionId)
  await Promise.all([a.stop(), b.stop()])
  const pass = join(scratch, 'password'), archive = join(scratch, 'team.godbot')
  await writeFile(pass, randomUUID(), { mode: 0o600 })
  const cli = async (host, command, extra = []) => {
    const bin = join(host.home, 'profiles/web/node_modules/dsh-godbot/bin/godbot.mjs')
    const args = ['workspace', command, '--home', host.home, '--file', archive, '--password-file', pass, ...extra]
    const { stdout } = await run(process.execPath, [bin, ...args], { timeout: 30_000 })
    return JSON.parse(stdout)
  }
  const saved = await cli(a, 'backup')
  assert.equal(saved.archive, archive)
  assert.ok(saved.sessions >= 1)
  const restored = await cli(b, 'restore', ['--map', a.workspace + '=' + b.workspace])
  assert.equal(restored.restored, true)
  assert.equal(restored.recovery, 'godbot workspace rollback')
  await b.start()
  const after = await b.snapshot()
  assert.ok(after.bots.some(bot => bot.id === worker.id))
  const chat = await b.bot('chat', { botId: worker.id })
  assert.equal(chat.sessionId, src.sessionId)
  assert.ok(chat.items.some(item => item.kind === 'bot' && item.text === evidence), 'the restored chat holds the reply')
  await b.stop()
  assert.deepEqual(await cli(b, 'rollback'), { state: 'rolled-back' })
  await b.start()
  const reverted = await b.snapshot()
  assert.deepEqual(reverted.bots.map(bot => bot.id), initial.bots.map(bot => bot.id))
  assert.ok(!reverted.bots.some(bot => bot.id === worker.id))
  note('single-roster-archive', { botId: worker.id, sessionId: src.sessionId, archiveSessions: saved.sessions, rollback: true })
}
