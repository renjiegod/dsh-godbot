#!/usr/bin/env node
// Compare a representative payload for every frozen feed name using the actual
// public HTTP stream. This does not count all notice kinds or the phone transport.
import assert from 'node:assert/strict'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { parseArgs } from 'node:util'
import { inspectArchive } from '../../test/e2e/artifacts.mjs'
import { goHostDriver } from '../../test/e2e/go-host.mjs'
import { createHost, openBrowser, until } from '../../test/e2e/host.mjs'
import { openFeed } from '../../test/e2e/trace-http.mjs'
import { verifyHostManifest } from './host-artifact.mjs'

const input = 'A direct message for the public feed'
const answer = 'Proof of the public feed'
const botName = 'Feed fixture lead'
const route = 'deepseek-official/deepseek-flash'
const fields = val => Object.keys(val).sort()

function binding(payload, expected) {
  return Object.entries(expected).every(([name, value]) => payload[name] === value)
}

function streamResult(rows, direct) {
  const messages = rows.filter(({ name, value }) => name === 'stream' && binding(value, direct)).map(row => row.value)
  for (const end of messages.filter(item => item.phase === 'end')) {
    const one = messages.filter(row => row.attemptId === end.attemptId)
    if (one[0]?.phase !== 'start' || one.at(-1)?.phase !== 'end') continue
    const body = one.slice(1, -1)
    if (body.map(item => item.text).join('') !== answer) continue
    return {
      frames: [one[0], body[0], end],
      content: body.map(item => item.text).join(''),
    }
  }
}

async function capture({ artifact, browser, scratch, go }) {
  const host = await createHost({ scratch, browser, reportDir: scratch, note() {} }, {}, go ? goHostDriver : undefined)
  let closeFeed
  try {
    await host.install(artifact)
    await host.start()
    const lead = await host.bot('create-bot', { name: botName, model: route })
    const worker = await host.bot('create-bot', { name: 'Feed fixture worker', model: route })
    for (const bot of [lead, worker]) {
      await until(async () => (await host.bot('chat', { botId: bot.id })).items.some(item => item.kind === 'bot'), 'the fixture introduction')
    }
    const rows = []
    closeFeed = await openFeed(host.page.context(), host.url, {
      begin: () => () => {},
      event: (_transport, name, value) => rows.push({ name, value }),
      wait: stream => stream.catch(() => {}),
    })
    host.model.reply = () => answer
    const chat = await host.bot('chat', { botId: lead.id })
    const direct = { botId: lead.id, sessionId: chat.sessionId }
    await host.bot('send', { sessionId: chat.sessionId, text: input })
    const room = await host.bot('create-room', { name: 'Feed fixture room', members: [lead.id, worker.id] })
    await host.bot('send', { sessionId: room.id, text: 'An isolated group message' })
    const card = await host.bot('board-action', { op: 'create', title: 'Feed fixture card', requestId: 'create-fixture-card' })
    await host.bot('board-comment', { id: card.id, op: 'post', body: 'Feed fixture discussion', requestId: 'create-fixture-comment' })
    const event = (key, compare = () => true) => rows.find(({ name, value }) => name === key && compare(value))?.value
    try {
      await until(() => check().missing.length === 0, 'one complete example of every frozen feed event', 15_000)
    } catch {
      // Preserve exactly which names or stream phases the candidate delivered.
    }
    function check() {
      const stream = streamResult(rows, direct)
      const hello = event('hello')
      const samples = {
        hello,
        revision: event('revision', row => row.revision > hello?.revision),
        live: event('live'),
        message: event('message', row => binding(row, direct) && row.item?.kind === 'user' && row.item?.text === input),
        reply: event('message', row => binding(row, direct) && row.item?.kind === 'bot' && row.item?.text === answer),
        notice: event('notice', row => binding(row, { ...direct, kind: 'message', text: answer })),
        'chat-timeline': event('chat-timeline', row => row.sessionId === direct.sessionId),
        room: event('room', row => row.roomId === room.id),
        stream: stream?.frames,
        'work-board': event('work-board'),
        'work-board-discussion': event('work-board-discussion', row => row.id === card.id),
      }
      return { samples, stream, missing: Object.entries(samples).filter(([, value]) => value === undefined).map(([name]) => name) }
    }
    const { samples, stream, missing } = check()
    const shape = Object.fromEntries(Object.entries(samples).filter(([, item]) => item !== undefined).map(([key, item]) =>
      [key, key === 'stream' ? item.map(fields) : { top: fields(item), ...(item.item ? { item: fields(item.item) } : {}) }]))
    const groupsOnDirectFeed = rows.filter(row =>
      row.name === 'message' && (row.value?.item?.text === 'An isolated group message' || row.value.sessionId === room.id)).length
    const observed = [...new Set(rows.map(row => row.name))].sort()
    const snapshot = await host.bot('hello')
    const cursor = {
      matchingBoot: samples.hello?.boot === snapshot.boot,
      api: samples.hello?.api,
      sequenceIsInteger: Number.isSafeInteger(samples.hello?.seq),
      revisionIsInteger: Number.isSafeInteger(samples.hello?.revision),
    }
    return {
      version: artifact.version, buildId: artifact.buildId, sha256: artifact.sha256,
      ...(artifact.archiveSha256 ? { archiveSha256: artifact.archiveSha256, manifestSha256: artifact.manifestSha256 } : {}),
      observed, missing, shape, cursor, groupsOnDirectFeed, samples, streamContent: stream?.content,
    }
  } finally {
    await closeFeed?.()
    await host.close()
  }
}

