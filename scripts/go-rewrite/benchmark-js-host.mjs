import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { cpus, release, tmpdir } from 'node:os'
import { join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { parseArgs } from 'node:util'
import { inspectArchive } from '../../test/e2e/artifacts.mjs'
import { buildGoHost, goHostDriver } from '../../test/e2e/go-host.mjs'
import { createHost, installedVersions, openBrowser, until } from '../../test/e2e/host.mjs'
import { verifyHostManifest } from './host-artifact.mjs'

const sampleCount = 30
const botCount = 3
const modelDelay = 250

async function elapsedMs(operation) {
  const started = performance.now()
  await operation()
  return Math.round((performance.now() - started) * 100) / 100
}

async function sampleReads(read) {
  await read()
  const samplesMs = []
  for (let i = 0; i < sampleCount; i++) samplesMs.push(await elapsedMs(read))
  const ordered = samplesMs.toSorted((a, b) => a - b)
  return {
    samplesMs,
    medianMs: ordered[Math.ceil(sampleCount / 2) - 1],
    p95Ms: ordered[Math.ceil(sampleCount * 0.95) - 1],
  }
}

function listenerRssKiB(url) {
  const address = '-iTCP@127.0.0.1:' + new URL(url).port
  const pid = execFileSync('lsof', ['-nPta', address, '-sTCP:LISTEN'], { encoding: 'utf8' }).trim()
  assert.match(pid, /^\d+$/, 'expected exactly one listener in the test profile')
  const kib = Number(execFileSync('ps', ['-o', 'rss=', '-p', pid], { encoding: 'utf8' }).trim())
  assert.ok(kib > 0, 'listener has no RSS measurement')
  return kib
}

async function measureHost(host) {
  const startupToVerifiedWebMs = await elapsedMs(() => host.start())
  const bots = []
  for (let index = 0; index < botCount; index++) {
    const bot = await host.bot('create-bot', {
      name: 'Performance Fixture ' + index,
      model: 'deepseek-official/deepseek-flash',
    })
    bots.push(bot)
  }
  for (const bot of bots) {
    await until(async () => {
      const chat = await host.bot('chat', { botId: bot.id })
      return chat.items.some(row => row.kind === 'bot')
    }, 'the initial fixture reply')
  }
  const rssAfterGreetingsKiB = listenerRssKiB(host.url)
  const state = await sampleReads(async () => {
    const snapshot = await host.bot('state')
    assert.ok(bots.every(bot => snapshot.bots.some(entry => entry.id === bot.id)))
  })

  let active = 0
  let peakModelRequests = 0
  const receipt = 'p0 performance receipt'
  host.model.reply = async (body) => {
    if (!JSON.stringify(body.messages).includes('p0-concurrent-')) return 'Fixture acknowledged.'
    active++
    peakModelRequests = Math.max(peakModelRequests, active)
    try {
      await delay(modelDelay)
      return receipt
    } finally {
      active--
    }
  }

  const turns = []
  const totalMs = await elapsedMs(async () => {
    await Promise.all(bots.map(async (bot, index) => {
      await host.bot('send', { sessionId: bot.id, text: 'p0-concurrent-' + index })
      turns[index] = await until(async () => {
        const chat = await host.bot('chat', { botId: bot.id })
        const reply = chat.items.find(row => row.kind === 'bot' && row.text === receipt)
        return reply && { botId: bot.id, sessionId: chat.sessionId, turn: reply.turn }
      }, 'a completed fixture turn in each conversation', 40_000)
    }))
  })
  await until(async () => {
    const result = await host.bot('turn-process', turns[0])
    return result.rev && !result.running
  }, 'the first measured turn to settle in execution history')
  const history = await sampleReads(async () => {
    const result = await host.bot('turn-process', turns[0])
    assert.ok(result.rev && !result.running)
  })
  return {
    startupToVerifiedWebMs, rssAfterGreetingsKiB, state, history,
    concurrentTurns: { bots: botCount, completed: turns.length, modelDelayMs: modelDelay, peakModelRequests, totalMs },
  }
}

async function main() {
  const { values } = parseArgs({ options: {
    host: { type: 'string', default: 'js' },
    artifact: { type: 'string' },
    'go-publisher-key': { type: 'string' },
    output: { type: 'string' },
  } })
  const goHost = values.host === 'go'
  if (!values.output || !['js', 'go'].includes(values.host) || (!goHost && !values.artifact)
      || Boolean(values['go-publisher-key']) !== (goHost && Boolean(values.artifact))) {
    throw new Error('Usage: benchmark-js-host.mjs [--artifact PACKAGE.tgz | --host go [--artifact candidate.json --go-publisher-key PUBLIC_KEY_FILE]] --output REPORT.json')
  }
  const scratch = await mkdtemp(join(tmpdir(), 'godbot-host-perf-'))
  let browser
  let host
  try {
    let artifact
    if (goHost && values.artifact) {
      const publisher = await readFile(values['go-publisher-key'], 'utf8')
      const platform = process.platform + '-' + (process.arch === 'x64' ? 'amd64' : process.arch)
      const verified = await verifyHostManifest(values.artifact, publisher, { destination: scratch, platform })
      artifact = verified.artifact
    } else {
      artifact = goHost ? await buildGoHost(scratch) : await inspectArchive(values.artifact)
    }
    const launch = await openBrowser()
    browser = launch.browser
    host = await createHost({ scratch, browser, reportDir: scratch, note() {} }, {}, goHost ? goHostDriver : undefined)
    await host.install(artifact)
    const metrics = await measureHost(host)
    const report = {
      recordedAt: new Date().toISOString(), platform: process.platform + '/' + process.arch,
      osRelease: release(), cpuModel: cpus()[0].model, browser: browser.version(), versions: installedVersions(),
      version: artifact.version, [goHost ? 'binarySha256' : 'archiveSha256']: artifact.sha256, buildId: artifact.buildId,
      ...(artifact.archiveSha256 ? { archiveSha256: artifact.archiveSha256, manifestSha256: artifact.manifestSha256 } : {}),
      clientSha256: artifact.clientSha256, ...metrics,
    }
    await writeFile(values.output, JSON.stringify(report, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
    console.log('Wrote performance samples to', values.output)
  } finally {
    try {
      await host?.close()
    } finally {
      try { await browser?.close() } finally { await rm(scratch, { recursive: true, force: true }) }
    }
  }
}

await main()
