#!/usr/bin/env node
// Exercise notice producers over an encrypted phone link with a loopback relay and fake FCM.
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { pathToFileURL } from 'node:url'
import { parseArgs } from 'node:util'
import { inspectArchive } from '../../test/e2e/artifacts.mjs'
import { channel } from '../../test/e2e/cases/WORK-BOARD.mjs'
import { buildGoHost, goHostDriver } from '../../test/e2e/go-host.mjs'
import { createHost, openBrowser, until } from '../../test/e2e/host.mjs'
import { startRelay } from '../../test/e2e/phone-relay.mjs'
import { installTicketPolicy, startTickets } from '../../test/e2e/tickets.mjs'
import { names, ticketInput } from '../../test/e2e/fixtures/ticket-client.mjs'
import {
  RelayTransport, RpcClient, SecureTransport, decryptPush, deviceIdFor,
  generateKeyPair, generatePushKey, parsePairingUri, randomToken,
} from '../../src/host/team-runtime/mobile-link.js'
import { verifyHostManifest } from './host-artifact.mjs'

const route = 'deepseek-official/deepseek-flash'
const fixtureName = 'Notice Fixture Bot'
const roomName = 'Notice Fixture Room'
const token = 'isolated-phone-notice-fcm-token'
const invocation = (name, input) => [{ type: 'tool_use', name, input }]
const pick = (rows, kind, text) => rows.find(row => row.kind === kind && (text === undefined || row.text === text))
const confirm = { type: 'confirm', id: 'continue-review', confirmLabel: 'Continue' }
const proof = 'Phone group chatter'
const namesUnderTest = ['message', 'question', 'approval', 'component-view', 'raw-view', 'group', 'done', 'board-ready', 'board-discussion']

function androidProjection(app, envelope, key, wrongKey, expected) {
  const { h: host, c: ciphertext } = envelope
  const routeData = { kind: expected.kind, host }
  for (const field of ['botId', 'roomId', 'sessionId', 'workItemId', 'commentId']) {
    if (expected[field] !== undefined) routeData[field] = expected[field]
  }
  const local = {
    title: expected.title, body: expected.body,
    channelId: ['approval', 'question', 'view'].includes(expected.kind) ? 'needs-you' : 'messages',
    data: routeData,
  }
  const serialized = JSON.stringify(envelope)
  const shapes = [
    envelope,
    { data: envelope },
    { data: { dataString: serialized } },
    { data: { body: serialized } },
  ]
  for (const payload of shapes) {
    const fields = app.pushFields(payload)
    assert.deepEqual(fields, { h: host, c: ciphertext }, 'Android extracts the unchanged relay envelope')
    const opened = app.openPush(fields, id => id === host ? key : undefined)
    assert.deepEqual(opened, expected, 'Android opens the same authenticated notice')
    assert.deepEqual(app.pushContent(opened, host), local, 'Android keeps the notification channel and route fields')
  }
  const fields = { h: host, c: ciphertext }
  assert.equal(app.openPush(fields, () => undefined), null, 'Android rejects an unknown host key')
  assert.equal(app.openPush(fields, () => wrongKey), null, 'Android rejects another phone key')
  return { channelId: local.channelId, envelopeShapes: shapes.length, routeFields: Object.keys(routeData).sort() }
}

