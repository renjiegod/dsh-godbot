import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'
import { sameUnsignedMacBinary, verifyAppleCode, verifyMacEncoderDistribution, verifyMacEncoderService } from './macos-computer-bundle.mjs'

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
    const sign = (file, identifier) => execFileSync('/usr/bin/codesign', [
      '--force', '--sign', '-', '--identifier', identifier, '--timestamp=none', '--', file,
    ], { stdio: 'pipe' })
    const cliIdentifier = 'io.github.renjiegod.godbot'
    const graphicalIdentifier = 'io.github.renjiegod.godbot.computerhost'
    sign(cli, cliIdentifier)
    sign(view, graphicalIdentifier)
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
