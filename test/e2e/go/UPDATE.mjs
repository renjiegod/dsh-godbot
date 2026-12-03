import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { generateKeyPairSync, sign } from 'node:crypto'
import { chmod, copyFile, mkdir, readFile, writeFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { promisify } from 'node:util'
import { sha256 } from '../artifacts.mjs'
import { buildGoHost } from '../go-host.mjs'
import { until } from '../host.mjs'
import { openFullTeam, openSettingsPage } from '../native-ui.mjs'

const run = promisify(execFile)
const updateAPI = '/repos/renjiegod/godbot/releases'

async function verifyBrowserRestart(host, candidate, next, fixed, idleMs, offer, note) {
  let release
  const main = await openFullTeam(host)
  const text = 'Finish this turn before the pending browser update restarts.'
  const reply = 'The browser restart waited for this completed turn.'
  try {
    await host.bot('update-settings', { mode: 'notify' })
    offer()
    await host.bot('update-check', { fresh: true })
    const ready = await until(async () => {
      const check = await host.bot('update-check')
      return check.phase === 'ready' && check.canRestartDsh && check
    }, 'a verified staged update exposes browser-only scheduling')
    assert.equal(ready.canInterruptRestart, true)
    assert.equal(ready.latest, next.version)
    assert.ok(ready.restart.boot)
    const check = host.page.getByRole('button', { name: /^(检查更新|Check for updates)$/u })
    const checkFromAbout = async before => {
      await check.click()
      const after = await until(async () => {
        const view = await host.bot('update-check')
        return !view.checking && !view.checkFailed && view.checkedAt > before.checkedAt && view
      }, 'the About button checks the release feed')
      await check.waitFor()
      return after
    }
    await openSettingsPage(host, /^(关于 Godbot|About Godbot)$/u)
    assert.equal((await checkFromAbout(ready)).phase, 'ready')
    await host.page.locator('button.bt-settings-close:visible').click()

    const denied = await host.fetch(host.url + '/api/godbot/team', {
      method: 'POST', headers: { 'content-type': 'application/json', origin: host.url },
      body: JSON.stringify({ endpoint: 'update-restart', payload: { mode: 'now', interrupt: true } }),
    })
    assert.equal(denied.status, 401)
    await assert.rejects(host.bot('update-restart', { mode: 'later' }), /Choose when Godbot should restart/u)

    const banner = host.page.locator('.bt-update-banner')
    const notice = banner.locator('.bt-update-notice[data-phase="ready"]')
    const restartName = /^(Restart now to update|立即重启更新)$/u
    await banner.getByRole('button', { name: restartName }).waitFor()
    assert.equal(await notice.getAttribute('aria-expanded'), 'false')
    const desktop = host.page.viewportSize()
    await host.page.setViewportSize({ width: 390, height: 844 })
    await host.page.locator('.bt-rail-top .bt-update[data-phase="ready"]').click()
    const details = host.page.getByRole('dialog', { name: /^(Godbot update|Godbot 更新)$/u })
    await details.getByRole('button', { name: restartName }).waitFor()
    await host.page.keyboard.press('Escape')
    await details.waitFor({ state: 'hidden' })
    await host.page.setViewportSize(desktop)

    const schedule = banner.getByRole('button', { name: /^(?:Restart when work finishes|任务结束后重启)$/u })
    const cancel = banner.getByRole('button', { name: /^(?:Cancel scheduled restart|取消计划重启)$/u })
    const blockTurn = async () => {
      let active = false
      const untilReleased = new Promise(resolve => { release = resolve })
      host.model.reply = async body => {
        if (JSON.stringify(body.messages.at(-1)?.content ?? '').includes(text)) {
          active = true
          await untilReleased
        }
        return reply
      }
      await host.bot('send', { sessionId: main, text })
      await until(() => active, 'the browser restart fixture turn is active')
    }
    await blockTurn()
    await host.bot('update-restart', { mode: 'now' })
    await until(async () => /Confirm the interruption/u.test((await host.bot('update-check')).restart.error),
      'a direct restart cannot interrupt new work without consent')
    assert.equal((await host.bot('update-check')).restart.boot, ready.restart.boot)
    assert.equal(sha256(await readFile(fixed)), candidate.sha256)
    await schedule.click()
    await cancel.waitFor()
    assert.equal(await notice.getAttribute('aria-expanded'), 'false')
    const pending = await host.bot('update-check')
    assert.equal(pending.restart.phase, 'waiting')
    assert.ok(pending.restart.work.some(item => item.kind === 'turns'))
    assert.equal((await host.bot('update-restart')).id, pending.restart.id, 'duplicate schedule reuses its receipt')
    const prompt = host.page.waitForEvent('dialog')
    const click = banner.getByRole('button', { name: /^(Interrupt work and restart now|立即中断并重启)$/u }).click()
    assert.equal((await prompt).type(), 'confirm')
    await (await prompt).dismiss()
    await click
    assert.equal((await host.bot('update-check')).restart.id, pending.restart.id)
    await cancel.click()
    await until(async () => !(await host.bot('update-check')).restart.phase, 'the browser cancelled its queued restart')
    release()
    await until(async () => !(await host.bot('state')).partsRunning?.[main], 'the cancelled restart lets the turn finish')
    await delay(idleMs + 1100)
    assert.equal(sha256(await readFile(fixed)), candidate.sha256)
    assert.equal((await host.bot('update-check')).restart.boot, ready.restart.boot)
    assert.equal((await host.snapshot()).buildId, candidate.buildId)

    await blockTurn()
    await schedule.click()
    await cancel.waitFor()
    assert.equal(sha256(await readFile(fixed)), candidate.sha256)
    const reloaded = host.page.waitForEvent('framenavigated', {
      predicate: frame => frame === host.page.mainFrame(), timeout: 30_000,
    })
    release()
    const [upgraded] = await Promise.all([host.nextManagedBoot(next, { keepBrowser: true }), reloaded])
    assert.equal(upgraded.version, next.version)
    assert.equal(sha256(await readFile(fixed)), next.sha256)
    assert.notEqual((await host.bot('update-check')).restart.boot, ready.restart.boot)
    await banner.locator('.bt-update-notice[data-phase="updated"]').waitFor()
    assert.equal(await banner.getByRole('button', { name: restartName }).count(), 0)
    const history = (await host.bot('chat', { botId: main })).items
    assert.equal(history.filter(item => item.text === text).length, 2)
    assert.equal(history.filter(item => item.text === reply).length, 2)

    await openSettingsPage(host, /^(关于 Godbot|About Godbot)$/u)
    await host.page.getByRole('combobox', { name: /^(自动更新|Automatic updates)$/u }).selectOption('off')
    const before = await until(async () => {
      const view = await host.bot('update-check')
      return view.mode === 'off' && !view.checking && view
    }, 'manual update mode has no check in progress')
    assert.equal(before.phase, 'updated')
    assert.equal((await checkFromAbout(before)).phase, 'updated')
    await host.page.getByText(/^(已是最新版本|Up to date) · /u).waitFor()

    const session = (await host.page.context().cookies()).find(item => item.name.startsWith('godbot_session_'))
    assert.ok(session)
    await host.stop()
    await host.install({ ...next, path: fixed })
    await host.start()
    const oldSession = await host.fetch(host.url + '/api/godbot/session', {
      headers: { cookie: session.name + '=' + session.value },
    })
    assert.equal(oldSession.status, 401)
    note('browser-managed-update-restart', { directSidebarRestart: true, compactRestartAvailable: true,
      cancelledBeforeIdle: true, deniedAnonymous: true, refusedUnconfirmedInterruption: true, dismissedConfirmation: true,
      activatedAfterIdle: true, changedBoot: true, preservedCompletedTurns: true, originalPageReloaded: true,
      manualCheckWithStagedRelease: true, manualCheckAfterUpgrade: true,
      previouslyAuthenticatedCookieDeniedAfterSupervisorRestart: true })
  } finally {
    release?.()
  }
}

async function verifyImmediateBrowserRestart(host, next, fixed, busy, offer, pauseNextCheck, note) {
  const main = await openFullTeam(host)
  const text = 'Keep this conversation after restarting to update.'
  const reply = 'The conversation is still here.'
  let release
  let started = false
  const held = new Promise(resolve => { release = resolve })
  host.model.reply = async body => {
    if (busy && !started && JSON.stringify(body.messages.at(-1)?.content ?? '').includes(text)) {
      started = true
      await held
    }
    return reply
  }
  try {
    await host.bot('update-settings', { mode: busy ? 'notify' : 'auto' })
    await host.bot('send', { sessionId: main, text })
    if (busy) await until(() => started, 'the turn is active until the user restarts')
    else await until(async () => (await host.bot('chat', { botId: main })).items.some(item => item.text === reply)
      && !(await host.bot('state')).partsRunning?.[main], 'the host has only just gone idle')
    offer()
    await host.bot('update-check', { fresh: true })
    const ready = await until(async () => {
      const check = await host.bot('update-check')
      return check.phase === 'ready' && check.canInterruptRestart && check
    }, 'the verified release exposes a restart for this managed host')
    const banner = host.page.locator('.bt-update-banner')
    let restart
    if (busy) {
      await banner.getByRole('button', { name: /^(Restart when work finishes|任务结束后重启)$/u }).click()
      await until(async () => (await host.bot('update-check')).restart.phase === 'waiting', 'the restart is scheduled')
      restart = banner.getByRole('button', { name: /^(Interrupt work and restart now|立即中断并重启)$/u })
      host.page.once('dialog', dialog => dialog.accept())
    } else {
      await openSettingsPage(host, /^(关于 Godbot|About Godbot)$/u)
      restart = host.page.locator('.bt-settings-layer').getByRole('button', { name: /^(Restart now to update|立即重启更新)$/u })
      const checking = pauseNextCheck()
      await host.bot('update-check', { fresh: true })
      await until(checking, 'the update check is waiting for the release feed')
    }
    const reloaded = host.page.waitForEvent('framenavigated', {
      predicate: frame => frame === host.page.mainFrame(), timeout: 30_000,
    })
    await restart.click()
    const [upgraded] = await Promise.all([host.nextManagedBoot(next, { keepBrowser: true }), reloaded])
    assert.equal(upgraded.version, next.version)
    assert.equal(sha256(await readFile(fixed)), next.sha256)
    assert.notEqual((await host.bot('update-check')).restart.boot, ready.restart.boot)
    const history = await until(async () => {
      const items = (await host.bot('chat', { botId: main, turnStatuses: true })).items
      return items.some(item => item.text === reply) && items
    }, 'the same conversation is available after the update')
    assert.equal(history.filter(item => item.text === text).length, 1)
    if (busy) assert.ok(history.some(item => item.kind === 'turn-status' && item.status === 'interrupted'))
    note(busy ? 'browser-interrupt-and-restart' : 'browser-restart-now', {
      advancedPendingRestart: busy, interruptedTurn: busy, restartedDuringReleaseCheck: !busy,
      originalPageReloaded: true, savedConversation: true,
      installed: next.version,
    })
  } finally {
    release()
  }
}

export default async function goUpdate({ candidate, makeHost, note, scratch, updatePublisher, publisherKey }) {
  assert.ok(updatePublisher && publisherKey, 'Go update verification requires the one-time fixture publisher')
  const next = await buildGoHost(scratch, { publisherKey, version: '1.0.1-go-update.1', buildId: candidate.buildId + '-update' })
  const wrongPublisher = generateKeyPairSync('ed25519').privateKey
  const platform = process.platform
  const arch = process.arch === 'x64' ? 'amd64' : process.arch
  async function pack(version, binary) {
    const packageDir = join(scratch, version)
    await mkdir(packageDir, { mode: 0o700 })
    await writeFile(join(packageDir, 'godbot'), binary, { mode: 0o700 })
    const name = `godbot-${version}-${platform}-${arch}.tar.gz`
    await run('tar', ['-czf', join(scratch, name), '-C', packageDir, 'godbot'])
    const archive = await readFile(join(scratch, name))
    const digest = sha256(archive)
    const sums = Buffer.from(`${digest}  ${name}\n`)
    return { version, name, archive, digest, sums,
      goodSignature: sign(null, sums, updatePublisher.privateKey).toString('base64'),
      badSignature: sign(null, sums, wrongPublisher).toString('base64') }
  }
  const passing = await pack(next.version, await readFile(next.path))
  const failureVersion = '1.0.2-go-update.1'
  const failing = await pack(failureVersion, `#!/bin/sh
if [ "$1" = "--version" ]; then printf '%s\n' 'godbot ${failureVersion}'; exit 0; fi
printf '%s\n' 'failed-before-http' >> "$GODBOT_HOME/failed-update-starts.txt"
exit 27
`)
  let published = false, signed = false, checked = 0, offered = passing
  let pauseCheck
  const pauseNextCheck = () => {
    let paused = false
    pauseCheck = () => { paused = true }
    return () => paused
  }
  const feed = createServer((req, res) => {
    const send = (body, contentType = 'application/octet-stream') => {
      res.writeHead(200, { 'content-type': contentType })
      res.end(body)
    }
    if (req.url?.split('?')[0] === updateAPI) {
      checked += 1
      if (pauseCheck) {
        pauseCheck()
        pauseCheck = undefined
        return
      }
      const assets = [
        { name: offered.name, size: offered.archive.length, digest: 'sha256:' + offered.digest },
        { name: 'SHA256SUMS' }, { name: 'SHA256SUMS.sig' },
      ].map(asset => ({ ...asset, browser_download_url: origin + '/assets/' + asset.name }))
      const releases = [{
        tag_name: 'v0.2.71',
        assets: [{ name: 'dsh-godbot-0.2.71.tgz', browser_download_url: origin + '/legacy/dsh-godbot-0.2.71.tgz' }],
      }]
      if (published) releases.unshift({ tag_name: 'v' + offered.version, prerelease: true, body: 'Fixture release notes', assets })
      return send(JSON.stringify(releases), 'application/json')
    }
    if (req.url === '/assets/SHA256SUMS') return send(offered.sums)
    if (req.url === '/assets/SHA256SUMS.sig') return send(signed ? offered.goodSignature : offered.badSignature)
    if (req.url === '/assets/' + offered.name) return send(offered.archive)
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

    published = false
    const browserManaged = await makeHost({ managed: true, env: { GODBOT_UPDATE_CHECK: '1', GODBOT_UPDATE_API: origin,
      GODBOT_TEST_UPDATE_IDLE_MS: String(idleMs), GODBOT_TEST_RESUME_DELAY_MS: '300' } })
    const browserBin = join(browserManaged.bin, 'godbot-browser-restart-fixture')
    await copyFile(candidate.path, browserBin)
    await browserManaged.install({ ...candidate, path: browserBin })
    await browserManaged.start()
    await verifyBrowserRestart(browserManaged, candidate, next, browserBin, idleMs, () => { published = true }, note)
    await browserManaged.stop()

    for (const busy of [false, true]) {
      published = false
      const immediate = await makeHost({ managed: true, env: { GODBOT_UPDATE_CHECK: '1', GODBOT_UPDATE_API: origin,
        GODBOT_TEST_UPDATE_IDLE_MS: '120000', GODBOT_TEST_RESUME_DELAY_MS: '300' } })
      const fixed = join(immediate.bin, 'godbot-restart-now-fixture')
      await copyFile(candidate.path, fixed)
      await immediate.install({ ...candidate, path: fixed })
      await immediate.start()
      await verifyImmediateBrowserRestart(immediate, next, fixed, busy, () => { published = true }, pauseNextCheck, note)
      await immediate.stop()
    }

    published = false
    const managed = await makeHost({ managed: true, env: { GODBOT_UPDATE_CHECK: '1', GODBOT_UPDATE_API: origin,
      GODBOT_TEST_UPDATE_IDLE_MS: String(idleMs), GODBOT_TEST_RESUME_DELAY_MS: '300' } })
    const managedBin = join(managed.bin, 'godbot-managed-fixture')
    await copyFile(candidate.path, managedBin)
    await managed.install({ ...candidate, path: managedBin })
    await managed.start()
    await assert.rejects(run(managedBin, ['service', 'supervise', '--listen', '127.0.0.1:0'], {
      env: { HOME: managed.root, PATH: process.env.PATH, GODBOT_HOME: managed.godbotHome },
    }), /another supervisor is using this GODBOT_HOME/u)
    const managedBot = (await managed.bot('state')).mainBotId
    const marker = 'Retain this message while the supervisor restarts the worker.'
    let waitingTurn = false
    const finish = new Promise(resolve => { releaseTurn = resolve })
    managed.model.reply = async body => {
      if (JSON.stringify(body.messages.at(-1)?.content ?? '').includes(marker)) {
        waitingTurn = true
        await finish
      }
      return 'The managed worker saved the reply before draining.'
    }
    await managed.bot('send', { sessionId: managedBot, text: marker })
    await until(() => waitingTurn, 'managed worker turn to be active')
    published = true
    await managed.bot('update-check', { fresh: true })
    await until(async () => (await managed.bot('update-check')).waiting.some(item => item.kind === 'turns'), 'managed updater to see the active turn')
    await delay(idleMs + 200)
    assert.equal((await managed.snapshot()).buildId, candidate.buildId)
    assert.equal(sha256(await readFile(managedBin)), candidate.sha256)
    releaseTurn()
    const upgraded = await managed.nextManagedBoot(next)
    assert.equal(upgraded.version, next.version)
    assert.equal(sha256(await readFile(managedBin)), next.sha256)
    const statePath = join(managed.godbotHome, 'versions', 'state.json')
    const receipt = async () => JSON.parse(await readFile(statePath, 'utf8'))
    await until(async () => (await receipt()).current === next.version && !(await receipt()).bootPending, 'HTTP-confirmed candidate boot')
    history = (await managed.bot('chat', { botId: managedBot })).items
    assert.equal(history.filter(item => item.text === marker).length, 1)
    assert.equal(history.filter(item => item.text === 'The managed worker saved the reply before draining.').length, 1)

    offered = failing
    await managed.bot('update-check', { fresh: true })
    await managed.nextManagedBoot(next)
    const attempts = (await readFile(join(managed.godbotHome, 'failed-update-starts.txt'), 'utf8')).trim().split('\n')
    assert.deepEqual(attempts, ['failed-before-http', 'failed-before-http'])
    assert.equal(sha256(await readFile(managedBin)), next.sha256)
    const rolledBack = await receipt()
    assert.equal(rolledBack.current, next.version)
    assert.equal(rolledBack.rejected, failureVersion)
    assert.equal(Boolean(rolledBack.bootPending), false)
    await managed.bot('update-check', { fresh: true })
    await delay(idleMs + 400)
    assert.equal((await managed.bot('update-check')).available, false)
    assert.equal((await managed.snapshot()).buildId, next.buildId)
    history = (await managed.bot('chat', { botId: managedBot })).items
    assert.equal(history.filter(item => item.text === marker).length, 1)
    note('managed-update-verified', { installed: next.version, failedVersion: failureVersion, failedStarts: attempts.length,
      httpConfirmed: true, activeTurnDrained: true, rejectedVersionNotReinstalled: true, retainedChat: true })
  } finally {
    releaseTurn?.()
    await new Promise(resolve => { feed.close(resolve); feed.closeAllConnections() })
  }
}
