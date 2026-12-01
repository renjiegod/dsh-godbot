import { createHash } from 'node:crypto'
import { foldCalls } from '../../../src/host/team-runtime/core/usage.js'
import { installCommentStore } from '../../../src/host/work-board-comment-store.js'
import { installBoardIndex } from '../../../src/host/work-board-index.js'
import { installWorkLifecycle } from '../../../src/host/work-board-lifecycle.js'
import { writeSqlite } from './helpers.mjs'

const fileKey = (name, mime) => createHash('sha256').update(JSON.stringify([name.normalize('NFC'), mime])).digest('hex')

/** 0.1.0 godbot.sqlite3: records table + event_sequences index only (no board_* tables). */
export function buildGodbotSqlite010(dbPath, rows) {
  writeSqlite(dbPath, (db) => {
    db.exec(`
      PRAGMA journal_mode = WAL;
      PRAGMA busy_timeout = 3000;
      CREATE TABLE IF NOT EXISTS records (
        seq INTEGER PRIMARY KEY AUTOINCREMENT,
        collection TEXT NOT NULL,
        id TEXT NOT NULL,
        data TEXT NOT NULL,
        UNIQUE(collection, id)
      );
      CREATE INDEX IF NOT EXISTS event_sequences ON records(seq) WHERE collection='events';
    `)
    const put = db.prepare('INSERT INTO records(collection,id,data) VALUES(?,?,?)')
    db.exec('BEGIN')
    for (const [collection, row] of rows) put.run(collection, row.id, JSON.stringify(row))
    db.exec('COMMIT')
  })
}

