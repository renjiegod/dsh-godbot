#!/usr/bin/env node
import assert from 'node:assert/strict'
import { existsSync, readFileSync, readdirSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import { fileURLToPath } from 'node:url'
import yaml from 'js-yaml'
import { collectAttachments, includeDescendants, logLines, logRelative, relocateLog, sessionHeader, sessionRefs, sha } from '../../../src/host/backup-files.js'
import { decryptSecrets, isEncryptedSecretsFile } from '../../../src/host/team-runtime/core/secrets-crypto.js'
import { foldCalls } from '../../../src/host/team-runtime/core/usage.js'
import { decryptPush, deviceIdFor, encryptPush, isPushKey } from '../../../src/host/team-runtime/mobile-link.js'
import { readBoardOnly } from '../../../src/host/work-board.js'
import { FIXTURE_PROVIDERS, fixtureBrowserSecret, fixtureKey, parseCredentialsDocument, providerRefs } from './credentials.mjs'
import { FIXTURE_PASSPHRASE, VERSIONS, walkFiles } from './helpers.mjs'
import { ALL_SESSION_EVENT_TYPES } from './sessions-builder.mjs'

const HERE = dirname(fileURLToPath(import.meta.url))
const FORBIDDEN_PATTERNS = [
  // Any home directory path: the fixtures only use /fixtures/godbot-migration/<tag>/….
  /\/(?:Users|home)\/[A-Za-z0-9._-]+/,
  /\bsk-[A-Za-z0-9]{16,}\b/,
  /\bghp_[A-Za-z0-9]{20,}\b/,
  /\bAIza[A-Za-z0-9_-]{20,}\b/,
]

const EXPECTED_BOARD_TABLES = [
  'board_artifact_versions',
  'board_cards',
  'board_comment_files',
  'board_comment_requests',
  'board_comment_routes',
  'board_comment_runs',
  'board_comments',
  'board_dirty',
  'board_requests',
  'board_retired_artifacts',
  'board_version',
  'board_work_bindings',
  'board_work_input_receipts',
  'board_work_log',
  'board_work_outbox',
  'board_work_turns',
]

const EXPECTED_STATE_KEYS_0271 = [
  'abandonedWorks', 'agents', 'botGoals', 'botInbox', 'bots', 'capabilities', 'closedCards', 'components',
  'computer', 'exchangeTurns', 'exchanges', 'im', 'localAgents', 'mainBotIds', 'mainRenamed',
  'mainRoleRenamed', 'prefs', 'privateArchives', 'questions', 'requests', 'revision', 'roomBatches',
  'rooms', 'scheduleCheckIns', 'secretRequests', 'sections', 'switching', 'version', 'views',
  'whaleStored', 'works', 'workspaceId',
]

function readJson(path) {
  return JSON.parse(readFileSync(path, 'utf8'))
}

function checkTextPrivacy(label, content) {
  for (const pattern of FORBIDDEN_PATTERNS) {
    if (pattern.test(content)) {
      throw new Error(`Privacy check failed in ${label}: matched ${pattern}`)
    }
  }
}

function scanPrivacy(rootDir) {
  const skipExt = new Set(['.png', '.sqlite', '.sqlite3', '.zstd'])
  for (const file of walkFiles(rootDir)) {
    const ext = file.path.slice(file.path.lastIndexOf('.'))
    if (skipExt.has(ext)) continue
    checkTextPrivacy(file.path, readFileSync(join(rootDir, file.path), 'utf8'))
  }
}

function verifySessionLogs(dshDir, state, workspaceJson, scheduleJson, meta) {
  const sessionsRoot = join(dshDir, 'sessions')
  assert.ok(existsSync(sessionsRoot), 'missing sessions root')

  const discovered = new Map()
  const eventTypes = new Set()
  const objects = new Map()

  for (const proj of readdirSync(sessionsRoot, { withFileTypes: true })) {
    if (!proj.isDirectory()) continue
    const pd = join(sessionsRoot, proj.name)
    for (const sess of readdirSync(pd, { withFileTypes: true })) {
      if (!sess.isDirectory()) continue
      const sd = join(pd, sess.name)
      const files = readdirSync(sd).filter(n => /^session\.v4\.jsonl(?:\.zstd)?$/.test(n))
      assert.equal(files.length, 1, `expected single v4 session file in ${sd}`)
      const filename = files[0]
      const fullPath = join(sd, filename)
      const compressed = filename.endsWith('.zstd')
      const raw = readFileSync(fullPath)
      const header = sessionHeader(fullPath, compressed)
      assert.equal(header.type, 'session')
      assert.equal(header.version, 4)
      assert.equal(header.id, sess.name)
      assert.equal(logRelative(header, filename), `${proj.name}/${sess.name}/${filename}`)

      const lines = logLines(raw, compressed)
      assert.equal(lines[0].id, sess.name)
      for (let i = 1; i < lines.length; i++) {
        assert.equal(lines[i].seq, i - 1, `expected contiguous seq in ${sess.name}`)
      }
      if (compressed) {
        // Confirm frame 1 is an independent checksummed header frame that relocateLog can rewrite.
        const relocated = relocateLog(raw, true, { ...header })
        assert.equal(logLines(relocated, true).length, lines.length)
      }
      for (const line of lines) {
        eventTypes.add(line.type)
        for (const pat of FORBIDDEN_PATTERNS) {
          if (pat.test(JSON.stringify(line))) throw new Error(`Privacy leak inside session ${sess.name}`)
        }
      }
      collectAttachments(lines, objects)
      discovered.set(sess.name, { header, lines, fullPath })
    }
  }

  const directRefs = sessionRefs(state)
  for (const box of Object.values(state.botInbox ?? {})) {
    if (box.args?.sessionId) directRefs.add(box.args.sessionId)
    if (box.conversation) directRefs.add(box.conversation)
  }
  for (const sid of Object.keys(state.localAgents?.sessions ?? {})) directRefs.add(sid)
  for (const task of Object.values(scheduleJson.tables?.tasks ?? {})) {
    const sid = task.target?.sessionId ?? task.sessionId
    if (sid) directRefs.add(sid)
  }

  const headers = [...discovered.values()].map(d => d.header)
  const allGodbotRefs = includeDescendants(new Set(directRefs), headers)
  for (const sid of allGodbotRefs) {
    assert.ok(discovered.has(sid), `missing referenced Godbot session log: ${sid}`)
  }

  const nonGodbot = [...discovered.keys()].filter(id => !allGodbotRefs.has(id))
  assert.equal(allGodbotRefs.size, meta.expectedCounts.godbotSessions, `${meta.tag} godbot session count mismatch`)
  assert.equal(nonGodbot.length, meta.expectedCounts.nonGodbotSessions, `${meta.tag} non-godbot session count mismatch`)

  return { discovered, eventTypes, objects, allGodbotRefs }
}

function verifyAttachments(dshDir, objects) {
  const root = join(dshDir, 'attachments', 'v1')
  for (const [relPath, expectedSha] of objects.entries()) {
    const full = join(root, relPath)
    assert.ok(existsSync(full), `missing attachment object: ${relPath}`)
    assert.equal(sha(readFileSync(full)), expectedSha, `attachment sha256 mismatch for ${relPath}`)
  }
}

function verifyPhoneAndComputer(teamDir, stateDir, versionTag) {
  const phone = readJson(join(teamDir, 'phone.json'))
  assert.equal(deviceIdFor(phone.identity.publicKey), phone.identity.deviceId, 'phone host identity deviceId mismatch')
  assert.ok(phone.devices.length >= 1, 'expected paired phone device fixture')
  for (const dev of phone.devices) {
    assert.equal(deviceIdFor(dev.identityKey), dev.deviceId, 'paired phone deviceId mismatch')
    const push = phone.pushKeys?.[dev.deviceId]
    assert.ok(push && isPushKey(push.key), 'missing or invalid pushKey for paired device')
    const sealed = encryptPush(push.key, phone.identity.deviceId, { v: 1, kind: 'message', title: 'Test', body: 'Ping', time: 1700000000 })
    const opened = decryptPush(push.key, phone.identity.deviceId, sealed)
    assert.equal(opened.body, 'Ping')
  }
  if (versionTag === 'v0.1.0') {
    assert.equal(phone.version, undefined, 'v0.1.0 phone.json should predate version 2')
    assert.equal(phone.server, undefined, 'v0.1.0 phone.json should predate explicit server URL')
    return
  }
  assert.equal(phone.version, 2)
  assert.ok(typeof phone.server === 'string' && phone.server.startsWith('wss://'))

  const cc = readJson(join(stateDir, 'computer-controller.json'))
  assert.equal(cc.version, 1)
  assert.equal(deviceIdFor(cc.identity.publicKey), cc.identity.deviceId, 'computer-controller identity mismatch')
  assert.ok(Array.isArray(cc.machines) && cc.machines.length >= 1)
}

function verifySecrets(teamDir, versionTag, passphrase) {
  const secretsRaw = readJson(join(teamDir, 'secrets.json'))
  if (versionTag === 'v0.2.70') {
    assert.ok(isEncryptedSecretsFile(secretsRaw), 'v0.2.70 secrets.json must be encrypted v2 envelope')
    const decrypted = decryptSecrets(secretsRaw, passphrase)
    assert.equal(decrypted.version, 1)
    assert.ok(decrypted.secrets.length >= 1)
    return
  }
  assert.equal(isEncryptedSecretsFile(secretsRaw), false)
  assert.equal(secretsRaw.version, 1)
  assert.ok(Array.isArray(secretsRaw.secrets) && secretsRaw.secrets.length >= 1)
}

function verifyDatabases(stateDir, teamDir, state, sessionsMap, versionTag, meta) {
  const godbotDb = new DatabaseSync(join(stateDir, 'godbot.sqlite3'), { readOnly: true })
  try {
    assert.equal(godbotDb.prepare('PRAGMA quick_check').get().quick_check, 'ok')
    const tables = new Set(godbotDb.prepare("SELECT name FROM sqlite_master WHERE type='table'").all().map(r => r.name))
    const boardTables = EXPECTED_BOARD_TABLES.filter(t => tables.has(t))
    assert.equal(boardTables.length, meta.expectedCounts.boardTables, `${versionTag} board_* table count mismatch`)

    if (versionTag === 'v0.1.0') {
      const teams = godbotDb.prepare("SELECT count(*) AS n FROM records WHERE collection='teams'").get().n
      const members = godbotDb.prepare("SELECT count(*) AS n FROM records WHERE collection='members'").get().n
      assert.equal(teams, meta.expectedCounts.legacyTeams)
      assert.equal(members, meta.expectedCounts.legacyMembers)
    } else {
      const legacyCount = godbotDb.prepare("SELECT count(*) AS n FROM records WHERE collection IN ('teams','members')").get().n
      assert.equal(legacyCount, 0, `${versionTag} must not retain 0.1.0 teams/members`)
      const triggers = godbotDb.prepare("SELECT name FROM sqlite_master WHERE type='trigger'").all().map(r => r.name).sort()
      assert.deepEqual(triggers, ['work_board_DELETE', 'work_board_INSERT', 'work_board_UPDATE'])
    }
  } finally {
    godbotDb.close()
  }

  // Exercise readBoardOnly directly on 0.2.x fixtures to confirm real host SQL compatibility
  if (versionTag !== 'v0.1.0') {
    const rtStub = { state, botOf: id => state.bots?.[id], roomOf: id => state.rooms?.[id] }
    const boardView = readBoardOnly(stateDir, rtStub, 'board-view', {})
    assert.ok(boardView.columns.some(col => col.items.length > 0), `${versionTag} readBoardOnly returned no visible cards`)
    const itemId = boardView.columns.flatMap(c => c.items).find(i => (i.comments ?? 0) > 0)?.id
    assert.ok(itemId, `${versionTag} expected card with discussion comments`)
    const item = readBoardOnly(stateDir, rtStub, 'board-item', { id: itemId })
    assert.equal(item.id, itemId)
    const disc = readBoardOnly(stateDir, rtStub, 'board-discussion', { id: itemId })
    assert.ok(disc.entries.length >= 1, `${versionTag} discussion entries missing`)
    const arts = readBoardOnly(stateDir, rtStub, 'board-artifacts', { id: itemId })
    assert.ok(arts.artifacts[0]?.versions.length >= 2, `${versionTag} artifact versions missing`)
    const firstVer = arts.artifacts[0].versions[0]
    const filePayload = readBoardOnly(stateDir, rtStub, 'board-comment-file', { id: itemId, commentId: firstVer.commentId, fileId: firstVer.id })
    assert.ok(Buffer.from(filePayload.bytes, 'base64').length > 0, `${versionTag} artifact file bytes empty`)
  }

  // Verify usage.sqlite
  const usageDb = new DatabaseSync(join(teamDir, 'usage.sqlite'), { readOnly: true })
  try {
    assert.equal(usageDb.prepare('PRAGMA quick_check').get().quick_check, 'ok')
    const uv = usageDb.prepare('PRAGMA user_version').get().user_version
    assert.equal(uv, meta.expectedCounts.usageUserVersion)
    const markCols = usageDb.prepare('PRAGMA table_info(marks)').all().map(c => c.name)
    if (uv === 2) assert.ok(!markCols.includes('listed'), 'v2 usage marks must omit listed column')
    else assert.ok(markCols.includes('listed'), 'v3 usage marks must include listed column')

    // Confirm stored folded calls match foldCalls(session.events)
    const calls = usageDb.prepare('SELECT key, session, input, output FROM calls WHERE live=0').all()
    for (const [sid, sess] of sessionsMap.entries()) {
      const folded = foldCalls(sess.lines)
      for (const row of folded.rows) {
        const stored = calls.find(c => c.session === sid && c.key === `${sid}:${row.key}`)
        if (stored) {
          assert.equal(stored.input, row.input)
          assert.equal(stored.output, row.output)
        }
      }
    }
  } finally {
    usageDb.close()
  }

  if (versionTag !== 'v0.1.0') {
    const execDb = new DatabaseSync(join(teamDir, 'execution.sqlite'), { readOnly: true })
    try {
      assert.equal(execDb.prepare('PRAGMA quick_check').get().quick_check, 'ok')
      const turnParts = execDb.prepare('SELECT DISTINCT part FROM execution_turns').all().map(r => r.part)
      assert.ok(turnParts.length >= 1)
      for (const p of turnParts) assert.ok(sessionsMap.has(p), `execution_turns part ${p} missing session`)
    } finally {
      execDb.close()
    }

    const idxDb = new DatabaseSync(join(teamDir, 'chat-index.sqlite'), { readOnly: true })
    try {
      assert.equal(idxDb.prepare('PRAGMA user_version').get().user_version, 3)
      const hits = idxDb.prepare('SELECT session, text FROM lines WHERE lines MATCH ?').all('"synthetic"')
      assert.ok(hits.length >= 1, `${versionTag} FTS5 chat-index MATCH returned 0 rows`)
    } finally {
      idxDb.close()
    }
  }
}

export function verifyVersionFixture(versionDir, expectedTag) {
  const meta = readJson(join(versionDir, 'fixture-meta.json'))
  const spec = VERSIONS[expectedTag]
  assert.ok(spec, `Unknown expected version tag: ${expectedTag}`)
  assert.equal(meta.version, spec.version)
  assert.equal(meta.commit, spec.commit)
  assert.equal(meta.buildId, spec.buildId)
  assert.equal(meta.repo, spec.repo)
  assert.equal(meta.teamDirectory, spec.teamDirName)

  // Verify exact file inventory & SHA-256 digests
  const diskFiles = walkFiles(versionDir).filter(f => f.path !== 'fixture-meta.json')
  assert.deepEqual(
    diskFiles.map(f => ({ path: f.path, bytes: f.bytes, sha256: f.sha256 })),
    meta.files,
    `${expectedTag} file inventory or SHA-256 mismatch`,
  )

  scanPrivacy(versionDir)

  const dshDir = join(versionDir, meta.dsh)
  const homeDir = join(versionDir, meta.home)
  const stateDir = join(dshDir, 'godbot', 'web')
  const teamDir = join(stateDir, meta.teamDirectory)

  assert.ok(existsSync(teamDir), `missing team directory ${teamDir}`)
  const oppositeTeamDir = meta.teamDirectory === 'ds-bot' ? 'team-workspace' : 'ds-bot'
  assert.equal(existsSync(join(stateDir, oppositeTeamDir)), false, `unexpected sibling dir ${oppositeTeamDir}`)

  const pkg = readJson(join(dshDir, 'profiles', 'web', 'node_modules', 'dsh-godbot', 'package.json'))
  assert.equal(pkg.version, spec.version)
  assert.ok(pkg.repository.url.includes(spec.repo.replace('https://', '')))

  const cordis = yaml.load(readFileSync(join(dshDir, 'profiles', 'web', 'cordis.patch.yml'), 'utf8'))
  assert.ok(Array.isArray(cordis))
  for (const reqPlugin of ['llm-deepseek', 'llm-pi-ai', 'agent-default-model', 'permission', 'approval', 'sandbox-policy']) {
    assert.ok(cordis.some(e => e.id === reqPlugin), `cordis.patch.yml missing ${reqPlugin}`)
  }
  // The credentials document as dsh-credentials-local reads it, and each configured
  // provider's ref resolving to that provider's synthetic key.
  const credentialsPath = join(dshDir, '.credentials.yaml')
  const creds = parseCredentialsDocument(readFileSync(credentialsPath, 'utf8'), credentialsPath)
  assert.deepEqual(creds.ignoredKeys, [])
  const providers = providerRefs(cordis)
  assert.deepEqual(providers.map(({ provider, ref }) => [provider, ref]), FIXTURE_PROVIDERS.map(({ provider, ref }) => [provider, ref]), 'cordis.patch.yml providers and their credential refs')
  for (const { provider, ref } of providers) {
    assert.equal(creds.refs.get(ref), fixtureKey(provider, expectedTag), `credential ref ${ref} does not resolve to the ${provider} key`)
  }
  assert.deepEqual([...creds.refs.keys()].sort(), providers.map(({ ref }) => ref).sort(), 'credential refs no provider reads')
  const session = creds.records.get('client-connection/browser-session')
  assert.equal(session?.kind, 'grant')
  assert.equal(session.payload.version, 1)
  assert.equal(Buffer.from(session.payload.secret, 'base64url').length, 32, 'browser session secret is not 32 bytes')
  assert.equal(session.payload.secret, fixtureBrowserSecret(expectedTag))

  const state = readJson(join(teamDir, 'state.json'))
  assert.equal(state.version, 1)
  if (expectedTag === 'v0.1.0') {
    assert.equal(typeof state.mainBotId, 'string')
    assert.equal(state.mainBotIds, undefined)
    assert.equal(state.whaleStored, undefined)
    assert.equal(state.prefs?.theme, 'grok')
    assert.ok(Object.values(state.bots).some(b => b.lab))
    assert.ok(Object.values(state.rooms).some(r => r.mode === undefined && r.admin === undefined))
    assert.ok(existsSync(join(teamDir, 'group-logs')))
    assert.ok(existsSync(join(teamDir, 'group-lines')))
  } else {
    assert.ok(Array.isArray(state.mainBotIds) && state.mainBotIds.length >= 1)
    assert.equal(state.whaleStored, true)
    if (expectedTag === 'v0.2.71') {
      for (const k of EXPECTED_STATE_KEYS_0271) {
        assert.ok(Object.hasOwn(state, k), `v0.2.71 state.json missing top-level key ${k}`)
      }
      for (const work of Object.values(state.works ?? {})) {
        for (const res of work.results ?? []) {
          if (res.file) {
            const p = join(teamDir, 'handoff-results', res.file)
            assert.ok(existsSync(p), `missing handoff-result ${res.file}`)
            assert.equal(readFileSync(p, 'utf8').length, res.length)
          }
        }
      }
      assert.ok(existsSync(join(teamDir, 'side')))
      assert.ok(existsSync(join(teamDir, 'btw')))
      assert.ok(existsSync(join(teamDir, 'avatars', 'index.json')))
      assert.ok(existsSync(join(teamDir, 'skills', 'bots')))
      assert.ok(existsSync(join(teamDir, 'ocr.json')))
      assert.ok(existsSync(join(teamDir, 'im', 'connections.json')))
    }
    const sbDir = join(homeDir, '.local', 'share', 'dsh-godbot', 'sandbox-accounts')
    assert.ok(existsSync(sbDir) && readdirSync(sbDir).some(f => f.endsWith('.json')))
  }

  const workspaceJson = readJson(join(dshDir, 'storages', 'workspace.json'))
  const scheduleJson = readJson(join(dshDir, 'storages', 'schedule.json'))
  const { discovered, eventTypes, objects } = verifySessionLogs(dshDir, state, workspaceJson, scheduleJson, meta)

  // Collect attachments from state, sqlite records, and ledger as backup-files.js does
  collectAttachments(state, objects)
  const gdb = new DatabaseSync(join(stateDir, 'godbot.sqlite3'), { readOnly: true })
  try {
    for (const r of gdb.prepare('SELECT data FROM records').all()) collectAttachments(JSON.parse(r.data), objects)
  } finally {
    gdb.close()
  }
  const ledgerDir = join(teamDir, 'ledger')
  if (existsSync(ledgerDir)) {
    for (const f of readdirSync(ledgerDir).filter(n => n.endsWith('.jsonl'))) {
      for (const line of readFileSync(join(ledgerDir, f), 'utf8').trim().split('\n').filter(Boolean)) {
        collectAttachments(JSON.parse(line), objects)
      }
    }
  }
  verifyAttachments(dshDir, objects)

  if (expectedTag === 'v0.2.71') {
    const missingTypes = ALL_SESSION_EVENT_TYPES.filter(t => !eventTypes.has(t))
    assert.deepEqual(missingTypes, [], `v0.2.71 missing session event types: ${missingTypes.join(', ')}`)
  }

  verifyPhoneAndComputer(teamDir, stateDir, expectedTag)
  verifySecrets(teamDir, expectedTag, expectedTag === 'v0.2.70' ? FIXTURE_PASSPHRASE : null)
  verifyDatabases(stateDir, teamDir, state, discovered, expectedTag, meta)

  return { meta, discoveredCount: discovered.size, eventTypeCount: eventTypes.size, attachmentCount: objects.size }
}

export function verifyAllFixtures(rootDir = HERE) {
  const manifest = readJson(join(rootDir, 'manifest.json'))
  assert.equal(manifest.baseline.version, '0.2.71')
  assert.equal(manifest.baseline.commit, VERSIONS['v0.2.71'].commit)
  if (manifest.localScaleFile) {
    const lsPath = join(rootDir, manifest.localScaleFile)
    const rawScale = readFileSync(lsPath, 'utf8')
    assert.equal(sha(Buffer.from(rawScale, 'utf8')), manifest.localScaleSha256, 'local-scale.json sha256 mismatch')
    checkTextPrivacy(manifest.localScaleFile, rawScale)
  }
  const summary = {}
  for (const tag of Object.keys(VERSIONS)) {
    const entry = manifest.versions[tag]
    assert.ok(entry, `manifest missing ${tag}`)
    assert.equal(sha(readFileSync(join(rootDir, entry.metaFile))), entry.metaSha256, `${tag} fixture-meta.json sha256 mismatch`)
    summary[tag] = verifyVersionFixture(join(rootDir, tag), tag)
  }
  return summary
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const dir = process.argv[2] ? resolve(process.argv[2]) : HERE
  const summary = verifyAllFixtures(dir)
  console.log(JSON.stringify({ ok: true, dir, summary }, null, 2))
}
