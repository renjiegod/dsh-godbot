// The recorded read-only reference (contracts/read-only/) and its comparison, checked
// without a Host: what it covers, that the comparison catches changes, and that the
// outbound seams refuse everything but the fake GitHub.
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { mkdtemp, rm } from 'node:fs/promises'
import { request } from 'node:https'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { connect } from 'node:net'
import { connect as tlsConnect } from 'node:tls'
import { after, describe, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { compareReference, readOnlyCoverage, VOLATILE } from './read-only/reference.mjs'
import { scriptedReply } from './read-only/scenario.mjs'
import { refusesThrough, startOutboundProxy } from './read-only/seams.mjs'

const root = fileURLToPath(new URL('../..', import.meta.url))
const reference = JSON.parse(readFileSync(join(root, 'contracts/read-only/reference-v0.2.71.json'), 'utf8'))
const coverage = JSON.parse(readFileSync(join(root, 'contracts/read-only/coverage-v0.2.71.json'), 'utf8'))
const teamChannel = JSON.parse(readFileSync(join(root, 'contracts/team-channel.json'), 'utf8'))
const copy = value => JSON.parse(JSON.stringify(value))
const sampleOf = (doc, id) => doc.samples.find(sample => sample.id === id)

// The endpoints the recorded release cases never call (wire coverage at f058851;
// G2-STEER, recorded later on the same archive, adds none).
const WITHOUT_RELEASE_CAPTURE = ['avatar', 'avatar-library', 'browser-result', 'browser-wait', 'changes-check', 'changes-diff', 'changes-summary',
  'computer-shot', 'dsh-update-install', 'exchange-text', 'file-download', 'file-text', 'group-rows-many', 'image', 'markdown-image',
  'provider-models', 'repo-stars', 'secret-store', 'secret-unlock', 'thinking']

describe('coverage', () => {
  test('the reference is the frozen 0.2.71 archive', () => {
    assert.equal(reference.baseline.version, '0.2.71')
    assert.equal(reference.baseline.buildId, 'ced9b6230e717053')
    assert.equal(reference.baseline.archiveSha256, '5ed57079f0c5328b0e7d75c69b93bcff893cba453d2d3f93ed05610c639421b0')
  })

  test('each of the 61 read-only endpoints has a release case or a reference sample', () => {
    const recomputed = readOnlyCoverage({ teamChannel, goldenDir: join(root, 'contracts/golden/release-v0.2.71'), reference })
    assert.equal(recomputed.readOnlyCount, 61)
    assert.deepEqual(recomputed.missing, [])
    assert.deepEqual(recomputed, coverage, 'coverage-v0.2.71.json is current')
    assert.deepEqual(recomputed.endpoints.filter(entry => entry.release.length === 0).map(entry => entry.name), WITHOUT_RELEASE_CAPTURE)
  })

  test('every endpoint without a release capture has data, empty or refused samples as it can give them', () => {
    const kinds = Object.fromEntries(coverage.endpoints.map(entry => [entry.name, entry.kinds]))
    for (const name of WITHOUT_RELEASE_CAPTURE) assert.ok(kinds[name].length > 0, name)
    // computer-shot answers null with computer use off; a screen capture needs OS permission (G6).
    const withData = WITHOUT_RELEASE_CAPTURE.filter(name => kinds[name].includes('data'))
    assert.deepEqual(WITHOUT_RELEASE_CAPTURE.filter(name => !withData.includes(name)), ['browser-result', 'browser-wait', 'computer-shot'])
    // secret-store always answers the store's status; computer-shot has only its off state.
    for (const name of WITHOUT_RELEASE_CAPTURE) {
      if (!['computer-shot', 'secret-store'].includes(name)) assert.ok(kinds[name].some(kind => kind !== 'data'), `${name} has an empty or refused sample`)
    }
  })

  test('the outbound receipts show the fake GitHub, the fake npm and nothing else', () => {
    // The count, then the failure the second host sees.
    assert.deepEqual(reference.receipts.github.map(row => [row.host, row.path, row.status]).sort(),
      [['api.github.com', '/repos/renjiegod/godbot', 200], ['api.github.com', '/repos/renjiegod/godbot', 503]])
    assert.ok(reference.receipts.npm.includes('install -g @deepseek-ai/dsh@0.2.2-rc.6'))
    assert.deepEqual(reference.receipts.refusedOutbound, [{ method: 'CONNECT', target: 'example.com:443' }])
    assert.equal(reference.receipts.proxyRefusalCheck, 'HTTP/1.1 403 Forbidden')
  })

  test('no machine path, home directory or passphrase is recorded', () => {
    const text = JSON.stringify(reference)
    for (const pattern of [/\/Users\/[A-Za-z0-9._-]+/u, /\/home\/[A-Za-z0-9._-]+/u, /\/var\/folders\//u, /\/private\/(?:var|tmp)\//u, /reference-passphrase/u]) {
      assert.doesNotMatch(text, pattern)
    }
  })
})

describe('comparison', () => {
  test('a reference matches itself', () => {
    assert.deepEqual(compareReference(reference, copy(reference)), [])
  })

  test('a changed, missing or added value in a sample body is a difference', () => {
    const changed = copy(reference)
    sampleOf(changed, 'repo-stars.count').response.body.value = 43
    delete sampleOf(changed, 'avatar.photo').response.body.value.ref
    sampleOf(changed, 'avatar-library.one').response.body.value.extra = true
    const found = compareReference(reference, changed).map(d => [d.id, d.path, d.change].join(' ')).sort()
    assert.deepEqual(found, [
      'avatar-library.one response.body.value.extra added',
      'avatar.photo response.body.value.ref missing',
      'repo-stars.count response.body.value value',
    ])
  })

  test('a refusal code, HTTP status, request or endpoint change is a difference', () => {
    const changed = copy(reference)
    sampleOf(changed, 'browser-wait.off').response.body.error.code = 'bot/refused'
    sampleOf(changed, 'secret-store.plaintext').response.status = 500
    sampleOf(changed, 'thinking.measured').request.payload.turn = 9
    sampleOf(changed, 'image.full').endpoint = 'image-full'
    const paths = compareReference(reference, changed).map(d => `${d.id} ${d.path}`)
    assert.ok(paths.includes('browser-wait.off response.body.error.code'))
    assert.ok(paths.includes('secret-store.plaintext response.status'))
    assert.ok(paths.includes('thinking.measured request.payload.turn'))
    assert.ok(paths.includes('image.full endpoint'))
  })

  test('a missing or extra sample, a list of another length and another type are differences', () => {
    const changed = copy(reference)
    changed.samples = changed.samples.filter(sample => sample.id !== 'changes-diff.file')
    changed.samples.push({ ...copy(sampleOf(reference, 'repo-stars.count')), id: 'repo-stars.again' })
    sampleOf(changed, 'group-rows-many.ranges').response.body.value.pop()
    sampleOf(changed, 'avatar.none').response.body.value.ref = 'r'
    const differences = compareReference(reference, changed)
    assert.ok(differences.some(d => d.id === 'changes-diff.file' && d.change === 'missing'))
    assert.ok(differences.some(d => d.id === 'repo-stars.again' && d.change === 'added'))
    assert.ok(differences.some(d => d.id === 'group-rows-many.ranges' && d.change === 'length'))
    assert.ok(differences.some(d => d.id === 'avatar.none' && d.change === 'type'))
  })

  test('another archive, or other outbound receipts, are differences', () => {
    const changed = copy(reference)
    changed.baseline.archiveSha256 = '0'.repeat(64)
    changed.receipts.npm = ['install -g @deepseek-ai/dsh@0.2.2-rc.7']
    const sections = compareReference(reference, changed).map(d => d.section)
    assert.ok(sections.includes('baseline'))
    assert.ok(sections.includes('receipts'))
  })

  test('only the declared volatile value is masked, and only when it is plausible', () => {
    const mark = VOLATILE['thinking.measured']['response.body.value.ms']
    assert.equal(mark(62), '<duration-ms>')
    assert.equal(mark(0), 0)
    assert.equal(mark(undefined), undefined)
    assert.equal(sampleOf(reference, 'thinking.measured').response.body.value.ms, '<duration-ms>')
  })
})

describe('scenario script', () => {
  const user = text => ({ role: 'user', content: [{ type: 'text', text }] })
  test('the newest marker in the prompt decides, a finished tool step reports done', () => {
    assert.equal(scriptedReply({ messages: [user('@Reader WRITE-FILE please\n@Writer LONG-POST please')] }).startsWith('Long reference post.'), true)
    assert.equal(scriptedReply({ messages: [user('WRITE-FILE')] })[0].name, 'write')
    assert.equal(scriptedReply({ messages: [user('x'), { role: 'assistant', content: [{ type: 'tool_use', name: 'write', input: {} }] }, user('result')] }), 'Reference tool step finished.')
    assert.equal(scriptedReply({ messages: [user('hello')] }), 'Reference model acknowledged the request.')
  })
})

describe('outbound seams', () => {
  const temps = []
  after(async () => { for (const dir of temps) await rm(dir, { recursive: true, force: true }) })

  test('the proxy answers api.github.com with the fake and refuses every other destination', async () => {
    const dir = await mkdtemp(join(tmpdir(), 'godbot-ro-proxy-'))
    temps.push(dir)
    const proxy = await startOutboundProxy(dir, { github: ({ path }) => ({ status: 200, body: { path, stargazers_count: 7 } }) })
    try {
      assert.equal(await refusesThrough(proxy.url, 'example.com:443'), 'HTTP/1.1 403 Forbidden')
      assert.equal(await refusesThrough(proxy.url, 'api.github.com:80'), 'HTTP/1.1 403 Forbidden')
      const { port } = new URL(proxy.url)
      const body = await new Promise((resolve, reject) => {
        const socket = connect(Number(port), '127.0.0.1', () => socket.write('CONNECT api.github.com:443 HTTP/1.1\r\nHost: api.github.com:443\r\n\r\n'))
        socket.once('data', (head) => {
          if (!String(head).startsWith('HTTP/1.1 200')) return reject(new Error(String(head)))
          const secure = tlsConnect({ socket, servername: 'api.github.com', ca: readFileSync(proxy.caFile) })
          const req = request({ host: 'api.github.com', path: '/repos/renjiegod/godbot', createConnection: () => secure }, (res) => {
            let text = ''
            res.on('data', chunk => { text += chunk })
            res.on('end', () => resolve(JSON.parse(text)))
          })
          req.on('error', reject)
          req.end()
        })
        socket.once('error', reject)
      })
      assert.deepEqual(body, { path: '/repos/renjiegod/godbot', stargazers_count: 7 })
      assert.deepEqual(proxy.refused.map(row => row.target), ['example.com:443', 'api.github.com:80'])
      assert.equal(proxy.exchanges.length, 1)
    } finally {
      await proxy.close()
    }
  })
})
