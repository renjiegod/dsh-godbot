import { createCipheriv, createHash, scryptSync } from 'node:crypto'
import { mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import { constants, zstdCompressSync } from 'node:zlib'
import { logRelative, sha } from '../../../src/host/backup-files.js'
import { decryptSecrets } from '../../../src/host/team-runtime/core/secrets-crypto.js'
import { deviceIdFor, generateKeyPair, toBase64Url } from '../../../src/host/team-runtime/mobile-link.js'

export const FIXTURE_PASSPHRASE = 'godbot-fixture-passphrase-v0270'

export const VERSIONS = {
  'v0.1.0': {
    version: '0.1.0',
    commit: '71e8cac48c52095dedb8564032b879061bc9ee81',
    buildId: '49cfc194aa042ce4',
    repo: 'https://github.com/renjiegod/dsh-godbot',
    enginesDsh: '0.2.2-rc.1',
    teamDirName: 'ds-bot',
    baseTime: 1763613082000,
    description: '0.1.0 two-roster cutover baseline (ds-bot 0.3.8, pre-board godbot.sqlite3, legacy state.json/phone v1/usage v2)',
  },
  'v0.2.70': {
    version: '0.2.70',
    commit: '4b753ce34356311dd3f53cbf898d92abc34f45fd',
    buildId: 'f4d765c07809a84b',
    repo: 'https://github.com/renjiegod/dsh-godbot',
    enginesDsh: '>=0.2.2-rc.2 <0.2.3-0',
    teamDirName: 'ds-bot',
    baseTime: 1764563529000,
    description: 'Previous public release before 0.2.71 (pre-rename dsh-godbot, upgraded ds-bot layout, encrypted secrets.json v2, full board v2)',
  },
  'v0.2.71': {
    version: '0.2.71',
    commit: '29dc3ddbf1635870fd5a426392dc11914bc5f73d',
    buildId: 'ced9b6230e717053',
    repo: 'https://github.com/renjiegod/godbot',
    enginesDsh: '>=0.2.2-rc.2 <0.2.3-0',
    teamDirName: 'team-workspace',
    baseTime: 1764576091000,
    description: 'Frozen alignment baseline 0.2.71 (post-rename renjiegod/godbot, team-workspace layout, full 32-key state, all 47 v4 session event types)',
  },
}

export function deterministicBytes(label, length) {
  const chunks = []
  let counter = 0
  let total = 0
  while (total < length) {
    const digest = createHash('sha256').update(`${label}#${counter++}`).digest()
    chunks.push(digest)
    total += digest.length
  }
  return Buffer.concat(chunks).subarray(0, length)
}

export function deterministicUuid(label) {
  const bytes = Buffer.from(deterministicBytes(label, 16))
  bytes[6] = (bytes[6] & 0x0f) | 0x40
  bytes[8] = (bytes[8] & 0x3f) | 0x80
  const hex = bytes.toString('hex')
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20, 32)}`
}

export function deterministicKeyPair(label) {
  const pair = generateKeyPair(new Uint8Array(deterministicBytes(label, 32)))
  return { ...pair, deviceId: deviceIdFor(pair.publicKey) }
}

export function deterministicPushKey(label) {
  return toBase64Url(new Uint8Array(deterministicBytes(label, 32)))
}

export function deterministicToken(label) {
  return toBase64Url(new Uint8Array(deterministicBytes(label, 32)))
}

/** Match secrets-crypto.js AES-256-GCM + scrypt envelope using deterministic salt/IV for reproducible fixtures. */
export function deterministicSecretsEnvelope(payload, passphrase, label) {
  const salt = deterministicBytes(`${label}:salt`, 16)
  const iv = deterministicBytes(`${label}:iv`, 12)
  const kdf = { name: 'scrypt', N: 1 << 15, r: 8, p: 1 }
  const key = scryptSync(Buffer.from(passphrase, 'utf8'), salt, 32, { N: kdf.N, r: kdf.r, p: kdf.p, maxmem: 256 * 1024 * 1024 })
  const cipher = createCipheriv('aes-256-gcm', key, iv)
  cipher.setAAD(Buffer.from('ds-bot secrets v2', 'utf8'))
  const ciphertext = Buffer.concat([cipher.update(Buffer.from(JSON.stringify(payload), 'utf8')), cipher.final()])
  const envelope = {
    version: 2,
    encrypted: true,
    kdf,
    salt: salt.toString('base64'),
    iv: iv.toString('base64'),
    tag: cipher.getAuthTag().toString('base64'),
    ciphertext: ciphertext.toString('base64'),
  }
  decryptSecrets(envelope, passphrase)
  return envelope
}

export function writeJson(path, value) {
  mkdirSync(dirname(path), { recursive: true, mode: 0o755 })
  writeFileSync(path, JSON.stringify(value, null, 2) + '\n', 'utf8')
}

export function writeText(path, content) {
  mkdirSync(dirname(path), { recursive: true, mode: 0o755 })
  writeFileSync(path, content, 'utf8')
}

export function writeBytes(path, bytes) {
  mkdirSync(dirname(path), { recursive: true, mode: 0o755 })
  writeFileSync(path, bytes)
}

/** Write a clean, checkpointed single-file SQLite DB so read-only consumers never spawn -wal/-shm sidecars. */
export function writeSqlite(path, buildFn) {
  mkdirSync(dirname(path), { recursive: true, mode: 0o755 })
  for (const suffix of ['', '-wal', '-shm', '-journal']) rmSync(path + suffix, { force: true })
  const db = new DatabaseSync(path)
  try {
    buildFn(db)
    db.exec('PRAGMA wal_checkpoint(TRUNCATE); PRAGMA journal_mode = DELETE;')
  } finally {
    db.close()
  }
}

/**
 * Write a DSH v4 session log. Compressed logs put the header in frame 1 with
 * ZSTD_c_checksumFlag=1 so backup-files.js relocateLog/sessionHeader work identically to live DSH.
 */
export function writeSessionV4(dshDir, header, events, { compressed = true } = {}) {
  const filename = compressed ? 'session.v4.jsonl.zstd' : 'session.v4.jsonl'
  const rel = logRelative(header, filename)
  const target = join(dshDir, 'sessions', rel)
  const headerLine = Buffer.from(JSON.stringify(header) + '\n', 'utf8')
  const bodyLines = events.map(e => Buffer.from(JSON.stringify(e) + '\n', 'utf8'))

  if (!compressed) {
    writeBytes(target, Buffer.concat([headerLine, ...bodyLines]))
    return target
  }

  const compressFrame = buf => zstdCompressSync(buf, { params: { [constants.ZSTD_c_checksumFlag]: 1 } })
  const frames = [compressFrame(headerLine)]
  if (bodyLines.length > 1) {
    const mid = Math.ceil(bodyLines.length / 2)
    frames.push(compressFrame(Buffer.concat(bodyLines.slice(0, mid))))
    frames.push(compressFrame(Buffer.concat(bodyLines.slice(mid))))
  } else if (bodyLines.length === 1) {
    frames.push(compressFrame(bodyLines[0]))
  }
  writeBytes(target, Buffer.concat(frames))
  return target
}

/** Write an attachment under dsh/attachments/v1/ following backup-files.js layout. */
export function writeAttachment(dshDir, { mediaType = null, name, content }) {
  const bytes = Buffer.isBuffer(content) ? content : Buffer.from(content, 'utf8')
  const digest = sha(bytes)
  const bucket = digest.slice(0, 2)
  const root = join(dshDir, 'attachments', 'v1')
  if (mediaType) {
    writeBytes(join(root, 'objects', bucket, digest), bytes)
    return { attachmentId: `sha256:${digest}`, mediaType, name, bytes: bytes.length, sha256: digest }
  }
  writeBytes(join(root, 'file-objects', bucket, digest), bytes)
  writeBytes(join(root, 'files', bucket, digest, name), bytes)
  return { attachmentId: `sha256:${digest}`, name, bytes: bytes.length, sha256: digest }
}

export function walkFiles(dir, base = dir) {
  const results = []
  for (const ent of readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
    const full = join(dir, ent.name)
    if (ent.isDirectory()) results.push(...walkFiles(full, base))
    else if (ent.isFile()) {
      const rel = full.slice(base.length + 1).split('\\').join('/')
      const data = readFileSync(full)
      results.push({ path: rel, bytes: statSync(full).size, sha256: sha(data) })
    }
  }
  return results
}
