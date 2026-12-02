// A long-running real Godbot for phone app tests: an isolated DSH Web with the packaged plugin,
// a godbot-server relay (with fake FCM), phone access on, and a small control API so a UI test
// can check on the computer what the phone did. Stop it with Ctrl-C.
//
//   GODBOT_RELAY_BIN=<godbot-relay> node test/e2e/phone-host.mjs [--host js|go] [--artifact <tgz|candidate.json>] [--go-publisher-key <file>] [--control-port <port>]
//
// Prints `RELAY <ws url>`, `CONTROL <http url>` and `PAIRING <godbot://pair?…>`. Control API (JSON):
// On Go, --receipt-endpoints <frozen team-channel.json> adds PHONE_RECEIPTS with the path to private JSONL outcomes.
//   POST /pair                      a fresh pairing link        → {uri}
//   POST /channel {endpoint, payload} the team channel, as the window calls it → its value
//   POST /reply {text}              what the fixture model answers from now on
//   GET  /info                      {relay, pairing, workspace}
import { execFileSync } from 'node:child_process'
import { createServer } from 'node:http'
import { mkdir, mkdtemp, readFile, realpath } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { parseArgs } from 'node:util'
import { buildArchive, inspectArchive, repository } from './artifacts.mjs'
import { buildGoHost, goHostDriver } from './go-host.mjs'
import { createHost, openBrowser, until } from './host.mjs'
import { startRelay } from './phone-relay.mjs'
import { verifyHostManifest } from '../../scripts/go-rewrite/host-artifact.mjs'

const { values } = parseArgs({ options: { host: { type: 'string', default: 'js' }, artifact: { type: 'string' }, 'go-publisher-key': { type: 'string' }, 'control-port': { type: 'string' }, 'receipt-endpoints': { type: 'string' } } })
if (!['js', 'go'].includes(values.host)) throw new Error('--host is js or go')
const goHost = values.host === 'go'
if (Boolean(values['go-publisher-key']) !== (goHost && Boolean(values.artifact))) {
  throw new Error('A Go candidate manifest requires --host go --artifact candidate.json --go-publisher-key PUBLIC_KEY_FILE')
}
let receiptEndpoints
if (values['receipt-endpoints']) {
  if (!goHost) throw new Error('--receipt-endpoints requires --host go')
  const { endpoints } = JSON.parse(await readFile(values['receipt-endpoints'], 'utf8'))
  receiptEndpoints = endpoints.map(row => row.name).join(',')
  if (!receiptEndpoints) throw new Error('The phone receipt contract contains no endpoints')
}
const scratch = await mkdtemp(join(tmpdir(), 'godbot-phone-host-'))
const reportDir = join(scratch, 'report')
const fixtureWorkspace = join(scratch, 'phone-folder')
await mkdir(reportDir, { recursive: true })
await mkdir(fixtureWorkspace)
const workspace = await realpath(fixtureWorkspace)
const note = (event, detail) => console.error(`[note] ${event} ${JSON.stringify(detail ?? {})}`)

let candidate
if (goHost && values.artifact) {
  const publisher = await readFile(values['go-publisher-key'], 'utf8')
  const platform = process.platform + '-' + (process.arch === 'x64' ? 'amd64' : process.arch)
  const verified = await verifyHostManifest(resolve(values.artifact), publisher, { destination: scratch, platform })
  const revision = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: repository, encoding: 'utf8' }).trim()
  if (verified.manifest.commit !== revision) throw new Error('Go host candidate commit differs from this test checkout')
  candidate = verified.artifact
} else {
  candidate = goHost ? await buildGoHost(scratch) : values.artifact ? await inspectArchive(values.artifact) : await buildArchive(scratch)
}
const { browser } = await openBrowser()
const relay = await startRelay(scratch, note)
const host = await createHost({ scratch, browser, reportDir, note }, receiptEndpoints ? { phoneRelay: relay.url } : {}, goHost ? goHostDriver : undefined)
const receiptPath = receiptEndpoints && join(host.root, 'phone-receipts.jsonl')
if (receiptPath) {
  host.env.GODBOT_TEST_PHONE_RECEIPTS = receiptPath
  host.env.GODBOT_TEST_PHONE_RECEIPT_ENDPOINTS = receiptEndpoints
}
await host.install(candidate)
await host.start()

async function channel(endpoint, payload = null) {
  const res = await host.page.context().request.post(host.url + '/api/godbot/team', {
    data: { endpoint, payload }, headers: { Origin: host.url }, timeout: 30_000,
  })
  const result = await res.json()
  if (!result.ok) throw Object.assign(new Error(result.error?.message ?? 'request failed'), { code: result.error?.code })
  return result.value
}

await channel('phone-set', { server: relay.url, on: true })
await until(async () => (await channel('phone-set', {})).status === 'online', 'Godbot online at the relay', 30_000)
let pairing = (await channel('phone-pair')).pairing.uri
let reply = 'Fixture acknowledged'
host.model.reply = () => reply

const control = createServer((req, res) => {
  let body = ''
  req.setEncoding('utf8')
  req.on('data', chunk => { body += chunk })
  req.on('end', async () => {
    const send = (status, value) => { res.writeHead(status, { 'content-type': 'application/json' }); res.end(JSON.stringify(value)) }
    try {
      const input = body ? JSON.parse(body) : {}
      if (req.method === 'GET' && req.url === '/info') return send(200, { relay: relay.url, pairing, workspace })
      if (req.method === 'POST' && req.url === '/pair') {
        pairing = (await channel('phone-pair')).pairing.uri
        return send(200, { uri: pairing })
      }
      if (req.method === 'POST' && req.url === '/channel') return send(200, { ok: true, value: await channel(input.endpoint, input.payload ?? null) })
      if (req.method === 'POST' && req.url === '/reply') {
        reply = String(input.text ?? reply)
        return send(200, { ok: true })
      }
      send(404, { ok: false, error: 'unknown route' })
    } catch (error) {
      send(200, { ok: false, error: error.message, code: error.code })
    }
  })
})
await new Promise(resolve => control.listen(Number(values['control-port'] ?? 0), '127.0.0.1', resolve))
console.log(`RELAY ${relay.url}`)
console.log(`CONTROL http://127.0.0.1:${control.address().port}`)
if (receiptPath) console.log(`PHONE_RECEIPTS ${receiptPath}`)
console.log(`PAIRING ${pairing}`)

let stopping = false
async function stop() {
  if (stopping) return
  stopping = true
  control.close()
  await host.close().catch(() => {})
  await relay.close().catch(() => {})
  await browser.close().catch(() => {})
  process.exit(0)
}
process.on('SIGINT', stop)
process.on('SIGTERM', stop)
