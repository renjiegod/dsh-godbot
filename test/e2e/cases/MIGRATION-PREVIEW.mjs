import assert from 'node:assert/strict'
import { buildGoHost } from '../go-host.mjs'
import { until } from '../host.mjs'
import { openFullTeam, openSettingsPage } from '../native-ui.mjs'
import { channel } from './WORK-BOARD.mjs'

export default async function migrationPreview({ makeHost, candidate, scratch, note }) {
  const target = await buildGoHost(scratch)
  const previewEnv = { GODBOT_MIGRATION_PREVIEW_BIN: target.path, GODBOT_MIGRATION_PREVIEW_SHA256: target.sha256 }
  const host = await makeHost({ env: previewEnv })
  await host.install(candidate)
  await host.start()
  const main = await openFullTeam(host)
  const marker = 'Read-only migration preview fixture'
  await host.bot('send', { sessionId: main, text: marker })
  await until(async () => {
    const state = await host.bot('state')
    const chat = await host.bot('chat', { botId: main })
    return Object.keys(state.work.turns).length === 0 && chat.items.some(item => item.text === marker)
  }, 'fixture turn to finish')
  const source = await host.bot('state')
  await assert.rejects(host.bot('migration-preview-start'), /Unknown endpoint|refused/u)
  assert.equal((await channel(host, 'migration-preview-status')).available, true)

  const about = candidate.version.startsWith('0.3.')
  const previewStatus = () => channel(host, 'migration-preview-status')
  if (about) {
    await openSettingsPage(host, /^(关于 Godbot|About Godbot)$/u)
    await host.page.getByRole('button', { name: /^(准备只读预览|Prepare read-only preview)$/u }).click()
  } else {
    assert.equal((await channel(host, 'migration-preview-start')).phase, 'preparing')
  }
  const status = await until(async () => {
    const value = await previewStatus()
    return ['ready', 'failed'].includes(value.phase) && value
  }, 'preview verification receipt', 90_000)
  assert.equal(status.phase, 'ready', status.reason)
  assert.ok(status.checks > 0)
  const origin = new URL(status.url).origin
  assert.notEqual(origin, host.url)

  let preview
  if (about) {
    const popup = host.page.context().waitForEvent('page')
    await host.page.getByRole('link', { name: /^(打开只读预览|Open read-only preview)$/u }).click()
    preview = await popup
  } else {
    preview = await host.page.context().newPage()
    await preview.goto(status.url)
  }
  await preview.waitForURL(url => url.origin === origin && !url.searchParams.has('token'))
  await preview.waitForLoadState('domcontentloaded')
  // The browser consumed the one-time login and the new process answers the
  // normal Go HTTP channel with its own owner cookie.
  const request = async (endpoint, payload = {}) => preview.request.post(origin + '/api/godbot/team', {
    headers: { Origin: origin }, data: { endpoint, payload },
  }).then(r => r.json())
  const loaded = await request('state')
  assert.equal(loaded.ok, true, loaded.error?.code)
  assert.equal(loaded.value.revision, source.revision)
  assert.match(loaded.value.readOnly, /read-only/u)
  const chat = await request('chat', { botId: main })
  assert.ok(chat.value.items.some(item => item.text === marker))
  const write = await request('set-prefs', { theme: 'paper' })
  assert.equal(write.error.code, 'bot/read-only')
  await preview.close()
  if (about) await host.page.getByRole('button', { name: /^(关闭预览|Close preview)$/u }).click()
  else await channel(host, 'migration-preview-stop')
  await until(async () => {
    try { await host.fetch(origin, { signal: AbortSignal.timeout(500) }); return false } catch { return true }
  }, 'preview process to close')
  await until(async () => (await previewStatus()).phase === 'idle', 'preview storage to be removed')
  const after = await host.bot('state')
  assert.equal(after.revision, source.revision)
  assert.equal(after.readOnly, null)
  note('verified-isolated-preview', { about, bridgeVersion: candidate.version, goBuild: target.buildId,
    checks: status.checks, warnings: status.warnings, sourceRevisionPreserved: true, previewClosed: true })

  const rejected = await makeHost({ env: { ...previewEnv, GODBOT_MIGRATION_PREVIEW_SHA256: '0'.repeat(64) } })
  await rejected.install(candidate)
  await rejected.start()
  await openFullTeam(rejected)
  await channel(rejected, 'migration-preview-start')
  const mismatch = await until(async () => {
    const value = await channel(rejected, 'migration-preview-status')
    return value.phase === 'failed' && value
  }, 'bad candidate digest to be rejected')
  assert.equal(mismatch.reason, 'prepare')
  assert.equal(mismatch.url, undefined)
  note('preview-digest-mismatch-rejected', { candidateExecuted: false })
}
