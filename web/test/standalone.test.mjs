import assert from 'node:assert/strict'
import { mkdtempSync, existsSync, readFileSync, rmSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import test from 'node:test'
import { createElement as h } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { createClient } from '../../src/client/model.js'
import {
  callRpc,
  extractLoginToken,
  installReadOnlyNavigationBridge,
} from '../src/transport/http-client.js'
import {
  MarkdownText,
  fileExtension,
  fileSizeText,
  projectUserText,
} from '../src/shims/dsh-primitives.js'
import { createStandaloneContext } from '../src/shell/cordis-shim.js'
import {
  paginateRequestFor,
  resolveSessionTarget,
  splitRenderSegments,
} from '../src/shell/session-helpers.js'
import { buildStandaloneWeb } from '../scripts/build.mjs'

test('extractLoginToken handles login URLs and raw tokens', () => {
  assert.equal(extractLoginToken(''), '')
  assert.equal(extractLoginToken('abc-123'), 'abc-123')
  assert.equal(
    extractLoginToken('http://127.0.0.1:41234/?token=tok_xyz#/godbot'),
    'tok_xyz',
  )
  assert.equal(
    extractLoginToken('https://127.0.0.1:9000/login?token= tok_trim '),
    'tok_trim',
  )
})

test('resolveSessionTarget selects active bot session, archived part, and group room', () => {
  const roster = {
    ready: true,
    byId: {
      'sess-main': { id: 'bot-main', name: 'Main', sessionId: 'sess-main', parts: [{ id: 'part-old-1' }] },
      'part-old-1': { id: 'bot-main', name: 'Main', sessionId: 'sess-main', parts: [{ id: 'part-old-1' }] },
    },
    roomsById: {
      'room-1': { id: 'room-1', name: 'DevGroup' },
    },
  }
  const active = resolveSessionTarget(roster, { sessionId: 'sess-main', partId: null })
  assert.equal(active.kind, 'bot')
  assert.equal(active.botId, 'bot-main')
  assert.equal(active.sessionId, 'sess-main')
  assert.equal(active.activePartId, 'sess-main')
  assert.equal(active.isArchivedPart, false)
  assert.equal(active.currentPartIndex, 1)

  const archived = resolveSessionTarget(roster, { sessionId: 'sess-main', partId: 'part-old-1' })
  assert.equal(archived.kind, 'bot')
  assert.equal(archived.sessionId, 'part-old-1')
  assert.equal(archived.partId, 'part-old-1')
  assert.equal(archived.activePartId, 'sess-main')
  assert.equal(archived.isArchivedPart, true)

  const room = resolveSessionTarget(roster, { sessionId: 'room-1', partId: null })
  assert.equal(room.kind, 'room')
  assert.equal(room.roomId, 'room-1')
  assert.equal(room.sessionId, 'room-1')
})

test('paginateRequestFor routes intra-part beforeSeq to chat and earlier parts to earlier', () => {
  const targetActive = {
    kind: 'bot',
    botId: 'bot-1',
    sessionId: 'part-current',
    isArchivedPart: false,
    currentPartIndex: 2,
  }
  assert.deepEqual(
    paginateRequestFor({ target: targetActive, cursor: { part: 2, beforeSeq: 41 } }),
    { endpoint: 'chat', payload: { botId: 'bot-1', cursor: { part: 2, beforeSeq: 41 }, inlineTools: true, turnStatuses: true } },
  )
  assert.deepEqual(
    paginateRequestFor({ target: targetActive, cursor: { part: 1 } }),
    { endpoint: 'earlier', payload: { sessionId: 'part-current', cursor: { part: 1 } } },
  )
  const targetArchived = {
    kind: 'bot',
    botId: 'bot-1',
    sessionId: 'part-0',
    partId: 'part-0',
    isArchivedPart: true,
    currentPartIndex: 2,
  }
  assert.deepEqual(
    paginateRequestFor({ target: targetArchived, cursor: { beforeSeq: 12 } }),
    { endpoint: 'chat', payload: { botId: 'bot-1', partId: 'part-0', cursor: { beforeSeq: 12 }, inlineTools: true, turnStatuses: true } },
  )
  assert.deepEqual(
    paginateRequestFor({ target: { kind: 'room', roomId: 'room-1', sessionId: 'room-1' }, cursor: { beforeSeq: 8 } }),
    { endpoint: 'room-chat', payload: { roomId: 'room-1', cursor: { beforeSeq: 8 } } },
  )

  const segs = splitRenderSegments([
    { kind: 'user', timelineId: 'u1', turn: 1 },
    { kind: 'bot', timelineId: 'b0', turn: 1 },
    { kind: 'tool', timelineId: 't1', turn: 1 },
    { kind: 'tool', timelineId: 't2', turn: 1 },
    { kind: 'user', timelineId: 'u2', turn: 2 },
    { kind: 'tool', timelineId: 't3', turn: 2 },
    { kind: 'turn-status', timelineId: 's1', turn: 2, status: 'stopped' },
    { kind: 'bot', timelineId: 'b1', turn: 2 },
    { kind: 'user', timelineId: 'u3', turn: 3 },
    { kind: 'bot', timelineId: 'b2', turn: 3 },
  ])
  assert.deepEqual(segs.map(s => [s.kind, s.items?.length ?? 1]), [
    ['standard', 2],
    ['tools', 2],
    ['standard', 1],
    ['tools', 1],
    ['turn-status', 1],
    ['standard', 1],
    ['standard', 2],
  ])
})

test('adjacent tools with the same turn number stay in their own session part', () => {
  const partOne = { kind: 'tool', turn: 1, sessionId: 'part-1', toolId: 'call-1' }
  const partTwo = { kind: 'tool', turn: 1, sessionId: 'part-2', toolId: 'call-2' }
  assert.deepEqual(splitRenderSegments([partOne, partTwo]), [
    { kind: 'tools', items: [partOne] },
    { kind: 'tools', items: [partTwo] },
  ])
})

test('callRpc normalizes standalone snapshot mode and bridges execution.history', async () => {
  const originalFetch = globalThis.fetch
  const calls = []
  globalThis.fetch = async (url, init) => {
    calls.push({ url: String(url), method: init?.method, body: init?.body ? JSON.parse(init.body) : null })
    if (String(url).endsWith('/api/godbot/snapshot')) {
      return new Response(JSON.stringify({
        ok: true,
        value: {
          version: '1.0.0-test',
          buildId: 'go-build-1',
          clientSha256: 'deadbeef',
          workspaceRuntime: { mode: 'standalone' },
        },
      }), { status: 200, headers: { 'content-type': 'application/json' } })
    }
    if (String(url).endsWith('/api/godbot/team')) {
      const body = JSON.parse(init.body)
      if (body.endpoint === 'turn-process') {
        return new Response(JSON.stringify({
          ok: true,
          value: {
            running: true,
            events: [{ kind: 'tool', toolId: 't-1', name: 'Read', state: 'ok', output: 'ok' }],
          },
        }), { status: 200, headers: { 'content-type': 'application/json' } })
      }
      if (body.endpoint === 'chat-tool') {
        return new Response(JSON.stringify({
          ok: true,
          value: { toolId: 't-1', name: 'Read', output: 'full text' },
        }), { status: 200, headers: { 'content-type': 'application/json' } })
      }
    }
    return new Response('{}', { status: 404 })
  }
  try {
    const snap = await callRpc('godbot/snapshot', { args: {} })
    assert.equal(snap.ok, true)
    assert.equal(snap.value.workspaceRuntime.mode, 'embedded')
    assert.equal(snap.value.workspaceRuntime.rawMode, 'standalone')
    assert.equal(snap.value.buildId, 'go-build-1')

    const proc = await callRpc('godbot/dispatch', {
      args: {},
      request: { action: 'execution.history', kind: 'turn', botId: 'b1', sessionId: 's1', turn: 3 },
    })
    assert.equal(proc.ok, true)
    assert.equal(proc.value.running, true)
    assert.equal(proc.value.events[0].id, 't-1')

    const tool = await callRpc('godbot/dispatch', {
      args: {},
      request: { action: 'execution.history', kind: 'tool', sessionId: 's1', toolId: 't-1' },
    })
    assert.equal(tool.ok, true)
    assert.equal(tool.value.events[0].id, 't-1')
    assert.equal(tool.value.events[0].output, 'full text')

    const batch = await callRpc('godbot/dispatch', {
      args: {},
      request: { action: 'execution.history', kind: 'turns', botId: 'b1', sessionId: 's1', turns: [3] },
    })
    assert.equal(batch.ok, true)
    assert.equal(batch.value.byTurn[3].events[0].id, 't-1')
  } finally {
    globalThis.fetch = originalFetch
  }
})

test('createClient reads process details and batches onlyTools through standalone dispatch', async (t) => {
  const calls = []
  const teamRoute = '/api/godbot/team'
  const dispatchRoute = '/api/godbot/dispatch'
  const readOnly = { ok: false, error: { code: 'bot/read-only', message: 'Read-only in P1' } }
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    const body = JSON.parse(init.body)
    calls.push({ url, body })
    if (url === dispatchRoute) {
      if (body.args?.request?.onlyTools === true) {
        return Response.json({ ok: true, value: { byTurn: {
          3: { running: false, events: [{ type: 'tool', id: 't-3' }] },
          4: { running: true, events: [{ type: 'tool', id: 't-4' }] },
        } } })
      }
      return Response.json(readOnly)
    }
    assert.equal(url, teamRoute)
    if (body.endpoint === 'chat-tool') {
      return Response.json({ ok: true, value: { name: 'Read', output: 'full text' } })
    }
    assert.equal(body.endpoint, 'turn-process')
    const { turn } = body.payload
    return Response.json({
      ok: true,
      value: { running: turn === 4, events: [{ type: 'tool', toolId: `t-${turn}` }] },
    })
  })

  const client = createClient({ rpc: { call: (_endpoint, method, args) => callRpc(method, args) } })
  const session = { botId: 'b1', sessionId: 's1' }
  const history = { ...session, action: 'execution.history' }
  const turn3 = { running: false, events: [{ type: 'tool', toolId: 't-3', id: 't-3' }] }
  const onlyTools = { ...history, turns: [3, 4], onlyTools: true }

  assert.deepEqual(await client.dispatch({ ...history, turn: 3 }), turn3)
  assert.deepEqual(
    await client.dispatch(onlyTools),
    { byTurn: {
      3: { running: false, events: [{ type: 'tool', id: 't-3' }] },
      4: { running: true, events: [{ type: 'tool', id: 't-4' }] },
    } },
  )
  assert.deepEqual(
    await client.dispatch({ ...history, turn: 4, toolId: 't-4' }),
    { events: [{ id: 't-4', type: 'tool', name: 'Read', output: 'full text' }] },
  )

  const write = { action: 'task.create', title: 'Read-only test' }
  await assert.rejects(client.dispatch(write), /^Error: bot\/read-only/)
  assert.deepEqual(await callRpc('godbot/dispatch', { request: write }), readOnly)
  assert.deepEqual(calls, [
    { url: teamRoute, body: { endpoint: 'turn-process', payload: { ...session, turn: 3 } } },
    { url: dispatchRoute, body: { args: { request: onlyTools } } },
    { url: teamRoute, body: { endpoint: 'chat-tool', payload: { ...session, turn: 4, toolId: 't-4' } } },
    { url: dispatchRoute, body: { args: { request: write } } },
    { url: dispatchRoute, body: { request: write } },
  ])
})