const { values } = parseArgs({ options: {
  baseline: { type: 'string' }, candidate: { type: 'string' },
  'go-publisher-key': { type: 'string' }, output: { type: 'string' },
} })
const { baseline, candidate, 'go-publisher-key': key, output } = values
if (!baseline || !candidate || !key || !output) {
  throw new Error('Usage: compare-feed.mjs --baseline frozen.tgz --candidate candidate.json --go-publisher-key FILE --output FILE')
}
const roster = JSON.parse(await readFile(new URL('../../contracts/feed-events.json', import.meta.url), 'utf8')).events.map(row => row.name).sort()
const scratch = await mkdtemp(join(tmpdir(), 'godbot-feed-contract-'))
let browser
try {
  const jsPackage = await inspectArchive(baseline)
  assert.equal(jsPackage.version, '0.2.71')
  const platform = process.platform + '-' + (process.arch === 'x64' ? 'amd64' : process.arch)
  const { artifact } = await verifyHostManifest(candidate, await readFile(key, 'utf8'), { destination: scratch, platform })
  browser = (await openBrowser()).browser
  const js = await capture({ artifact: jsPackage, browser, scratch, go: false })
  const go = await capture({ artifact, browser, scratch, go: true })
  const problems = []
  function equals(label, actual, expected) {
    try {
      assert.deepEqual(actual, expected)
    } catch {
      problems.push({ label, actual, expected })
    }
  }
  for (const [side, result] of Object.entries({ js, go })) {
    equals(side + ' observed names', result.observed, roster)
    equals(side + ' representative payloads missing', result.missing, [])
    equals(side + ' stream content', result.streamContent, answer)
    equals(side + ' direct group leakage', result.groupsOnDirectFeed, 0)
    equals(side + ' feed boot binding', result.cursor.matchingBoot, true)
    equals(side + ' sequence is an integer', result.cursor.sequenceIsInteger, true)
    equals(side + ' revision is an integer', result.cursor.revisionIsInteger, true)
  }
  for (const name of [...roster, 'reply']) equals(name + ' payload shape', go.shape[name], js.shape[name])
  equals('API version', go.cursor.api, js.cursor.api)
  await writeFile(output, JSON.stringify({ roster, js, go, problems, passed: problems.length === 0 }, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
  process.exitCode = problems.length === 0 ? 0 : 1
} finally {
  try { await browser?.close() } finally { await rm(scratch, { recursive: true, force: true }) }
}
