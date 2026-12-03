// Writes pkg/linkproto/testdata/ts-vectors.json: byte-exact outputs of the TypeScript
// phone link in src/link for
// fixed inputs. The Go port must reproduce every one of them.
//
//   node scripts/go-rewrite/link-vectors.mjs [--bundle PATH] [--check]
//
// --check compares a fresh run with the committed file instead of writing it. Noise
// ephemerals and the push nonce come from fixed byte sources, so the output is stable.
import { createHash } from 'node:crypto'
import { readFileSync, writeFileSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { bundleLink } from '../build-link.mjs'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..')
const args = process.argv.slice(2)
const bundleAt = args.indexOf('--bundle')
const bundle = bundleAt >= 0 ? resolve(args[bundleAt + 1]) : null
const out = join(root, 'pkg/linkproto/testdata/ts-vectors.json')
const link = bundle ? await import(pathToFileURL(bundle).href) : await import('../../src/link/index.ts')
const { NoiseIkSession, SecureMessageCodec, createNoisePrologue, deviceIdFor, encodeHandshakeHello, generateKeyPair, identityFingerprint, pairingUri, toBase64Url } = link

const hex = bytes => Buffer.from(bytes).toString('hex')
const sha = bytes => createHash('sha256').update(bytes).digest('hex')
// Deterministic "random" bytes: SHA-256 counter stream of a label.
function stream(label) {
  let counter = 0
  let buffer = Buffer.alloc(0)
  return (length) => {
    while (buffer.length < length) {
      buffer = Buffer.concat([buffer, createHash('sha256').update(`${label}:${counter++}`).digest()])
    }
    const taken = buffer.subarray(0, length)
    buffer = buffer.subarray(length)
    return Uint8Array.from(taken)
  }
}
const keysFrom = label => generateKeyPair(stream(label)(32))

const host = keysFrom('host-static')
const phone = keysFrom('phone-static')
const hostId = deviceIdFor(host.publicKey)
const phoneId = deviceIdFor(phone.publicKey)
const connectionId = '6f1c4a52-9a0e-4b3e-8f7e-2d9c1b0a7e44'
const prologue = createNoisePrologue(connectionId, hostId, phoneId)

const phoneRandom = stream('phone-ephemeral')
const hostRandom = stream('host-ephemeral')
const initiator = new NoiseIkSession({ role: 'initiator', localPrivateKey: phone.privateKey, localPublicKey: phone.publicKey, remotePublicKey: host.publicKey, prologue, random: phoneRandom })
const responder = new NoiseIkSession({ role: 'responder', localPrivateKey: host.privateKey, localPublicKey: host.publicKey, remotePublicKey: phone.publicKey, prologue, random: hostRandom })
const hello1 = encodeHandshakeHello({ name: 'Pixel 9', pairingCode: 'code-123' })
const message1 = initiator.writeHandshake(hello1)
const read1 = responder.readHandshake(message1)
const hello2 = encodeHandshakeHello({ name: 'Desk' })
const message2 = responder.writeHandshake(hello2)
const read2 = initiator.readHandshake(message2)
const toHost = ['{"v":1,"id":"a","type":"rpc.request","timestamp":1,"payload":{"method":"bot","params":{}}}', 'second']
const toPhone = ['{"v":1,"id":"b","type":"rpc.response","timestamp":2,"payload":{"requestId":"a","result":null}}', 'third']

// DSBF: a 100,001-byte message becomes three fragments.
const big = Uint8Array.from({ length: 100_001 }, (_, index) => (index * 31 + 7) & 0xff)
const codec = new SecureMessageCodec()
const fragments = codec.encode(big)
const second = codec.encode(Uint8Array.from({ length: 49_153 }, (_, index) => index & 0xff))

// The push nonce comes from @noble/ciphers' randomBytes, so the vector is a ciphertext
// to open, not one to reproduce.
const pushKey = toBase64Url(stream('push-key')(32))
const notice = { v: 1, kind: 'approval', title: 'Desk · 审批', body: 'Run `npm test`?', time: 1764600000000, seq: 7, botId: 'b1', sessionId: 's1' }

const vectors = {
  source: 'src/link (scripts/build-link.mjs)',
  bundleSha256: sha(bundle ? readFileSync(bundle) : await bundleLink()),
  protocol: {
    aliceDeviceId: deviceIdFor('hSDwCYkwp1R0i33ctD73Wg2_Og0mOBr066SpjqqbTmo'),
    zeroDeviceId: deviceIdFor(toBase64Url(new Uint8Array(32))),
  },
  keys: {
    host, phone, hostId, phoneId,
    hostFingerprint: identityFingerprint(host.publicKey),
    hostEphemeral: hex(stream('host-ephemeral')(32)),
  },
  noise: {
    connectionId,
    prologueHex: hex(prologue),
    message1: hex(message1),
    hello1: hex(hello1),
    read1: hex(read1),
    message2: hex(message2),
    hello2: hex(hello2),
    read2: hex(read2),
    toHost: toHost.map(text => ({ plain: text, cipher: hex(initiator.encrypt(new TextEncoder().encode(text))) })),
    toPhone: toPhone.map(text => ({ plain: text, cipher: hex(responder.encrypt(new TextEncoder().encode(text))) })),
  },
  fragments: {
    messageLength: big.byteLength,
    messageSha256: sha(big),
    frames: fragments.map(frame => ({ length: frame.byteLength, header: hex(frame.subarray(0, 17)), sha256: sha(frame) })),
    nextHeader: hex(second[0].subarray(0, 17)),
  },
  pairing: {
    offer: { server: 'wss://relay.example.test:8443/v1/link', hostDeviceId: hostId, hostKey: host.publicKey, code: 'Ab-_cd', name: 'Ren 的 MacBook ~*+&=' },
    uri: pairingUri({ server: 'wss://relay.example.test:8443/v1/link', hostDeviceId: hostId, hostKey: host.publicKey, code: 'Ab-_cd', name: 'Ren 的 MacBook ~*+&=' }),
  },
  push: {
    key: pushKey,
    hostDeviceId: hostId,
    notice,
    ciphertext: link.encryptPush(pushKey, hostId, notice),
  },
}

const text = `${JSON.stringify(vectors, null, 2)}\n`
if (args.includes('--check')) {
  const committed = JSON.parse(readFileSync(out, 'utf8'))
  delete committed.push.ciphertext
  const fresh = JSON.parse(text)
  delete fresh.push.ciphertext
  if (JSON.stringify(committed) !== JSON.stringify(fresh)) {
    console.error('pkg/linkproto/testdata/ts-vectors.json is out of date: run node scripts/go-rewrite/link-vectors.mjs')
    process.exit(1)
  }
  console.log('link vectors match the TypeScript bundle')
} else {
  writeFileSync(out, text)
  console.log(`wrote ${out}`)
}