test('installReadOnlyNavigationBridge switches archived part when bot-open-part answers bot/read-only', async () => {
  const originalWindow = globalThis.window
  const selected = []
  globalThis.window = {
    fetch: async () => new Response(JSON.stringify({
      ok: false,
      error: { code: 'bot/read-only', message: 'Read-only in P1' },
    }), { status: 200, headers: { 'content-type': 'application/json' } }),
  }
  const restore = installReadOnlyNavigationBridge(
    () => true,
    (botId, sessionId) => selected.push({ botId, sessionId }),
  )
  try {
    const res = await globalThis.window.fetch('/api/godbot/team', {
      method: 'POST',
      body: JSON.stringify({ endpoint: 'bot-open-part', payload: { botId: 'b1', sessionId: 'part-old' } }),
    })
    const payload = await res.json()
    assert.equal(payload.ok, true)
    assert.deepEqual(selected, [{ botId: 'b1', sessionId: 'part-old' }])
  } finally {
    restore()
    globalThis.window = originalWindow
  }
})

test('createStandaloneContext separates activeTarget.partId from retained mainView session', () => {
  const ctx = createStandaloneContext({ connection: { rpc: { call: async () => ({ ok: true, value: null }) } } })
  ctx.sessions.syncFromSnapshot([{ id: 'b1', sessionId: 's-active', parts: ['part-old'] }], [{ id: 'room-1' }])
  ctx.sessions.setMainSession('s-active')
  assert.equal(ctx.sessions.list.getSnapshot().byId['s-active'].retainedBy.mainView, 1)
  ctx.sessions.setViewedPart('s-active', 'part-old')
  assert.equal(ctx.sessions.list.getSnapshot().byId['s-active'].retainedBy.mainView, 1)
  assert.deepEqual(ctx.sessions.activeTarget.getSnapshot(), { sessionId: 's-active', partId: 'part-old' })
  ctx.sessions.setMainSession('room-1')
  assert.equal(ctx.sessions.list.getSnapshot().byId['room-1'].retainedBy.mainView, 1)
  assert.deepEqual(ctx.sessions.activeTarget.getSnapshot(), { sessionId: 'room-1', partId: null })
})

