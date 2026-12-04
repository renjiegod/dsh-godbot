import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { chmod, mkdir, mkdtemp, readFile, readdir, rm, symlink, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'
import { prepareComputerInstall, sameUnsignedMacBinary, verifyAppleCode, verifyMacEncoderDistribution, verifyMacEncoderService } from './macos-computer-bundle.mjs'

test('an encoder never falls back to another architecture or an unspecified source', async () => {
  await assert.rejects(verifyMacEncoderDistribution({ platform: 'darwin-amd64' }), /No audited macOS encoder/u)
  await assert.rejects(verifyMacEncoderDistribution({ platform: 'darwin-arm64' }), /corresponding source directories/u)
  await assert.rejects(verifyMacEncoderService({}), /needs the pinned macOS encoder/u)
})

test('Apple identities change signatures without changing the Mach-O build', {
  skip: process.platform !== 'darwin',
}, async () => {
  const dir = await mkdtemp(join(tmpdir(), 'godbot-macho-fixture-'))
  try {
    const source = join(dir, 'probe.c')
    const original = join(dir, 'original')
    const changed = join(dir, 'changed')
    await writeFile(source, 'int main(void) { return 0; }\n')
    execFileSync('/usr/bin/xcrun', ['clang', source, '-o', original])
    await writeFile(source, 'int main(void) { return 7; }\n')
    execFileSync('/usr/bin/xcrun', ['clang', source, '-o', changed])
    const cli = join(dir, 'cli')
    const view = join(dir, 'graphical')
    const unsigned = await readFile(original)
    await writeFile(cli, unsigned, { mode: 0o700 })
    await writeFile(view, unsigned, { mode: 0o700 })
    const entitlements = join(dir, 'large-entitlements.plist')
    await writeFile(entitlements, '<?xml version="1.0"?><plist version="1.0"><dict>' +
      '<key>org.godbot.test.padding</key><string>' + 'x'.repeat(96 * 1024) + '</string></dict></plist>')
    const sign = (file, identifier, options = []) => execFileSync('/usr/bin/codesign', [
      '--force', '--sign', '-', '--identifier', identifier, '--timestamp=none', ...options, '--', file,
    ], { stdio: 'pipe' })
    const cliIdentifier = 'io.github.renjiegod.godbot'
    const graphicalIdentifier = 'io.github.renjiegod.godbot.computerhost'
    sign(cli, cliIdentifier)
    // A large signature leaves a larger __LINKEDIT mapping after signature removal.
    sign(view, graphicalIdentifier, ['--entitlements', entitlements])
    sign(changed, graphicalIdentifier)
    const [standalone, graphical, otherBuild] = await Promise.all([readFile(cli), readFile(view), readFile(changed)])
    assert.equal(standalone.equals(graphical), false)
    assert.match(await sameUnsignedMacBinary(standalone, graphical), /^[0-9a-f]{64}$/u)
    await assert.rejects(sameUnsignedMacBinary(standalone, otherBuild), /different builds/u)
    const pinned = '61fd8daa05b0d145167c413e5d73201ebb94ae5cf073fcf1da909c62cbd8edbe'
    await assert.rejects(verifyAppleCode(view, graphicalIdentifier, pinned), /no leaf certificate/u)
    await assert.rejects(verifyAppleCode(view, cliIdentifier, pinned), /Could not verify Apple code signature/u)
    // Each original retains its own signature.
    assert.deepEqual(await readFile(cli), standalone)
    assert.deepEqual(await readFile(view), graphical)
  } finally {
    await rm(dir, { recursive: true, force: true })
  }
})

test('install preparation rejects unsafe destinations and unverifiable inputs without staging any assets', {
  skip: process.platform !== 'darwin',
}, async () => {
  const root = await mkdtemp(join(tmpdir(), 'godbot-computer-install-'))
  try {
    const input = join(root, 'bad.app')
    const parent = join(root, 'private')
    const output = join(parent, 'installed')
    const alias = join(root, 'parent-link')
    await mkdir(input, { mode: 0o700 })
    await mkdir(parent, { mode: 0o700 })
    await symlink(parent, alias, 'dir')
    const options = { bundle: input, output, platform: 'darwin-arm64' }

    await assert.rejects(prepareComputerInstall({ ...options, output: join(alias, 'installed') }), /existing private installation parent/u)
    await chmod(parent, 0o770)
    await assert.rejects(prepareComputerInstall(options), /existing private installation parent/u)
    await chmod(parent, 0o700)
    await assert.rejects(prepareComputerInstall(options), /Unexpected entry/u)
    assert.deepEqual(await readdir(parent), [])
    await assert.rejects(prepareComputerInstall({ ...options, output: join(parent, 'bad\npath') }), /Invalid.*installation path/u)

    await mkdir(output, { mode: 0o700 })
    const sentinel = join(output, 'previous')
    await writeFile(sentinel, 'preexisting install', { mode: 0o600 })
    await assert.rejects(prepareComputerInstall(options), /installation path already exists/u)
    assert.deepEqual(await readdir(output), ['previous'])
    assert.equal(await readFile(sentinel, 'utf8'), 'preexisting install')
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})
