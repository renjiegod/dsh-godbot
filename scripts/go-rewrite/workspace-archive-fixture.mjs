// The JS side of the workspace archive checks (internal/migrate workspace tests).
//
//   node scripts/go-rewrite/workspace-archive-fixture.mjs backup <dir>
//     builds a JS profile at <dir>/dsh (godbot/web/team-workspace) holding a team
//     with Bot sessions, a subagent, an unrelated session, records, a board card,
//     attachments, ledgers, schedules and team folders; backs it up with the JS
//     `godbot workspace backup` into <dir>/team.godbot (password <dir>/password)
//     and prints what the profile holds.
//
//   node scripts/go-rewrite/workspace-archive-fixture.mjs restore <dir> <archive> <password-file> [FROM=TO ...]
//     restores the archive into a fresh JS profile at <dir>/dsh with the JS
//     `godbot workspace restore` and prints what the profile then holds.
//
// Fixtures only: no real home, account or key is read.
import { createHash, randomUUID } from 'node:crypto'
import { existsSync, mkdirSync, readFileSync, readdirSync, realpathSync, statSync, writeFileSync } from 'node:fs'
import { join, relative } from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import { constants, zstdCompressSync } from 'node:zlib'
import { Store } from '../../src/host/store.js'
import { installBoardIndex } from '../../src/host/work-board-index.js'
import { workspaceCommand } from '../../src/host/workspace-archive.js'
import { logRelative, logLines } from '../../src/host/backup-files.js'

const [verb, target, ...rest] = process.argv.slice(2)
mkdirSync(target, { recursive: true, mode: 0o700 })
const root = realpathSync(target)
const dsh = join(root, 'dsh')
const dir = join(dsh, 'godbot', 'web')
const team = join(dir, 'team-workspace')
const sha = bytes => createHash('sha256').update(bytes).digest('hex')

function profile() {
  mkdirSync(join(team, 'workspace'), { recursive: true, mode: 0o700 })
  new Store(dir).close()
}

function writeLog(header, events, compressed) {
  const lines = [header, ...events].map(line => JSON.stringify(line) + '\n')
  const name = compressed ? 'session.v4.jsonl.zstd' : 'session.v4.jsonl'
  const path = join(dsh, 'sessions', logRelative(header, name))
  mkdirSync(join(path, '..'), { recursive: true })
  const bytes = compressed
    ? Buffer.concat([zstdCompressSync(Buffer.from(lines[0]), { params: { [constants.ZSTD_c_checksumFlag]: 1 } }),
      zstdCompressSync(Buffer.from(lines.slice(1).join('')), { params: { [constants.ZSTD_c_checksumFlag]: 1 } })])
    : Buffer.from(lines.join(''))
  writeFileSync(path, bytes)
}

function attachment(path, bytes) {
  const file = join(dsh, 'attachments', 'v1', path)
  mkdirSync(join(file, '..'), { recursive: true })
  writeFileSync(file, bytes)
}