test('createStandaloneContext orders Bot sessions by the host\'s part activity', () => {
  const ctx = createStandaloneContext({ connection: { rpc: { call: async () => ({ ok: true, value: null }) } } })
  const bots = [
    { id: 'b1', sessionId: 's-1', createdAt: 100 },
    { id: 'b2', sessionId: 's-2', createdAt: 200, parts: ['s-2-old'] },
  ]
  ctx.sessions.syncFromSnapshot(bots, [])
  assert.equal(ctx.sessions.list.getSnapshot().byId['s-1'].updatedAt, 100, 'falls back to when the Bot was added')
  ctx.sessions.syncFromSnapshot(bots, [], { 's-1': 5000, 's-2-old': 4000 })
  const rows = ctx.sessions.list.getSnapshot().byId
  assert.equal(rows['s-1'].updatedAt, 5000)
  assert.equal(rows['s-2-old'].updatedAt, 4000)
  assert.equal(rows['s-2'].updatedAt, 200)
  ctx.sessions.updateSessionMeta('s-1', { updatedAt: 9000 })
  ctx.sessions.syncFromSnapshot(bots, [], { 's-1': 5000 })
  assert.equal(ctx.sessions.list.getSnapshot().byId['s-1'].updatedAt, 5000, 'the host\'s time wins over a reply\'s')
  ctx.sessions.syncFromSnapshot(bots, [], {})
  assert.equal(ctx.sessions.list.getSnapshot().byId['s-1'].updatedAt, 5000, 'a restarted host that has not read the chats yet keeps the order')
})

