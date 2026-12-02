import { execFileSync } from 'node:child_process'
import { createHash, createPublicKey, verify } from 'node:crypto'
import { constants } from 'node:fs'
import { mkdtemp, open, readdir, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { isDeepStrictEqual, parseArgs } from 'node:util'

const repository = fileURLToPath(new URL('../../', import.meta.url))
const schema = 'godbot.host-candidate.v1'
const platforms = ['darwin-amd64', 'darwin-arm64', 'linux-amd64', 'linux-arm64']
const checksum = 'SHA256SUMS'
const signature = 'SHA256SUMS.sig'
const installer = 'install.sh'
const sha256 = data => createHash('sha256').update(data).digest('hex')
const hexDigest = /^[0-9a-f]{64}$/u
const revision = /^[0-9a-f]{40}$/u
const releaseVersion = /^\d+\.\d+\.\d+(?:-[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*)?$/u
const tarLimit = 128 * 1024 * 1024

async function readRegular(path, limit = tarLimit) {
  const fd = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
  try {
    const stat = await fd.stat()
    if (!stat.isFile() || stat.size <= 0 || stat.size > limit) throw new Error('Invalid candidate asset file: ' + path)
    const bytes = await fd.readFile()
    if (bytes.length !== stat.size) throw new Error('Candidate asset changed while reading: ' + path)
    return bytes
  } finally { await fd.close() }
}

function decodeBase64(text, length) {
  const value = Buffer.from(text.trim(), 'base64')
  if (value.length !== length || value.toString('base64') !== text.trim()) throw new Error('Invalid Ed25519 key or signature encoding')
  return value
}

function assetDigest(name, bytes) {
  return { name, bytes: bytes.length, sha256: sha256(bytes) }
}

function archiveName(version, platform) { return `godbot-${version}-${platform}.tar.gz` }

function archivedBinary(bytes, name) {
  const tar = (args, maxBuffer) => execFileSync('tar', args, { input: bytes, maxBuffer, timeout: 60_000, stdio: ['pipe', 'pipe', 'pipe'] })
  try {
    // Read to stdout only. Candidate archives never extract filenames onto disk.
    const listing = String(tar(['-tvzf', '-'], 32768)).trimEnd().split('\n')
    const members = String(tar(['-tzf', '-'], 32768)).trimEnd().split('\n').sort()
    if (!isDeepStrictEqual(members, ['LICENSE', 'THIRD_PARTY_NOTICES', 'godbot']) || listing.length !== 3 || listing.some(line => !line.startsWith('-'))) {
      throw new Error('Expected three regular files: godbot and the two license files')
    }
    return tar(['-xOzf', '-', 'godbot'], tarLimit)
  } catch (error) {
    throw new Error('Invalid Go host archive ' + name + ': ' + error.message)
  }
}

function checkArchitecture(data, platform) {
  if (data.length < 24) throw new Error('Missing executable header for ' + platform)
  const [os, arch] = platform.split('-')
  let valid
  if (os === 'darwin') {
    const cpu = arch === 'amd64' ? 0x01000007 : 0x0100000c
    valid = data.readUInt32LE(0) === 0xfeedfacf && data.readUInt32LE(4) === cpu
  } else {
    const machine = arch === 'amd64' ? 62 : 183
    valid = data.readUInt32BE(0) === 0x7f454c46 && data[4] === 2 && data[5] === 1 && data.readUInt16LE(18) === machine
  }
  if (!valid) throw new Error('Archive executable architecture does not match ' + platform)
}

async function checkMacSignature(contents, platform) {
  const dir = await mkdtemp(join(tmpdir(), 'godbot-check-codesign-'))
  const binary = join(dir, 'godbot')
  try {
    await writeFile(binary, contents, { flag: 'wx', mode: 0o700 })
    execFileSync('sh', [join(repository, 'scripts/go-rewrite/verify-macos-signature.sh'), binary],
      { stdio: ['ignore', 'pipe', 'pipe'], timeout: 15000 })
  } catch {
    throw new Error('The macOS archive does not carry the pinned Godbot signing certificate: ' + platform)
  } finally {
    await rm(dir, { recursive: true, force: true })
  }
}

async function readCandidate({ directory, version, commit, clientSha256, publisherKey, platform, requireMacSignature }) {
  if (!releaseVersion.test(version ?? '') || !revision.test(commit ?? '') || !hexDigest.test(clientSha256 ?? '')) {
    throw new Error('Expected a release version, full commit and embedded Web SHA-256')
  }
  if (platform && !platforms.includes(platform)) throw new Error('Unsupported Go artifact platform ' + platform)
  if (requireMacSignature && process.platform !== 'darwin') throw new Error('Checking macOS code signatures needs macOS')
  const pub = decodeBase64(publisherKey, 32)
  const key = createPublicKey({ key: Buffer.concat([Buffer.from('302a300506032b6570032100', 'hex'), pub]), format: 'der', type: 'spki' })
  const sums = await readRegular(join(directory, checksum), 65536)
  const sig = await readRegular(join(directory, signature), 1024)
  if (!verify(null, sums, key, decodeBase64(String(sig), 64))) throw new Error('Invalid candidate publisher signature')
  const archives = platforms.map(target => archiveName(version, target))
  const checksums = new Map()
  for (const line of String(sums).trimEnd().split('\n')) {
    const fields = /^([0-9a-f]{64})  (.+)$/u.exec(line)
    if (!fields || !archives.includes(fields[2]) || checksums.has(fields[2])) throw new Error('SHA256SUMS must name each Go platform archive once')
    checksums.set(fields[2], fields[1])
  }
  if (checksums.size !== archives.length) throw new Error('SHA256SUMS is missing a Go platform archive')
  const assets = []
  const builds = []
  let binary
  for (const [index, target] of platforms.entries()) {
    const name = archives[index]
    const bytes = await readRegular(join(directory, name))
    const archive = assetDigest(name, bytes)
    if (archive.sha256 !== checksums.get(name)) throw new Error('Archive SHA-256 does not match signed sums: ' + name)
    assets.push(archive)
    const contents = archivedBinary(bytes, name)
    checkArchitecture(contents, target)
    if (requireMacSignature && target.startsWith('darwin-')) await checkMacSignature(contents, target)
    builds.push({ platform: target, archive: name, binary: { bytes: contents.length, sha256: sha256(contents) } })
    if (target === platform) binary = contents
  }
  for (const [name, data] of [[checksum, sums], [signature, sig], [installer, await readRegular(join(directory, installer), 65536)]]) {
    assets.push(assetDigest(name, data))
  }
  const manifest = { schema, version, commit, buildId: commit, clientSha256, publisherSha256: sha256(pub), assets, builds }
  return { manifest, binary }
}

/** The candidate record for one four-platform package-host.sh output. */
export async function createHostManifest(options) {
  return (await readCandidate(options)).manifest
}

/** Check every signed archive before returning or staging a platform's executable. */
export async function verifyHostManifest(manifestPath, publisherKey, { destination, platform, requireMacSignature } = {}) {
  if (Boolean(destination) !== Boolean(platform)) throw new Error('Staging needs both a Go platform and a destination')
  const data = await readRegular(manifestPath, 65536)
  const manifestSha256 = sha256(data)
  const saved = JSON.parse(data)
  if (saved?.schema !== schema) throw new Error('Unsupported Go host candidate manifest')
  const { manifest, binary } = await readCandidate({ directory: dirname(manifestPath), version: saved.version, commit: saved.commit,
    clientSha256: saved.clientSha256, publisherKey, platform, requireMacSignature })
  if (!isDeepStrictEqual(saved, manifest)) throw new Error('Candidate manifest does not match the verified assets')
  let artifact
  if (destination) {
    const path = resolve(destination, 'godbot')
    await writeFile(path, binary, { flag: 'wx', mode: 0o700 })
    const build = manifest.builds.find(item => item.platform === platform)
    const archive = manifest.assets.find(item => item.name === build.archive)
    artifact = { kind: 'go', path, version: manifest.version, buildId: manifest.buildId, clientSha256: manifest.clientSha256,
      sha256: build.binary.sha256, archiveSha256: archive.sha256, manifestSha256 }
  }
  return { manifest, manifestSha256, artifact }
}

// Same order and content as the Go host's httpapi.AssetsHash.
export async function embeddedClientSha256(root) {
  const hash = createHash('sha256')
  const walk = async prefix => {
    const names = (await readdir(join(root, prefix), { withFileTypes: true })).sort((a, b) => a.name < b.name ? -1 : a.name > b.name ? 1 : 0)
    for (const entry of names) {
      const path = prefix ? prefix + '/' + entry.name : entry.name
      if (entry.isDirectory()) await walk(path)
      else {
        hash.update(path)
        hash.update(Buffer.from([0]))
        hash.update(createHash('sha256').update(await readFile(join(root, path))).digest())
      }
    }
  }
  await walk('')
  return hash.digest('hex')
}

async function main() {
  const [action, ...args] = process.argv.slice(2)
  const { values } = parseArgs({ args, options: { dir: { type: 'string' }, version: { type: 'string' },
    'publisher-key': { type: 'string' }, 'require-macos-signature': { type: 'boolean' } } })
  if (!['create', 'verify'].includes(action) || !values.dir || !values['publisher-key'] || (action === 'create') !== Boolean(values.version)) {
    throw new Error('Usage: host-artifact.mjs create --dir DIR --version VERSION --publisher-key PUB | verify --dir DIR --publisher-key PUB [--require-macos-signature]')
  }
  const directory = resolve(values.dir)
  const manifestPath = join(directory, 'candidate.json')
  const publisherKey = await readFile(values['publisher-key'], 'utf8')
  const requireMacSignature = values['require-macos-signature']
  if (action === 'verify') {
    const { manifest, manifestSha256 } = await verifyHostManifest(manifestPath, publisherKey, { requireMacSignature })
    console.log(JSON.stringify({ manifestSha256, ...manifest }, null, 2))
    return
  }
  const git = args => execFileSync('git', args, { encoding: 'utf8', cwd: repository }).trim()
  if (git(['status', '--porcelain', '--', 'cmd', 'internal', 'go.mod', 'go.sum'])) throw new Error('Host candidate needs a clean build checkout')
  const manifest = await createHostManifest({ directory, version: values.version, commit: git(['rev-parse', 'HEAD']),
    clientSha256: await embeddedClientSha256(join(repository, 'internal', 'httpapi', 'web')), publisherKey, requireMacSignature })
  await writeFile(manifestPath, JSON.stringify(manifest, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
  console.log(manifestPath)
}

if (import.meta.main) main().catch(error => { console.error(error.message); process.exitCode = 1 })
