#!/usr/bin/env node
import { existsSync, mkdirSync, readFileSync, rmSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { parseArgs } from 'node:util'
import { sha } from '../../../src/host/backup-files.js'
import { buildChatIndexSqlite, buildExecutionSqlite, buildGodbotSqlite010, buildGodbotSqlite02x, buildUsageSqlite } from './db-builder.mjs'
import {
  FIXTURE_PASSPHRASE,
  VERSIONS,
  deterministicKeyPair,
  deterministicPushKey,
  deterministicSecretsEnvelope,
  deterministicToken,
  deterministicUuid,
  walkFiles,
  writeBytes,
  writeJson,
  writeText,
} from './helpers.mjs'
import { buildBasicSession, buildFullCoverageSession, writeBuiltSession } from './sessions-builder.mjs'

const HERE = dirname(fileURLToPath(import.meta.url))

// Minimal 1x1 PNG (valid signature & IHDR/IDAT/IEND) for deterministic avatar/image fixtures.
const TINY_PNG = Buffer.from(
  '89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000a49444154789c63000100000500010d0a2db40000000049454e44ae426082',
  'hex',
)

function writeSharedProfileFiles(dshDir, versionTag, spec) {
  const synthBase = `/fixtures/godbot-migration/${versionTag}`
  writeJson(join(dshDir, 'profiles', 'web', 'package.json'), {
    name: 'dsh-profile-web',
    private: true,
    dependencies: { 'dsh-godbot': spec.version },
  })
  writeJson(join(dshDir, 'profiles', 'web', 'node_modules', 'dsh-godbot', 'package.json'), {
    name: 'dsh-godbot',
    version: spec.version,
    repository: { type: 'git', url: `git+${spec.repo}.git` },
    engines: { node: '>=24.9', dsh: spec.enginesDsh },
  })
  writeText(
    join(dshDir, 'profiles', 'web', 'cordis.patch.yml'),
    [
      '- id: ui-settings-general',
      '  name: "@deepseek-ai/dsh-client-ui-settings-general"',
      '  config:',
      '    welcomeNoticeVersion: 2',
      '- id: llm-deepseek',
      '  name: "@deepseek-ai/dsh-llm-deepseek-api-key"',
      '  config:',
      '    baseURL: http://127.0.0.1:4100/deepseek',
      '    models:',
      '      - id: deepseek-chat',
      '        name: deepseek-v4.1-flash',
      '        contextWindow: 128000',
      '        inputModalities:',
      '          - text',
      '          - image',
      '- id: agent-default-model',
      '  name: "@deepseek-ai/dsh-agent-default-model"',
      '  config:',
      '    provider: deepseek-official',
      '    model: deepseek-chat',
      '    reasoningEffort: medium',
      '- id: ui-theme',
      '  name: "@deepseek-ai/dsh-client-ui-theme"',
      '  config:',
      '    preference: system',
      '- id: sandbox-policy',
      '  name: "@deepseek-ai/dsh-sandbox-policy"',
      '  config:',
      '    mode: workspace-write',
      `    workspaceRoot: ${synthBase}/workspace`,
      '- id: approval',
      '  name: "@deepseek-ai/dsh-user-approval"',
      '  config:',
      '    policy: on-request',
      '- id: permission',
      '  name: "@deepseek-ai/dsh-permission-presets"',
      '  config:',
      '    defaultPreset: workspace-write',
      '    presets:',
      '      read-only:',
      '        sandbox: read-only',
      '        approval: on-request',
      '      workspace-write:',
      '        sandbox: workspace-write',
      '        approval: on-request',
      '      danger-full-access:',
      '        sandbox: danger-full-access',
      '        approval: never',
      '- id: llm-pi-ai',
      '  name: "@deepseek-ai/dsh-llm-pi-ai"',
      '  config:',
      '    providers:',
      '      fixture-openai:',
      '        displayName: Fixture OpenAI',
      '        apiKeyEnv: FIXTURE_OPENAI_KEY',
      '        api: openai-completions',
      '        baseURL: http://127.0.0.1:4100/v1',
      '        models:',
      '          - id: gpt-fixture',
      '            name: gpt-fixture',
      '            contextWindow: 128000',
      '            input:',
      '              - text',
      '              - image',
      '      fixture-responses:',
      '        displayName: Fixture Responses',
      '        apiKeyEnv: FIXTURE_RESPONSES_KEY',
      '        api: openai-responses',
      '        baseURL: http://127.0.0.1:4100/v1',
      '        models:',
      '          - id: gpt-resp-fixture',
      '            name: gpt-resp-fixture',
      '            contextWindow: 200000',
      '            reasoningEfforts:',
      '              off: none',
      '              medium: medium',
      '              high: high',
      '            input:',
      '              - text',
      '              - image',
      '- id: agent-preset-registry',
      '  name: "@deepseek-ai/dsh-agent-preset-registry"',
      '  config:',
      '    default: default',
      '    selectedDefault: default',
      '- insert:',
      '    - id: godbot',
      '      name: dsh-godbot',
      '',
    ].join('\n'),
  )
  writeText(
    join(dshDir, '.credentials.yaml'),
    [
      'version: 1',
      'records: {}',
      'refs:',
      '  DEEPSEEK_API_KEY:',
      '    source: env',
      '    env: FIXTURE_DEEPSEEK_KEY_SYNTHETIC',
      '  FIXTURE_OPENAI_KEY:',
      '    source: env',
      '    env: FIXTURE_OPENAI_KEY_SYNTHETIC',
      '  FIXTURE_RESPONSES_KEY:',
      '    source: env',
      '    env: FIXTURE_RESPONSES_KEY_SYNTHETIC',
      '',
    ].join('\n'),
  )
}

function writeAttachmentFile(dshDir, { mediaType = null, name, bytes }) {
  const buf = Buffer.isBuffer(bytes) ? bytes : Buffer.from(bytes, 'utf8')
  const digest = sha(buf)
  const bucket = digest.slice(0, 2)
  const root = join(dshDir, 'attachments', 'v1')
  if (mediaType) {
    writeBytes(join(root, 'objects', bucket, digest), buf)
    return { attachmentId: `sha256:${digest}`, mediaType, name, bytes: buf.length }
  }
  writeBytes(join(root, 'file-objects', bucket, digest), buf)
  writeBytes(join(root, 'files', bucket, digest, name), buf)
  return { attachmentId: `sha256:${digest}`, name, bytes: buf.length }
}

function build010Fixture(rootDir) {
  const versionTag = 'v0.1.0'
  const spec = VERSIONS[versionTag]
  const dshDir = join(rootDir, 'dsh')
  const homeDir = join(rootDir, 'home')
  const stateDir = join(dshDir, 'godbot', 'web')
  const teamDir = join(stateDir, spec.teamDirName)
  const base = spec.baseTime
  const synthBase = `/fixtures/godbot-migration/${versionTag}`
  const teamWs = `${synthBase}/workspaces/legacy-team`
  const workerWs = `${synthBase}/workspaces/worker`
  const privWs = `${synthBase}/workspaces/private-bot`

  writeSharedProfileFiles(dshDir, versionTag, spec)

  const botMainId = `session-${deterministicUuid('010:bot-main')}`
  const botMainPart0 = `session-${deterministicUuid('010:bot-main-p0')}`
  const botWorkerId = `session-${deterministicUuid('010:bot-worker')}`
  const botPrivId = `session-${deterministicUuid('010:bot-priv')}`
  const roomId = `session-${deterministicUuid('010:room')}`
  const roomMainSess = `session-${deterministicUuid('010:room-main')}`
  const roomWorkerSess = `session-${deterministicUuid('010:room-worker')}`
  const subChildSess = `session-${deterministicUuid('010:subchild')}`
  const unrelatedSess = `session-${deterministicUuid('010:unrelated')}`

  const attImg = writeAttachmentFile(dshDir, { mediaType: 'image/png', name: '010-proof.png', bytes: TINY_PNG })
  const longText = '010-legacy-inline-text '.repeat(110).trim() // > 2000 chars (TEXT_KEPT)

  const hostIdentity = deterministicKeyPair('010:phone:host')
  const phoneDevice = deterministicKeyPair('010:phone:device')
  const pushKey = deterministicPushKey('010:phone:push')

  // Legacy 0.1.0 state.json: singular mainBotId, no whaleStored, legacy theme/color, inline long exchanges & room log, no capabilities.
  const state = {
    version: 1,
    workspaceId: deterministicUuid('010:workspace'),
    mainBotId: botMainId,
    revision: 42,
    prefs: { theme: 'grok' },
    closedViews: { legacy: true },
    btwCards: { legacy: [] },
    bots: {
      [botMainId]: {
        id: botMainId,
        name: 'Chief',
        role: 'Main coordinator',
        color: 'kimi',
        model: 'deepseek-official/deepseek-chat',
        lab: 'legacy-lab',
        sessionId: botMainId,
        openParts: [{ sessionId: botMainPart0, segments: [], startedAt: base - 50000 }],
        segments: [{ sessionId: botMainPart0, endedAt: base - 10000, tokens: 1200 }],
        createdAt: base - 60000,
      },
      [botWorkerId]: {
        id: botWorkerId,
        name: 'Builder',
        role: 'Worker bot',
        color: 'blue',
        model: 'local-codex-cli/default',
        sessionId: botWorkerId,
        workDir: workerWs,
        createdAt: base - 40000,
      },
      [botPrivId]: {
        id: botPrivId,
        name: 'PrivateNote',
        role: 'Private assistant',
        color: 'violet',
        private: true,
        model: 'deepseek-official/deepseek-chat',
        sessionId: botPrivId,
        workDir: privWs,
        createdAt: base - 30000,
      },
    },
    rooms: {
      [roomId]: {
        id: roomId,
        name: 'Legacy Team Room',
        members: [botMainId, botWorkerId],
        // Intentionally omit mode & admin (0.1.0 pre-group-settings format)
        botRounds: 3,
        lateRounds: 1,
        relays: 2,
        seq: 2,
        log: [
          { who: 'user', text: 'Kick off legacy sync', seq: 1, time: base - 5000 },
          { who: 'Chief', botId: botMainId, text: longText, seq: 2, time: base - 4000 },
        ],
        sessions: {
          [botMainId]: roomMainSess,
          [botWorkerId]: roomWorkerSess,
        },
        createdAt: base - 25000,
      },
    },
    exchanges: [
      {
        id: deterministicUuid('010:ex-1'),
        from: botMainId,
        to: botWorkerId,
        role: 'request',
        text: longText,
        time: base - 3500,
      },
    ],
  }
  writeJson(join(teamDir, 'state.json'), state)

  // Legacy 0.1.0 group-logs & group-lines (pre-ledger)
  writeText(
    join(teamDir, 'group-logs', `${roomId}.jsonl`),
    [
      JSON.stringify({ who: 'user', text: 'Kick off legacy sync', seq: 1, time: base - 5000 }),
      JSON.stringify({ who: 'Chief', botId: botMainId, text: longText, seq: 2, time: base - 4000 }),
    ].join('\n') + '\n',
  )
  writeText(join(teamDir, 'group-lines', roomId, '2.txt'), longText)

  // Legacy phone.json v1 (omits version & server)
  writeJson(join(teamDir, 'phone.json'), {
    identity: { deviceId: hostIdentity.deviceId, publicKey: hostIdentity.publicKey, privateKey: hostIdentity.privateKey },
    accessToken: deterministicToken('010:phone:access'),
    devices: [{ deviceId: phoneDevice.deviceId, identityKey: phoneDevice.publicKey, name: 'Fixture Android 010', pairedAt: base - 20000 }],
    pushKeys: { [phoneDevice.deviceId]: { key: pushKey, at: base - 19000 } },
  })

  // Plaintext v1 secrets.json
  writeJson(join(teamDir, 'secrets.json'), {
    version: 1,
    secrets: [{
      name: 'SYNTH_010_TOKEN',
      value: 'fixture-010-not-a-secret-value',
      purpose: 'Fixture 0.1.0 plaintext secret check',
      scope: 'all',
      requestedBy: botMainId,
      createdAt: base - 15000,
      updatedAt: base - 15000,
    }],
  })

  // Memory files
  writeText(join(teamDir, 'memory', 'team', 'MEMORY.md'), '# Team memory\n- Baseline 0.1.0 synthetic fixture fact [a010 · 11-20]\n')
  writeText(join(teamDir, 'memory', 'bots', botMainId, 'MEMORY.md'), '# Memory\n- Chief synthetic note [b010 · 11-20]\n')
  writeText(join(teamDir, 'memory', 'bots', botPrivId, 'MEMORY.md'), '# Memory\n- Private synthetic note [p010 · 11-20]\n')

  // 0.1.0 two-roster godbot.sqlite3 (NO board_* tables!)
  const legTeamId = deterministicUuid('010:legacy-team')
  const legDshId = deterministicUuid('010:legacy-member-dsh')
  const legCodexId = deterministicUuid('010:legacy-member-codex')
  const legTurnId = deterministicUuid('010:legacy-turn')
  const legCmdId = deterministicUuid('010:legacy-cmd')
  const legTaskId = deterministicUuid('010:legacy-task')
  const legMsgId = deterministicUuid('010:legacy-msg')
  const legIntId = deterministicUuid('010:legacy-int')
  const legEvtId = deterministicUuid('010:legacy-evt')

  buildGodbotSqlite010(join(stateDir, 'godbot.sqlite3'), [
    ['teams', { id: legTeamId, name: 'Retired 010 Team', cwd: teamWs, stopped: false, leadId: legDshId }],
    ['members', { id: legDshId, teamId: legTeamId, name: 'Legacy DSH', role: 'Coordinator', memory: '', kind: 'dsh', cwd: teamWs, workspaceMode: 'shared', nativeId: null, activeTurnId: null, status: 'idle' }],
    ['members', { id: legCodexId, teamId: legTeamId, name: 'Legacy Codex', role: 'Coder', memory: '', kind: 'codex', cwd: teamWs, workspaceMode: 'shared', nativeId: 'codex-thread-010', activeTurnId: null, status: 'idle' }],
    ['turns', { id: legTurnId, teamId: legTeamId, memberId: legDshId, status: 'completed', startedAt: new Date(base - 8000).toISOString(), endedAt: new Date(base - 7000).toISOString() }],
    ['commands', { id: legCmdId, teamId: legTeamId, memberId: legDshId, turnId: legTurnId, status: 'completed' }],
    ['events', { id: legEvtId, teamId: legTeamId, memberId: legDshId, turnId: legTurnId, type: 'text', text: 'Legacy 0.1.0 event' }],
    ['tasks', { id: legTaskId, teamId: legTeamId, ownerId: legDshId, title: 'Old board task', criteria: 'Report a receipt', status: 'reported', evidence: 'ok' }],
    ['messages', { id: legMsgId, teamId: legTeamId, from: 'user', to: [legDshId], taskId: legTaskId, text: 'Run legacy task' }],
    ['interactions', { id: legIntId, teamId: legTeamId, memberId: legDshId, status: 'answered', decision: 'answered', answer: { q1: 'yes' } }],
  ])

  // Sessions
  const sessions = [
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botMainId, cwd: `${synthBase}/team-workspace`, createdAt: base - 20000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Start 0.1.0 fixture chat', assistantText: 'Ready in 0.1.0.', attachmentRef: attImg,
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botMainPart0, cwd: `${synthBase}/team-workspace`, createdAt: base - 50000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Older 0.1.0 part', assistantText: 'Archived part 0.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: subChildSess, cwd: `${synthBase}/team-workspace`, createdAt: base - 15000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Subagent task 0.1.0', assistantText: 'Subagent complete.', parentSession: botMainId, inheritedSeed: true,
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botWorkerId, cwd: workerWs, createdAt: base - 40000,
      provider: 'local-codex-cli', model: 'default',
      userText: 'Build step 0.1.0', assistantText: 'Built.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botPrivId, cwd: privWs, createdAt: base - 30000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Private synthetic note', assistantText: 'Saved privately.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomId, cwd: `${synthBase}/team-workspace`, createdAt: base - 25000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Room init', assistantText: 'Room ready.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomMainSess, cwd: `${synthBase}/team-workspace`, createdAt: base - 24000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Room turn Chief', assistantText: 'Chief reply in room.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomWorkerSess, cwd: workerWs, createdAt: base - 23000,
      provider: 'local-codex-cli', model: 'default',
      userText: 'Room turn Builder', assistantText: 'Builder reply in room.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: unrelatedSess, cwd: `${synthBase}/unrelated`, createdAt: base - 10000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Plain DSH session outside Godbot', assistantText: 'Unrelated session.',
    })),
  ]

  // usage.sqlite v2 (marks without `listed` column)
  buildUsageSqlite(join(teamDir, 'usage.sqlite'), {
    userVersion: 2,
    sessions: sessions.slice(0, 8).map(s => ({ ...s, sealed: s.header.id === botMainPart0 })),
    owners: [
      { session: botMainId, owner: botMainId, name: 'Chief' },
      { session: botWorkerId, owner: botWorkerId, name: 'Builder' },
      { session: roomMainSess, owner: botMainId, name: 'Chief' },
    ],
    kinds: [
      { session: botMainId, kind: 'chat' },
      { session: roomMainSess, kind: 'group' },
    ],
  })

  writeJson(join(dshDir, 'storages', 'workspace.json'), {
    unit: { name: 'workspace', version: 2 },
    global: {
      initialized: true,
      defaultWorkspaceId: 'ws-010',
      workspaceIds: ['ws-010'],
      archivedSessionIds: [botMainPart0, unrelatedSess],
      pinnedSessionIds: [],
    },
    tables: {
      workspaces: {
        'ws-010': {
          path: `${synthBase}/team-workspace`,
          title: '0.1.0 Fixture Workspace',
          sessionIds: [botMainId, botMainPart0, roomId],
          createdAt: new Date(base - 60000).toISOString(),
          updatedAt: new Date(base).toISOString(),
        },
      },
    },
  })

  writeJson(join(dshDir, 'storages', 'schedule.json'), {
    unit: { name: 'schedule', version: 2 },
    global: {},
    tables: {
      tasks: {
        'sched-010-ended': {
          record: { id: 'sched-010-ended', kind: 'once', title: '0.1.0 check', prompt: 'Check status', scheduledAt: new Date(base - 10000).toISOString() },
          involvedSessionIds: [botMainId],
          status: 'ended',
          createdAt: new Date(base - 20000).toISOString(),
          updatedAt: new Date(base - 9000).toISOString(),
          target: { kind: 'session', sessionId: botMainId },
        },
      },
    },
  })

  // Keep workspace dir placeholder inside home for completeness
  writeText(join(homeDir, '.keep'), '')
  writeText(join(teamDir, 'workspace', 'README.md'), '# 0.1.0 Synthetic Workspace\n')

  return buildVersionMeta(rootDir, versionTag, spec, {
    dsh: 'dsh',
    home: 'home',
    teamDirectory: spec.teamDirName,
    passphrase: null,
    expectedCounts: { bots: 3, rooms: 1, legacyTeams: 1, legacyMembers: 2, godbotSessions: 8, nonGodbotSessions: 1, boardTables: 0, usageUserVersion: 2 },
  })
}