/** 0.2.70 / 0.2.71 godbot.sqlite3: records + all 16 board_* tables, indexes, and triggers. */
export function buildGodbotSqlite02x(dbPath, data) {
  writeSqlite(dbPath, (db) => {
    db.exec(`
      PRAGMA journal_mode = WAL;
      PRAGMA busy_timeout = 3000;
      CREATE TABLE IF NOT EXISTS records (
        seq INTEGER PRIMARY KEY AUTOINCREMENT,
        collection TEXT NOT NULL,
        id TEXT NOT NULL,
        data TEXT NOT NULL,
        UNIQUE(collection, id)
      );
      CREATE INDEX IF NOT EXISTS run_records ON records(collection,json_extract(data,'$.runId'),seq)
        WHERE json_extract(data,'$.runId') IS NOT NULL;
    `)
    installBoardIndex(db)
    installCommentStore(db)
    installWorkLifecycle(db)
    db.exec(`
      CREATE INDEX IF NOT EXISTS board_parent ON board_cards(json_extract(meta,'$.parent'));
      CREATE INDEX IF NOT EXISTS board_duplicate ON board_cards(json_extract(meta,'$.duplicateOf'));
      CREATE INDEX IF NOT EXISTS board_waiting_dispatch ON board_cards(number)
        WHERE kind='draft' AND json_extract(meta,'$.dispatchPending') IS NOT NULL;
      CREATE INDEX IF NOT EXISTS board_edits ON records(json_extract(data,'$.number'),seq) WHERE collection='boardEditHistory';
    `)

    db.exec('BEGIN')
    const putRec = db.prepare('INSERT INTO records(collection,id,data) VALUES(?,?,?)')
    for (const [collection, row] of data.records ?? []) putRec.run(collection, row.id, JSON.stringify(row))

    const putCard = db.prepare('INSERT INTO board_cards(number,kind,scope,source_id,origin_key,meta,summary) VALUES(?,?,?,?,?,?,?)')
    for (const c of data.cards ?? []) {
      putCard.run(c.number, c.kind, c.scope ?? '', c.source_id, c.origin_key ?? null, JSON.stringify(c.meta ?? {}), c.summary ? JSON.stringify(c.summary) : null)
    }

    const putReq = db.prepare('INSERT INTO board_requests(id,fingerprint,number,outcome) VALUES(?,?,?,?)')
    for (const r of data.boardRequests ?? []) putReq.run(r.id, r.fingerprint, r.number, r.outcome ?? null)

    if (data.boardVersion != null) {
      db.prepare('INSERT OR REPLACE INTO board_version(id,revision) VALUES(1,?)').run(data.boardVersion)
    }

    const putComment = db.prepare('INSERT INTO board_comments(id,number,root_id,parent_id,data) VALUES(?,?,?,?,?)')
    for (const c of data.comments ?? []) {
      putComment.run(c.id, c.number, c.root_id, c.parent_id ?? null, JSON.stringify(c.data))
    }

    const putFile = db.prepare('INSERT INTO board_comment_files(id,comment_id,name,mime,bytes) VALUES(?,?,?,?,?)')
    const putVersion = db.prepare(`INSERT INTO board_artifact_versions(file_id,number,artifact_key,version,created)
      SELECT ?,?,?,COALESCE(MAX(version),0)+1,? FROM board_artifact_versions WHERE number=? AND artifact_key=?`)
    for (const f of data.commentFiles ?? []) {
      const bytes = Buffer.isBuffer(f.bytes) ? f.bytes : Buffer.from(f.bytes, 'utf8')
      putFile.run(f.id, f.comment_id, f.name, f.mime, bytes)
      putVersion.run(f.id, f.number, fileKey(f.name, f.mime), f.created, f.number, fileKey(f.name, f.mime))
    }

    const putRetired = db.prepare('INSERT INTO board_retired_artifacts(id) VALUES(?)')
    for (const id of data.retiredArtifacts ?? []) putRetired.run(id)

    const putRoute = db.prepare('INSERT INTO board_comment_routes(number,bot_id,session_id) VALUES(?,?,?)')
    for (const r of data.commentRoutes ?? []) putRoute.run(r.number, r.bot_id, r.session_id)

    const putCReq = db.prepare('INSERT INTO board_comment_requests(id,number,comment_id,fingerprint) VALUES(?,?,?,?)')
    for (const r of data.commentRequests ?? []) putCReq.run(r.id, r.number, r.comment_id, r.fingerprint)

    const putCRun = db.prepare(`INSERT INTO board_comment_runs
      (id,number,comment_id,bot_id,state,session_id,turn_id,reply_id,created,mode,bound_id,bound_turn,retry_of,reason)
      VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
    for (const r of data.commentRuns ?? []) {
      putCRun.run(r.id, r.number, r.comment_id, r.bot_id, r.state, r.session_id ?? null, r.turn_id ?? null, r.reply_id ?? null,
        r.created, r.mode ?? null, r.bound_id ?? null, r.bound_turn ?? null, r.retry_of ?? null, r.reason ?? null)
    }

    const putBind = db.prepare('INSERT INTO board_work_bindings(source,number,attempt) VALUES(?,?,?)')
    for (const b of data.workBindings ?? []) putBind.run(b.source, b.number, b.attempt)

    const putInRec = db.prepare('INSERT INTO board_work_input_receipts(source,message_id,session_id,turn_id,fingerprint) VALUES(?,?,?,?,?)')
    for (const r of data.workInputReceipts ?? []) putInRec.run(r.source, r.message_id, r.session_id, r.turn_id, r.fingerprint)

    const putWTurn = db.prepare('INSERT INTO board_work_turns(session_id,turn_id,number,attempt,bot_id,kind,status,at,updated,tools,last_tool) VALUES(?,?,?,?,?,?,?,?,?,?,?)')
    for (const t of data.workTurns ?? []) {
      putWTurn.run(t.session_id, t.turn_id, t.number, t.attempt, t.bot_id ?? null, t.kind ?? 'turn', t.status, t.at, t.updated, t.tools ?? 0, t.last_tool ?? null)
    }

    const putWLog = db.prepare('INSERT INTO board_work_log(number,data) VALUES(?,?)')
    for (const l of data.workLog ?? []) putWLog.run(l.number, JSON.stringify(l.data))

    const putOutbox = db.prepare('INSERT INTO board_work_outbox(id,number,attempt,state,text) VALUES(?,?,?,?,?)')
    for (const o of data.workOutbox ?? []) putOutbox.run(o.id, o.number, o.attempt, o.state, o.text)

    // Steady-state board projection has already reconciled dirty triggers.
    db.exec('DELETE FROM board_dirty')
    db.exec('COMMIT')
  })
}

export function buildUsageSqlite(dbPath, { userVersion, sessions, owners, kinds, meteredCalls = [] }) {
  writeSqlite(dbPath, (db) => {
    db.exec('PRAGMA busy_timeout = 5000; PRAGMA journal_mode = WAL;')
    if (userVersion === 2) {
      db.exec(`
        CREATE TABLE calls (key TEXT PRIMARY KEY, session TEXT NOT NULL, time INTEGER NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, kind TEXT NOT NULL, live INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, output INTEGER NOT NULL);
        CREATE INDEX calls_session ON calls (session);
        CREATE TABLE marks (session TEXT PRIMARY KEY, through INTEGER NOT NULL, fold TEXT NOT NULL, sealed INTEGER NOT NULL);
        CREATE TABLE owners (session TEXT PRIMARY KEY, owner TEXT NOT NULL, name TEXT NOT NULL);
        CREATE TABLE kinds (session TEXT PRIMARY KEY, kind TEXT NOT NULL);
        PRAGMA user_version = 2;
      `)
    } else {
      db.exec(`
        CREATE TABLE calls (key TEXT PRIMARY KEY, session TEXT NOT NULL, time INTEGER NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, kind TEXT NOT NULL, live INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, output INTEGER NOT NULL);
        CREATE INDEX calls_session ON calls (session);
        CREATE TABLE marks (session TEXT PRIMARY KEY, through INTEGER NOT NULL, fold TEXT NOT NULL, sealed INTEGER NOT NULL, listed INTEGER);
        CREATE TABLE owners (session TEXT PRIMARY KEY, owner TEXT NOT NULL, name TEXT NOT NULL);
        CREATE TABLE kinds (session TEXT PRIMARY KEY, kind TEXT NOT NULL);
        PRAGMA user_version = 3;
      `)
    }

    const putCall = db.prepare('INSERT INTO calls(key,session,time,provider,model,kind,live,input,cache_read,cache_write,output) VALUES(?,?,?,?,?,?,?,?,?,?,?)')
    const putMark = userVersion === 2
      ? db.prepare('INSERT INTO marks(session,through,fold,sealed) VALUES(?,?,?,?)')
      : db.prepare('INSERT INTO marks(session,through,fold,sealed,listed) VALUES(?,?,?,?,?)')
    const putOwner = db.prepare('INSERT INTO owners(session,owner,name) VALUES(?,?,?)')
    const putKind = db.prepare('INSERT INTO kinds(session,kind) VALUES(?,?)')

    db.exec('BEGIN')
    for (const s of sessions) {
      const sid = s.header.id
      const folded = foldCalls(s.events)
      for (const row of folded.rows) {
        putCall.run(`${sid}:${row.key}`, sid, row.time, row.provider, row.model, s.usageKind ?? 'chat', 0, row.input, row.cacheRead, row.cacheWrite, row.output)
      }
      const lastSeq = s.events.length ? s.events.at(-1).seq : -1
      const args = [sid, lastSeq, JSON.stringify(folded.state), s.sealed ? 1 : 0]
      if (userVersion !== 2) args.push(s.listed ?? null)
      putMark.run(...args)
    }
    for (const c of meteredCalls) {
      putCall.run(c.key, c.session, c.time, c.provider, c.model, c.kind, 1, c.input, c.cacheRead, c.cacheWrite, c.output)
    }
    for (const o of owners) putOwner.run(o.session, o.owner, o.name)
    for (const k of kinds) putKind.run(k.session, k.kind)
    db.exec('COMMIT')
  })
}

export function buildExecutionSqlite(dbPath, { turns, events, restarts }) {
  writeSqlite(dbPath, (db) => {
    db.exec(`
      PRAGMA journal_mode = WAL;
      PRAGMA synchronous = NORMAL;
      CREATE TABLE IF NOT EXISTS execution_turns (
        part TEXT NOT NULL, turn INTEGER NOT NULL, started_at TEXT NOT NULL, ended_at TEXT,
        PRIMARY KEY(part, turn)
      ) STRICT;
      CREATE TABLE IF NOT EXISTS execution_events (
        seq INTEGER PRIMARY KEY, part TEXT NOT NULL, turn INTEGER NOT NULL, identity TEXT NOT NULL, data TEXT NOT NULL,
        UNIQUE(part, turn, identity)
      ) STRICT;
      CREATE INDEX IF NOT EXISTS execution_by_turn ON execution_events(part, turn, seq);
      CREATE TABLE IF NOT EXISTS execution_restarts (
        part TEXT NOT NULL, turn INTEGER NOT NULL, checkpoint TEXT NOT NULL,
        resumed_turn INTEGER, needs_retry INTEGER NOT NULL DEFAULT 0,
        PRIMARY KEY(part, turn)
      ) STRICT;
    `)
    const putTurn = db.prepare('INSERT INTO execution_turns(part,turn,started_at,ended_at) VALUES(?,?,?,?)')
    const putEvent = db.prepare('INSERT INTO execution_events(part,turn,identity,data) VALUES(?,?,?,?)')
    const putRestart = db.prepare('INSERT INTO execution_restarts(part,turn,checkpoint,resumed_turn,needs_retry) VALUES(?,?,?,?,?)')

    db.exec('BEGIN')
    for (const t of turns) putTurn.run(t.part, t.turn, t.started_at, t.ended_at ?? null)
    for (const e of events) putEvent.run(e.part, e.turn, e.identity, JSON.stringify(e.data))
    for (const r of restarts) putRestart.run(r.part, r.turn, r.checkpoint, r.resumed_turn ?? null, r.needs_retry ?? 0)
    db.exec('COMMIT')
  })
}

export function buildChatIndexSqlite(dbPath, { lines, marks }) {
  writeSqlite(dbPath, (db) => {
    db.exec(`
      PRAGMA journal_mode = WAL;
      CREATE VIRTUAL TABLE lines USING fts5(text, session UNINDEXED, seq UNINDEXED, time UNINDEXED, who UNINDEXED, tokenize = 'trigram');
      CREATE TABLE marks (session TEXT PRIMARY KEY, through INTEGER NOT NULL, keep INTEGER NOT NULL, sealed INTEGER NOT NULL, turn INTEGER NOT NULL);
      PRAGMA user_version = 3;
    `)
    const putLine = db.prepare('INSERT INTO lines(text,session,seq,time,who) VALUES(?,?,?,?,?)')
    const putMark = db.prepare('INSERT INTO marks(session,through,keep,sealed,turn) VALUES(?,?,?,?,?)')

    db.exec('BEGIN')
    for (const l of lines) putLine.run(l.text, l.session, l.seq, l.time, l.who)
    for (const m of marks) putMark.run(m.session, m.through, m.keep, m.sealed ? 1 : 0, m.turn)
    db.exec('COMMIT')
  })
}