test('the DSH Agent sidebar reads and refreshes a persisted title on the original session', () => {
  const bots = [{ id: 'bot', sessionId: 'bot-session' }]
  const agents = [{ id: 'legacy-agent', sessions: ['legacy-session', 'bot-session'] }]
  const ctx = createStandaloneContext({ connection: { rpc: { call: async () => ({ ok: true, value: null }) } },
    initialSnapshot: { bots, agents, partTitles: { 'legacy-session': 'Imported title' } } })
  const row = () => ctx.sessions.list.getSnapshot().byId['legacy-session']
  assert.equal(row().displayTitle, 'Imported title')
  ctx.sessions.setMainSession('legacy-session')
  ctx.sessions.syncFromSnapshot(bots, [], {}, agents, { 'legacy-session': 'Owner title', 'bot-session': 'Wrong owner' })
  assert.equal(row().title, 'Owner title')
  assert.equal(row().displayTitle, 'Owner title')
  assert.equal(row().id, 'legacy-session')
  assert.equal(row().retainedBy.mainView, 1)
  assert.equal(ctx.sessions.list.getSnapshot().byId['bot-session'].displayTitle, '')
  ctx.dispose()
})

test('MarkdownText sanitizes dangerous links and primitive helpers format values', () => {
  const html = renderToStaticMarkup(h(MarkdownText, {
    text: 'Check [bad](javascript:alert(1)) and [good](https://example.com) and `code`',
  }))
  assert.equal(html.includes('javascript:'), false)
  assert.equal(html.includes('href="https://example.com"'), true)
  assert.equal(html.includes('<code>code</code>') || html.includes('gb-md-inlinecode'), true)

  assert.equal(fileExtension('report.FINAL.md'), 'md')
  assert.equal(fileSizeText(2048), '2.0 KB')
  assert.equal(projectUserText('hello world'), 'hello world')
})

test('buildStandaloneWeb produces embeddable index.html and static assets', async () => {
  const tmp = mkdtempSync(path.join(os.tmpdir(), 'godbot-web-build-'))
  try {
    const res = await buildStandaloneWeb({ targetOutDir: tmp })
    assert.equal(res.files.length, 5)
    for (const file of res.files) {
      assert.ok(file.bytes > 0, `${file.path} should be non-empty`)
      assert.equal(existsSync(path.join(tmp, file.path)), true)
    }
    const indexHtml = readFileSync(path.join(tmp, 'index.html'), 'utf8')
    assert.equal(indexHtml.includes('./assets/app.js'), true)
    assert.equal(indexHtml.includes('./assets/app.css'), true)
    assert.equal(indexHtml.includes('godbot-icon-936d999aa57c.svg'), true)
  } finally {
    rmSync(tmp, { recursive: true, force: true })
  }
})