async function backup() {
  profile()
  const bot = 'session-' + randomUUID(), part = 'session-' + randomUUID(), child = 'session-' + randomUUID(), other = 'session-' + randomUUID()
  const work = join(root, 'work')
  mkdirSync(work, { recursive: true })
  const image = Buffer.from('fixture image bytes'), imageId = sha(image)
  const doc = Buffer.from('fixture ledger document'), docId = sha(doc)
  attachment('objects/' + imageId.slice(0, 2) + '/' + imageId, image)
  attachment('file-objects/' + docId.slice(0, 2) + '/' + docId, doc)
  attachment('files/' + docId.slice(0, 2) + '/' + docId + '/notes.txt', doc)
  const t0 = 1764633600000
  const header = (id, cwd, parentSession) => ({ type: 'session', version: 4, id, createdAt: t0, cwd, ...(parentSession ? { parentSession } : {}), isSeeded: false, delegationDepth: parentSession ? 1 : 0 })
  const event = (seq, type, data) => ({ type, seq, time: t0 + seq, data })
  writeLog(header(bot, work), [
    event(1, 'turn/start', { turn: 1 }),
    event(2, 'user/message', { content: [{ type: 'text', text: 'look' }, { type: 'image', attachmentId: 'sha256:' + imageId, mediaType: 'image/png', width: 1, height: 1, bytes: image.length }] }),
    event(3, 'turn/end', { turn: 1 }),
  ], true)
  writeLog(header(part, join(team, 'workspace')), [event(1, 'turn/start', { turn: 1 })], false)
  writeLog(header(child, work, bot), [event(1, 'turn/start', { turn: 1 })], false)
  writeLog(header(other, work), [event(1, 'turn/start', { turn: 1 })], false)
  writeFileSync(join(team, 'state.json'), JSON.stringify({
    revision: 41, workspaceId: 'godbot-workspace', mainBotIds: [bot], prefs: { workDir: join(team, 'workspace') },
    bots: { [bot]: { id: bot, name: 'Archive Worker', sessionId: bot, workDir: work, capabilities: ['skill-a', 'connector-b'], segments: [{ sessionId: part }] } },
    rooms: {}, capabilities: { items: { 'skill-a': { kind: 'skill' }, 'connector-b': { kind: 'connector' } } },
    connectors: { tickets: { url: 'http://127.0.0.1:1' } }, secrets: { stored: true }, localAgents: { sessions: {}, custom: { mine: {} } },
  }))
  const store = new Store(dir)
  store.put('tasks', { id: 'task-1', teamId: 'godbot-workspace', ownerId: bot, title: 'Keep this assignment', status: 'reported', evidence: 'archive-evidence' })
  store.put('nativeRoutines', { id: 'routine-1', teamId: 'godbot-workspace', status: 'active', revision: 2, nextAt: t0 })
  store.put('githubSources', { id: 'gh-1', paused: false, cwd: join(team, 'workspace') })
  store.put('automationGrants', { id: 'grant-1', token: 'never-leaves' })
  installBoardIndex(store.db)
  store.db.prepare("INSERT INTO board_cards(number,kind,scope,source_id,meta,origin_key,summary) VALUES(47,'draft','','draft',?,?,?)")
    .run(JSON.stringify({ title: 'Recover the work item', version: 3, priority: 1 }), 'message/47', JSON.stringify({ phase: 'todo', title: 'Recover the work item', refs: [] }))
  store.db.prepare("INSERT INTO board_requests VALUES('retained-request','retained-fingerprint',47,'ok')").run()
  store.close()
  for (const [path, text] of [['memory/team.md', '# Team memory\n'], ['skills/review/SKILL.md', 'Review\n'], ['workspace/notes.txt', 'team notes\n'],
    ['learning/state.json', '{}'], ['inflight.json', '{"turns":{},"queued":{},"inputs":{}}'],
    ['ledger/2026-12.jsonl', JSON.stringify({ file: { attachmentId: 'sha256:' + docId, name: 'notes.txt' } }) + '\n']]) {
    mkdirSync(join(team, path, '..'), { recursive: true })
    writeFileSync(join(team, path), text)
  }
  const usage = new DatabaseSync(join(team, 'usage.sqlite'))
  usage.exec(`CREATE TABLE calls (key TEXT PRIMARY KEY, session TEXT NOT NULL, time INTEGER NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, kind TEXT NOT NULL, live INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, output INTEGER NOT NULL);
    CREATE TABLE marks (session TEXT PRIMARY KEY, through INTEGER NOT NULL, fold TEXT NOT NULL, sealed INTEGER NOT NULL, listed INTEGER);
    CREATE TABLE owners (session TEXT PRIMARY KEY, owner TEXT NOT NULL, name TEXT NOT NULL);
    CREATE TABLE kinds (session TEXT PRIMARY KEY, kind TEXT NOT NULL); PRAGMA user_version = 3;`)
  usage.prepare('INSERT INTO calls VALUES (?,?,?,?,?,?,?,?,?,?,?)').run('call-1', bot, t0, 'deepseek-official', 'deepseek-flash', 'chat', 0, 10, 0, 0, 5)
  usage.close()
  const execution = new DatabaseSync(join(team, 'execution.sqlite'))
  execution.exec(`CREATE TABLE execution_turns (part TEXT NOT NULL, turn INTEGER NOT NULL, started_at TEXT NOT NULL, ended_at TEXT, PRIMARY KEY(part, turn)) STRICT;
    CREATE TABLE execution_events (seq INTEGER PRIMARY KEY, part TEXT NOT NULL, turn INTEGER NOT NULL, identity TEXT NOT NULL, data TEXT NOT NULL, UNIQUE(part, turn, identity)) STRICT;
    CREATE TABLE execution_restarts (part TEXT NOT NULL, turn INTEGER NOT NULL, checkpoint TEXT NOT NULL, resumed_turn INTEGER, needs_retry INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(part, turn)) STRICT;`)
  execution.prepare('INSERT INTO execution_turns VALUES (?,?,?,?)').run(bot, 1, '2026-12-02T00:00:00Z', '2026-12-02T00:00:01Z')
  execution.close()
  mkdirSync(join(dsh, 'storages'), { recursive: true })
  writeFileSync(join(dsh, 'storages', 'workspace.json'), JSON.stringify({ unit: { name: 'workspace', version: 2 },
    global: { initialized: true, workspaceIds: ['ws-1'], archivedSessionIds: [part, other], pinnedSessionIds: [bot] },
    tables: { workspaces: { 'ws-1': { path: work, name: 'work', sessionIds: [bot, child, other] } } } }))
  writeFileSync(join(dsh, 'storages', 'schedule.json'), JSON.stringify({ unit: { name: 'schedule', version: 2 },
    tables: { tasks: { 'sched-1': { target: { sessionId: bot }, status: 'active' }, 'sched-2': { sessionId: other, status: 'active' } } } }))
  const archive = join(root, 'team.godbot'), password = join(root, 'password')
  writeFileSync(password, randomUUID() + '\n', { mode: 0o600 })
  return { archive, password, dsh, dir, team, work, bot, part, child, other, imageId, docId,
    result: await workspaceCommand(['backup', '--home', dsh, '--file', archive, '--password-file', password]) }
}

