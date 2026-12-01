// G5: a phone paired with the JS host reaches the Go host that `godbot migrate` built
// from that host's phone.json, without pairing again. Everything runs on an isolated
// copy against a local relay; the source phone.json is only read (its SHA-256 is
// recorded before and after) and the relay it names is never contacted.
//
//   node scripts/go-rewrite/link-migrated-phone.mjs --binary GODBOT --relay GODBOT_RELAY \
//     --source-dsh DIR --phone-json FILE --out DIR [--team-dir ds-bot] [--bundle FILE]
//
// --source-dsh is a dsh home to clone (for example a migration snapshot's source/dsh);
// --phone-json is the phone.json to copy into the clone's team directory. The report
// (OUT/report.json) names devices by id and carries no private key, token or push key.
//
// Steps: (1) the JS host's HostLink and DeviceRegistry (the bundle core/phone.js runs)
// connect to the local relay with the copied identity and token, and a TS phone pairs
// with a code, which phone.js's write puts into the copy; (2) `godbot migrate snapshot`
// and `import` build a Go home from the copy; (3) `godbot serve --phone-relay` starts
// on it; (4) the paired TS phone connects with no code and calls hello and state.
import { execFileSync, spawn } from 'node:child_process'
import { createHash } from 'node:crypto'
import { chmodSync, cpSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { createServer } from 'node:net'
import { dirname, join, resolve } from 'node:path'
import { createInterface } from 'node:readline'
import { fileURLToPath, pathToFileURL } from 'node:url'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..')
const args = Object.fromEntries(process.argv.slice(2).reduce((pairs, value, index, all) => (value.startsWith('--') ? [...pairs, [value.slice(2), all[index + 1]]] : pairs), []))
for (const name of ['binary', 'relay', 'source-dsh', 'phone-json', 'out']) if (!args[name]) throw new Error(`--${name} is required`)
const out = resolve(args.out)
const teamDir = args['team-dir'] ?? 'ds-bot'
const link = await import(pathToFileURL(resolve(args.bundle ?? join(root, 'src/host/team-runtime/mobile-link.js'))).href)
const { DeviceRegistry, HostLink, RelayTransport, RpcClient, SecureTransport, deviceIdFor, generateKeyPair, randomToken } = link

const sha = data => createHash('sha256').update(data).digest('hex')
// Children end with this script, also when a step fails.
const children = new Set()
process.on('exit', () => { for (const child of children) child.kill('SIGTERM') })
const log = []
const step = (name, detail = {}) => { log.push({ at: new Date().toISOString(), step: name, ...detail }); console.log(name, JSON.stringify(detail)) }
const minimalEnv = extra => ({ PATH: process.env.PATH, HOME: process.env.HOME, TMPDIR: process.env.TMPDIR, LANG: process.env.LANG ?? 'en_US.UTF-8', ...extra })

const sourceBefore = sha(readFileSync(args['phone-json']))
rmSync(join(out, 'work'), { recursive: true, force: true })
rmSync(join(out, 'home'), { recursive: true, force: true })
const work = join(out, 'work')
const dsh = join(work, 'dsh')
mkdirSync(work, { recursive: true, mode: 0o700 })
execFileSync('cp', ['-cR', resolve(args['source-dsh']), dsh])
const copyPath = join(dsh, 'godbot', 'web', teamDir, 'phone.json')
writeFileSync(copyPath, readFileSync(args['phone-json']), { mode: 0o600 })
chmodSync(copyPath, 0o600)
const original = JSON.parse(readFileSync(copyPath, 'utf8'))
const summary = doc => ({
  version: doc.version, on: doc.on, push: doc.push ?? null, server: doc.server ?? null,
  hostDeviceId: doc.identity?.deviceId, hostKeySha256: sha(doc.identity?.publicKey ?? ''),
  privateKeySha256: sha(doc.identity?.privateKey ?? ''), accessTokenSha256: sha(doc.accessToken ?? ''),
  devices: (doc.devices ?? []).map(d => ({ deviceId: d.deviceId, name: d.name, pairedAt: d.pairedAt })),
  pushKeysFor: Object.keys(doc.pushKeys ?? {}),
})
step('copied phone.json', { source: args['phone-json'], sourceSha256: sourceBefore, copy: summary(original) })

// A local relay with its own data file.
async function startRelay() {
  const child = spawn(resolve(args.relay), [], { env: minimalEnv({ GODBOT_RELAY_HOST: '127.0.0.1', GODBOT_RELAY_PORT: '0', GODBOT_RELAY_DATA: join(work, 'relay.db') }), stdio: ['ignore', 'pipe', 'pipe'] })
  children.add(child)
  const url = await new Promise((resolve, reject) => {
    createInterface({ input: child.stdout }).on('line', line => { const m = /^godbot-relay listening on (ws:\/\/\S+)$/.exec(line); if (m) resolve(m[1]) })
    child.once('exit', code => reject(new Error(`relay exited ${code}`)))
  })
  return { url, stop: () => new Promise(r => { child.once('exit', r); child.kill('SIGTERM') }) }
}
const relay = await startRelay()
step('local relay', { url: relay.url })

const phoneSelf = (() => { const keys = generateKeyPair(); return { deviceId: deviceIdFor(keys.publicKey), ...keys } })()
const phoneToken = randomToken()
function phone(desk, hello = {}) {
  const transport = new RelayTransport(relay.url, { deviceId: phoneSelf.deviceId, identityKey: phoneSelf.publicKey, accessToken: phoneToken, targetDeviceId: desk.deviceId })
  const secure = new SecureTransport(transport, phoneSelf, { deviceId: desk.deviceId, identityKey: desk.publicKey }, { hello, handshakeTimeoutMs: 10_000 })
  return { client: new RpcClient(secure, 30_000), secure }
}

// (1) The JS host on the copy: phone.js's read, registry and write.
const data = JSON.parse(readFileSync(copyPath, 'utf8'))
const registry = new DeviceRegistry(data.devices, devices => {
  data.devices = devices
  writeFileSync(copyPath, `${JSON.stringify(data, null, 2)}\n`, { mode: 0o600 })
})
const jsHost = new HostLink({
  url: relay.url, identity: data.identity, accessToken: data.accessToken, name: 'JS host (copy)',
  admits: (id, key) => registry.admits(id, key), authorize: (id, key, hello) => registry.authorize(id, key, hello),
  handle: async (method, params) => ({ ok: true, value: { host: 'js', method, endpoint: params?.endpoint ?? null } }),
  push: data.push !== false, retryMs: [100, 1000],
})
jsHost.start()
await jsHost.waitOnline(10_000)
const { code } = registry.openPairing()
const first = phone(data.identity, { pairingCode: code, name: 'P5 TS phone' })
await first.client.connect()
const jsReply = await first.client.rpc('bot', { endpoint: 'hello', payload: {} })
await first.client.close()
await jsHost.stop()
const paired = JSON.parse(readFileSync(copyPath, 'utf8'))
step('paired with the JS host', { jsHostName: first.secure.hostHello()?.name, reply: jsReply, phone: phoneSelf.deviceId, copy: summary(paired) })

// (2) Migrate the copy.
const migration = join(work, 'migration')
const home = join(out, 'home')
const snapshot = JSON.parse(execFileSync(resolve(args.binary), ['migrate', 'snapshot', '--out', migration, '--dsh-home', dsh, '--share-home', join(work, 'share'), '--profile', 'web'], { env: minimalEnv({}), encoding: 'utf8' }))
const imported = JSON.parse(execFileSync(resolve(args.binary), ['migrate', 'import', '--migration', migration, '--home', home, '--vault-file', join(work, 'vault.json')], { env: minimalEnv({}), encoding: 'utf8', maxBuffer: 64 << 20 }))
step('migrated', { snapshotFiles: snapshot.files, hostRunning: snapshot.hostRunning ?? null, settings: imported.settings ?? imported.report?.settings ?? null, importElapsed: imported.importElapsed ?? null })
const row = JSON.parse(execFileSync('sqlite3', [join(home, 'godbot.db'), "SELECT data FROM settings WHERE name = 'phone'"], { encoding: 'utf8' }))
step('imported phone row', { row: summary(row), sameAsCopy: JSON.stringify(row) === JSON.stringify(paired) })

// (3) The Go host on the migrated home, pointed at the local relay. Its proxy settings
// lead to a listener that only counts: a dial to any other host (the stored relay
// above all) would arrive there instead of leaving this machine.
let proxied = 0
const trap = createServer(socket => { proxied += 1; socket.destroy() })
await new Promise(r => trap.listen(0, '127.0.0.1', r))
const proxy = `http://127.0.0.1:${trap.address().port}`
const goHost = spawn(resolve(args.binary), ['serve', '--listen', '127.0.0.1:0', '--no-open', '--phone-relay', relay.url], { env: minimalEnv({ GODBOT_HOME: home, GODBOT_UPDATE_CHECK: '0', HTTPS_PROXY: proxy, HTTP_PROXY: proxy, NO_PROXY: '' }), stdio: ['ignore', 'pipe', 'pipe'] })
children.add(goHost)
let goLog = ''
goHost.stderr.on('data', chunk => { goLog += chunk })
const login = await new Promise((resolve, reject) => {
  createInterface({ input: goHost.stdout }).on('line', line => { const m = /^Godbot listening at (http:\/\/\S+)$/.exec(line); if (m) resolve(m[1]) })
  goHost.once('exit', code => reject(new Error(`godbot serve exited ${code}: ${goLog}`)))
})
const origin = new URL(login).origin
const cookie = (await fetch(login, { redirect: 'manual' })).headers.get('set-cookie').split(';')[0]
const team = async (endpoint, payload = {}) => (await fetch(`${origin}/api/godbot/team`, { method: 'POST', headers: { 'content-type': 'application/json', origin, cookie }, body: JSON.stringify({ endpoint, payload }) })).json()
let view
for (const started = Date.now(); Date.now() - started < 20_000;) {
  view = (await team('state')).value.phone
  if (view.status === 'online') break
  await new Promise(r => setTimeout(r, 100))
}
step('Go host online', { status: view.status, server: view.server, phones: view.phones, pushAvailable: view.pushAvailable })

// (4) The paired phone, no code.
const back = phone(data.identity)
await back.client.connect()
const hello = await back.client.rpc('bot', { endpoint: 'hello', payload: { api: [1] } })
const state = await back.client.rpc('bot', { endpoint: 'state', payload: {} })
const connected = (await team('state')).value.phone.phones.find(p => p.id === phoneSelf.deviceId)
step('paired phone reached the Go host', {
  hostName: back.secure.hostHello()?.name,
  hello: { api: hello.value.api, plugin: hello.value.plugin, capabilities: hello.value.capabilities.length, boot: typeof hello.value.boot, seq: hello.value.seq, readOnly: hello.value.readOnly },
  state: { ok: state.ok, bots: state.value.bots?.length ?? null, rooms: state.value.rooms?.length ?? null, revision: state.value.revision },
  connected,
})
await back.client.close()
goHost.kill('SIGTERM')
await new Promise(r => goHost.once('exit', r))
await relay.stop()
trap.close()

const sourceAfter = sha(readFileSync(args['phone-json']))
const report = {
  ok: hello.ok === true && hello.value.plugin?.name === 'dsh-godbot' && state.ok === true && view.status === 'online'
    && view.phones.length === paired.devices.length && sourceAfter === sourceBefore
    && JSON.stringify(row) === JSON.stringify(paired) && connected?.connected === true && proxied === 0,
  source: { path: args['phone-json'], sha256Before: sourceBefore, sha256After: sourceAfter, unchanged: sourceAfter === sourceBefore },
  relayUsed: relay.url,
  // Connections the Go host made through its proxy (anything but loopback): none.
  proxiedConnections: proxied,
  goHostLog: goLog.split('\n').filter(line => line.includes('phone link')),
  steps: log,
}
writeFileSync(join(out, 'report.json'), `${JSON.stringify(report, null, 2)}\n`)
console.log(report.ok ? 'G5 migrated phone: PASS' : 'G5 migrated phone: FAIL')
process.exit(report.ok ? 0 : 1)
