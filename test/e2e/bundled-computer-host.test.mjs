import assert from 'node:assert/strict'
import { test } from 'node:test'
import { bundledComputerBlocker, bundledComputerHostOptions, prepareBundledComputerFixture } from './bundled-computer-host.mjs'

const account = { platform: 'darwin', arch: 'arm64', uid: 501 }
const artifact = { version: '1.0.0-rc.1', buildId: 'candidate-1', clientSha256: 'a'.repeat(64),
  archiveSha256: 'b'.repeat(64), manifestSha256: 'c'.repeat(64), sha256: 'd'.repeat(64) }
const options = { scratch: '/private/tmp/godbot-fixture', releaseDirectory: '/candidate', hostManifest: '/candidate/candidate.json',
  publisherKey: 'fixture-key', artifact }
const proof = { platform: 'darwin-arm64', version: artifact.version, buildId: artifact.buildId, clientSha256: artifact.clientSha256,
  hostArchiveSha256: artifact.archiveSha256, hostManifestSha256: artifact.manifestSha256, hostExecutableSha256: artifact.sha256 }

test('only an Apple silicon login with an explicit companion and host archive is eligible', () => {
  const input = { ...account, releaseDirectory: options.releaseDirectory, hostManifest: options.hostManifest }
  assert.equal(bundledComputerBlocker(input), undefined)
  for (const absent of ['releaseDirectory', 'hostManifest']) {
    assert.match(bundledComputerBlocker({ ...input, [absent]: undefined }), /--go-macos-companion DIR with --artifact/)
  }
  for (const overrides of [{ platform: 'linux' }, { arch: 'x64' }, { uid: 0 }]) {
    assert.match(bundledComputerBlocker({ ...input, ...overrides }), /non-root Apple silicon Mac/)
  }
})

test('preparation verifies the declared release and binds every identity field to the staged host', async () => {
  const match = await prepareBundledComputerFixture(options, async args => {
    assert.deepEqual(args, { releaseDirectory: options.releaseDirectory, candidate: options.hostManifest,
      publisherKey: options.publisherKey, platform: 'darwin-arm64', output: options.scratch + '/prepared-computer' })
    return { proof }
  })
  assert.deepEqual(match, { directory: options.scratch + '/prepared-computer', proof })

  await assert.rejects(prepareBundledComputerFixture({ ...options, artifact: { ...artifact, archiveSha256: undefined } },
    () => assert.fail('must stop before preparing assets')), /verified Go host archive/)
  await assert.rejects(prepareBundledComputerFixture(options, async () => ({ proof: undefined })), /does not match/)
  for (const field of Object.keys(proof)) {
    await assert.rejects(prepareBundledComputerFixture(options, async () => ({ proof: { ...proof, [field]: 'different' } })), /does not match/)
  }
  await assert.rejects(prepareBundledComputerFixture(options, async () => { throw new Error('invalid signature') }), /invalid signature/)
})

test('prepared assets only reach the case-owned target host', () => {
  const own = options.scratch + '/case-bundled'
  const prepared = options.scratch + '/prepared-computer'
  const controller = { env: {} }
  assert.equal(bundledComputerHostOptions(controller, own, prepared), controller)
  const target = own + '/single-install-123/target'
  const fixture = { env: { GODBOT_COMPUTER_HOME: target } }
  assert.deepEqual(bundledComputerHostOptions(fixture, own, prepared), {
    env: { GODBOT_COMPUTER_HOME: target, GODBOT_COMPUTER_PREPARED_DESKTOP: prepared },
  })
  assert.deepEqual(fixture.env, { GODBOT_COMPUTER_HOME: target })
  for (const outside of ['target', own, own + '-other/target', own + '/../target']) {
    assert.throws(() => bundledComputerHostOptions({ env: { GODBOT_COMPUTER_HOME: outside } }, own, prepared), /inside this case/)
  }
  assert.throws(() => bundledComputerHostOptions({ env: { GODBOT_COMPUTER_PREPARED_DESKTOP: '/other' } }, own, prepared), /own local configuration/)
  assert.throws(() => bundledComputerHostOptions({ env: { HOME: '/other' } }, own, prepared), /own local configuration/)
})