async function restore(archive, password, maps) {
  profile()
  writeFileSync(join(team, 'state.json'), '{}')
  const result = await workspaceCommand(['restore', '--home', dsh, '--file', archive, '--password-file', password, ...maps.flatMap(m => ['--map', m])])
  return { dsh, team, result, ...inspect() }
}

// What a JS profile holds: its state, records, board, session logs and files.
function inspect() {
  const state = JSON.parse(readFileSync(join(team, 'state.json')))
  const db = new DatabaseSync(join(dir, 'godbot.sqlite3'), { readOnly: true })
  const records = db.prepare('SELECT collection, id, data FROM records ORDER BY seq').all().map(row => ({ ...row, data: JSON.parse(row.data) }))
  const cards = db.prepare('SELECT number, kind FROM board_cards').all().map(row => ({ ...row }))
  db.close()
  const sessions = {}
  const walk = (path) => {
    for (const name of readdirSync(path)) {
      const full = join(path, name)
      if (statSync(full).isDirectory()) walk(full)
      else if (name.startsWith('session.v4.jsonl')) {
        const lines = logLines(readFileSync(full), name.endsWith('zstd'))
        sessions[lines[0].id] = { path: relative(dsh, full), cwd: lines[0].cwd, events: lines.length - 1 }
      }
    }
  }
  if (existsSync(join(dsh, 'sessions'))) walk(join(dsh, 'sessions'))
  const files = []
  const list = (path, prefix) => {
    for (const name of readdirSync(path)) {
      const full = join(path, name)
      if (statSync(full).isDirectory()) list(full, prefix + name + '/')
      else files.push(prefix + name)
    }
  }
  list(team, '')
  const storages = {}
  for (const name of ['workspace', 'schedule']) {
    const file = join(dsh, 'storages', name + '.json')
    if (existsSync(file)) storages[name] = JSON.parse(readFileSync(file))
  }
  const attachments = existsSync(join(dsh, 'attachments', 'v1')) ? (() => { const out = []; const l = (p, x) => { for (const n of readdirSync(p)) { const f = join(p, n); if (statSync(f).isDirectory()) l(f, x + n + '/'); else out.push(x + n) } }; l(join(dsh, 'attachments', 'v1'), ''); return out.sort() })() : []
  return { state, records, cards, sessions, files: files.sort(), storages, attachments }
}

if (verb === 'backup') console.log(JSON.stringify(await backup()))
else if (verb === 'restore') console.log(JSON.stringify(await restore(rest[0], rest[1], rest.slice(2))))
else {
  console.error('usage: workspace-archive-fixture.mjs backup <dir> | restore <dir> <archive> <password-file> [FROM=TO ...]')
  process.exit(2)
}
