// The read-only reference scenario: two isolated Hosts on the frozen 0.2.71 package,
// fake model, update source and outbound proxy (seams.mjs), and every read-only team
// endpoint the release suite never calls, each answered with data where the endpoint
// has data to give, and in its empty and refused states.
//
// Each sample is one real `POST /api/godbot/team` with its HTTP status and body. The
// scenario checks each answer as it goes, so a capture that did not reach the state it
// meant to sample fails instead of recording the wrong thing.
import assert from 'node:assert/strict'
import { cp, mkdir, readFile, readdir, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { createHost, until } from '../../e2e/host.mjs'
import { startMessagesModel, startOutboundProxy, startUpdateSource, refusesThrough, writeFakeNpm } from './seams.mjs'

const PNG = Buffer.from('89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000a49444154789c63000100000500010d0a2db40000000049454e44ae426082', 'hex')
const PNG_URL = 'data:image/png;base64,' + PNG.toString('base64')
export const FAKE_STARS = 42
export const FAKE_VERIFIED_DSH = '0.2.2-rc.6'
const PASSPHRASE = 'reference-passphrase-0271'
const distinct = list => [...new Map(list.map(item => [JSON.stringify(item), item])).values()].sort((a, b) => JSON.stringify(a).localeCompare(JSON.stringify(b)))

// The fixture model's script, by the last marker the newest user text names (a group
// prompt carries earlier lines too). After one of the scripted tools it reports done.
const SCRIPT = {
  'THINK-FIRST': () => [{ type: 'thinking', thinking: 'Considering the reference question carefully before answering it.' }, { type: 'text', text: 'Reference answer after thinking.' }],
  'WRITE-FILE': () => [{ type: 'tool_use', name: 'write', input: { file_path: 'group-notes.md', content: '# Group notes\n\nLine one.\nLine two.\n' } }],
  'LONG-POST': () => 'Long reference post. ' + 'Paragraph of reference text for the long post. '.repeat(400),
  'SHOW-CHART': () => 'Here is the chart:\n\n![chart](chart.png)\n',
  'PRESENT-NOTES': () => [{ type: 'tool_use', name: 'present', input: { files: [{ path: 'report.md' }] } }],
  'ASK-WRITER': () => [{ type: 'tool_use', name: 'message_bot', input: { to: 'Writer', topic: 'Reference request', message: 'Reference request from Reader. ' + 'Detailed context for the request. '.repeat(700) } }],
}
const SCRIPTED_TOOLS = new Set(['write', 'present', 'message_bot'])
const textOf = message => (typeof message.content === 'string' ? message.content
  : message.content.map(block => (block.type === 'text' ? block.text : '')).join(' '))
export function scriptedReply(body) {
  const previous = body.messages.at(-2)
  if (previous?.role === 'assistant' && Array.isArray(previous.content) && previous.content.some(block => block.type === 'tool_use' && SCRIPTED_TOOLS.has(block.name))) {
    return 'Reference tool step finished.'
  }
  const user = body.messages.findLast(message => message.role === 'user')
  const text = user ? textOf(user) : ''
  let chosen
  let at = -1
  for (const marker of Object.keys(SCRIPT)) {
    const index = text.lastIndexOf(marker)
    if (index > at) { at = index; chosen = marker }
  }
  return chosen ? SCRIPT[chosen]() : 'Reference model acknowledged the request.'
}

/**
 * Runs the scenario. `browser` is a Playwright browser, `scratch` a private directory.
 * @returns {Promise<{ samples: object[], receipts: object, hosts: object[] }>}
 */
export async function captureReadOnly({ candidate, browser, scratch, note = () => {}, log = () => {}, exportDir }) {
  const samples = []
  const hosts = []
  const seams = []
  const call = async (host, endpoint, payload = {}) => {
    const response = await host.post('/api/godbot/team', { endpoint, payload }, { timeout: 45_000 })
    return { status: response.status(), body: await response.json() }
  }
  // One recorded sample. `expect(body)` must hold, or the capture fails.
  const sample = async (host, id, endpoint, payload, kind, expect) => {
    const response = await call(host, endpoint, payload)
    try {
      assert.equal(response.status, 200, `${id}: HTTP status`)
      expect(response.body)
    } catch (error) {
      throw new Error(`${id}: ${error.message}\n${JSON.stringify(response.body).slice(0, 600)}`)
    }
    samples.push({ id, endpoint, kind, host: hosts.indexOf(host) + 1, request: { payload }, response })
    log(`${id} → ${response.body.ok ? 'ok' : response.body.error?.code}`)
    return response.body.value
  }
  const ok = check => body => { assert.equal(body.ok, true, 'expected ok'); check?.(body.value) }
  const refused = code => body => { assert.equal(body.ok, false, 'expected a refusal'); assert.equal(body.error.code, code) }
  const value = async (host, endpoint, payload) => {
    const { body } = await call(host, endpoint, payload)
    if (!body.ok) throw new Error(`${endpoint}: ${body.error.code} ${body.error.message}`)
    return body.value
  }

  try {
    let githubDown = false
    const proxy = await startOutboundProxy(join(scratch, 'certificates'), {
      github: ({ method, path }) => (githubDown ? { status: 503, body: { message: 'Service Unavailable' } }
        : method === 'GET' && path === '/repos/renjiegod/godbot'
        ? { status: 200, body: { full_name: 'renjiegod/godbot', stargazers_count: FAKE_STARS } }
        : { status: 404, body: { message: 'Not Found' } }),
    })
    seams.push(proxy)
    const updates = await startUpdateSource(candidate, { verifiedDsh: FAKE_VERIFIED_DSH })
    seams.push(updates)
    const model = await startMessagesModel()
    model.reply = scriptedReply
    seams.push(model)
    const isolated = extra => ({
      env: { ...proxy.env(), GODBOT_UPDATE_CHECK: '1', GODBOT_UPDATE_API: updates.url },
      patch: [
        { id: 'llm-deepseek', config: { baseURL: model.url + '/' } },
        { id: 'godbot', config: { teamWorkspace: { updateApi: updates.url, ...extra } } },
      ],
    })
    const makeHost = async (extra = {}) => {
      const host = await createHost({ scratch, browser, reportDir: scratch, note }, isolated(extra))
      hosts.push(host)
      return host
    }

    // ----- Host 1: a team with data -----
    const main = await makeHost()
    const npmLog = join(scratch, 'npm-install.log')
    await writeFakeNpm(main.bin, npmLog)
    await main.install(candidate)
    await main.start()

    // Before anything exists: the empty and refused answers.
    await sample(main, 'avatar.unknown-bot', 'avatar', { botId: 'session-00000000-0000-4000-8000-000000000000' }, 'refused', refused('bot/not-found'))
    await sample(main, 'avatar-library.empty', 'avatar-library', {}, 'empty', ok(v => assert.deepEqual(v, { items: [], total: 0, next: 0 })))
    await sample(main, 'secret-store.plaintext', 'secret-store', {}, 'data', ok(v => assert.equal(v.mode, 'plaintext')))
    await sample(main, 'secret-unlock.short-passphrase', 'secret-unlock', { passphrase: 'short' }, 'refused', refused('bot/refused'))
    await sample(main, 'thinking.unknown-session', 'thinking', { sessionId: 'session-00000000-0000-4000-8000-000000000000', turn: 1 }, 'empty', ok(v => assert.equal(v, null)))
    await sample(main, 'thinking.no-turn', 'thinking', { sessionId: 'session-00000000-0000-4000-8000-000000000000' }, 'empty', ok(v => assert.equal(v, null)))
    await sample(main, 'changes-check.unknown', 'changes-check', { sessionId: 'session-00000000-0000-4000-8000-000000000000', seq: 1 }, 'empty', ok(v => assert.equal(v, false)))
    await sample(main, 'changes-summary.unknown', 'changes-summary', { sessionId: 'session-00000000-0000-4000-8000-000000000000', seq: 1 }, 'refused', refused('bot/refused'))
    await sample(main, 'changes-diff.unknown', 'changes-diff', { sessionId: 'session-00000000-0000-4000-8000-000000000000', seq: 1, index: 0 }, 'refused', refused('bot/refused'))
    await sample(main, 'exchange-text.unknown', 'exchange-text', { id: '00000000-0000-4000-8000-000000000000' }, 'refused', refused('bot/stale'))
    await sample(main, 'file-text.no-file', 'file-text', {}, 'refused', refused('bot/invalid'))
    await sample(main, 'file-text.unreadable', 'file-text', { file: { attachmentId: 'sha256:' + '0'.repeat(64), name: 'missing.txt' } }, 'refused', refused('bot/unavailable'))
    await sample(main, 'group-rows-many.unknown-room', 'group-rows-many', { roomId: 'session-00000000-0000-4000-8000-000000000000', ranges: [{ from: 0 }] }, 'empty',
      ok(v => assert.deepEqual(v, [{ rows: [], open: false, speaking: [] }])))
    await sample(main, 'group-rows-many.no-ranges', 'group-rows-many', { roomId: 'session-00000000-0000-4000-8000-000000000000' }, 'empty', ok(v => assert.deepEqual(v, [])))
    await sample(main, 'provider-models.no-endpoint', 'provider-models', {}, 'refused', refused('bot/invalid'))
    await sample(main, 'image.unknown-session', 'image', { sessionId: 'session-00000000-0000-4000-8000-000000000000', attachmentId: 'sha256:' + '0'.repeat(64) }, 'refused', refused('bot/not-found'))
    await sample(main, 'markdown-image.no-path', 'markdown-image', { sessionId: 'session-00000000-0000-4000-8000-000000000000' }, 'refused', refused('bot/invalid'))
    await sample(main, 'markdown-image.unknown-session', 'markdown-image', { sessionId: 'session-00000000-0000-4000-8000-000000000000', path: 'chart.png' }, 'refused', refused('bot/not-found'))
    await sample(main, 'file-download.no-file', 'file-download', { sessionId: 'session-00000000-0000-4000-8000-000000000000' }, 'refused', refused('bot/invalid'))
    await sample(main, 'file-download.bad-offset', 'file-download', { sessionId: 'session-00000000-0000-4000-8000-000000000000', attachmentId: 'x', offset: -1 }, 'refused', refused('bot/invalid'))
    await sample(main, 'file-download.unknown-session', 'file-download', { sessionId: 'session-00000000-0000-4000-8000-000000000000', attachmentId: 'sha256:' + '0'.repeat(64) }, 'refused', refused('bot/not-found'))
    // Computer use is off on a test Host: no screen is ever captured.
    await sample(main, 'computer-shot.off', 'computer-shot', {}, 'empty', ok(v => assert.equal(v, null)))
    await sample(main, 'browser-wait.off', 'browser-wait', { clientId: 'reference-window' }, 'refused', refused('bot/browser-off'))
    await sample(main, 'browser-result.off', 'browser-result', { id: 'read-1', ok: true, page: {} }, 'refused', refused('bot/browser-off'))
    // Nothing is offered until a check has read the release feed.
    await sample(main, 'dsh-update-install.nothing-offered', 'dsh-update-install', {}, 'refused', refused('bot/refused'))

    // External reads through the seams.
    await sample(main, 'repo-stars.count', 'repo-stars', {}, 'data', ok(v => assert.equal(v, FAKE_STARS)))
    await value(main, 'update-check', { fresh: true })
    await sample(main, 'dsh-update-install.installing', 'dsh-update-install', {}, 'data', ok(v => {
      assert.equal(v.phase, 'installing')
      assert.equal(v.verified, FAKE_VERIFIED_DSH)
    }))
    await until(async () => (await value(main, 'update-check', {})).dsh?.phase === 'installed', 'the fake npm install to finish', 20_000)

    // A team: Reader (with a photo) and Writer, both in the Host's git workspace so
    // their file changes have a review.
    const reader = await value(main, 'create-bot', { name: 'Reader', model: 'deepseek-official/deepseek-flash', workDir: main.workspace, avatar: { image: PNG_URL } })
    const writer = await value(main, 'create-bot', { name: 'Writer', model: 'deepseek-official/deepseek-flash', workDir: main.workspace })
    for (const bot of [reader, writer]) {
      await until(async () => (await value(main, 'chat', { botId: bot.id })).items?.some(item => item.kind === 'bot'), bot.name + ' greeted the user', 60_000)
    }
    await sample(main, 'avatar.photo', 'avatar', { botId: reader.id }, 'data', ok(v => assert.equal(v.image, PNG_URL)))
    await sample(main, 'avatar.none', 'avatar', { botId: writer.id }, 'empty', ok(v => assert.equal(v.ref, null)))
    await value(main, 'avatar-import', { items: [{ name: 'Reference photo', image: PNG_URL }] })
    await sample(main, 'avatar-library.one', 'avatar-library', {}, 'data', ok(v => assert.equal(v.total, 1)))
    await sample(main, 'avatar-library.past-end', 'avatar-library', { offset: 5, limit: 2 }, 'empty', ok(v => assert.deepEqual(v.items, [])))

    // A turn that thinks, and the greeting turn that did not.
    const readerChat = (await value(main, 'state', {})).bots.find(bot => bot.id === reader.id).sessionId
    await value(main, 'send', { sessionId: reader.id, text: 'THINK-FIRST about the reference question.' })
    const thought = await until(async () => (await value(main, 'chat', { botId: reader.id })).items.find(item => item.text === 'Reference answer after thinking.'), 'the thinking reply', 60_000)
    await sample(main, 'thinking.measured', 'thinking', { sessionId: readerChat, turn: thought.turn }, 'data', ok(v => assert.ok(Number.isInteger(v.ms) && v.ms > 0)))
    await sample(main, 'thinking.no-reasoning', 'thinking', { sessionId: readerChat, turn: 1 }, 'empty', ok(v => assert.deepEqual(v, {})))

    // A photo in the chat, and a Markdown image the Bot names from its workspace.
    await writeFile(join(main.workspace, 'chart.png'), PNG)
    const staged = await value(main, 'stage-image', { mediaType: 'image/png', data: PNG.toString('base64') })
    await value(main, 'send', { sessionId: reader.id, text: 'SHOW-CHART for this photo', images: [staged.id] })
    const shown = await until(async () => {
      const items = (await value(main, 'chat', { botId: reader.id })).items
      return items.at(-1)?.text?.includes('chart.png') ? items : undefined
    }, 'the chart reply', 60_000)
    const photo = shown.findLast(item => item.kind === 'user').imageRefs[0]
    await sample(main, 'image.full', 'image', { sessionId: readerChat, attachmentId: photo.attachmentId }, 'data', ok(v => assert.equal(v.data, PNG.toString('base64'))))
    await sample(main, 'image.preview', 'image', { sessionId: readerChat, attachmentId: photo.attachmentId, preview: true }, 'data', ok(v => assert.equal(v.mime, 'image/png')))
    await sample(main, 'image.unknown-attachment', 'image', { sessionId: readerChat, attachmentId: 'sha256:' + '0'.repeat(64) }, 'refused', refused('bot/not-found'))
    await sample(main, 'markdown-image.workspace', 'markdown-image', { sessionId: readerChat, path: 'chart.png' }, 'data', ok(v => assert.equal(v.bytes, PNG.toString('base64'))))
    await sample(main, 'markdown-image.unchanged', 'markdown-image', { sessionId: readerChat, path: 'chart.png', knownRev: `${PNG.length}:ebf4f635a17d10d6` }, 'data', ok(v => assert.equal(v.unchanged, true)))
    await sample(main, 'markdown-image.missing', 'markdown-image', { sessionId: readerChat, path: 'absent.png' }, 'refused', body => assert.equal(body.ok, false))
    await sample(main, 'markdown-image.scheme', 'markdown-image', { sessionId: readerChat, path: 'https://example.invalid/chart.png' }, 'refused', refused('bot/invalid'))
    const outside = join(scratch, 'outside.png')
    await writeFile(outside, PNG)
    await sample(main, 'markdown-image.outside-workspace', 'markdown-image', { sessionId: readerChat, path: outside }, 'refused', refused('bot/forbidden'))

    // A presented deliverable.
    await writeFile(join(main.workspace, 'report.md'), '# Reference report\n\nPresented to the user.\n')
    await value(main, 'send', { sessionId: reader.id, text: 'PRESENT-NOTES now' })
    const presented = await until(async () => (await value(main, 'chat', { botId: reader.id })).items.findLast(item => item.files?.length)?.files[0], 'the presented file', 60_000)
    await sample(main, 'file-download.presented', 'file-download', { sessionId: presented.sessionId, seq: presented.seq, index: presented.index }, 'data',
      ok(v => assert.equal(Buffer.from(v.bytes, 'base64').toString(), '# Reference report\n\nPresented to the user.\n')))
    await sample(main, 'file-download.presented-chunk', 'file-download', { sessionId: presented.sessionId, seq: presented.seq, index: presented.index, offset: 0 }, 'data', ok(v => assert.equal(v.done, true)))
    await sample(main, 'file-download.presented-other-session', 'file-download', { sessionId: (await value(main, 'state', {})).bots.find(bot => bot.id === writer.id).sessionId, seq: presented.seq, index: 0 }, 'refused', refused('bot/not-found'))

    // A Bot-to-Bot request long enough to travel as a file.
    await value(main, 'send', { sessionId: reader.id, text: 'ASK-WRITER about the reference request' })
    const exchange = await until(async () => (await value(main, 'exchange', { a: reader.id, b: writer.id }))?.find(entry => entry.from === reader.id), 'the request to Writer', 60_000)
    // Ledger exchanges are found through their pair; the id alone names only the
    // older team-wide list.
    await sample(main, 'exchange-text.by-pair', 'exchange-text', { id: exchange.id, a: reader.id, b: writer.id }, 'data', ok(v => assert.ok(v.text.startsWith('Reference request from Reader.'))))
    await sample(main, 'exchange-text.reversed-pair', 'exchange-text', { id: exchange.id, a: writer.id, b: reader.id }, 'data', ok(v => assert.ok(v.text.startsWith('Reference request from Reader.'))))
    await sample(main, 'exchange-text.id-without-pair', 'exchange-text', { id: exchange.id }, 'refused', refused('bot/stale'))
    // The long request went as a file (attachLong); the dialogs read it through file-text.
    const long = exchange.files?.[0]
    assert.ok(long, 'the long request to Writer travelled as a file')
    await sample(main, 'file-text.long-message', 'file-text', { file: long }, 'data', ok(v => assert.ok(v.text.startsWith('Reference request from Reader.'))))

    // A group: Reader changes a file, Writer answers.
    const room = await value(main, 'create-room', { members: [reader.id, writer.id], name: 'Reference group' })
    await value(main, 'send', { sessionId: room.id, text: '@Reader WRITE-FILE please' })
    await until(async () => (await value(main, 'room-chat', { roomId: room.id })).items.some(item => item.botId === reader.id), 'Reader in the group', 60_000)
    await value(main, 'send', { sessionId: room.id, text: '@Writer LONG-POST please' })
    await until(async () => (await value(main, 'room-chat', { roomId: room.id })).items.some(item => item.botId === writer.id), 'Writer in the group', 60_000)
    const ranges = [{ from: 0 }, { from: 1 }, { from: 2 }, { from: 0, to: 2 }]
    const views = await sample(main, 'group-rows-many.ranges', 'group-rows-many', { roomId: room.id, ranges }, 'data', ok(v => assert.equal(v.length, ranges.length)))
    const changes = views.flatMap(view => view.rows).find(row => row.changes)?.changes
    assert.ok(changes, 'a group row carries Reader\'s changes')
    await sample(main, 'changes-check.available', 'changes-check', { sessionId: changes.sessionId, seq: changes.seq }, 'data', ok(v => assert.equal(v, true)))
    await sample(main, 'changes-summary.turn', 'changes-summary', { sessionId: changes.sessionId, seq: changes.seq }, 'data', ok(v => assert.equal(v.files.length, 1)))
    await sample(main, 'changes-diff.file', 'changes-diff', { sessionId: changes.sessionId, seq: changes.seq, index: 0 }, 'data', ok(v => assert.ok(JSON.stringify(v).includes('Line two.'))))
    await sample(main, 'changes-diff.no-such-file', 'changes-diff', { sessionId: changes.sessionId, seq: changes.seq, index: 7 }, 'refused', refused('bot/refused'))

    // Models a custom endpoint offers (the fixture model's /models).
    await sample(main, 'provider-models.discovered', 'provider-models', { baseURL: model.url, api: 'anthropic-messages', key: 'reference-provider-key' }, 'data', ok())

    // An encrypted secrets file, locked after a restart.
    await value(main, 'secret-encrypt', { passphrase: PASSPHRASE })
    await sample(main, 'secret-store.encrypted', 'secret-store', {}, 'data', ok(v => assert.equal(v.mode, 'encrypted')))
    await main.restart()
    await sample(main, 'secret-store.locked', 'secret-store', {}, 'data', ok(v => assert.equal(v.locked, true)))
    await sample(main, 'secret-unlock.wrong-passphrase', 'secret-unlock', { passphrase: 'not-the-passphrase' }, 'refused', body => assert.equal(body.ok, false))
    await sample(main, 'secret-unlock.passphrase', 'secret-unlock', { passphrase: PASSPHRASE }, 'data', ok())
    await sample(main, 'secret-store.unlocked', 'secret-store', {}, 'data', ok(v => assert.equal(v.locked, false)))

    // The first host's data, for a Go host to import and answer the same requests.
    if (exportDir) {
      await main.stop()
      await exportHost(main, exportDir)
      // The first host's samples with their real IDs and paths, to replay on the import.
      await writeFile(join(exportDir, 'samples-raw.json'), JSON.stringify(samples.filter(entry => entry.host === 1), null, 2) + '\n')
    }

    // ----- Host 2: Bot browsers on (as in the desktop window) -----
    const windowHost = await makeHost({ browser: true })
    await windowHost.install(candidate)
    await windowHost.start()
    // GitHub failing: a Host that never read the count answers null.
    githubDown = true
    await sample(windowHost, 'repo-stars.github-unavailable', 'repo-stars', {}, 'empty', ok(v => assert.equal(v, null)))
    githubDown = false
    await sample(windowHost, 'browser-wait.no-client', 'browser-wait', {}, 'refused', refused('bot/invalid'))
    await sample(windowHost, 'browser-wait.idle', 'browser-wait', { clientId: 'reference-window', open: {} }, 'empty', ok(v => assert.deepEqual(v.requests, [])))
    await sample(windowHost, 'browser-result.unknown-read', 'browser-result', { id: 'read-404', ok: true, page: { url: 'https://example.invalid/' } }, 'empty', ok())

    // What reached outside the Hosts: only the fake GitHub, and the proxy refuses the rest.
    const refusal = await refusesThrough(proxy.url, 'example.com:443')
    return {
      samples,
      hosts: hosts.map((host, index) => ({ host: index + 1, browsers: index === 1 })),
      // As sets: background update checks poll the feed, and DSH asks npm for its
      // prefix, a timing-dependent number of times.
      receipts: {
        github: distinct(proxy.exchanges),
        refusedOutbound: distinct(proxy.refused),
        proxyRefusalCheck: refusal,
        updateSource: distinct(updates.exchanges),
        npm: distinct((await readFile(npmLog, 'utf8')).trim().split('\n')),
      },
      // Paths the normalizer must alias.
      paths: { scratch, roots: hosts.map(host => host.root) },
    }
  } finally {
    for (const host of hosts.reverse()) await host.close().catch(() => {})
    for (const seam of seams) await seam.close().catch(() => {})
  }
}

// What `godbot migrate snapshot` reads from a dsh home, plus the host's work folder
// (the Bots' workDir, where the workspace image and the presented file live). The
// installed plugin and its node_modules stay out, except the package metadata the
// import reads for the source version.
const DSH_PARTS = ['godbot', 'sessions', 'attachments', 'storages', '.credentials.yaml']
export async function exportHost(host, dir) {
  await mkdir(join(dir, 'dsh', 'profiles', 'web', 'node_modules', 'dsh-godbot'), { recursive: true, mode: 0o700 })
  for (const name of DSH_PARTS) {
    try { await cp(join(host.home, name), join(dir, 'dsh', name), { recursive: true, verbatimSymlinks: true }) } catch (error) { if (error.code !== 'ENOENT') throw error }
  }
  for (const name of ['cordis.patch.yml', 'node_modules/dsh-godbot/package.json']) {
    await cp(join(host.home, 'profiles', 'web', name), join(dir, 'dsh', 'profiles', 'web', name))
  }
  await cp(host.workspace, join(dir, 'work'), { recursive: true, filter: source => !source.includes('/.git/') && !source.endsWith('/.git') })
  // Paths recorded inside the data are the capture host's; a comparison aliases them.
  await writeFile(join(dir, 'paths.json'), JSON.stringify({ hostRoot: host.root, dshHome: host.home, workspace: host.workspace }, null, 2) + '\n')
  return (await readdir(dir)).sort()
}
