import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import { fileURLToPath } from 'node:url'
import { sha256 } from '../e2e/artifacts.mjs'
import { compareGolden } from '../e2e/compare-golden.mjs'
import { createNormalizer, createTrace, modelInput, pollIteration, readGolden } from '../e2e/golden.mjs'

const id = '01234567-89ab-4def-8123-456789abcdef'
const tape = entries => ({ entries })
const exchange = (response, args = { text: 'probe' }) => ({
  host: 1, source: 'http', request: { method: 'POST', path: '/api/godbot/team', body: { endpoint: 'send', payload: args } },
  response: { status: 200, body: response },
})
const event = (phase, text) => ({ host: 1, source: 'sse', event: 'stream', data: { attemptId: id, phase, text } })
const model = (messages, tools = []) => ({
  host: 1, source: 'model', request: { model: 'fixture', sessionId: 's1', messages, tools },
})

test('normalize without losing booleans, status codes, identity equality or counter order', () => {
  const normalize = createNormalizer()
  normalize.path('/var/folders/local/host-k9a47g', '<host-1>')
  const [row] = normalize.entries([{
    host: 1, status: 401, ok: false, rpcId: id, keyring: { [id]: true },
    error: { code: 'bot/refused', message: 'localized rejection' },
    account: { token: 'fixture-secret', hostKey: 'tracking fixture key' },
    cwd: '/private/var/folders/local/host-k9a47g/fixture',
    encoded: 'godbot://pair?code=unit-code',
    url: 'http://127.0.0.1:30768/action?token=a%2Fb',
    values: [{ revision: 90 }, { revision: 38 }, { revision: 90 }],
  }])
  assert.equal(row.host, 1)
  assert.equal(row.status, 401)
  assert.equal(row.ok, false)
  assert.equal(row.keyring[row.rpcId], true)
  assert.deepEqual(row.error, { code: 'bot/refused' })
  assert.deepEqual(row.account, { hostKey: '<secret>', token: '<secret>' })
  assert.equal(row.cwd, '<host-1>/fixture')
  assert.equal(row.encoded, 'godbot://pair?<secret>')
  assert.match(row.url, /^http:\/\/127\.0\.0\.1:<port:\d+>\/action\?token=<secret>$/u)
  assert.deepEqual(row.values.map(item => item.revision), [2, 1, 2])
})

test('capture retains failed exchanges and distinguishes eventual polls from checks', async () => {
  const recorder = createTrace('fixture', '/tmp/godbot-test')
  const host = recorder.host()
  const pending = { matched: false }
  await pollIteration.run(pending, () => assert.rejects(host.exchange('phone', { method: 'connect' }, async () => {
    throw Object.assign(new Error('display copy'), { code: 'NOT_PAIRED' })
  })))
  const matched = { matched: false }
  await pollIteration.run(matched, () => host.exchange('http', { method: 'read' }, async () => false))
  matched.matched = true
  const { entries } = await recorder.finish()
  assert.equal(entries[0].poll, 'pending')
  assert.deepEqual(entries[0].response, { transportError: 'NOT_PAIRED' })
  assert.equal(entries[1].poll, 'matched')
  assert.equal(entries[1].response, false)
})

test('golden comparison distinguishes permission errors and requests instead of matching only cases', () => {
  const denied = exchange({ ok: false, error: { code: 'bot/refused' } })
  const allowed = exchange({ ok: true, value: false })
  assert.deepEqual(compareGolden(tape([denied]), tape([denied])), [])
  assert.ok(compareGolden(tape([denied]), tape([allowed])).some(diff => diff.section === 'negative'))
  assert.ok(compareGolden(tape([allowed]), tape([exchange({ ok: true, value: false }, { text: 'changed stimulus' })]))
    .some(diff => diff.section === 'issued'))
})