function build0270Fixture(rootDir) {
  const versionTag = 'v0.2.70'
  const spec = VERSIONS[versionTag]
  const dshDir = join(rootDir, 'dsh')
  const homeDir = join(rootDir, 'home')
  const stateDir = join(dshDir, 'godbot', 'web')
  const teamDir = join(stateDir, spec.teamDirName) // ds-bot (upgraded 0.2.70 profile)
  const base = spec.baseTime
  const synthBase = `/fixtures/godbot-migration/${versionTag}`
  const wsMain = `${synthBase}/workspaces/main`
  const wsCoder = `${synthBase}/workspaces/coder`

  writeSharedProfileFiles(dshDir, versionTag, spec)

  const botMainId = `session-${deterministicUuid('0270:bot-main')}`
  const botCoderId = `session-${deterministicUuid('0270:bot-coder')}`
  const botSandboxId = `session-${deterministicUuid('0270:bot-sandbox')}`
  const roomId = `session-${deterministicUuid('0270:room')}`
  const roomMainSess = `session-${deterministicUuid('0270:room-main')}`
  const roomCoderSess = `session-${deterministicUuid('0270:room-coder')}`
  const unrelatedSess = `session-${deterministicUuid('0270:unrelated')}`

  const attFile = writeAttachmentFile(dshDir, { mediaType: null, name: 'upgrade-proof.txt', bytes: Buffer.from('v0.2.70 synthetic attachment proof') })

  const hostIdentity = deterministicKeyPair('0270:phone:host')
  const phoneDevice = deterministicKeyPair('0270:phone:device')
  const pushKey = deterministicPushKey('0270:phone:push')
  const computerIdentity = deterministicKeyPair('0270:computer:controller')
  const machineHost = deterministicKeyPair('0270:computer:machine')

  const state = {
    version: 1,
    workspaceId: deterministicUuid('0270:workspace'),
    mainBotIds: [botMainId],
    whaleStored: true,
    revision: 1204,
    prefs: { theme: 'system' },
    computer: { enabled: true },
    sections: [{ id: 'sec-0270', name: 'Core Team', description: 'Upgraded 0.2.70 section' }],
    capabilities: { items: {} },
    privateArchives: [],
    agents: {},
    bots: {
      [botMainId]: {
        id: botMainId,
        name: 'Lead',
        role: 'Main coordinator',
        color: 'cyan',
        avatar: { shape: 'godbot' },
        model: 'deepseek-official/deepseek-chat',
        appliedModel: 'deepseek-official/deepseek-chat',
        effort: 'medium',
        sessionId: botMainId,
        openParts: [],
        segments: [],
        createdAt: base - 100000,
      },
      [botCoderId]: {
        id: botCoderId,
        name: 'CodexWorker',
        role: 'Engineering bot',
        color: 'blue',
        model: 'local-codex-cli/default',
        appliedModel: 'local-codex-cli/default',
        effort: 'high',
        permission: 'workspace-write',
        sectionId: 'sec-0270',
        workDir: wsCoder,
        sessionId: botCoderId,
        openParts: [],
        segments: [],
        createdAt: base - 90000,
      },
      [botSandboxId]: {
        id: botSandboxId,
        name: 'SandboxBot',
        role: 'Isolated runner',
        color: 'green',
        model: 'local-sandbox-antigravity-sandbox-fixture-a/default',
        accountProfileId: 'sandbox-fixture-a',
        sandboxKind: 'antigravity',
        sandboxBinding: { bindingId: 'bind-0270', hostCwd: wsCoder, guestCwd: '/workspace/coder' },
        sectionId: 'sec-0270',
        workDir: wsCoder,
        sessionId: botSandboxId,
        openParts: [],
        segments: [],
        createdAt: base - 80000,
      },
    },
    rooms: {
      [roomId]: {
        id: roomId,
        name: 'Release Sync',
        members: [botMainId, botCoderId],
        admin: botMainId,
        mode: 'admin',
        notice: 'Stay on 0.2.70 baseline.',
        sectionId: 'sec-0270',
        named: true,
        seq: 1,
        seen: { [botMainId]: 1, [botCoderId]: 1 },
        log: [{ who: 'Lead', botId: botMainId, text: 'Ready in 0.2.70.', seq: 1, time: base - 15000 }],
        sessions: { [botMainId]: roomMainSess, [botCoderId]: roomCoderSess },
        segments: {},
        parts: [],
        tasks: {},
        createdAt: base - 70000,
      },
    },
    exchanges: [],
    exchangeTurns: { [botCoderId]: [1] },
    works: {},
    requests: {
      'req-0270-1': { fingerprint: sha(Buffer.from('req-0270-1')), outcome: 'done', at: base - 12000, receipt: 'ok' },
    },
    botInbox: {
      'inbox-0270-1': {
        id: 'inbox-0270-1',
        conversation: botCoderId,
        sequence: 1,
        at: base - 10000,
        args: { fromId: botMainId, toId: botCoderId, sessionId: botCoderId, text: 'Verify 0.2.70 build', files: [], role: 'request', exchangeId: 'ex-0270-1' },
        state: 'queued',
      },
    },
    questions: {},
    views: {},
    botGoals: {},
    closedCards: {},
    roomBatches: {},
    switching: {},
    localAgents: {
      custom: [],
      sessions: {
        [botCoderId]: { route: 'local-codex-cli', cliSessionId: 'cli-0270-codex', cwd: wsCoder, model: 'default', effort: 'high' },
      },
    },
    im: { connections: {} },
  }
  writeJson(join(teamDir, 'state.json'), state)

  // Encrypted v2 secrets.json envelope
  writeJson(
    join(teamDir, 'secrets.json'),
    deterministicSecretsEnvelope(
      {
        version: 1,
        secrets: [{
          name: 'SYNTH_0270_SECRET',
          value: 'fixture-0270-encrypted-secret',
          purpose: 'Verify v2 scrypt+AES-256-GCM migration',
          scope: [botMainId, botCoderId],
          requestedBy: botMainId,
          createdAt: base - 40000,
          updatedAt: base - 40000,
        }],
      },
      FIXTURE_PASSPHRASE,
      '0270:secrets',
    ),
  )

  // Paired phone.json v2
  writeJson(join(teamDir, 'phone.json'), {
    version: 2,
    on: true,
    server: 'wss://relay.example.invalid/v1/link',
    identity: { deviceId: hostIdentity.deviceId, publicKey: hostIdentity.publicKey, privateKey: hostIdentity.privateKey },
    accessToken: deterministicToken('0270:phone:access'),
    devices: [{ deviceId: phoneDevice.deviceId, identityKey: phoneDevice.publicKey, name: 'Fixture Pixel 0270', pairedAt: base - 30000 }],
    pushKeys: { [phoneDevice.deviceId]: { key: pushKey, at: base - 29000 } },
  })

  // computer-controller.json
  writeJson(join(stateDir, 'computer-controller.json'), {
    version: 1,
    identity: { ...computerIdentity, accessToken: deterministicToken('0270:computer:access') },
    machines: [{
      hostDeviceId: machineHost.deviceId,
      hostKey: machineHost.publicKey,
      name: 'Fixture Linux Box',
      os: 'linux',
      account: 'fixture',
      desktop: true,
      terminal: true,
      server: 'wss://relay.example.invalid/v1/link',
      lastSeen: base - 5000,
    }],
  })

  // inflight.json with interrupted turn + queued item
  writeJson(join(teamDir, 'inflight.json'), {
    turns: {
      [botCoderId]: {
        botId: botCoderId,
        turn: 2,
        since: base - 4000,
        trigger: { role: 'request', exchangeId: 'ex-0270-1' },
        initiator: { kind: 'bot', actor: botMainId, unattended: false },
      },
    },
    queued: {
      [botCoderId]: [{ args: { exchangeId: 'ex-0270-2', fromId: botMainId, toId: botCoderId, text: 'Follow-up after restart', role: 'request' } }],
    },
    inputs: {},
  })

  writeJson(join(stateDir, 'provider-accounts.json'), {
    version: 1,
    providers: {
      antigravity: { accounts: { 'sandbox-fixture-a': { customName: 'Fixture Sandbox A', managed: true } }, defaultAccountId: 'sandbox-fixture-a' },
      codex: { accounts: { '@local': { customName: 'Local Default', managed: true } }, defaultAccountId: null },
    },
  })
  writeJson(join(stateDir, 'provider-usage.json'), {
    version: 1,
    accounts: {
      'codex:@local': { binding: 'bind-local-codex', status: 'ok', reason: null, checkedAt: new Date(base).toISOString(), sample: { updatedAt: new Date(base).toISOString(), subject: 'fixture', emailHash: sha(Buffer.from('fixture@localhost')), plan: 'plus', windows: [], credits: null } },
    },
  })
  writeJson(join(stateDir, 'sandbox-settings.json'), { enabled: true })
  writeJson(join(teamDir, 'update-settings.json'), { mode: 'notify' })

  writeJson(join(homeDir, '.local', 'share', 'dsh-godbot', 'sandbox-accounts', 'sandbox-fixture-a.json'), {
    id: 'sandbox-fixture-a',
    name: 'Fixture Sandbox A',
    programs: { antigravity: '/usr/local/bin/agy', claude: '/usr/local/bin/claude', codex: '/usr/local/bin/codex' },
    machineId: '0123456789abcdef0123456789abcdef',
    uid: 1000,
    ssh: ['/bin/bash', `${synthBase}/sandbox/ssh.sh`, `${synthBase}/sandbox/ssh.config`, 'lima-sandbox-fixture-a'],
    start: ['/bin/bash', `${synthBase}/sandbox/start.sh`],
    workspaces: [{ hostPath: wsCoder, guestPath: '/workspace/coder', readOnly: false, filesystem: 'virtiofs', source: 'mount0' }],
    lima: { executable: '/usr/local/bin/limactl', home: `${synthBase}/.lima`, instance: 'godbot-fixture-a' },
  })

  // Memory, Ledger, Learning, Browser profile
  writeText(join(teamDir, 'memory', 'team', 'MEMORY.md'), '# Team memory\n- 0.2.70 release check baseline [m0270 · 12-01]\n')
  writeText(join(teamDir, 'memory', 'bots', botMainId, 'MEMORY.md'), '# Memory\n- Lead 0.2.70 note [m0270b · 12-01]\n')
  writeText(join(teamDir, 'memory', 'journal.jsonl'), JSON.stringify({ op: 'add', scope: 'team', id: 'm0270', after: '- 0.2.70 release check baseline [m0270 · 12-01]', at: base - 20000 }) + '\n')
  writeJson(join(teamDir, 'memory', 'reviewed.json'), { [botMainId]: 1 })
  writeText(join(teamDir, 'ledger', `group-${roomId}.jsonl`), JSON.stringify({ who: 'Lead', botId: botMainId, text: 'Ready in 0.2.70.', seq: 1, time: base - 15000 }) + '\n')
  writeJson(join(teamDir, 'learning', 'state.json'), { pending: {}, cursors: { [botMainId]: 1 }, proposals: {}, settled: {}, declined: [], learned: {}, agentsPending: {}, lastRun: base - 10000 })
  writeJson(join(teamDir, 'browser-profiles', botMainId, 'cookies.json'), [{ name: 'fixture_cookie', value: 'synth', domain: '127.0.0.1' }])

  // godbot.sqlite3 with full 16 board_* tables
  const taskId = `task-${deterministicUuid('0270:task-1')}`
  const msgId = `msg-${deterministicUuid('0270:msg-1')}`
  const delivId = msgId
  const comment1Id = deterministicUuid('0270:comment-1')
  const comment2Id = deterministicUuid('0270:comment-2')
  const file1Id = deterministicUuid('0270:cfile-1')
  const file2Id = deterministicUuid('0270:cfile-2')

  buildGodbotSqlite02x(join(stateDir, 'godbot.sqlite3'), {
    boardVersion: 2,
    records: [
      ['tasks', { id: taskId, createdAt: new Date(base - 30000).toISOString(), updatedAt: new Date(base - 10000).toISOString(), teamId: 'bot-workspace', unattended: false, ownerId: botCoderId, requesterId: 'user', title: 'Task before update', criteria: 'Confirm receipt', dependsOn: [], status: 'reported', evidence: 'Verified 0.2.70 receipt', evidenceRevision: 1, revision: 2, attempt: 1, exchangeId: 'ex-0270-task', assignmentId: delivId, blockedBy: [], failure: null }],
      ['messages', { id: msgId, createdAt: new Date(base - 29000).toISOString(), teamId: 'bot-workspace', from: 'user', to: [botCoderId], kind: 'assignment', taskId, text: 'Verify receipt', attempt: 1, exchangeId: 'ex-0270-task', unattended: false }],
      ['botTaskDeliveries', { id: delivId, messageId: msgId, botId: botCoderId, taskId, state: 'replied', seq: 1, sessionId: botCoderId, turnId: 1, questionId: null }],
      ['usageReceipts', { id: 'ur-0270-1', key: `${botMainId}:1:1:0`, time: base - 25000, provider: 'deepseek-official', model: 'deepseek-chat', input: 420, cacheRead: 120, cacheWrite: 40, output: 85, owner: botMainId }],
      ['localUsageGaps', { id: 'gap-0270-1', provider: 'local-codex-cli', model: 'default', time: base - 20000, missing: false }],
      ['automationSetupRequests', { id: 'asr-0270-1', fingerprint: sha(Buffer.from('asr-0270-1')), result: { version: 1, mode: 'once', id: 'sched-0270-1' } }],
    ],
    cards: [
      {
        number: 1, kind: 'task', scope: '', source_id: taskId, origin_key: `task:${taskId}`,
        meta: { title: 'Task before update', owner: botCoderId, criteria: 'Confirm receipt', priority: 2, labels: ['upgrade'], updated: base - 10000, version: 2 },
        summary: { title: 'Task before update', owner: botCoderId, room: null, source: 'task', refs: [`bot/${botCoderId}`], phase: 'review', mark: 'reported', needs: true, hint: 'Confirm receipt', updated: base - 10000, version: '2' },
      },
      {
        number: 2, kind: 'draft', scope: '', source_id: 'draft-0270-1', origin_key: 'draft:0270-1',
        meta: { title: 'Before upgrade', owner: botMainId, criteria: 'Check attachments across v1 and v2', priority: 1, updated: base - 8000, version: 1 },
        summary: { title: 'Before upgrade', owner: botMainId, room: null, source: 'draft', refs: [`bot/${botMainId}`], phase: 'todo', mark: 'draft', needs: false, hint: 'Check attachments across v1 and v2', updated: base - 8000, version: '1' },
      },
    ],
    boardRequests: [{ id: 'breq-0270-1', fingerprint: sha(Buffer.from('breq-0270-1')), number: 2, outcome: 'created' }],
    comments: [
      { id: comment1Id, number: 2, root_id: comment1Id, parent_id: null, data: { revision: 1, createdAt: base - 7500, body: 'Original upgrade proof' } },
      { id: comment2Id, number: 2, root_id: comment1Id, parent_id: comment1Id, data: { revision: 1, createdAt: base - 6500, botId: botMainId, body: 'Updated upgrade proof' } },
    ],
    commentFiles: [
      { id: file1Id, comment_id: comment1Id, number: 2, name: 'upgrade-proof.txt', mime: 'text/plain', bytes: 'Version one', created: base - 7500 },
      { id: file2Id, comment_id: comment2Id, number: 2, name: 'upgrade-proof.txt', mime: 'text/plain', bytes: 'Version two', created: base - 6500 },
    ],
    commentRequests: [{ id: 'creq-0270-1', number: 2, comment_id: comment1Id, fingerprint: sha(Buffer.from('creq-0270-1')) }],
    commentRoutes: [{ number: 2, bot_id: botMainId, session_id: botMainId }],
    commentRuns: [{ id: 'crun-0270-1', number: 2, comment_id: comment2Id, bot_id: botMainId, state: 'replied', session_id: botMainId, turn_id: 1, reply_id: comment2Id, created: base - 6400, mode: 'reply' }],
    workBindings: [],
    workInputReceipts: [],
    workTurns: [],
    workLog: [],
    workOutbox: [],
  })

  // Sessions
  const sessions = [
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botMainId, cwd: wsMain, createdAt: base - 60000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Prepare 0.2.70 synthetic state', assistantText: '0.2.70 synthetic state ready.', attachmentRef: attFile,
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botCoderId, cwd: wsCoder, createdAt: base - 50000,
      provider: 'local-codex-cli', model: 'default',
      userText: 'Complete task before update', assistantText: 'Task receipt confirmed.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botSandboxId, cwd: wsCoder, createdAt: base - 45000,
      provider: 'local-sandbox-antigravity-sandbox-fixture-a', model: 'default',
      userText: 'Run inside sandbox', assistantText: 'Sandbox run complete.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomId, cwd: wsMain, createdAt: base - 40000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Sync room init', assistantText: 'Room opened.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomMainSess, cwd: wsMain, createdAt: base - 39000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Lead group update', assistantText: 'Ready in 0.2.70.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomCoderSess, cwd: wsCoder, createdAt: base - 38000,
      provider: 'local-codex-cli', model: 'default',
      userText: 'Coder group update', assistantText: 'Coder acknowledged.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: unrelatedSess, cwd: `${synthBase}/unrelated`, createdAt: base - 10000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Plain DSH chat', assistantText: 'Unrelated.',
    })),
  ]

  buildUsageSqlite(join(teamDir, 'usage.sqlite'), {
    userVersion: 3,
    sessions: sessions.slice(0, 6).map(s => ({ ...s, sealed: false, listed: null })),
    owners: [
      { session: botMainId, owner: botMainId, name: 'Lead' },
      { session: botCoderId, owner: botCoderId, name: 'CodexWorker' },
      { session: botSandboxId, owner: botSandboxId, name: 'SandboxBot' },
      { session: roomMainSess, owner: botMainId, name: 'Lead' },
      { session: roomCoderSess, owner: botCoderId, name: 'CodexWorker' },
    ],
    kinds: [
      { session: botMainId, kind: 'chat' },
      { session: roomMainSess, kind: 'group' },
    ],
  })

  buildExecutionSqlite(join(teamDir, 'execution.sqlite'), {
    turns: [
      { part: botMainId, turn: 1, started_at: new Date(base - 59000).toISOString(), ended_at: new Date(base - 58000).toISOString() },
      { part: botCoderId, turn: 1, started_at: new Date(base - 49000).toISOString(), ended_at: new Date(base - 48000).toISOString() },
      { part: botCoderId, turn: 2, started_at: new Date(base - 4000).toISOString(), ended_at: null },
    ],
    events: [
      { part: botCoderId, turn: 1, identity: 'message:4', data: { type: 'input', seq: 4, text: 'Complete task before update' } },
      { part: botCoderId, turn: 1, identity: 'message:7', data: { type: 'text', seq: 7, text: 'Task receipt confirmed.', layout: [] } },
      { part: botCoderId, turn: 2, identity: 'tool:call-0270-interrupted', data: { type: 'tool', id: 'call-0270-interrupted', name: 'shell', status: 'interrupted', input: '{"command":"sleep 1"}' } },
    ],
    restarts: [
      { part: botCoderId, turn: 2, checkpoint: 'host-restart', resumed_turn: null, needs_retry: 1 },
    ],
  })

  buildChatIndexSqlite(join(teamDir, 'chat-index.sqlite'), {
    lines: [
      { text: 'Prepare 0.2.70 synthetic state', session: botMainId, seq: 6, time: base - 59000, who: 'user' },
      { text: '0.2.70 synthetic state ready.', session: botMainId, seq: 9, time: base - 58000, who: 'bot' },
    ],
    marks: [{ session: botMainId, through: 11, keep: 0, sealed: 0, turn: 1 }],
  })

  writeJson(join(dshDir, 'storages', 'workspace.json'), {
    unit: { name: 'workspace', version: 2 },
    global: { initialized: true, defaultWorkspaceId: 'ws-0270', workspaceIds: ['ws-0270'], archivedSessionIds: [unrelatedSess], pinnedSessionIds: [] },
    tables: {
      workspaces: {
        'ws-0270': { path: wsMain, title: '0.2.70 Fixture Workspace', sessionIds: [botMainId, roomId], createdAt: new Date(base - 100000).toISOString(), updatedAt: new Date(base).toISOString() },
      },
    },
  })
  writeJson(join(dshDir, 'storages', 'schedule.json'), {
    unit: { name: 'schedule', version: 2 },
    global: {},
    tables: {
      tasks: {
        'sched-0270-paused': {
          record: { id: 'sched-0270-paused', kind: 'cron', title: 'Nightly check', prompt: 'Inspect queue', scheduledAt: new Date(base + 3600000).toISOString() },
          involvedSessionIds: [botMainId],
          status: 'paused',
          createdAt: new Date(base - 50000).toISOString(),
          updatedAt: new Date(base - 10000).toISOString(),
          target: { kind: 'session', sessionId: botMainId },
        },
      },
    },
  })
  writeText(join(teamDir, 'workspace', 'README.md'), '# 0.2.70 Synthetic Workspace\n')

  return buildVersionMeta(rootDir, versionTag, spec, {
    dsh: 'dsh',
    home: 'home',
    teamDirectory: spec.teamDirName,
    passphrase: FIXTURE_PASSPHRASE,
    expectedCounts: { bots: 3, rooms: 1, legacyTeams: 0, legacyMembers: 0, godbotSessions: 6, nonGodbotSessions: 1, boardTables: 16, usageUserVersion: 3 },
  })
}