async function capture({ artifact, browser, scratch, go, androidApp }) {
  const root = await mkdtemp(join(scratch, go ? 'go-' : 'js-'))
  const phases = {}
  const links = []
  let host, relay, tickets
  try {
    host = await createHost({ scratch, browser, reportDir: root, note: () => {} }, {}, go ? goHostDriver : undefined)
    relay = await startRelay(root, () => {})
    tickets = await startTickets()
    await installTicketPolicy(host)
    await host.install(artifact)
    await host.start()
    async function phoneSettings(endpoint, payload = {}) {
      const response = await host.post('/api/godbot/team', { endpoint, payload })
      const result = await response.json()
      assert.ok(response.ok() && result.ok, result.error?.message)
      return result.value
    }
    await phoneSettings('phone-set', { server: relay.url, on: true })
    const readPhone = () => phoneSettings('phone-set')
    await until(async () => (await readPhone()).pushAvailable, 'host negotiated push', 12_000)
    const identity = () => {
      const keys = generateKeyPair()
      return { ...keys, deviceId: deviceIdFor(keys.publicKey), accessToken: randomToken() }
    }
    async function pair() {
      const phone = identity()
      const offer = parsePairingUri((await phoneSettings('phone-pair')).pairing.uri)
      const relayLink = new RelayTransport(offer.server, {
        deviceId: phone.deviceId, identityKey: phone.publicKey, accessToken: phone.accessToken,
        targetDeviceId: offer.hostDeviceId, push: true,
      })
      const connection = new SecureTransport(relayLink, phone, { deviceId: offer.hostDeviceId, identityKey: offer.hostKey },
        { hello: { name: 'Isolated notice fixture', pairingCode: offer.code } })
      const client = new RpcClient(connection)
      links.push(client)
      await client.connect()
      return { client, relayLink, phone, offer }
    }
    const online = await pair()
    const away = await pair()
    const key = generatePushKey()
    const onlineKey = generatePushKey()
    assert.deepEqual(await online.client.rpc('push.key', { key: onlineKey }), { ok: true })
    assert.deepEqual(await away.client.rpc('push.key', { key }), { ok: true })
    assert.deepEqual(await online.relayLink.registerPush(token + '-connected', [online.offer.hostDeviceId]), { ok: true })
    assert.deepEqual(await away.relayLink.registerPush(token, [away.offer.hostDeviceId]), { ok: true })
    await away.client.close()
    await until(async () => (await readPhone()).phones.some(row => row.id === away.phone.deviceId && row.push && !row.connected),
      'the paired phone offline and still holding its key', 12_000)
    const notices = []
    online.client.onEvent(event => {
      if (event.event === 'notice') notices.push(event.data)
    })
    const hello = await online.client.rpc('bot', { endpoint: 'hello', payload: { api: [1] } })
    assert.equal(hello.ok, true)
    assert.ok(hello.value.boot)
    const lead = await host.bot('create-bot', { name: fixtureName, model: route, workDir: host.workspace })
    await until(async () => (await host.bot('chat', { botId: lead.id })).items.some(row => row.kind === 'bot'), 'intro')
    const sessionId = (await host.bot('chat', { botId: lead.id })).sessionId
    const connected = () => relay.google.messages.some(row => row.body.message.token === token + '-connected')
    const send = (id, text) => host.bot('send', { sessionId: id, text, requestId: randomToken() })
    const owner = (action, args) => host.rpc('godbot/dispatch', { request: { action, teamId: 'godbot-workspace', ...args } })
    const setupTool = (name, args, after = 'Fixture done') => {
      let sent = false
      host.model.reply = () => {
        if (sent) return after
        sent = true
        return invocation(name, args)
      }
    }
    const rows = () => relay.google.messages.flatMap(({ body, authorization }) => {
      const message = body.message
      if (message.token !== token) return []
      return [{ opened: decryptPush(key, message.data.h, message.data.c), message, authorization }]
    })
    async function phase(label, kind, body, subject, run, verify = async () => {}) {
      const begin = notices.length
      const pushes = relay.google.messages.length
      try {
        await run()
        const notice = await until(() => pick(notices.slice(begin), kind, body), label + ' online notice', 8_000)
        const cursor = await online.client.rpc('bot', { endpoint: 'notices', payload: { boot: hello.value.boot, since: notice.seq - 1 } })
        assert.equal(cursor.ok, true, label + ' notice cursor result')
        assert.equal(cursor.value.reset, false)
        assert.deepEqual(cursor.value.notices.find(row => row.seq === notice.seq), notice)
        if (kind === 'group') {
          // A subsequent encrypted notice in the done phase also proves relay progress.
          assert.equal(relay.google.messages.length, pushes)
          phases[label] = { notice, noOfflinePush: true }
          await verify(notice)
          return
        }
        const entry = await until(() => rows().find(row => row.opened.seq === notice.seq), label + ' offline push', 8_000)
        const { message, authorization, opened } = entry
        const expected = {
          v: 1, kind, title: notice.title ? notice.name + ' · ' + notice.title : notice.name ?? '',
          body: notice.text, time: notice.time, seq: notice.seq,
        }
        for (const field of ['botId', 'sessionId', 'roomId']) {
          if (notice[field] !== undefined) expected[field] = notice[field]
        }
        if (notice.workItemId && notice.commentId) {
          expected.workItemId = notice.workItemId
          expected.commentId = notice.commentId
        }
        assert.deepEqual(opened, expected)
        assert.deepEqual(Object.keys(message.data).sort(), ['c', 'h', 'v'])
        assert.equal(authorization, 'Bearer fake-access-token')
        assert.equal(message.data.h, away.offer.hostDeviceId)
        assert.equal(message.android.priority, 'HIGH')
        assert.equal(message.android.ttl, '21600s')
        assert.equal(message.android.collapse_key, kind + ':' + subject(notice))
        assert.throws(() => decryptPush(onlineKey, message.data.h, message.data.c))
        assert.equal(connected(), false)
        const android = androidApp ? androidProjection(androidApp, message.data, key, onlineKey, expected) : undefined
        phases[label] = { notice, opened, priority: message.android.priority, ttl: message.android.ttl,
          collapseKey: message.android.collapse_key, recipientAndPrivacyVerified: true, ...(android ? { android } : {}) }
        await verify(notice)
      } catch (error) {
        phases[label] = { ...phases[label], error: String(error.message), notices: notices.slice(begin) }
      }
    }
    const session = notice => notice.sessionId
    const roomSubject = notice => notice.roomId
    host.model.reply = () => 'Fixture plain reply'
    await phase('message', 'message', 'Fixture plain reply', session,
      () => send(sessionId, 'Send a short reply'),
      notice => assert.deepEqual([notice.botId, notice.sessionId, notice.name], [lead.id, sessionId, fixtureName]))
    setupTool('ask_user', { question: 'Fixture question?', options: [{ label: 'yes' }] })
    await phase('question', 'question', 'Fixture question?', session,
      () => send(sessionId, 'Ask a question'), async notice => {
        assert.equal(notice.sessionId, sessionId)
        const card = (await host.bot('state')).questions[sessionId]
        assert.equal(card.question, notice.text)
        await host.bot('answer-question', { sessionId, questionId: card.id, answer: { selected: ['yes'], custom: '' } })
        await until(async () => (await host.bot('chat', { botId: lead.id })).items.some(row => row.kind === 'bot' && row.text === 'Fixture done'), 'answered question settled')
      })
    await host.bot('connector-add', { name: 'tickets', url: tickets.url })
    const groupWorker = await host.bot('create-bot', { name: 'Peer Notice Bot', model: route })
    await until(async () => (await host.bot('chat', { botId: groupWorker.id })).items.some(row => row.kind === 'bot'), 'peer intro')
    setupTool(names.write, ticketInput('phone-approval'), 'Fixture approval settled')
    await phase('approval', 'approval', names.write, session,
      () => send(sessionId, 'Review a synthetic change'), async notice => {
        const card = (await host.bot('state')).work.approvals.find(row => row.sessionId === notice.sessionId && row.tool === notice.text)
        assert.ok(card?.answerable)
        assert.equal(tickets.calls.length, 0)
        await host.bot('approval-answer', { id: card.id, choice: 'reject' })
        await until(async () => (await host.bot('chat', { botId: lead.id })).items.some(row => row.kind === 'bot' && row.text === 'Fixture approval settled'), 'rejected approval settled')
        assert.equal(tickets.calls.length, 0)
      })
    const component = 'notice-fixture'
    await owner('components.save', { name: component, template: { title: 'Published fixture view', view: confirm } })
    await owner('components.publish', { name: component })
    await owner('components.grants', { name: component, bots: [lead.id], functions: [] })
    function observeView(title, acknowledgement) {
      return async notice => {
        assert.equal(notice.sessionId, sessionId)
        const card = (await host.bot('state')).views[sessionId]
        assert.equal(card.title, title)
        assert.deepEqual(card.view, confirm)
        const result = await online.client.rpc('bot', { endpoint: 'view-reply',
          payload: { sessionId, viewId: card.id, action: confirm.id, values: { confirmed: true } } })
        assert.ok(result.ok, JSON.stringify(result.error))
        await until(async () => (await host.bot('chat', { botId: lead.id })).items.some(row => row.kind === 'bot' && row.text === acknowledgement), 'answered view settled')
      }
    }
    setupTool('show_component', { name: component }, 'Fixture component settled')
    await phase('component-view', 'view', 'Published fixture view', session,
      () => send(sessionId, 'Show the published component'), observeView('Published fixture view', 'Fixture component settled'))
    setupTool('show_view', { title: 'Direct fixture view', view: confirm }, 'Fixture view settled')
    await phase('raw-view', 'view', 'Direct fixture view', session,
      () => send(sessionId, 'Show a direct view'), observeView('Direct fixture view', 'Fixture view settled'))
    const guardChecks = []
    for (const row of [
      { title: 'Fixture read-only view', view: { type: 'text', text: 'No action' }, projected: true },
      { title: 'Fixture incompatible wait option', view: confirm, await_reply: false, projected: false },
      ...(go ? [{ title: 'Fixture disallowed HTML', view: { type: 'html', html: '<p>fixture</p>', summary: 'fixture' }, projected: false }] : []),
    ]) {
      const { projected, ...args } = row
      const after = 'Finished ' + row.title
      const begin = notices.length
      try {
        setupTool('show_view', args, after)
        await send(sessionId, 'Try ' + row.title)
        const chat = await until(async () => {
          const chat = await host.bot('chat', { botId: lead.id })
          if (chat.items.some(item => item.kind === 'bot' && item.text === after)) return chat
        }, row.title + ' tool call completed', 8_000)
        assert.equal(chat.items.some(item => item.kind === 'view' && item.title === row.title), projected)
        assert.equal((await host.bot('state')).views?.[sessionId], undefined)
        assert.ok(!notices.slice(begin).some(row => row.kind === 'view'))
        guardChecks.push({ title: row.title, projected, noWaitingCard: true })
      } catch (error) {
        guardChecks.push({ title: row.title, error: String(error.message) })
      }
    }
    const room = await host.bot('create-room', { name: roomName, members: [lead.id, groupWorker.id] })
    host.model.reply = () => proof
    await phase('group', 'group', proof, roomSubject, () => send(room.id, '@' + fixtureName + ' add group chatter'),
      notice => assert.deepEqual([notice.botId, notice.roomId, notice.title], [lead.id, room.id, roomName]))
    await until(async () => !(await host.bot('room-chat', { roomId: room.id })).running, 'group chatter settled')
    setupTool('bash', { description: 'Write an isolated fixture result', command: "printf 'fixture result\n' > phone-notice-proof.txt" }, '[PASS]')
    await phase('done', 'done', '', roomSubject, () => send(room.id, '@' + fixtureName + ' produce the fixture file and then be silent'),
      async notice => {
        assert.deepEqual([notice.botId, notice.roomId, notice.title], [lead.id, room.id, roomName])
        assert.equal(await readFile(join(host.workspace, 'phone-notice-proof.txt'), 'utf8'), 'fixture result\n')
        const finished = (await host.bot('room-chat', { roomId: room.id })).items.findLast(item => item.event === 'done')
        assert.equal(finished.botId, lead.id)
        if (go) {
          assert.equal(finished.changes.files[0].path, 'phone-notice-proof.txt')
          assert.equal(finished.changes.workspace, undefined)
          assert.deepEqual([finished.changes.sessionId, finished.changes.turn], [finished.work.sessionId, finished.work.turn])
        }
      })
    const runData = await host.bot('room-chat', { roomId: room.id })
    const seed = (await host.bot('chat', { botId: lead.id })).items.find(item => item.kind === 'user' && item.text === 'Send a short reply')
    assert.ok(seed?.seq)
    const card = await channel(host, 'board-action', { op: 'create', title: 'Phone notice fixture card', requestId: 'phone-origin-create',
      origin: { botId: lead.id, sessionId, messageId: String(seed.seq), turnId: seed.turn } })
    const dispatch = () => channel(host, 'board-action', { id: card.id, op: 'dispatch', owner: groupWorker.id,
      criteria: 'Produce one synthetic line.', version: card.version, requestId: 'phone-origin-dispatch' })
    const cardSubject = notice => notice.workItemId
    host.model.reply = () => 'Isolated assignment evidence.'
    await phase('board-ready', 'done', card.id + ' · 待验收', cardSubject, dispatch, async notice => {
      assert.deepEqual([notice.workItemId, notice.botId, notice.sessionId], [card.id, lead.id, sessionId])
      assert.equal(notice.commentId, undefined)
      const stored = await channel(host, 'board-item', { id: card.id })
      assert.equal(stored.phase, 'review')
      assert.equal(stored.evidence, 'Isolated assignment evidence.')
      await dispatch()
    })
    const discussionBody = 'Isolated discussion reply.'
    host.model.reply = () => discussionBody
    const post = () => channel(host, 'board-comment', { id: card.id, op: 'post', body: 'Explain the synthetic evidence',
      requestId: 'phone-origin-comment' })
    let parent
    await phase('board-discussion', 'message', card.id + ' · ' + discussionBody, cardSubject,
      async () => { parent = await post() }, async notice => {
        const thread = await channel(host, 'board-discussion', { id: card.id, thread: parent.commentId })
        const reply = thread.entries.find(entry => entry.body === discussionBody)
        assert.deepEqual([notice.workItemId, notice.commentId, notice.botId, notice.sessionId],
          [card.id, reply.id, groupWorker.id, reply.conversation.sessionId])
        assert.deepEqual(await post(), parent)
      })
    host.model.reply = () => 'Fixture delivery count barrier'
    await send(sessionId, 'Check the notice count after both request retries')
    await until(() => rows().some(({ opened }) => opened.kind === 'message' && opened.body === 'Fixture delivery count barrier'),
      'a later real FCM receipt', 8_000)
    const pushed = rows().map(({ opened }) => opened)
    const duplicates = {
      pushes: pushed.length - new Set(pushed.map(row => row.seq)).size,
      boardReady: pushed.filter(row => row.kind === 'done' && row.body === card.id + ' · 待验收').length,
      boardDiscussion: pushed.filter(row => row.kind === 'message' && row.body === card.id + ' · ' + discussionBody).length,
    }
    return { version: artifact.version, buildId: artifact.buildId, sha256: artifact.sha256,
      ...(artifact.archiveSha256 ? { archiveSha256: artifact.archiveSha256, manifestSha256: artifact.manifestSha256 } : {}),
      phases, guardChecks, onlineNoticeKinds: [...new Set(notices.map(row => row.kind))].sort(),
      offlinePushKinds: [...new Set(rows().map(({ opened }) => opened.kind))].sort(),
      groupOnlyOnline: !pushed.some(row => row.kind === 'group'), connectedDeviceExcluded: !connected(), duplicates,
      groupItems: runData.items, groupFile: await readFile(join(host.workspace, 'phone-notice-proof.txt'), 'utf8').catch(() => null) }
  } finally {
    for (const link of links) await link.close().catch(() => {})
    try {
      await host?.close()
    } finally {
      try { await tickets?.close() } finally { await relay?.close() }
    }
  }
}