test('replay allows download progress to appear between update reads', () => {
  const view = exchange({ ok: true, value: { phase: 'preparing' } })
  view.request.body.endpoint = 'update-check'
  const reading = structuredClone(view)
  reading.response.body.value.progress = { downloaded: 20, total: 100 }
  assert.deepEqual(compareGolden(tape([view]), tape([reading])), [])
  reading.response.body = { ok: false, error: { code: 'bot/refused' } }
  assert.ok(compareGolden(tape([view]), tape([reading])).some(diff => diff.section === 'negative'))
})

test('golden comparison joins chunks and checks user messages and tool arguments', () => {
  const want = tape([event('start'), event(undefined, 'hello'), event('end'),
    model([{ role: 'user', content: 'question' }]),
    model([{ role: 'assistant', content: [{ type: 'tool_use', name: 'mock_tool', input: { value: false } }] }])])
  const got = tape([event('start'), event(undefined, 'hel'), event(undefined, 'lo'), event('end'), ...want.entries.slice(3)])
  assert.deepEqual(compareGolden(want, got), [])
  got.entries[2].data.text = ' NO'
  got.entries[got.entries.length - 1] = model([{ role: 'assistant', content: [{ type: 'tool_use', name: 'mock_tool', input: { value: true } }] }])
  assert.deepEqual(compareGolden(want, got).map(diff => diff.section), ['ordered', 'model'])
})

test('credential arguments and runtime-only model prompts stay out of public fixtures', () => {
  const key = 'x'.repeat(43)
  const [row] = createNormalizer().entries([{
    host: 1,
    request: { endpoint: 'secret-set', payload: { name: 'FIXTURE', value: 'fixture password' } },
    rpc: { method: 'push.key', args: { key } },
    event: { role: 'system', content: [{ type: 'text', text: 'private driver prompt' }] },
    pasted: { endpoint: 'local-agent-login-input', payload: { loginId: id, text: 'fixture otp' } },
    typed: { endpoint: 'local-agent-login-term-write', payload: { loginId: id, data: 'otp\r' } },
    challenge: { loginId: id, method: 'device', code: 'FIXTURE-CODE' },
  }])
  assert.deepEqual(row.request.payload, { name: 'FIXTURE', value: '<secret>' })
  assert.equal(row.rpc.args.key, '<secret>')
  assert.deepEqual(row.event.content, [{ type: 'text' }])
  assert.equal(row.pasted.payload.text, '<secret>')
  assert.deepEqual(row.typed.payload.data, { bytes: 4, submit: true })
  assert.equal(row.challenge.code, '<secret>')
  const user = { type: 'text', text: 'user input' }
  const tool = { name: 'fixture_tool', description: 'private tool instructions' }
  const call = modelInput({ sessionId: 'fixture', body: { model: 'fixture', tools: [tool], messages: [
    { role: 'system', content: 'system prompt' },
    { role: 'user', content: [{ type: 'text', text: 'You are an AI agent powered by DeepSeek Harness. Fixture system block.' }, user] },
  ] } })
  assert.deepEqual(call.messages, [{ role: 'user', content: [user] }])
  assert.deepEqual(call.tools, [{ name: 'fixture_tool' }])
})

// 47 release cases recorded on 0.2.71, and G2-STEER, recorded on the same 0.2.71
// archive for gate G2 of the Go rewrite.
test('the frozen corpus index verifies all 48 case digests and their capture metadata', async () => {
  const root = new URL('../../contracts/golden/release-v0.2.71/', import.meta.url)
  const index = JSON.parse(await readFile(new URL('index.json', root), 'utf8'))
  assert.equal(index.baseline.commit, '29dc3ddbf1635870fd5a426392dc11914bc5f73d')
  assert.equal(new Set(index.cases.map(row => row.id)).size, 48)
  for (const entry of index.cases) {
    assert.equal(sha256(await readFile(new URL(entry.file, root))), entry.sha256)
    const tape = await readGolden(fileURLToPath(root), entry.id)
    assert.equal(tape.entries.length, Object.values(entry.observations).reduce((sum, count) => sum + count, 0))
  }
})