function build0271Fixture(rootDir) {
  const versionTag = 'v0.2.71'
  const spec = VERSIONS[versionTag]
  const dshDir = join(rootDir, 'dsh')
  const homeDir = join(rootDir, 'home')
  const stateDir = join(dshDir, 'godbot', 'web')
  const teamDir = join(stateDir, spec.teamDirName) // team-workspace (post-rename frozen baseline)
  const base = spec.baseTime
  const synthBase = `/fixtures/godbot-migration/${versionTag}`
  const wsMain = `${synthBase}/workspaces/main`
  const wsMoved = `${synthBase}/workspaces/main-relocated`
  const wsCoder = `${synthBase}/workspaces/coder`
  const wsClaude = `${synthBase}/workspaces/claude`
  const wsArchive = `${synthBase}/workspaces/archived-priv`

  writeSharedProfileFiles(dshDir, versionTag, spec)

  const botMainId = `session-${deterministicUuid('0271:bot-main')}`
  const botMainOldSeg = `session-${deterministicUuid('0271:bot-main-seg0')}`
  const botMainOpenPart = `session-${deterministicUuid('0271:bot-main-open')}`
  const botCoderId = `session-${deterministicUuid('0271:bot-coder')}`
  const botClaudeId = `session-${deterministicUuid('0271:bot-claude')}`
  const botSubChildId = `session-${deterministicUuid('0271:bot-main-subchild')}`
  const privArchId = `session-${deterministicUuid('0271:priv-arch')}`
  const roomId = `session-${deterministicUuid('0271:room')}`
  const roomCurSess = `session-${deterministicUuid('0271:room-cur')}`
  const roomMainSess = `session-${deterministicUuid('0271:room-main')}`
  const roomCoderSess = `session-${deterministicUuid('0271:room-coder')}`
  const roomCoderSeg0 = `session-${deterministicUuid('0271:room-coder-seg0')}`
  const dshAgentSess = `session-${deterministicUuid('0271:dsh-agent')}`
  const unrelatedSess = `session-${deterministicUuid('0271:unrelated')}`

  const attImg = writeAttachmentFile(dshDir, { mediaType: 'image/png', name: 'snapshot.png', bytes: TINY_PNG })
  const attFile = writeAttachmentFile(dshDir, { mediaType: null, name: 'spec-note.txt', bytes: Buffer.from('v0.2.71 frozen baseline attachment proof') })

  const hostIdentity = deterministicKeyPair('0271:phone:host')
  const phoneDevice = deterministicKeyPair('0271:phone:device')
  const pushKey = deterministicPushKey('0271:phone:push')
  const computerIdentity = deterministicKeyPair('0271:computer:controller')
  const machineHost = deterministicKeyPair('0271:computer:machine')

  const avatarSha = sha(TINY_PNG)
  const handoffLongText = 'handoff-result-body '.repeat(130).trim() // > 2000 chars

  // Full 32 top-level keys matching state.json observed at 0.2.71
  const state = {
    version: 1,
    workspaceId: deterministicUuid('0271:workspace'),
    mainBotIds: [botMainId],
    mainRenamed: true,
    mainRoleRenamed: true,
    whaleStored: true,
    revision: 45287,
    prefs: { theme: 'dark', learnSkills: true, learnAgentsMd: true },
    computer: { enabled: true },
    sections: [
      { id: 'sec-core', name: 'Core Runtime', description: 'Go rewrite core deliverables', color: 'blue' },
      { id: 'sec-qa', name: 'Verification', description: 'Fixture and contract checks', collapsed: true, color: 'green' },
    ],
    capabilities: {
      items: {
        'skill-fixture-check': { kind: 'skill', name: 'fixture-check', description: 'Run synthetic fixture checks' },
      },
    },
    privateArchives: [
      { id: privArchId, name: 'ArchivedPrivateBot', sessionIds: [privArchId], workDir: wsArchive, archivedAt: base - 200000 },
    ],
    agents: {
      'dsh-agent': { id: 'dsh-agent', name: 'DSH Agent', sessions: [dshAgentSess] },
    },
    bots: {
      [botMainId]: {
        id: botMainId,
        name: 'GodBot',
        role: 'Main coordinator',
        color: 'cyan',
        avatar: { shape: 'godbot' },
        instructions: 'Coordinate Go rewrite tasks.',
        model: 'fixture-responses/gpt-resp-fixture',
        appliedModel: 'fixture-responses/gpt-resp-fixture',
        effort: 'high',
        appliedEffort: 'high',
        sessionId: botMainId,
        segments: [{ sessionId: botMainOldSeg, endedAt: base - 80000, tokens: 4500, note: 'Checkpoint handoff' }],
        openParts: [{ sessionId: botMainOpenPart, segments: [], startedAt: base - 40000, threadStartedAt: base - 40000 }],
        capabilities: ['skill-fixture-check'],
        godbotBrowserEnabled: true,
        godbotBrowserTarget: 'managed',
        computer: { level: 'ask' },
        createdAt: base - 200000,
        threadStartedAt: base - 80000,
      },
      [botCoderId]: {
        id: botCoderId,
        name: 'CodexGo',
        role: 'Go implementer',
        color: 'blue',
        sectionId: 'sec-core',
        model: 'local-codex-cli/default',
        appliedModel: 'local-codex-cli/default',
        effort: 'xhigh',
        modelOptions: { speed: 'fast' },
        permission: 'workspace-write',
        workDir: wsCoder,
        sessionId: botCoderId,
        segments: [],
        openParts: [],
        capabilities: [],
        createdAt: base - 150000,
      },
      [botClaudeId]: {
        id: botClaudeId,
        name: 'ClaudeReviewer',
        role: 'Contract verifier',
        color: 'orange',
        sectionId: 'sec-qa',
        model: 'local-claude-code/default',
        appliedModel: 'local-claude-code/default',
        effort: 'high',
        permission: 'read-only',
        workDir: wsClaude,
        sessionId: botClaudeId,
        segments: [],
        openParts: [],
        capabilities: [],
        failures: {
          [botClaudeId]: { turn: 1, code: 'ECONNRESET', message: 'Synthetic transient fault', provider: 'local-claude-code', at: base - 20000 },
        },
        createdAt: base - 140000,
      },
    },
    rooms: {
      [roomId]: {
        id: roomId,
        name: 'Go Rewrite Sync',
        members: [botMainId, botCoderId, botClaudeId],
        admin: botMainId,
        mode: 'admin',
        notice: 'Align on frozen 0.2.71 baseline.',
        sectionId: 'sec-core',
        named: true,
        sessionId: roomCurSess,
        parts: [{ sessionId: roomId, endedAt: base - 60000, reason: 'folder-changed' }],
        seq: 2,
        seen: { [botMainId]: 2, [botCoderId]: 2, [botClaudeId]: 1 },
        log: [
          { who: 'user', text: 'Kick off Go P0 checks.', seq: 1, time: base - 30000 },
          { who: 'GodBot', botId: botMainId, text: 'Assigning fixture verification.', seq: 2, time: base - 25000 },
        ],
        sessions: { [botMainId]: roomMainSess, [botCoderId]: roomCoderSess },
        segments: { [botCoderId]: [{ sessionId: roomCoderSeg0, endedAt: base - 50000, tokens: 1800, note: 'Segment 0' }] },
        goal: {
          id: 'rgoal-0271-1',
          revision: 2,
          status: 'active',
          title: 'Phase P0 alignment',
          objective: 'Freeze contracts, goldens, and migration fixtures',
          acceptance: 'All P0 checks green',
          constraints: ['Keep synthetic fixtures strictly isolated'],
          stages: [{ id: 'stg-1', title: 'P0', acceptance: 'G0 gate', status: 'active', tasks: [], reworks: 0 }],
          current: 0,
          nudges: 0,
          by: botMainId,
          createdAt: base - 50000,
          updatedAt: base - 10000,
          events: [{ at: base - 50000, kind: 'started', by: botMainId }],
          counter: { stage: 1, task: 1 },
          startedAt: base - 50000,
          idle: false,
        },
        tasks: {
          'rtask-0271-1': {
            id: 'rtask-0271-1',
            goal: 'Verify fixture checksums',
            botId: botCoderId,
            status: 'active',
            progress: 'Scanning v4 logs',
            startedAt: base - 20000,
            updatedAt: base - 10000,
            boardRuns: [{ sessionId: roomCoderSess, turnId: 1, workId: 'rwork-0271-1', at: base - 15000 }],
          },
        },
        createdAt: base - 120000,
      },
    },
    exchanges: [
      { id: 'ex-0271-1', from: botMainId, to: botCoderId, role: 'request', text: 'Check v0.2.71 fixtures', time: base - 18000 },
    ],
    exchangeTurns: { [botCoderId]: [1], [botClaudeId]: [1] },
    works: {
      'work-0271-1': {
        from: botMainId,
        to: botCoderId,
        fromPart: botMainId,
        open: [],
        results: [{ id: 'wres-0271-1', text: handoffLongText.slice(0, 2000), length: handoffLongText.length, file: 'work-0271-1.txt' }],
        at: base - 12000,
      },
    },
    abandonedWorks: {},
    requests: {
      'req-0271-1': { fingerprint: sha(Buffer.from('req-0271-1')), outcome: 'ok', at: base - 15000, run: 'run-0271-1', receipt: 'done' },
    },
    botInbox: {
      'inbox-0271-1': {
        id: 'inbox-0271-1',
        conversation: botCoderId,
        sequence: 2,
        at: base - 9000,
        args: { fromId: botMainId, toId: botCoderId, sessionId: botCoderId, fromPart: botMainId, text: 'Report P0.6 fixture status', files: [attFile], role: 'request', exchangeId: 'ex-0271-2', title: 'P0.6 status' },
        state: 'replied',
        acceptedAt: base - 8500,
        repliedAt: base - 7000,
        done: true,
        attempt: { token: 'att-0271-1', sessionId: botCoderId, messageId: 'msg-0271-1', turn: 1, provider: 'local-codex-cli', native: { route: 'local-codex-cli', cliSessionId: 'cli-0271-codex', cwd: wsCoder, turnId: 'cturn-1' } },
      },
    },
    questions: {
      [botMainId]: { id: 'q-0271-1', callId: 'call-q-1', prompt: 'Proceed with P0.6?', options: ['Yes', 'No'], createdAt: base - 6000 },
    },
    views: {},
    botGoals: {
      [botMainId]: {
        id: 'bgoal-0271-1',
        botId: botMainId,
        anchor: botMainId,
        objective: 'Maintain fixture alignment',
        acceptance: 'All verification tests pass',
        receipts: ['rcpt-1'],
        status: 'active',
        turns: 1,
        stalled: 0,
        plan: 1,
        history: [],
        revision: 1,
        checkpoint: { status: 'progress', summary: 'Fixtures generated', next: 'Run verify', evidence: 'ok' },
      },
    },
    closedCards: { [botMainId]: { 'call-closed-1': 'answered' } },
    roomBatches: {
      [`batch-${roomId}`]: { key: `batch-${roomId}`, pending: [], done: [botCoderId], results: [{ botId: botCoderId, ok: true }] },
    },
    components: [],
    scheduleCheckIns: { 'sched-0271-active': { at: base - 5000, sessionId: botMainId } },
    secretRequests: { 'sreq-0271-1': { name: 'FIXTURE_API_TOKEN', botId: botMainId, status: 'pending', at: base - 4000 } },
    switching: {},
    localAgents: {
      custom: [{ id: 'custom-acp', name: 'Fixture ACP', command: 'fixture-acp', args: ['--acp'] }],
      sessions: {
        [botCoderId]: { route: 'local-codex-cli', cliSessionId: 'cli-0271-codex', cwd: wsCoder, handedId: 'hand-0271-1', promptHash: sha(Buffer.from('prompt-codex')), model: 'default', defaultEffort: 'high', effort: 'xhigh', context: {} },
        [botClaudeId]: { route: 'local-claude-code', cliSessionId: 'cli-0271-claude', cwd: wsClaude, handedId: 'hand-0271-2', promptHash: sha(Buffer.from('prompt-claude')), model: 'default', defaultEffort: 'medium', effort: 'high', context: {} },
      },
      sandboxHistory: { [botCoderId]: false },
    },
    im: {
      connections: {
        'im-0271-1': { id: 'im-0271-1', platform: 'feishu', botId: botMainId, enabled: false, roomBindings: {} },
      },
    },
  }
  writeJson(join(teamDir, 'state.json'), state)

  // Plaintext secrets.json v1
  writeJson(join(teamDir, 'secrets.json'), {
    version: 1,
    secrets: [{
      name: 'FIXTURE_DEPLOY_TOKEN',
      value: 'fixture-0271-plaintext-value',
      purpose: 'Synthetic 0.2.71 secret redaction check',
      scope: 'all',
      requestedBy: botMainId,
      createdAt: base - 30000,
      updatedAt: base - 30000,
    }],
  })

  writeJson(join(teamDir, 'phone.json'), {
    version: 2,
    on: true,
    server: 'wss://relay.example.invalid/v1/link',
    identity: { deviceId: hostIdentity.deviceId, publicKey: hostIdentity.publicKey, privateKey: hostIdentity.privateKey },
    accessToken: deterministicToken('0271:phone:access'),
    devices: [{ deviceId: phoneDevice.deviceId, identityKey: phoneDevice.publicKey, name: 'Fixture Android 0271', pairedAt: base - 25000 }],
    pushKeys: { [phoneDevice.deviceId]: { key: pushKey, at: base - 24000 } },
  })

  writeJson(join(stateDir, 'computer-controller.json'), {
    version: 1,
    identity: { ...computerIdentity, accessToken: deterministicToken('0271:computer:access') },
    machines: [{
      hostDeviceId: machineHost.deviceId,
      hostKey: machineHost.publicKey,
      name: 'Fixture Workstation',
      os: 'darwin',
      account: 'fixture',
      desktop: true,
      terminal: true,
      server: 'wss://relay.example.invalid/v1/link',
      lastSeen: base - 2000,
    }],
  })

  writeJson(join(teamDir, 'inflight.json'), { turns: {}, queued: {}, inputs: {} })
  writeJson(join(teamDir, 'ocr.json'), { [attImg.attachmentId]: 'Text: Synthetic 1x1 fixture pixel.\nImage: Minimal transparent 1x1 PNG.' })
  writeJson(join(teamDir, 'update-settings.json'), { mode: 'auto' })
  writeJson(join(stateDir, 'provider-accounts.json'), {
    version: 1,
    providers: {
      codex: { accounts: { '@local': { customName: 'Fixture Codex', managed: true } }, defaultAccountId: null },
      claude: { accounts: { '@local': { customName: 'Fixture Claude', managed: true } }, defaultAccountId: null },
    },
  })
  writeJson(join(stateDir, 'provider-usage.json'), {
    version: 1,
    accounts: {
      'codex:@local': { binding: 'bind-0271-codex', status: 'ok', reason: null, checkedAt: new Date(base).toISOString(), sample: { updatedAt: new Date(base).toISOString(), subject: 'fixture', emailHash: sha(Buffer.from('fixture@localhost')), plan: 'pro', windows: [{ id: '5h', label: '5h', usedPercent: 12, remainingPercent: 88, remainingAmount: null, windowMinutes: 300, resetsAt: new Date(base + 3600000).toISOString(), disabled: false }], credits: null } },
    },
  })
  writeJson(join(stateDir, 'sandbox-settings.json'), { enabled: true })

  writeJson(join(homeDir, '.local', 'share', 'dsh-godbot', 'sandbox-accounts', 'sandbox-fixture-a.json'), {
    id: 'sandbox-fixture-a',
    name: 'Fixture Sandbox A',
    programs: { antigravity: '/usr/local/bin/agy', claude: '/usr/local/bin/claude', codex: '/usr/local/bin/codex' },
    machineId: 'fedcba9876543210fedcba9876543210',
    uid: 1001,
    ssh: ['/bin/bash', `${synthBase}/sandbox/ssh.sh`, `${synthBase}/sandbox/ssh.config`, 'lima-sandbox-fixture-a'],
    start: ['/bin/bash', `${synthBase}/sandbox/start.sh`],
    workspaces: [{ hostPath: wsCoder, guestPath: '/workspace/coder', readOnly: false, filesystem: 'virtiofs', source: 'mount0' }],
    lima: { executable: '/usr/local/bin/limactl', home: `${synthBase}/.lima`, instance: 'godbot-fixture-a' },
  })

  // Memory layout (team, sections, bots, groups, archive, snapshots, summaries, journal, reviewed, tidied)
  writeText(join(teamDir, 'memory', 'team', 'MEMORY.md'), '# Team memory\n- Frozen baseline is v0.2.71 (29dc3dd) [t0271 · 12-01]\n')
  writeText(join(teamDir, 'memory', 'sections', 'sec-core', 'MEMORY.md'), '# Section memory\n- Core runtime tracks P0 contracts [s0271 · 12-01]\n')
  writeText(join(teamDir, 'memory', 'bots', botMainId, 'MEMORY.md'), '# Memory\n- Links [[topics]] [b0271 · 12-01]\n\n## Index\n- [[topics]]\n')
  writeText(join(teamDir, 'memory', 'bots', botMainId, 'topics.md'), '# Topics\n- Synthetic topic detail [b0271t · 12-01]\n')
  writeJson(join(teamDir, 'memory', 'bots', botMainId, 'tidied.json'), { day: '2026-12-01', count: 1 })
  writeText(join(teamDir, 'memory', 'groups', roomId, 'MEMORY.md'), '# Group memory\n- Group alignment rule [g0271 · 12-01]\n')
  writeText(join(teamDir, 'memory', 'archive', privArchId, 'MEMORY.md'), '# Archived memory\n- Archived synthetic note [a0271 · 12-01]\n')
  writeText(join(teamDir, 'memory', 'snapshots', `${botMainId}.md`), '# Frozen Memory Snapshot\n- Frozen baseline is v0.2.71 (29dc3dd) [t0271 · 12-01]\n')
  writeJson(join(teamDir, 'memory', 'summaries', `${botMainId}.json`), { summary: 'Synthetic memory summary', updatedAt: base - 5000 })
  writeText(join(teamDir, 'memory', 'journal.jsonl'), JSON.stringify({ op: 'add', scope: 'team', id: 't0271', after: '- Frozen baseline is v0.2.71 (29dc3dd) [t0271 · 12-01]', at: base - 20000 }) + '\n')
  writeJson(join(teamDir, 'memory', 'reviewed.json'), { [botMainId]: 40, [botCoderId]: 10 })

  // Ledger books: pair book, group book, hashed book
  const pairBookName = `pair-${[botMainId, botCoderId].sort().join('-')}`
  const pairBookHash = sha(Buffer.from(pairBookName)).slice(0, 32)
  writeText(
    join(teamDir, 'ledger', `${pairBookHash}.jsonl`),
    [
      JSON.stringify({ id: 'ex-0271-1', from: botMainId, to: botCoderId, role: 'request', text: 'Check v0.2.71 fixtures', time: base - 18000, delivered: true }),
      JSON.stringify({ event: 'delivered', id: 'ex-0271-1', from: botMainId, time: base - 17900 }),
    ].join('\n') + '\n',
  )
  writeText(
    join(teamDir, 'ledger', `group-${roomId}.jsonl`),
    [
      JSON.stringify({ who: 'user', text: 'Kick off Go P0 checks.', seq: 1, time: base - 30000 }),
      JSON.stringify({ who: 'GodBot', botId: botMainId, text: 'Assigning fixture verification.', duration: 250, seq: 2, time: base - 25000 }),
    ].join('\n') + '\n',
  )

  // Learning state
  writeJson(join(teamDir, 'learning', 'state.json'), {
    pending: { [botMainId]: ['turn-1'] },
    cursors: { [botMainId]: 47 },
    proposals: {
      'prop-0271-1': { id: 'prop-0271-1', kind: 'agentsMd', botId: botMainId, at: base - 12000, folder: wsMain, path: 'AGENTS.md', base: '', exists: false, edits: [{ type: 'create' }], content: '# Synthetic AGENTS.md\n' },
    },
    settled: {
      'prop-0271-0': { id: 'prop-0271-0', kind: 'skill', action: 'create', botId: botMainId, at: base - 35000, name: 'fixture-check', description: 'Run synthetic fixture checks', content: '---\nname: fixture-check\ndescription: Run synthetic fixture checks\n---\nCheck fixtures.\n', why: 'Recurring check', sessionId: botMainId, outcome: 'accepted', settledAt: base - 34000 },
    },
    declined: [{ name: 'noisy-skill', description: 'Declined sample', at: base - 33000 }],
    learned: { [botMainId]: ['fixture-check'] },
    agentsPending: {},
    lastRun: base - 5000,
  })

  // Side, btw, avatars, skills, handoff-results, im, browser-profiles
  writeJson(join(teamDir, 'side', `${botMainId}.json`), [{ id: 'side-0271-1', title: 'Quick side check', entries: [{ id: 'se-1', question: 'Status?', answer: 'Green', status: 'done', at: base - 9000 }] }])
  writeJson(join(teamDir, 'btw', botMainId, `${botMainId}.json`), [{ id: 'btw-0271-1', callId: 'call-btw-1', question: 'Inline aside?', answer: 'Yes', status: 'done', turn: 1 }])
  writeJson(join(teamDir, 'avatars', 'index.json'), { version: 1, items: [{ id: avatarSha, name: 'fixture-pixel', mime: 'image/png', bytes: TINY_PNG.length, createdAt: base - 50000 }] })
  writeBytes(join(teamDir, 'avatars', 'files', `${avatarSha}.png`), TINY_PNG)
  writeText(join(teamDir, 'skills', 'bots', botMainId, 'fixture-check', 'SKILL.md'), '---\nname: fixture-check\ndescription: Run synthetic fixture checks\n---\nVerify all fixture invariants.\n')
  writeText(join(teamDir, 'handoff-results', 'work-0271-1.txt'), handoffLongText)
  writeJson(join(teamDir, 'im', 'connections.json'), { connections: {} })
  writeJson(join(teamDir, 'browser-profiles', botMainId, 'cookies.json'), [{ name: 'godbot_fixture', value: 'ok', domain: '127.0.0.1' }])

  // Full 16 board_* tables + records in godbot.sqlite3
  const taskId = `task-${deterministicUuid('0271:task-1')}`
  const msgId = `msg-${deterministicUuid('0271:msg-1')}`
  const runId = `run-${deterministicUuid('0271:run-1')}`
  const workId = 'work-card-0271-1'
  const c1 = deterministicUuid('0271:c1')
  const c2 = deterministicUuid('0271:c2')
  const f1 = deterministicUuid('0271:cf1')
  const f2 = deterministicUuid('0271:cf2')
  const fRetired = deterministicUuid('0271:cf-retired')

  buildGodbotSqlite02x(join(stateDir, 'godbot.sqlite3'), {
    boardVersion: 5,
    records: [
      ['tasks', { id: taskId, createdAt: new Date(base - 40000).toISOString(), updatedAt: new Date(base - 8000).toISOString(), teamId: 'bot-workspace', unattended: false, ownerId: botCoderId, requesterId: 'user', title: 'Generate migration fixtures', boardNumber: 1, boardOrigin: null, criteria: 'Cover 0.1.0, 0.2.70, 0.2.71', dependsOn: [], status: 'reported', evidence: 'Fixtures verified', evidenceRevision: 1, revision: 2, attempt: 1, exchangeId: 'ex-0271-task', assignmentId: msgId, blockedBy: [], failure: null, boardSession: botCoderId, boardSessionOwner: botCoderId }],
      ['messages', { id: msgId, createdAt: new Date(base - 39000).toISOString(), teamId: 'bot-workspace', from: 'user', to: [botCoderId], kind: 'assignment', taskId, text: 'Generate fixtures', attempt: 1, exchangeId: 'ex-0271-task', unattended: false }],
      ['botTaskDeliveries', { id: msgId, messageId: msgId, botId: botCoderId, taskId, state: 'replied', seq: 1, sessionId: botCoderId, turnId: 1, questionId: null }],
      ['automationRuns', { id: runId, teamId: 'bot-workspace', targetId: `bot/${botCoderId}`, attempt: 1, status: 'completed', createdAt: new Date(base - 35000).toISOString() }],
      ['fullTeamTasks', { id: 'ftt-0271-1', runId, attempt: 1, targetId: `bot/${botCoderId}`, status: 'reported', workId: 'w-run-1' }],
      ['fullTeamEvidence', { id: 'fte-0271-1', runId, createdAt: new Date(base - 34000).toISOString(), text: 'Full team check passed' }],
      ['nativeRoutines', { id: 'rout-0271-1', title: 'Synthetic routine', status: 'paused', nextAt: null, revision: 1 }],
      ['githubSources', { id: 'gh-0271-1', repo: 'renjiegod/godbot', paused: false }],
      ['boardWorkMigrations', { id: 'bwm-1', at: base - 60000 }],
      ['usageReceipts', { id: 'ur-0271-1', key: `${botMainId}:1:1:0`, time: base - 25000, provider: 'fixture-responses', model: 'gpt-resp-fixture', input: 610, cacheRead: 200, cacheWrite: 50, output: 60, owner: botMainId }],
      ['localUsageGaps', { id: 'gap-0271-1', provider: 'local-codex-cli', model: 'default', time: base - 20000, missing: false }],
      ['automationSetupRequests', { id: 'asr-0271-1', fingerprint: sha(Buffer.from('asr-0271-1')), result: { version: 1, mode: 'cron', id: 'sched-0271-active' } }],
    ],
    cards: [
      {
        number: 1, kind: 'task', scope: '', source_id: taskId, origin_key: `task:${taskId}`,
        meta: { title: 'Generate migration fixtures', owner: botCoderId, criteria: 'Cover 0.1.0, 0.2.70, 0.2.71', priority: 1, labels: ['p0', 'migration'], updated: base - 8000, version: 2 },
        summary: { title: 'Generate migration fixtures', owner: botCoderId, room: null, source: 'task', refs: [`bot/${botCoderId}`], phase: 'review', mark: 'reported', needs: true, hint: 'Cover 0.1.0, 0.2.70, 0.2.71', updated: base - 8000, version: '2' },
      },
      {
        number: 2, kind: 'work', scope: '', source_id: workId, origin_key: `work:${workId}`,
        meta: {
          title: 'Freeze 0.2.71 schema snapshots',
          owner: botClaudeId,
          room: roomId,
          criteria: 'All 16 board tables verified',
          priority: 2,
          updated: base - 5000,
          work: {
            state: 'review',
            source: 'bot',
            refs: [`bot/${botClaudeId}`, `room/${roomId}`],
            revision: 3,
            attempt: 1,
            requirements: 1,
            evidenceRevision: 1,
            evidence: 'Verified 16 board tables and 47 session events',
            evidenceRefs: ['test/fixtures/go-migration/'],
            waits: {},
            progress: 'Complete',
            execution: { botId: botClaudeId, sessionId: botClaudeId, turnId: 1 },
          },
        },
        summary: { title: 'Freeze 0.2.71 schema snapshots', owner: botClaudeId, room: roomId, source: 'work', refs: [`bot/${botClaudeId}`, `room/${roomId}`], phase: 'review', mark: 'reported', needs: true, lifecycleState: 'review', hint: 'Verified 16 board tables and 47 session events', nextActor: 'user', updated: base - 5000, version: '3' },
      },
      {
        number: 3, kind: 'draft', scope: '', source_id: 'draft-0271-1', origin_key: 'draft:0271-1',
        meta: { title: 'Follow-up P1 importer', owner: botMainId, criteria: 'Import all fixtures without blockers', priority: 0, startDate: '2026-12-01', dueDate: '2026-12-15', parent: 'GB-1', updated: base - 3000, version: 1 },
        summary: { title: 'Follow-up P1 importer', owner: botMainId, room: null, source: 'draft', refs: [`bot/${botMainId}`], phase: 'todo', mark: 'draft', needs: false, startDate: '2026-12-01', dueDate: '2026-12-15', hint: 'Import all fixtures without blockers', updated: base - 3000, version: '1' },
      },
      {
        number: 4, kind: 'room', scope: roomId, source_id: 'rtask-0271-1', origin_key: `room:${roomId}:rtask-0271-1`,
        meta: { title: 'Verify fixture checksums', owner: botCoderId, room: roomId, updated: base - 10000, version: 1 },
        summary: { title: 'Verify fixture checksums', owner: botCoderId, room: roomId, source: 'room', refs: [`bot/${botCoderId}`, `room/${roomId}`], phase: 'doing', mark: 'selfActive', needs: false, hint: 'Scanning v4 logs', updated: base - 10000, version: '10:active:0' },
      },
    ],
    boardRequests: [{ id: 'breq-0271-1', fingerprint: sha(Buffer.from('breq-0271-1')), number: 3, outcome: 'created' }],
    comments: [
      { id: c1, number: 2, root_id: c1, parent_id: null, data: { revision: 1, createdAt: base - 6000, body: 'Attach initial verification artifact' } },
      { id: c2, number: 2, root_id: c1, parent_id: c1, data: { revision: 1, createdAt: base - 5000, botId: botClaudeId, body: 'Updated verification artifact v2' } },
    ],
    commentFiles: [
      { id: f1, comment_id: c1, number: 2, name: 'artifact.txt', mime: 'text/plain', bytes: 'Artifact v1 bytes', created: base - 6000 },
      { id: f2, comment_id: c2, number: 2, name: 'artifact.txt', mime: 'text/plain', bytes: 'Artifact v2 bytes', created: base - 5000 },
      { id: fRetired, comment_id: c1, number: 2, name: 'old.txt', mime: 'text/plain', bytes: 'Retired bytes', created: base - 6100 },
    ],
    retiredArtifacts: [fRetired],
    commentRequests: [{ id: 'creq-0271-1', number: 2, comment_id: c1, fingerprint: sha(Buffer.from('creq-0271-1')) }],
    commentRoutes: [{ number: 2, bot_id: botClaudeId, session_id: botClaudeId }],
    commentRuns: [{ id: 'crun-0271-1', number: 2, comment_id: c2, bot_id: botClaudeId, state: 'replied', session_id: botClaudeId, turn_id: 1, reply_id: c2, created: base - 4900, mode: 'reply' }],
    workBindings: [{ source: `chat-message:["${botClaudeId}","1"]`, number: 2, attempt: 1 }],
    workInputReceipts: [{ source: `message:${msgId}`, message_id: msgId, session_id: botCoderId, turn_id: 1, fingerprint: sha(Buffer.from('wir-1')) }],
    workTurns: [{ session_id: botClaudeId, turn_id: 1, number: 2, attempt: 1, bot_id: botClaudeId, kind: 'turn', status: 'completed', at: base - 7000, updated: base - 5000, tools: 1, last_tool: 'shell' }],
    workLog: [{ number: 2, data: { at: base - 5000, kind: 'report', botId: botClaudeId, text: 'Submitted verification' } }],
    workOutbox: [{ id: 'wout-0271-1', number: 2, attempt: 1, state: 'sent', text: 'Report forwarded' }],
  })

  // Sessions: full 47-event coverage on botMainId + child fork + plain .jsonl session + DSH Agent + unrelated session
  const mainSess = writeBuiltSession(dshDir, buildFullCoverageSession({
    sessionId: botMainId, cwd: wsMain, createdAt: base - 80000,
    provider: 'fixture-responses', model: 'gpt-resp-fixture',
    imageAttachment: attImg, fileAttachment: attFile,
    childSessionId: botSubChildId, nextWorkspace: wsMoved,
  }))
  const sessions = [
    mainSess,
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botMainOldSeg, cwd: wsMain, createdAt: base - 160000,
      provider: 'fixture-responses', model: 'gpt-resp-fixture',
      userText: 'Segment 0 start', assistantText: 'Segment 0 sealed.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botMainOpenPart, cwd: wsMain, createdAt: base - 40000,
      provider: 'fixture-responses', model: 'gpt-resp-fixture',
      userText: 'Parallel open part', assistantText: 'Open part active.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botSubChildId, cwd: wsMain, createdAt: base - 75000,
      provider: 'fixture-responses', model: 'gpt-resp-fixture',
      userText: 'Forked child subagent check', assistantText: 'Child fork complete.',
      parentSession: botMainId, inheritedSeed: true,
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botCoderId, cwd: wsCoder, createdAt: base - 70000,
      provider: 'local-codex-cli', model: 'default',
      userText: 'Implement P0.6 fixture generator', assistantText: 'Implemented P0.6.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: botClaudeId, cwd: wsClaude, createdAt: base - 65000,
      provider: 'local-claude-code', model: 'default',
      userText: 'Verify contracts and fixtures', assistantText: 'Verified.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: privArchId, cwd: wsArchive, createdAt: base - 250000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Archived private session', assistantText: 'Archived safely.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomCurSess, cwd: wsMain, createdAt: base - 55000,
      provider: 'fixture-responses', model: 'gpt-resp-fixture',
      userText: 'Room current part', assistantText: 'Room synced.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomId, cwd: wsMain, createdAt: base - 120000,
      provider: 'fixture-responses', model: 'gpt-resp-fixture',
      userText: 'Room earlier part', assistantText: 'Moved to new folder.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomMainSess, cwd: wsMain, createdAt: base - 50000,
      provider: 'fixture-responses', model: 'gpt-resp-fixture',
      userText: 'GodBot room turn', assistantText: 'Assigning fixture verification.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomCoderSess, cwd: wsCoder, createdAt: base - 45000,
      provider: 'local-codex-cli', model: 'default',
      userText: 'CodexGo room turn', assistantText: 'Working on fixtures.',
    })),
    // Also exercise uncompressed session.v4.jsonl format on one historical segment
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: roomCoderSeg0, cwd: wsCoder, createdAt: base - 90000,
      provider: 'local-codex-cli', model: 'default',
      userText: 'Room coder segment 0', assistantText: 'Segment 0 done.',
    }), { compressed: false }),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: dshAgentSess, cwd: wsMain, createdAt: base - 35000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Plain DSH Agent sidebar session', assistantText: 'Read-only history on migration.',
    })),
    writeBuiltSession(dshDir, buildBasicSession({
      sessionId: unrelatedSess, cwd: `${synthBase}/unrelated`, createdAt: base - 10000,
      provider: 'deepseek-official', model: 'deepseek-chat',
      userText: 'Unrelated DSH session', assistantText: 'Should not migrate.',
    })),
  ]

  buildUsageSqlite(join(teamDir, 'usage.sqlite'), {
    userVersion: 3,
    sessions: sessions.slice(0, 13).map(s => ({
      ...s,
      sealed: [botMainOldSeg, roomId, roomCoderSeg0, privArchId].includes(s.header.id),
      listed: [botMainOldSeg, roomId].includes(s.header.id) ? 1 : null,
    })),
    meteredCalls: [{
      key: `live:${botMainId}:title:1`,
      session: botMainId,
      time: base - 60000,
      provider: 'fixture-responses',
      model: 'gpt-resp-fixture',
      kind: 'title',
      input: 95,
      cacheRead: 0,
      cacheWrite: 0,
      output: 12,
    }],
    owners: [
      { session: botMainId, owner: botMainId, name: 'GodBot' },
      { session: botMainOldSeg, owner: botMainId, name: 'GodBot' },
      { session: botMainOpenPart, owner: botMainId, name: 'GodBot' },
      { session: botSubChildId, owner: botMainId, name: 'GodBot' },
      { session: botCoderId, owner: botCoderId, name: 'CodexGo' },
      { session: botClaudeId, owner: botClaudeId, name: 'ClaudeReviewer' },
      { session: roomMainSess, owner: botMainId, name: 'GodBot' },
      { session: roomCoderSess, owner: botCoderId, name: 'CodexGo' },
    ],
    kinds: [
      { session: botMainId, kind: 'chat' },
      { session: botSubChildId, kind: 'subagent' },
      { session: roomMainSess, kind: 'group' },
    ],
  })

  buildExecutionSqlite(join(teamDir, 'execution.sqlite'), {
    turns: [
      { part: botMainId, turn: 1, started_at: new Date(base - 79000).toISOString(), ended_at: new Date(base - 76000).toISOString() },
      { part: botCoderId, turn: 1, started_at: new Date(base - 69000).toISOString(), ended_at: new Date(base - 68000).toISOString() },
    ],
    events: [
      { part: botMainId, turn: 1, identity: 'message:11', data: { type: 'input', seq: 11, text: 'Inspect synthetic workspace and run checks.' } },
      { part: botMainId, turn: 1, identity: 'tool:call-' + botMainId + '-1', data: { type: 'tool', id: 'call-' + botMainId + '-1', name: 'shell', status: 'completed', exitCode: 0, durationMs: 400, input: '{"command":"echo ok"}', output: 'ok' } },
      { part: botMainId, turn: 1, identity: 'message:40', data: { type: 'text', seq: 40, text: 'Checks finished with exit code 0.', layout: [{ type: 'text', text: 'Checks finished with exit code 0.' }] } },
    ],
    restarts: [],
  })

  buildChatIndexSqlite(join(teamDir, 'chat-index.sqlite'), {
    lines: [
      { text: 'Inspect synthetic workspace and run checks.', session: botMainId, seq: 11, time: base - 79000, who: 'user' },
      { text: 'Checks finished with exit code 0.', session: botMainId, seq: 40, time: base - 76000, who: 'bot' },
    ],
    marks: [{ session: botMainId, through: 47, keep: 0, sealed: 0, turn: 1 }],
  })

  writeJson(join(dshDir, 'storages', 'workspace.json'), {
    unit: { name: 'workspace', version: 2 },
    global: {
      initialized: true,
      defaultWorkspaceId: 'ws-0271',
      workspaceIds: ['ws-0271'],
      archivedSessionIds: [botMainOldSeg, roomId, roomCoderSeg0, privArchId, unrelatedSess],
      pinnedSessionIds: [botMainId],
    },
    tables: {
      workspaces: {
        'ws-0271': { path: wsMain, title: '0.2.71 Frozen Baseline Workspace', sessionIds: [botMainId, botMainOldSeg, botMainOpenPart, botSubChildId, roomCurSess, roomId, dshAgentSess], createdAt: new Date(base - 200000).toISOString(), updatedAt: new Date(base).toISOString() },
      },
    },
  })

  writeJson(join(dshDir, 'storages', 'schedule.json'), {
    unit: { name: 'schedule', version: 2 },
    global: {},
    tables: {
      tasks: {
        'sched-0271-active': {
          record: { id: 'sched-0271-active', kind: 'cron', title: 'Hourly drift check', prompt: 'Check contract drift', scheduledAt: new Date(base + 3600000).toISOString() },
          involvedSessionIds: [botMainId],
          status: 'active',
          createdAt: new Date(base - 50000).toISOString(),
          updatedAt: new Date(base - 5000).toISOString(),
          target: { kind: 'session', sessionId: botMainId },
        },
        'sched-0271-paused': {
          record: { id: 'sched-0271-paused', kind: 'cron', title: 'Weekly audit', prompt: 'Audit', scheduledAt: new Date(base + 86400000).toISOString() },
          involvedSessionIds: [botCoderId],
          status: 'paused',
          createdAt: new Date(base - 40000).toISOString(),
          updatedAt: new Date(base - 4000).toISOString(),
          target: { kind: 'session', sessionId: botCoderId },
        },
        'sched-0271-ended': {
          record: { id: 'sched-0271-ended', kind: 'once', title: 'One-shot check', prompt: 'Ping', scheduledAt: new Date(base - 20000).toISOString() },
          involvedSessionIds: [botMainId],
          status: 'ended',
          createdAt: new Date(base - 30000).toISOString(),
          updatedAt: new Date(base - 19000).toISOString(),
          target: { kind: 'session', sessionId: botMainId },
        },
      },
    },
  })
  writeText(join(teamDir, 'workspace', 'README.md'), '# 0.2.71 Synthetic Workspace\n')

  return buildVersionMeta(rootDir, versionTag, spec, {
    dsh: 'dsh',
    home: 'home',
    teamDirectory: spec.teamDirName,
    passphrase: null,
    expectedCounts: { bots: 3, rooms: 1, privateArchives: 1, dshAgents: 1, legacyTeams: 0, legacyMembers: 0, godbotSessions: 13, nonGodbotSessions: 1, boardTables: 16, usageUserVersion: 3 },
  })
}

