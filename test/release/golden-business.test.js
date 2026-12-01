import assert from 'node:assert/strict'
import test from 'node:test'
import { fileURLToPath } from 'node:url'
import { compareGolden } from '../e2e/compare-golden.mjs'
import { teamRequest } from '../e2e/golden-values.mjs'
import { assertTrace, createNormalizer, readGolden } from '../e2e/golden.mjs'

const directory = fileURLToPath(new URL('../../contracts/golden/release-v0.2.71/', import.meta.url))
const observed = id => readGolden(directory, id)
const differences = (before, after) => compareGolden(before, after).map(diff => diff.section)

function result(tape, source, endpoint, predicate = () => true) {
  for (const row of tape.entries) {
    if (row.source !== source || row.poll || !row.request) continue
    const request = teamRequest(row.request)
    if (request?.endpoint !== endpoint) continue
    const response = row.response?.body?.result?.value ?? row.response?.body ?? row.response
    if (response?.ok && predicate(response.value, request)) return response.value
  }
  assert.fail('Missing explicit ' + source + ' ' + endpoint + ' from the recorded scenario')
}

test('replay detects a missing capability in the recorded phone hello', async () => {
  const baseline = await observed('PHONE-PAGES')
  const actual = structuredClone(baseline)
  const hello = result(actual, 'phone', 'hello')
  assert.ok(hello.capabilities.length > 0)
  hello.capabilities = []
  assert.deepEqual(differences(baseline, actual), ['business'])

  const reordered = structuredClone(baseline)
  result(reordered, 'phone', 'hello').capabilities.reverse()
  assert.deepEqual(differences(baseline, reordered), [])
  result(reordered, 'phone', 'hello').capabilities[0] += '-changed'
  assert.deepEqual(differences(baseline, reordered), ['business'])
})

test('replay detects persistent roster and main Bot association changes in a recorded read', async () => {
  const baseline = await observed('E0')
  const actual = structuredClone(baseline)
  const state = result(actual, 'http', 'state', value => value.bots.length > 0)
  state.bots = []
  assert.deepEqual(differences(baseline, actual), ['business'])

  const relinked = structuredClone(baseline)
  const roster = result(relinked, 'http', 'state', value => value.bots.length > 1)
  const otherBot = roster.bots.find(bot => bot.id !== roster.mainBotId)
  roster.mainBotId = otherBot.id
  assert.deepEqual(differences(baseline, relinked), ['business'])

  const foreignPart = structuredClone(baseline)
  const assigned = result(foreignPart, 'http', 'state', value => value.bots.length > 1)
  assigned.bots[0].sessionId = assigned.bots[1].sessionId
  assert.deepEqual(differences(baseline, foreignPart), ['business'])
})

test('replay detects missing recorded history, changed text and broken conversation associations', async () => {
  const baseline = await observed('E0')
  const actual = structuredClone(baseline)
  result(actual, 'http', 'chat', value => value.items.length > 0).items = []
  assert.ok(differences(baseline, actual).includes('business'))

  const changed = structuredClone(baseline)
  const chat = result(changed, 'http', 'chat', value => value.items.some(item => item.kind === 'bot'))
  chat.items.find(item => item.kind === 'bot').text = 'A different recorded reply'
  assert.deepEqual(differences(baseline, changed), ['business'])

  const misrouted = structuredClone(baseline)
  const roster = result(misrouted, 'http', 'state', value => value.bots.length > 1)
  const wrongConversation = result(misrouted, 'http', 'chat', value => value.items.length > 0)
  wrongConversation.sessionId = roster.bots.find(bot => bot.sessionId !== wrongConversation.sessionId).sessionId
  assert.ok(differences(baseline, misrouted).includes('business'))

  const wrongTurn = structuredClone(baseline)
  const history = result(wrongTurn, 'http', 'chat', value =>
    value.items.some((item, index) => item.kind === 'bot' && value.items[index - 1]?.kind === 'user'))
  const reply = history.items.find((item, index) => item.kind === 'bot' && history.items[index - 1]?.kind === 'user')
  reply.turn = history.items[0].turn
  assert.deepEqual(differences(baseline, wrongTurn), ['business'])
})

