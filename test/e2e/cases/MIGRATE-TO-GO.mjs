import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { mkdir, readFile, stat, unlink, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { promisify } from 'node:util'
import { repository } from '../artifacts.mjs'
import { buildGoHost } from '../go-host.mjs'
import { dshForPreviousArchive, until } from '../host.mjs'
import { openFullTeam } from '../native-ui.mjs'
import { channel } from './WORK-BOARD.mjs'

const run = promisify(execFile)

export default async function migrateToGo({ makeHost, candidate, previous, scratch, note }) {
  const target = await buildGoHost(scratch)
  const scenarios = [...(previous ? [{ artifact: previous, legacy: true }] : []), { artifact: candidate, legacy: false }]
  for (const { artifact, legacy } of scenarios) {
    const host = await makeHost()
    await host.install(artifact, await dshForPreviousArchive(artifact))
    await host.start()
    const main = await openFullTeam(host)
    const bot = await host.bot('create-bot', { name: 'Migration fixture Bot', model: 'deepseek-official/deepseek-flash' })
    const room = await host.bot('create-room', { name: 'Migration fixture group', members: [main, bot.id] })
    const card = await channel(host, 'board-action', { op: 'create', title: 'Migration fixture card', requestId: 'migration-fixture-card' })
    const schedules = await host.bot('schedule-create', { target: bot.id, title: 'Migration fixture reminder',
      prompt: 'Read saved fixture state', when: { kind: 'every', minutes: 240 } })
    assert.ok(schedules.tasks.some(task => task.title === 'Migration fixture reminder'))
    await host.bot('send', { sessionId: bot.id, text: 'Migration fixture message' })
    await until(async () => {
      const state = await host.bot('state')
      const chat = await host.bot('chat', { botId: bot.id })
      return !Object.keys(state.work.turns).length && chat.items.some(item => item.text === 'Migration fixture message')
        && chat.items.some(item => item.kind === 'bot')
    }, 'fixture conversation to finish')
    let exportCount = 0, exportPath, readings
    if (!legacy) {
      await assert.rejects(host.bot('migration-readings'), /Unknown endpoint|refused/u)
      const exportResult = await channel(host, 'migration-readings')
      exportCount = exportResult.checks
      exportPath = join(host.home, 'godbot', 'web', 'team-workspace', 'migration-readings.json')
      assert.equal((await stat(exportPath)).mode & 0o777, 0o600)
      readings = JSON.parse(await readFile(exportPath, 'utf8'))
      assert.equal(readings.checks.length, exportCount)
      assert.ok(readings.checks.some(check => check.endpoint === 'board-item' && check.payload.id === card.id))
      assert.ok(readings.checks.some(check => check.endpoint === 'room-chat' && check.payload.roomId === room.id))
      assert.ok(readings.checks.some(check => check.endpoint === 'chat' && check.value.some(item => item.text === 'Migration fixture message')))
    }
    await host.stop()
    const absoluteHome = join(host.root, 'go-home')
    const migration = join(host.root, 'migration')
    const share = join(host.root, 'share')
    await mkdir(share, { mode: 0o700 })
    const cmd = async (subcommand, ...args) => JSON.parse((await run(target.path, ['migrate', subcommand, ...args], {
      cwd: host.root, env: { HOME: host.root, PATH: process.env.PATH, GODBOT_UPDATE_CHECK: '0' }, timeout: 45_000,
    })).stdout)
    const snapshot = await cmd('snapshot', '--dsh-home', host.home, '--share-home', share, '--out', migration)
    const checked = await cmd('check', '--migration', migration, '--home', absoluteHome, '--seed', '181')
    assert.deepEqual(checked.verify.blocking, [])
    assert.equal(checked.verify.checks.bridgeReadings, exportCount)
    assert.ok(!checked.import.settings.includes('migration-readings'))
    assert.equal(checked.import.sourceVersion, artifact.version)
    const repeated = await cmd('check', '--migration', migration, '--home', absoluteHome, '--seed', '181')
    assert.deepEqual(repeated.verify, checked.verify)
    assert.equal(repeated.import.sessionsImported, 0)
    if (!legacy && artifact.version.startsWith('0.3.')) {
      const args = ['test', './internal/migrate', '-run', '^Test(EveryInterruptionResumesIdentically|RepeatedImportIsIdenticalForEachVersion)$/^v0.3.0-bridge$', '-count=1', '-v']
      const { stdout } = await run('go', args, { cwd: repository, timeout: 120_000,
        env: { ...process.env, GODBOT_TEST_BRIDGE_DSH_HOME: host.home, GODBOT_TEST_BRIDGE_SHARE_HOME: share } })
      const interruptionPoints = Number(stdout.match(/verified-interruption-points=(\d+)/u)?.[1])
      assert.ok(interruptionPoints > 0, 'the bridge fixture verified after every resumed interruption')
      note('bridge-fixture-resume', { interruptionPoints, repeatedImport: true })
    }
    if (!legacy) {
      const message = readings.checks.flatMap(check => check.endpoint === 'chat' ? check.value : [])
        .find(item => item.text === 'Migration fixture message')
      message.text = 'mismatched-fixture-message-private'
      await writeFile(exportPath, JSON.stringify(readings))
      const staleMigration = join(host.root, 'stale-migration')
      await cmd('snapshot', '--dsh-home', host.home, '--share-home', share, '--out', staleMigration)
      await assert.rejects(cmd('check', '--migration', staleMigration, '--home', join(host.root, 'stale-home'), '--seed', '181'), error => {
        assert.equal(error.code, 1)
        assert.deepEqual(JSON.parse(error.stdout).verify.blocking, ['bridge-reading-content-differs'])
        assert.ok(!error.stdout.includes(message.text))
        return true
      })
      if (artifact.version.startsWith('0.3.')) {
        await unlink(exportPath)
        const missingMigration = join(host.root, 'missing-migration')
        await cmd('snapshot', '--dsh-home', host.home, '--share-home', share, '--out', missingMigration)
        await assert.rejects(cmd('check', '--migration', missingMigration, '--home', join(host.root, 'missing-home'), '--seed', '181'), error => {
          assert.equal(error.code, 1)
          assert.deepEqual(JSON.parse(error.stdout).verify.blocking, ['bridge-readings-missing'])
          return true
        })
      }
    }
    note('migration-readings', { legacy, from: artifact.version, to: target.version, snapshotFiles: snapshot.files,
      checks: checked.verify.checks, warnings: checked.verify.warnings, repeatedImport: true, alteredMessageBlocked: !legacy, missingExportBlocked: !legacy && artifact.version.startsWith('0.3.') })
  }
}