const { values } = parseArgs({ options: {
  baseline: { type: 'string' }, candidate: { type: 'string' }, 'go-publisher-key': { type: 'string' },
  output: { type: 'string' }, 'build-go': { type: 'boolean' }, 'android-app-checkout': { type: 'string' },
} })
const { baseline, candidate, 'go-publisher-key': key, 'build-go': build, output } = values
if (!baseline || !output || (!build && (!candidate || !key))) {
  throw new Error('Usage: compare-phone-notices.mjs --baseline FROZEN --candidate MANIFEST --go-publisher-key FILE --output FILE [--android-app-checkout PATH]')
}
const checkout = values['android-app-checkout']
let androidApp
let androidProjectionEvidence
if (checkout) {
  // Load the pure functions the Android background task calls after receiving an Expo payload.
  const revision = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: checkout, encoding: 'utf8' }).trim()
  const changes = execFileSync('git', ['status', '--porcelain', '--', 'src/team', 'godbot/link'],
    { cwd: checkout, encoding: 'utf8' })
  assert.equal(changes, '', 'Android notification and Link sources must be clean')
  androidApp = await import(pathToFileURL(resolve(checkout, 'src/team/push-payload.ts')).href)
  androidProjectionEvidence = { revision, scope: 'source payload parsing, decryption and local notification data from relay fixture envelopes' }
}
const scratch = await mkdtemp(join(tmpdir(), 'godbot-phone-notice-contract-'))
let browser
try {
  const jsPackage = await inspectArchive(baseline)
  assert.equal(jsPackage.version, '0.2.71')
  const platform = process.platform + '-' + (process.arch === 'x64' ? 'amd64' : process.arch)
  const artifact = build ? await buildGoHost(scratch)
    : (await verifyHostManifest(candidate, await readFile(key, 'utf8'), { destination: scratch, platform })).artifact
  browser = (await openBrowser()).browser
  async function side(artifact, go) {
    try { return await capture({ artifact, browser, scratch, go, androidApp }) }
    catch (e) { return { version: artifact.version, buildId: artifact.buildId, error: e.stack } }
  }
  const js = await side(jsPackage, false)
  const go = await side(artifact, true)
  const problems = []
  for (const [label, value] of Object.entries({ js, go })) {
    if (value.error) problems.push({ label, error: value.error })
    for (const name of namesUnderTest) {
      if (!value.phases?.[name] || value.phases[name].error) problems.push({ label, name, error: value.phases?.[name]?.error ?? 'unobserved' })
    }
    if (!value.groupOnlyOnline || !value.connectedDeviceExcluded) problems.push({ label, error: 'notification delivery exclusions failed' })
    for (const { title, error } of value.guardChecks ?? []) if (error) problems.push({ label, title, error })
    if (value.duplicates?.pushes !== 0 || value.duplicates.boardReady !== 1 || value.duplicates.boardDiscussion !== 1) {
      problems.push({ label, error: 'unexpected push count after idempotent retries', ...value.duplicates })
    }
  }
  function contract(phase) {
    if (!phase?.opened) return null
    const { opened, notice, ttl, priority, collapseKey } = phase
    return { keys: Object.keys(opened).sort(), kind: opened.kind, ttl, priority, title: opened.title,
      body: notice.workItemId ? opened.body.replace(notice.workItemId, 'GB-<id>') : opened.body,
      collapseBy: collapseKey.startsWith(opened.kind + ':')
        ? ['workItemId', 'sessionId', 'roomId', 'botId'].find(field => notice[field] === collapseKey.slice(opened.kind.length + 1)) : '' }
  }
  for (const name of namesUnderTest) {
    const oldShape = contract(js.phases?.[name])
    const newShape = contract(go.phases?.[name])
    if (JSON.stringify(oldShape) !== JSON.stringify(newShape)) problems.push({ name, oldShape, newShape })
  }
  await writeFile(output, JSON.stringify({ js, go, ...(androidProjectionEvidence ? { androidProjectionEvidence } : {}), problems, passed: !problems.length }, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
  process.exitCode = problems.length === 0 ? 0 : 1
} finally {
  try { await browser?.close() } finally { await rm(scratch, { recursive: true, force: true }) }
}