function buildVersionMeta(rootDir, versionTag, spec, extra) {
  const files = walkFiles(rootDir).filter(f => f.path !== 'fixture-meta.json')
  const meta = {
    schemaVersion: 1,
    version: spec.version,
    tag: versionTag,
    commit: spec.commit,
    buildId: spec.buildId,
    repo: spec.repo,
    enginesDsh: spec.enginesDsh,
    description: spec.description,
    ...extra,
    fileCount: files.length,
    totalBytes: files.reduce((sum, f) => sum + f.bytes, 0),
    files,
  }
  writeJson(join(rootDir, 'fixture-meta.json'), meta)
  return meta
}

export function generateAllFixtures({ outDir = HERE, clean = true } = {}) {
  const targetRoot = resolve(outDir)
  const builders = [
    ['v0.1.0', build010Fixture],
    ['v0.2.70', build0270Fixture],
    ['v0.2.71', build0271Fixture],
  ]
  const versions = {}
  for (const [tag, build] of builders) {
    const dir = join(targetRoot, tag)
    if (clean && existsSync(dir)) rmSync(dir, { recursive: true, force: true })
    mkdirSync(dir, { recursive: true })
    versions[tag] = build(dir)
  }

  const localScalePath = join(HERE, 'local-scale.json')
  const localScale = existsSync(localScalePath) ? JSON.parse(readFileSync(localScalePath, 'utf8')) : null
  if (localScale && targetRoot !== HERE) {
    writeText(join(targetRoot, 'local-scale.json'), readFileSync(localScalePath, 'utf8'))
  }
  const manifest = {
    schemaVersion: 1,
    baseline: {
      version: VERSIONS['v0.2.71'].version,
      commit: VERSIONS['v0.2.71'].commit,
      buildId: VERSIONS['v0.2.71'].buildId,
    },
    generator: 'test/fixtures/go-migration/generate.mjs',
    versions: Object.fromEntries(
      Object.entries(versions).map(([tag, meta]) => [
        tag,
        {
          version: meta.version,
          commit: meta.commit,
          buildId: meta.buildId,
          repo: meta.repo,
          teamDirectory: meta.teamDirectory,
          metaFile: `${tag}/fixture-meta.json`,
          metaSha256: sha(readFileSync(join(targetRoot, tag, 'fixture-meta.json'))),
          fileCount: meta.fileCount,
          totalBytes: meta.totalBytes,
          expectedCounts: meta.expectedCounts,
        },
      ]),
    ),
    localScaleFile: localScale ? 'local-scale.json' : null,
    localScaleSha256: localScale ? sha(readFileSync(localScalePath)) : null,
  }
  writeJson(join(targetRoot, 'manifest.json'), manifest)
  return manifest
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const { values } = parseArgs({ options: { out: { type: 'string' }, 'no-clean': { type: 'boolean' } } })
  const manifest = generateAllFixtures({ outDir: values.out ?? HERE, clean: !values['no-clean'] })
  console.log(JSON.stringify({ ok: true, outDir: resolve(values.out ?? HERE), versions: Object.keys(manifest.versions) }, null, 2))
}
