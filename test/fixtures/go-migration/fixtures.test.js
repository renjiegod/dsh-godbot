import assert from 'node:assert/strict'
import { cpSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import test from 'node:test'
import { fileURLToPath } from 'node:url'
import { constants, zstdCompressSync } from 'node:zlib'
import { sessionHeader, sha } from '../../../src/host/backup-files.js'
import { decryptSecrets, SecretsPassphraseError } from '../../../src/host/team-runtime/core/secrets-crypto.js'
import { readBoardOnly } from '../../../src/host/work-board.js'
import { FIXTURE_PROVIDERS, fixtureKey, originalCredentialParsers, parseCredentialsDocument } from './credentials.mjs'
import { generateAllFixtures } from './generate.mjs'
import { FIXTURE_PASSPHRASE, VERSIONS } from './helpers.mjs'
import { ALL_SESSION_EVENT_TYPES } from './sessions-builder.mjs'
import { verifyAllFixtures, verifyVersionFixture } from './verify.mjs'

const HERE = dirname(fileURLToPath(import.meta.url))

function copyToTemp(t, subpath = '') {
  const scratch = mkdtempSync(join(tmpdir(), 'godbot-go-mig-test-'))
  t.after(() => rmSync(scratch, { recursive: true, force: true }))
  if (subpath) {
    cpSync(join(HERE, subpath), join(scratch, subpath), { recursive: true })
    return join(scratch, subpath)
  }
  return scratch
}

function withPatchedMeta(versionDir, relPath, mutateFile) {
  mutateFile(join(versionDir, relPath))
  const metaPath = join(versionDir, 'fixture-meta.json')
  const meta = JSON.parse(readFileSync(metaPath, 'utf8'))
  const full = join(versionDir, relPath)
  if (!existsSync(full)) {
    meta.files = meta.files.filter(f => f.path !== relPath)
  } else {
    const buf = readFileSync(full)
    const entry = meta.files.find(f => f.path === relPath)
    if (entry) {
      entry.bytes = buf.length
      entry.sha256 = sha(buf)
    }
  }
  writeFileSync(metaPath, JSON.stringify(meta, null, 2) + '\n')
}

test('committed go-migration fixtures pass full provenance, schema, privacy, and cross-reference checks', () => {
  const summary = verifyAllFixtures(HERE)
  assert.deepEqual(Object.keys(summary).sort(), Object.keys(VERSIONS).sort())
  assert.equal(summary['v0.2.71'].eventTypeCount, ALL_SESSION_EVENT_TYPES.length)
})

test('fixture generator is byte-for-byte deterministic into an isolated directory', () => {
  const outDir = mkdtempSync(join(tmpdir(), 'godbot-go-mig-gen-'))
  try {
    const generated = generateAllFixtures({ outDir })
    const committed = JSON.parse(readFileSync(join(HERE, 'manifest.json'), 'utf8'))
    assert.deepEqual(generated, committed)
    const summary = verifyAllFixtures(outDir)
    assert.equal(summary['v0.2.71'].eventTypeCount, ALL_SESSION_EVENT_TYPES.length)
  } finally {
    rmSync(outDir, { recursive: true, force: true })
  }
})

test('local-scale.json captures strictly aggregate counts consistent with baseline telemetry', () => {
  const scale = JSON.parse(readFileSync(join(HERE, 'local-scale.json'), 'utf8'))
  assert.equal(scale.baseline.version, '0.2.71')
  assert.equal(scale.baseline.commit, VERSIONS['v0.2.71'].commit)
  assert.equal(scale.dshHome.sessions.totalFiles, scale.dshHome.sessions.godbotReferencedFiles + scale.dshHome.sessions.nonGodbotFiles)
  assert.equal(scale.dshHome.sessions.parseErrors, 0)
  assert.equal(Object.keys(scale.dshHome.sessions.eventTypeCounts).length, ALL_SESSION_EVENT_TYPES.length)
  assert.equal(Object.keys(scale.sqliteRowCounts.godbotSqlite.boardTables).length, 14) // populated/tracked tables
  assert.ok(scale.profile.teamFiles['execution.sqlite'].bytes > 300_000_000)
})

test('WAL checkpointing on copied v0.2.71 database preserves board readability without leaving dirty sidecars', (t) => {
  const vDir = copyToTemp(t, 'v0.2.71')
  const stateDir = join(vDir, 'dsh', 'godbot', 'web')
  const dbPath = join(stateDir, 'godbot.sqlite3')
  const db = new DatabaseSync(dbPath)
  try {
    db.exec('PRAGMA journal_mode = WAL;')
    db.prepare('INSERT INTO board_requests(id,fingerprint,number,outcome) VALUES(?,?,?,?)').run('wal-test', 'fp-wal', 3, 'ok')
    db.exec('PRAGMA wal_checkpoint(TRUNCATE); PRAGMA journal_mode = DELETE;')
  } finally {
    db.close()
  }
  const state = JSON.parse(readFileSync(join(stateDir, 'team-workspace', 'state.json'), 'utf8'))
  const view = readBoardOnly(stateDir, { state, botOf: id => state.bots[id], roomOf: id => state.rooms[id] }, 'board-view', {})
  assert.ok(view.columns.some(col => col.items.length > 0))
})

// --- Negative test cases ---

test('negative: missing referenced session log fails verification', (t) => {
  const vDir = copyToTemp(t, 'v0.2.71')
  const meta = JSON.parse(readFileSync(join(vDir, 'fixture-meta.json'), 'utf8'))
  const sessionRel = meta.files.find(f => f.path.includes('/sessions/') && f.path.endsWith('session.v4.jsonl.zstd') && !f.path.includes('unrelated')).path
  withPatchedMeta(vDir, sessionRel, p => rmSync(dirname(p), { recursive: true, force: true }))
  assert.throws(() => verifyVersionFixture(vDir, 'v0.2.71'), /missing referenced Godbot session log/)
})

test('negative: non-independent zstd header frame in session log fails relocateLog check', (t) => {
  const vDir = copyToTemp(t, 'v0.2.71')
  const meta = JSON.parse(readFileSync(join(vDir, 'fixture-meta.json'), 'utf8'))
  const sessionRel = meta.files.find(f => f.path.endsWith('session.v4.jsonl.zstd')).path
  withPatchedMeta(vDir, sessionRel, (p) => {
    const header = sessionHeader(p, true)
    // Put header + second line in the SAME single zstd frame (violates independent header frame invariant)
    const twoLines = Buffer.from(
      JSON.stringify(header) + '\n' +
      JSON.stringify({ type: 'permission/preset', seq: 0, time: header.createdAt + 10, data: { preset: 'workspace-write' } }) + '\n',
    )
    writeFileSync(p, zstdCompressSync(twoLines, { params: { [constants.ZSTD_c_checksumFlag]: 1 } }))
  })
  assert.throws(() => verifyVersionFixture(vDir, 'v0.2.71'), /no independent Zstandard header frame/i)
})

test('negative: tampered attachment bytes fail SHA-256 verification', (t) => {
  const vDir = copyToTemp(t, 'v0.1.0')
  const meta = JSON.parse(readFileSync(join(vDir, 'fixture-meta.json'), 'utf8'))
  const attRel = meta.files.find(f => f.path.startsWith('dsh/attachments/v1/')).path
  withPatchedMeta(vDir, attRel, (p) => {
    const buf = Buffer.from(readFileSync(p))
    buf[0] ^= 0xff
    writeFileSync(p, buf)
  })
  assert.throws(() => verifyVersionFixture(vDir, 'v0.1.0'), /attachment sha256 mismatch/)
})

test('negative: 0.1.0 fixture with unexpected board_cards table fails schema invariant', (t) => {
  const vDir = copyToTemp(t, 'v0.1.0')
  withPatchedMeta(vDir, 'dsh/godbot/web/godbot.sqlite3', (p) => {
    const db = new DatabaseSync(p)
    try {
      db.exec('CREATE TABLE board_cards (number INTEGER PRIMARY KEY)')
    } finally {
      db.close()
    }
  })
  assert.throws(() => verifyVersionFixture(vDir, 'v0.1.0'), /board_\* table count mismatch/)
})

test('negative: wrong passphrase on encrypted v0.2.70 secrets.json fails decryption', () => {
  const env = JSON.parse(readFileSync(join(HERE, 'v0.2.70', 'dsh', 'godbot', 'web', 'ds-bot', 'secrets.json'), 'utf8'))
  assert.throws(() => decryptSecrets(env, 'wrong-passphrase-value'), SecretsPassphraseError)
  const ok = decryptSecrets(env, FIXTURE_PASSPHRASE)
  assert.equal(ok.version, 1)
})

test('negative: mismatched phone.json identity deviceId fails verification', (t) => {
  const vDir = copyToTemp(t, 'v0.2.70')
  withPatchedMeta(vDir, 'dsh/godbot/web/ds-bot/phone.json', (p) => {
    const phone = JSON.parse(readFileSync(p, 'utf8'))
    phone.identity.deviceId = 'd-tampered-device-id'
    writeFileSync(p, JSON.stringify(phone, null, 2))
  })
  assert.throws(() => verifyVersionFixture(vDir, 'v0.2.70'), /phone host identity deviceId mismatch/)
})

test('negative: leaked personal path or API key pattern fails privacy guard', (t) => {
  const vDir = copyToTemp(t, 'v0.2.71')
  withPatchedMeta(vDir, 'dsh/godbot/web/team-workspace/memory/team/MEMORY.md', (p) => {
    writeFileSync(p, '# Team memory\n- Leaked path /Users/fixture-user/secret [leak · 12-01]\n')
  })
  assert.throws(() => verifyVersionFixture(vDir, 'v0.2.71'), /Privacy check failed/)
})

test('negative: unrecorded file modification fails fixture-meta SHA-256 check', (t) => {
  const vDir = copyToTemp(t, 'v0.2.71')
  const statePath = join(vDir, 'dsh', 'godbot', 'web', 'team-workspace', 'state.json')
  const state = JSON.parse(readFileSync(statePath, 'utf8'))
  state.revision += 1
  writeFileSync(statePath, JSON.stringify(state, null, 2))
  assert.throws(() => verifyVersionFixture(vDir, 'v0.2.71'), /file inventory or SHA-256 mismatch/)
})

// ---------------------------------------------------------------------------
// Credentials: each version's .credentials.yaml must be what its dsh reads. The
// equivalent parser always runs; every original dsh-credentials-local found (a
// global dsh install, or GODBOT_DSH_CREDENTIALS_LIBS) runs beside it and must agree.

const CREDENTIAL_TAGS = ['v0.1.0', 'v0.2.70', 'v0.2.71']
const parsers = async () => [{ version: 'equivalent', parse: parseCredentialsDocument }, ...await originalCredentialParsers()]

test('credentials: every version parses with each dsh parser and resolves its providers', async (t) => {
  const all = await parsers()
  t.diagnostic(`credential parsers: ${all.map(p => p.version).join(', ')}`)
  for (const tag of CREDENTIAL_TAGS) {
    const file = join(HERE, tag, 'dsh', '.credentials.yaml')
    const text = readFileSync(file, 'utf8')
    for (const { version, parse } of all) {
      const doc = parse(text, file)
      for (const { provider, ref } of FIXTURE_PROVIDERS) {
        assert.equal(doc.refs.get(ref), fixtureKey(provider, tag), `${tag} with ${version}: ${ref} → ${provider}`)
      }
      assert.deepEqual([...doc.records.keys()], ['client-connection/browser-session'], `${tag} with ${version}`)
      assert.deepEqual(doc.ignoredKeys, [], `${tag} with ${version}`)
    }
  }
})

const REJECTED_DOCUMENTS = {
  // The layout the first fixtures wrote: an object per ref. dsh reads strings only.
  'object refs': 'version: 1\nrecords: {}\nrefs:\n  DEEPSEEK_API_KEY:\n    source: env\n    env: FIXTURE_DEEPSEEK_KEY_SYNTHETIC\n',
  'pre-release flat layout': 'DEEPSEEK_API_KEY: synthetic-deepseek-key\n',
  'unknown version': 'version: 2\nrefs:\n  DEEPSEEK_API_KEY: synthetic-deepseek-key\n',
  'empty ref value': 'version: 1\nrefs:\n  DEEPSEEK_API_KEY: ""\n',
  'unaddressable ref name': 'version: 1\nrefs:\n  deepseek-key: synthetic-deepseek-key\n',
  'record key without scope': 'version: 1\nrecords:\n  browser-session:\n    kind: grant\n    payload: {}\n',
  'record of unknown kind': 'version: 1\nrecords:\n  client-connection/browser-session:\n    kind: token\n    payload: {}\n',
  'record with unknown field': 'version: 1\nrecords:\n  client-connection/browser-session:\n    kind: grant\n    payload: {}\n    expires: 1\n',
  'grant without payload': 'version: 1\nrecords:\n  client-connection/browser-session:\n    kind: grant\n',
  'duplicate ref': 'version: 1\nrefs:\n  DEEPSEEK_API_KEY: a\n  DEEPSEEK_API_KEY: b\n',
}

test('negative: credential documents dsh rejects are rejected by every parser', async () => {
  for (const { version, parse } of await parsers()) {
    for (const [name, text] of Object.entries(REJECTED_DOCUMENTS)) {
      assert.throws(() => parse(text, '/fixtures/credentials.yaml'), /credentials-local|credential (ref|key)/, `${version} accepted: ${name}`)
    }
  }
})

test('negative: a ref resolving to another provider, an unread ref or a short session secret fails verify', (t) => {
  const edits = {
    'swapped provider keys': text => text.replace('synthetic-fixture-openai-v0271-key', 'TMP').replace('synthetic-fixture-responses-v0271-key', 'synthetic-fixture-openai-v0271-key').replace('TMP', 'synthetic-fixture-responses-v0271-key'),
    'unread ref': text => `${text}  UNUSED_KEY: synthetic-unused-key\n`,
    'short session secret': text => text.replace(/secret: \S+/, 'secret: c2hvcnQ'),
  }
  const expected = {
    'swapped provider keys': /does not resolve to the fixture-openai key/,
    'unread ref': /credential refs no provider reads/,
    'short session secret': /browser session secret is not 32 bytes/,
  }
  for (const [name, edit] of Object.entries(edits)) {
    const vDir = copyToTemp(t, 'v0.2.71')
    withPatchedMeta(vDir, 'dsh/.credentials.yaml', (p) => writeFileSync(p, edit(readFileSync(p, 'utf8'))))
    assert.throws(() => verifyVersionFixture(vDir, 'v0.2.71'), expected[name], name)
  }
})
