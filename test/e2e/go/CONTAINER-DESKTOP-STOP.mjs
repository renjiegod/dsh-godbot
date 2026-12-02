import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { mkdtemp, symlink } from 'node:fs/promises'
import { join } from 'node:path'
import { promisify } from 'node:util'
import { findExecutable } from '../../../src/drivers/external/discover.js'
import {
  deviceIdFor, generateKeyPair, parsePairingUri, randomToken,
  RelayTransport, RpcClient, SecureTransport,
} from '../../../src/host/team-runtime/mobile-link.js'
import { EnvironmentError, until } from '../host.mjs'
import { startRelay } from '../phone-relay.mjs'

const exec = promisify(execFile)

export default async function containerDesktopStop({ makeHost, candidate, scratch, note }) {
  const docker = findExecutable('docker')
  if (!docker) throw new EnvironmentError('Docker CLI is required')
  const context = (await exec(docker, ['context', 'show'])).stdout.trim()
  const socket = (await exec(docker, ['context', 'inspect', context, '--format', '{{.Endpoints.docker.Host}}'])).stdout.trim()
  if (!socket.startsWith('unix://')) throw new EnvironmentError('A local Docker socket is required')
  const image = process.env.GODBOT_E2E_BROWSER_IMAGE || 'dsh-godbot-browser:1'
  try { await exec(docker, ['image', 'inspect', image]) }
  catch { throw new EnvironmentError('The local E10 X11 browser image is required') }
  const relay = await startRelay(await mkdtemp(join(scratch, 'desktop-stop-relay-')), note)
  let host, phone, resourceId
  const inContainer = (...args) => exec(docker, ['exec', resourceId, ...args])
  try {
    host = await makeHost({ env: { DOCKER_HOST: socket, GODBOT_BROWSER_CONTAINER_IMAGE: image } })
    await symlink(docker, join(host.bin, 'docker'))
    await host.install(candidate)
    await host.start()

    await host.bot('phone-set', { server: relay.url, on: true })
    await until(async () => (await host.bot('phone-set', {})).status === 'online', 'local relay connected')
    const offer = parsePairingUri((await host.bot('phone-pair')).pairing.uri)
    const keys = generateKeyPair()
    const identity = { ...keys, deviceId: deviceIdFor(keys.publicKey), accessToken: randomToken() }
    const transport = new RelayTransport(offer.server, {
      deviceId: identity.deviceId, identityKey: identity.publicKey, accessToken: identity.accessToken,
      targetDeviceId: offer.hostDeviceId,
    })
    phone = new RpcClient(new SecureTransport(transport, identity, { deviceId: offer.hostDeviceId, identityKey: offer.hostKey }, {
      hello: { name: 'Desktop Stop Fixture', pairingCode: offer.code },
    }))
    await phone.connect()
    const callPhone = async (endpoint, payload = {}) => {
      const result = await phone.rpc('bot', { endpoint, payload })
      if (!result.ok) throw Object.assign(new Error(result.error.message), { code: result.error.code })
      return result.value
    }

    const initial = await callPhone('state')
    const bot = initial.bots.find(row => row.id === initial.mainBotId)
    const sessionId = bot.sessionId ?? bot.id
    await host.bot('update-bot', { id: bot.id, model: 'deepseek-official/deepseek-flash' })
    const opened = await host.rpc('godbot/dispatch', { request: { action: 'browser.open', botId: bot.id, sessionId, target: 'container' } })
    resourceId = opened.resourceId
    const label = 'Desktop stop fixture'
    const receipt = '/profile/work/desktop-stop-' + randomUUID()
    await exec(docker, ['exec', '-d', resourceId, 'xterm', '-title', label, '-e', 'sh', '-c',
      'IFS= read -r line && printf %s "$line" > "$1"; sleep 60', 'fixture', receipt])
    await until(async () => (await inContainer('xdotool', 'getactivewindow', 'getwindowname')).stdout.trim() === label, 'fixture window gained focus')
    await inContainer('xdotool', 'type', 'known-field-value')

    async function askTool(name, input) {
      const marker = 'Desktop stop ' + randomUUID()
      let result, dispatched = false
      host.model.reply = ({ messages, tools }) => {
        const index = (messages ?? []).findLastIndex(row => JSON.stringify(row.content).includes(marker))
        if (index < 0 || !tools?.some(tool => tool.name === name)) return 'Fixture acknowledged'
        const latest = messages.slice(index + 1).flatMap(row => Array.isArray(row.content) ? row.content : []).findLast(block => block.type === 'tool_result')
        if (latest) {
          result = JSON.stringify(latest.content)
          return 'Fixture recorded result'
        }
        if (dispatched) return 'Fixture recorded completion'
        dispatched = true
        return [{ type: 'tool_use', name, input }]
      }
      await host.bot('send', { sessionId, text: marker })
      return { marker, result: () => result }
    }
    const state = () => callPhone('state', {})
    const card = () => until(async () => {
      const current = await state()
      if (current.computerLive?.bots?.[bot.id]?.state !== 'waiting') return
      return current.work.approvals.find(row => row.botId === bot.id && row.tool === 'godbot_desktop_input' && row.answerable)
    }, 'paired phone observes desktop input and Stop state')
    const frame = await askTool('godbot_desktop_view', {})
    const frameId = (await until(frame.result, 'actual container screenshot and window')).match(/Desktop frame: ([a-f0-9-]+\/\d+)/u)?.[1]
    assert.ok(frameId)
    await until(async () => !(await state()).partsRunning?.[sessionId], 'screenshot turn complete')
    const input = { frameId, kind: 'key', key: 'Enter' }
    const stopped = await askTool('godbot_desktop_input', input)
    const pending = await card()
    assert.deepEqual((await state()).computerLive.asks, {}, 'one-time input has no app grant request')
    await assert.rejects(callPhone('computer-stop', { botId: 'another-bot' }), { code: 'bot/stale' })
    assert.equal((await card()).id, pending.id, 'another Bot target kept this approval')
    assert.equal(await callPhone('computer-stop', { botId: bot.id }), true)
    await until(async () => {
      const current = await state()
      return !current.computerLive?.bots?.[bot.id] && !current.work.approvals.some(row => row.id === pending.id) && !current.partsRunning?.[sessionId]
    }, 'the target turn, Stop state and approval all settled')
    await assert.rejects(callPhone('computer-stop', { botId: bot.id }), { code: 'bot/stale' })
    const lateApproval = await host.post('/api/godbot/team', { endpoint: 'approval-answer', payload: { id: pending.id, choice: 'allow' } })
    const lateReply = await lateApproval.json()
    assert.equal(lateReply.ok, false)
    assert.equal(lateReply.error?.code, 'bot/stale')
    const { items } = await host.bot('chat', { botId: bot.id, turnStatuses: true })
    const turn = items.find(item => item.kind === 'user' && item.text === stopped.marker)?.turn
    assert.ok(turn)
    assert.equal(items.find(item => item.kind === 'turn-status' && item.turn === turn)?.status, 'stopped')
    await inContainer('test', '!', '-f', receipt)

    const later = await askTool('godbot_desktop_input', input)
    const laterCard = await card()
    assert.notEqual(laterCard.id, pending.id)
    await host.bot('approval-answer', { id: laterCard.id, choice: 'allow' })
    assert.match(await until(later.result, 'later approved input executed'), /input delivered/u)
    assert.equal((await inContainer('cat', receipt)).stdout, 'known-field-value')
    note('paired-container-desktop-stop', {
      botId: bot.id, turn, stoppedApproval: pending.id, approvedLater: laterCard.id,
      onlyStoppedTarget: true, duplicateStopRejected: true, lateApprovalRejected: true, cancelledInputAbsent: true,
    })
  } finally {
    try {
      await phone?.close()
      await host?.stop()
      if (resourceId) {
        const labels = (await exec(docker, ['volume', 'inspect', '--format', '{{index .Labels "io.godbot.browser-owner"}}', resourceId])).stdout.trim()
        assert.equal(resourceId, 'godbot-browser-' + labels.slice(0, 24))
        await exec(docker, ['volume', 'rm', resourceId])
      }
    } finally { await relay.close() }
  }
}
