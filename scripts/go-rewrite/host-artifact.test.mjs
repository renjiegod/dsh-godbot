import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { createHash, generateKeyPairSync, sign } from 'node:crypto'
import { mkdir, mkdtemp, readFile, readdir, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { basename, join } from 'node:path'
import { test } from 'node:test'
import { createHostManifest, verifyHostManifest } from './host-artifact.mjs'
import { prepareComputerInstall } from './macos-computer-bundle.mjs'

const version = '1.0.0-rc.181'
const commit = 'a'.repeat(40)
const clientSha256 = 'b'.repeat(64)
const platforms = ['darwin-amd64', 'darwin-arm64', 'linux-amd64', 'linux-arm64']
const archiveName = platform => `godbot-${version}-${platform}.tar.gz`
const digest = bytes => createHash('sha256').update(bytes).digest('hex')
const rawKey = key => key.export({ type: 'spki', format: 'der' }).subarray(-32).toString('base64')

function executableHeader(platform) {
  const binary = Buffer.alloc(64)
  if (platform.startsWith('linux-')) {
    binary.write('\x7fELF', 0, 'latin1')
    binary.set([2, 1, 1], 4) // ELF64, little-endian, current version.
    binary.writeUInt16LE(2, 16) // Executable file.
    binary.writeUInt16LE(platform === 'linux-arm64' ? 183 : 62, 18)
    binary.writeUInt32LE(1, 20)
    binary.writeUInt16LE(64, 52)
  } else {
    binary.writeUInt32LE(0xfeedfacf, 0)
    binary.writeUInt32LE(platform === 'darwin-arm64' ? 0x0100000c : 0x01000007, 4)
    binary.writeUInt32LE(2, 12) // MH_EXECUTE.
  }
  return binary
}

async function fixture(t, { wrongPlatform, missingNotice } = {}) {
  const root = await mkdtemp(join(tmpdir(), 'godbot-host-manifest-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const directory = join(root, 'dist')
  const stage = join(root, 'stage')
  const destination = join(root, 'verified')
  await Promise.all([mkdir(directory), mkdir(stage), mkdir(destination)])
  await Promise.all([
    writeFile(join(stage, 'LICENSE'), 'fixture license\n'),
    writeFile(join(stage, 'THIRD_PARTY_NOTICES'), 'fixture notices\n'),
    writeFile(join(directory, 'install.sh'), '#!/bin/sh\nexit 0\n', { mode: 0o700 }),
  ])
  const files = []
  for (const platform of platforms) {
    const name = archiveName(platform)
    await writeFile(join(stage, 'godbot'), executableHeader(platform === wrongPlatform ? 'darwin-arm64' : platform), { mode: 0o700 })
    const members = ['godbot', 'LICENSE']
    if (platform !== missingNotice) members.push('THIRD_PARTY_NOTICES')
    execFileSync('tar', ['--format=ustar', '-czf', join(directory, name), '-C', stage, ...members], {
      env: { ...process.env, COPYFILE_DISABLE: '1' },
    })
    files.push(`${digest(await readFile(join(directory, name)))}  ${name}`)
  }
  const keys = generateKeyPairSync('ed25519')
  const publisherKey = rawKey(keys.publicKey)
  const sums = Buffer.from(files.join('\n') + '\n')
  await Promise.all([
    writeFile(join(directory, 'SHA256SUMS'), sums),
    writeFile(join(directory, 'SHA256SUMS.sig'), sign(null, sums, keys.privateKey).toString('base64') + '\n'),
  ])
  return { directory, destination, publisherKey, signingKey: keys.privateKey, manifestPath: join(directory, 'candidate.json') }
}

async function writeManifest(options) {
  const manifest = await createHostManifest({
    directory: options.directory, publisherKey: options.publisherKey, version, commit, clientSha256,
  })
  const bytes = Buffer.from(JSON.stringify(manifest) + '\n')
  await writeFile(options.manifestPath, bytes)
  return { manifest, bytes }
}

test('verified host manifest binds all four archives and extracts the selected binary', async (t) => {
  const input = await fixture(t)
  const { manifest, bytes } = await writeManifest(input)
  const platform = 'linux-arm64'
  const result = await verifyHostManifest(input.manifestPath, input.publisherKey, { destination: input.destination, platform })
  assert.deepEqual(result.manifest, manifest)
  assert.equal(result.manifestSha256, digest(bytes))
  assert.deepEqual(result.manifest.assets.map(asset => asset.name).sort(), [
    ...platforms.map(archiveName), 'SHA256SUMS', 'SHA256SUMS.sig', 'install.sh',
  ].sort())
  assert.equal(basename(result.artifact.path), 'godbot')
  const { path, ...identity } = result.artifact
  const installed = await readFile(path)
  assert.deepEqual(installed, executableHeader(platform))
  assert.equal(identity.kind, 'go')
  assert.equal(identity.version, version)
  assert.equal(identity.buildId, commit)
  assert.equal(identity.clientSha256, clientSha256)
  assert.equal(identity.sha256, digest(installed))
  assert.equal(identity.archiveSha256, digest(await readFile(join(input.directory, archiveName(platform)))))
  assert.equal(identity.manifestSha256, digest(bytes))
})

test('verification rejects corruption of an unselected platform before extraction', async (t) => {
  const input = await fixture(t)
  await writeManifest(input)
  const otherArchive = join(input.directory, archiveName('darwin-amd64'))
  const bytes = await readFile(otherArchive)
  bytes[Math.floor(bytes.length / 2)] ^= 1
  await writeFile(otherArchive, bytes)
  await assert.rejects(async () => verifyHostManifest(input.manifestPath, input.publisherKey, {
    destination: input.destination, platform: 'linux-arm64',
  }))
  await assert.rejects(readFile(join(input.destination, 'godbot')), { code: 'ENOENT' })
})

test('verification needs the configured publisher key', async (t) => {
  const input = await fixture(t)
  await writeManifest(input)
  const wrongKey = rawKey(generateKeyPairSync('ed25519').publicKey)
  await assert.rejects(async () => verifyHostManifest(input.manifestPath, wrongKey))
})

test('verification binds the copied installer to the manifest', async (t) => {
  const input = await fixture(t)
  await writeManifest(input)
  await writeFile(join(input.directory, 'install.sh'), '#!/bin/sh\nexit 1\n')
  await assert.rejects(async () => verifyHostManifest(input.manifestPath, input.publisherKey))
})

test('a signed archive carrying a binary for another platform is refused', async (t) => {
  const input = await fixture(t, { wrongPlatform: 'linux-amd64' })
  await assert.rejects(async () => writeManifest(input))
})

test('a signed archive missing a required package member is refused', async (t) => {
  const input = await fixture(t, { missingNotice: 'darwin-amd64' })
  await assert.rejects(async () => writeManifest(input))
})

test('desktop companions require matching publisher, version, checksum and exact members', {
  skip: process.platform !== 'darwin',
}, async (t) => {
  const input = await fixture(t)
  await writeManifest(input)
  await mkdir(join(input.destination, 'private'), { mode: 0o700 })
  const parent = join(input.destination, 'private')
  const output = join(parent, 'desktop')
  const options = { releaseDirectory: input.directory, candidate: input.manifestPath, publisherKey: input.publisherKey,
    platform: 'darwin-arm64', output }
  const name = `godbot-computer-${version}-darwin-arm64.tar.gz`
  const archive = join(input.directory, name)
  const sums = join(input.directory, 'COMPUTER-SHA256SUMS')
  const signature = sums + '.sig'
  const stage = join(input.destination, 'malformed')
  await mkdir(stage, { mode: 0o700 })
  await writeFile(join(stage, 'proof.json'), '{}\n')
  execFileSync('/usr/bin/tar', ['-czf', archive, '-C', stage, 'proof.json'], {
    env: { ...process.env, COPYFILE_DISABLE: '1' },
  })
  const actual = digest(await readFile(archive))
  const seal = async (hash, filename, key = input.signingKey) => {
    const bytes = Buffer.from(`${hash}  ${filename}\n`)
    await writeFile(sums, bytes)
    await writeFile(signature, sign(null, bytes, key).toString('base64') + '\n')
  }
  await seal(actual, name, generateKeyPairSync('ed25519').privateKey)
  await assert.rejects(prepareComputerInstall(options), /Invalid companion publisher signature/u)
  await seal(actual, name.replace(version, '2.0.0'))
  await assert.rejects(prepareComputerInstall(options), /does not name this host version/u)
  await seal('1'.repeat(64), name)
  await assert.rejects(prepareComputerInstall(options), /companion checksum mismatch/u)
  await seal(actual, name)
  await assert.rejects(prepareComputerInstall(options), /Invalid Computer Host companion archive members/u)
  await assert.rejects(prepareComputerInstall({ ...options, platform: 'darwin-amd64' }), /No audited macOS encoder/u)
  assert.deepEqual(await readdir(parent), [])
})
