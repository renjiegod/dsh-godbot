import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { mkdir } from 'node:fs/promises'
import { join } from 'node:path'
import { promisify } from 'node:util'

const run = promisify(execFile)

// Use the actual old host to write the fixture, then import its stopped profile
// into the same writable Go build used by the other release cases.
export async function migrateFixtureHost(source, target, candidate, note) {
  const migration = join(target.root, 'migration')
  const share = join(target.root, 'empty-share')
  await mkdir(share, { mode: 0o700 })
  const env = {
    PATH: process.env.PATH, HOME: target.root, GODBOT_TEST: '1',
    GODBOT_SECRETS_PASSPHRASE: 'e2e-fixture-vault',
  }
  const command = async (subcommand, ...args) => {
    const { stdout } = await run(candidate.path, ['migrate', subcommand, ...args], {
      env, timeout: 120_000, maxBuffer: 16 << 20,
    })
    return JSON.parse(stdout)
  }
  await command('snapshot', '--dsh-home', source.home, '--share-home', share, '--out', migration, '--profile', 'web')
  const args = ['--migration', migration, '--home', target.godbotHome, '--runtime-vault']
  const { import: imported } = await command('import', ...args)
  const { verify: verified } = await command('verify', ...args, '--seed', '186')
  assert.deepEqual(verified.blocking, [])
  const { import: repeated } = await command('import', ...args)
  assert.equal(repeated.sessionsImported, 0)
  assert.deepEqual((await command('verify', ...args, '--seed', '186')).verify, verified)
  note('migrated-js-profile', {
    sourceVersion: imported.sourceVersion, importedSessions: imported.sessionsImported,
    checks: verified.checks, warnings: verified.warnings.length, repeatedImportMatched: true,
  })
  return target
}