test('replay detects a lost recorded chat invalidation while accepting legal coalescing', async () => {
  const baseline = await observed('E0')
  const actual = structuredClone(baseline)
  const original = actual.entries.length
  actual.entries = actual.entries.filter(row => row.event !== 'chat-timeline')
  assert.ok(actual.entries.length < original)
  assert.deepEqual(differences(baseline, actual), ['timelines'])

  const oneMissing = structuredClone(baseline)
  const conversation = result(oneMissing, 'http', 'chat', value => value.items.length > 0)
  oneMissing.entries = oneMissing.entries.filter(row =>
    row.event !== 'chat-timeline' || row.data.sessionId !== conversation.sessionId)
  assert.ok(oneMissing.entries.some(row => row.event === 'chat-timeline'))
  assert.deepEqual(differences(baseline, oneMissing), ['timelines'])

  const coalesced = structuredClone(baseline)
  const duplicate = coalesced.entries.findIndex(row => row.event === 'chat-timeline')
  coalesced.entries.splice(duplicate, 0, structuredClone(coalesced.entries[duplicate]))
  assert.deepEqual(compareGolden(baseline, coalesced), [])
  const seen = new Set()
  coalesced.entries = coalesced.entries.filter(row => {
    if (row.event !== 'chat-timeline') return true
    const key = row.host + ':' + row.source + ':' + row.data.sessionId
    if (seen.has(key)) return false
    seen.add(key)
    return true
  })
  assert.deepEqual(compareGolden(baseline, coalesced), [])
})

test('replay tolerates different pending polling attempts in the recorded scenario', async () => {
  const baseline = await observed('E0')
  const actual = structuredClone(baseline)
  const pending = actual.entries.findIndex(row => row.poll === 'pending')
  assert.ok(pending >= 0)
  actual.entries.splice(pending, 1, ...Array.from({ length: 3 }, () => structuredClone(actual.entries[pending])))
  assert.deepEqual(compareGolden(baseline, actual), [])
})

test('replay accepts a repacked update and an equivalent deferred install without losing version or digest checks', async () => {
  const baseline = await observed('UPDATE')
  const actual = structuredClone(baseline)
  const install = actual.entries.find(row => row.request?.path === '/api/pluginManager/installBundle')
  const args = teamRequest(install.request)
  const installed = install.response.body.result.value
  const digest = 'a1234567890123b'.padEnd(64, 'a')
  args.spec = args.spec.replace(/[a-f0-9]{64}(?=\.tgz$)/u, digest)
  if (installed.application === 'applied') {
    installed.application = 'restart-required'
    installed.restartReason = 'package-moved'
  } else {
    installed.application = 'applied'
    delete installed.restartReason
  }
  const state = actual.entries.findIndex(row => row.host === install.host && row.source === 'http' &&
    row.request && teamRequest(row.request)?.endpoint === 'state' && !row.poll)
  assert.ok(state >= 0)
  actual.entries.splice(state, 0, structuredClone(actual.entries[state]))
  const sources = actual.entries.filter(row => row.source === 'update-source')
  const downloads = sources.filter(row => row.response?.body?.sha256)
  assert.ok(downloads.length > 0)
  for (const { response } of sources) {
    if (response?.body?.sha256) response.body.sha256 = digest
    if (Array.isArray(response?.body)) {
      for (const release of response.body) {
        for (const asset of release.assets) asset.digest = 'sha256:' + digest
      }
    }
  }
  const artifact = {
    host: install.host, source: 'update-artifact', request: { path: args.spec },
    response: { name: installed.bundle, version: installed.version, sha256: digest },
  }
  actual.entries.push(artifact)
  const normalized = createNormalizer().entries([artifact])[0]
  assert.equal(normalized.request.path, args.spec)
  assert.equal(normalized.response.sha256, digest)
  assert.doesNotThrow(() => assertTrace(actual, { fresh: true }))
  assert.deepEqual(differences(baseline, actual), [])

  downloads[0].response.body.sha256 = 'b'.repeat(64)
  assert.deepEqual(differences(baseline, actual), ['updateSource'])
  downloads[0].response.body.sha256 = digest
  artifact.response.sha256 = 'b'.repeat(64)
  assert.throws(() => assertTrace(actual, { fresh: true }), /Generated archive digest/u)
  assert.deepEqual(differences(baseline, actual), ['localArchives'])
  artifact.response.sha256 = digest

  installed.version = '9.9.9'
  assert.deepEqual(differences(baseline, actual), ['issued', 'localArchives'])
  installed.version = artifact.response.version
  installed.restartReason = 'unexpected reason'
  assert.deepEqual(differences(baseline, actual), ['issued'])
})

test('replay tolerates an uninitialized runtime probe and still checks subsequent roster snapshots', async () => {
  const baseline = await observed('UPDATE')
  const actual = structuredClone(baseline)
  const [probe, settled] = actual.entries
    .filter(row => row.host === 1 && row.source === 'http' && !row.poll && row.request?.path === '/api/godbot/snapshot')
    .map(row => row.response.body.result.value)
  assert.ok(probe.bots.length > 0 && settled.bots.length > 0)
  Object.assign(probe, { mainBotId: null, bots: [], rooms: [], tasks: [] })
  assert.deepEqual(differences(baseline, actual), [])
  settled.bots = []
  assert.deepEqual(differences(baseline, actual), ['business'])
})
