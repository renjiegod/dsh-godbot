import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { generateKeyPairSync, sign } from 'node:crypto'
import { chmod, copyFile, mkdir, readFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { promisify } from 'node:util'
import { sha256 } from '../artifacts.mjs'
import { buildGoHost } from '../go-host.mjs'
import { until } from '../host.mjs'

const run = promisify(execFile)
const updateAPI = '/repos/renjiegod/godbot/releases'

export default async function goUpdate({ candidate, makeHost, note, scratch, updatePublisher, publisherKey }) {
  assert.ok(updatePublisher && publisherKey, 'Go update verification requires the one-time fixture publisher')
  const next = await buildGoHost(scratch, { publisherKey, version: '1.0.1-go-update.1', buildId: candidate.buildId + '-update' })
  const packageDir = join(scratch, 'archive')
  await mkdir(packageDir, { mode: 0o700 })
  await copyFile(next.path, join(packageDir, 'godbot'))
  await chmod(join(packageDir, 'godbot'), 0o700)
  const platform = process.platform
  const arch = process.arch === 'x64' ? 'amd64' : process.arch
  const archiveName = `godbot-${next.version}-${platform}-${arch}.tar.gz`
  await run('tar', ['-czf', join(scratch, archiveName), '-C', packageDir, 'godbot'])
  const archive = await readFile(join(scratch, archiveName))
  const sums = Buffer.from(`${sha256(archive)}  ${archiveName}\n`)
  const badPublisher = generateKeyPairSync('ed25519').privateKey
  const goodSignature = sign(null, sums, updatePublisher.privateKey).toString('base64')
  const badSignature = sign(null, sums, badPublisher).toString('base64')
  let published = false, signed = false, checked = 0
  const feed = createServer((req, res) => {
    const send = (body, contentType = 'application/octet-stream') => {
      res.writeHead(200, { 'content-type': contentType })
      res.end(body)
    }
    if (req.url?.split('?')[0] === updateAPI) {
      checked += 1
      const assets = [
        { name: archiveName, size: archive.length, digest: 'sha256:' + sha256(archive) },
        { name: 'SHA256SUMS' }, { name: 'SHA256SUMS.sig' },
      ].map(asset => ({ ...asset, browser_download_url: origin + '/assets/' + asset.name }))
      return send(JSON.stringify(published ? [{ tag_name: 'v' + next.version, prerelease: true, body: 'Fixture release notes', assets }] : []), 'application/json')
    }
    if (req.url === '/assets/SHA256SUMS') return send(sums)
    if (req.url === '/assets/SHA256SUMS.sig') return send(signed ? goodSignature : badSignature)
    if (req.url === '/assets/' + archiveName) return send(archive)
    res.writeHead(404).end()
  })
  await new Promise((resolve, reject) => feed.once('error', reject).listen(0, '127.0.0.1', resolve))
  const origin = `http://127.0.0.1:${feed.address().port}`
  let releaseTurn
  try {
    const idleMs = 1600
    const host = await makeHost({ env: { GODBOT_UPDATE_CHECK: '1', GODBOT_UPDATE_API: origin,
      GODBOT_TEST_UPDATE_IDLE_MS: String(idleMs), GODBOT_TEST_RESUME_DELAY_MS: '300' } })
    const fixed = join(host.bin, 'godbot-update-fixture')
    await copyFile(candidate.path, fixed)
    const running = { ...candidate, path: fixed }
    await host.install(running)
    await host.start()
    const settings = mode => host.bot('update-settings', { mode })
    const check = fresh => host.bot('update-check', { fresh })
    await until(() => checked, 'initial release check')
    assert.equal((await settings('off')).mode, 'off')
    const seen = checked
    await host.restart()
    await delay(1200)
    assert.equal((await check(false)).mode, 'off')
    assert.equal(checked, seen, 'off survives a restart and avoids a scheduled feed request')
    published = true
    await check(true)
    const bad = await until(async () => {
      const view = await check(false)
      return view.blocked && view
    }, 'the wrong publisher signature is refused')
    assert.equal(bad.blocked.reason, 'integrity')
    await assert.rejects(host.bot('update-install'), /No compatible update/u)
    assert.equal(sha256(await readFile(fixed)), candidate.sha256)

    signed = true
    assert.equal((await settings('notify')).mode, 'notify')
    await check(true)
    const ready = await until(async () => {
      const view = await check(false)
      return view.phase === 'ready' && view
    }, 'the correctly signed candidate is prepared')
    assert.equal(ready.latest, next.version)
    assert.equal(ready.notes, 'Fixture release notes')
    await delay(idleMs + 300)
    assert.equal(sha256(await readFile(fixed)), candidate.sha256, 'notify awaits an explicit install')
    const staged = join(host.godbotHome, 'versions', next.version, 'godbot')
    assert.equal(sha256(await readFile(staged)), next.sha256)

    const main = (await host.bot('state')).mainBotId
    const hold = 'Hold this fixture turn across update activity checks'
    let held = false
    const blocker = new Promise(resolve => { releaseTurn = resolve })
    host.model.reply = async body => {
      if (JSON.stringify(body.messages.at(-1)?.content ?? '').includes(hold)) {
        held = true
        await blocker
      }
      return 'The same workspace completed its fixture turn.'
    }
    await host.bot('send', { sessionId: main, text: hold })
    await until(() => held, 'the fixture turn is running')
    assert.equal((await settings('auto')).mode, 'auto')
    await until(async () => (await check(false)).waiting.some(item => item.kind === 'turns'), 'the updater accounts for a live turn')
    await delay(idleMs + 200)
    assert.equal(sha256(await readFile(fixed)), candidate.sha256, 'an active turn fences automatic installation')
    releaseTurn()
    await until(async () => !(await host.bot('state')).partsRunning?.[main], 'the fixture turn completed')
    const idleAt = Date.now()
    const installed = await until(async () => {
      const view = await check(false)
      return view.phase === 'installed' && view
    }, 'verified activation after the post-turn idle interval')
    assert.ok(Date.now() - idleAt >= idleMs - 250)
    assert.equal(installed.current, candidate.version)
    assert.equal(installed.installed, next.version)
    assert.equal(sha256(await readFile(fixed)), next.sha256)
    assert.equal((await host.snapshot()).buildId, candidate.buildId)
    assert.equal(sha256(await readFile(join(host.godbotHome, 'versions', candidate.version, 'godbot'))), candidate.sha256)

    await host.stop()
    await host.install({ ...next, path: fixed })
    await host.start()
    assert.equal((await host.snapshot()).buildId, next.buildId)
    let history = (await host.bot('chat', { botId: main })).items
    assert.equal(history.filter(item => item.text === hold).length, 1)
    assert.equal(history.filter(item => item.text === 'The same workspace completed its fixture turn.').length, 1)
    assert.equal((await check(false)).mode, 'auto')
    await settings('off')
    await host.stop()
    const rolled = JSON.parse((await run(fixed, ['update', 'rollback', '--bin', fixed], {
      env: { PATH: process.env.PATH, HOME: host.root, GODBOT_HOME: host.godbotHome, GODBOT_UPDATE_API: origin },
    })).stdout)
    assert.equal(rolled.to, candidate.version)
    assert.equal(sha256(await readFile(fixed)), candidate.sha256)
    await host.install(running)
    await host.start()
    assert.equal((await host.snapshot()).buildId, candidate.buildId)
    history = (await host.bot('chat', { botId: main })).items
    assert.equal(history.filter(item => item.text === hold).length, 1)
    assert.equal((await check(false)).mode, 'off')
    await check(true)
    await until(async () => (await check(false)).phase === 'ready', 'an explicit check stages a release in off mode')
    assert.equal(sha256(await readFile(fixed)), candidate.sha256)
    await host.bot('update-install')
    await until(async () => (await check(false)).phase === 'installed', 'an explicit install activates the verified archive')
    assert.equal(sha256(await readFile(fixed)), next.sha256)
    assert.equal((await check(false)).mode, 'off')
    note('go-update-verified', { fromBuild: candidate.buildId, toBuild: next.buildId, rejectedUntrustedPublisher: true,
      persistedModes: ['off', 'notify', 'auto'], deniedDuringTurn: true, idleThresholdMs: idleMs, rolledBack: true, manualInstallWithOff: true })
  } finally {
    releaseTurn?.()
    await new Promise(resolve => { feed.close(resolve); feed.closeAllConnections() })
  }
}
