#!/usr/bin/env node
// Run fixed-fixture JS and Go benchmarks in alternating order. Keep competing
// E2E and emulator processes out of the benchmark window.
import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { parseArgs } from 'node:util'

const { values } = parseArgs({ options: {
  baseline: { type: 'string' }, candidate: { type: 'string' },
  'go-publisher-key': { type: 'string' }, 'report-dir': { type: 'string' },
} })
const { baseline, candidate, 'go-publisher-key': key, 'report-dir': report } = values
if (!baseline || !candidate || !key || !report) {
  throw new Error('Usage: compare-performance.mjs --baseline frozen.tgz --candidate candidate.json --go-publisher-key FILE --report-dir DIR')
}
await mkdir(report, { mode: 0o700 })
const bench = fileURLToPath(new URL('./benchmark-js-host.mjs', import.meta.url))
const runs = { js: [], go: [] }
const order = [['js', 'go'], ['go', 'js'], ['js', 'go']]
for (const [index, sides] of order.entries()) {
  for (const side of sides) {
    const output = join(report, side + '-' + (index + 1) + '.json')
    const artifact = side === 'js' ? ['--artifact', baseline] : [
      '--host', 'go', '--artifact', candidate, '--go-publisher-key', key,
    ]
    const run = spawnSync(process.execPath, [bench, ...artifact, '--output', output], { stdio: 'inherit' })
    if (run.error || run.status !== 0) {
      throw new Error(side + ' benchmark ' + (index + 1) + ' failed', { cause: run.error })
    }
    runs[side].push(JSON.parse(await readFile(output, 'utf8')))
  }
}
const { js, go } = runs
assert.equal(js[0].version, '0.2.71')
for (const run of [...js, ...go]) {
  for (const field of ['platform', 'osRelease', 'cpuModel', 'browser']) assert.deepEqual(run[field], js[0][field])
  assert.equal(run.concurrentTurns.bots, 3)
  assert.equal(run.concurrentTurns.peakModelRequests, 3)
  assert.equal(run.concurrentTurns.completed, 3)
  assert.equal(run.concurrentTurns.modelDelayMs, js[0].concurrentTurns.modelDelayMs)
}
for (const side of [js, go]) {
  for (const run of side) {
    for (const field of ['version', 'archiveSha256', 'binarySha256', 'manifestSha256', 'buildId', 'clientSha256']) {
      assert.equal(run[field], side[0][field])
    }
    assert.equal(run.state.samplesMs.length, 30)
    assert.equal(run.history.samplesMs.length, 30)
  }
}
const median = points => points.toSorted((a, b) => a - b)[1]
const measurements = Object.fromEntries(Object.entries({
  startupMs: run => run.startupToVerifiedWebMs,
  rssKiB: run => run.rssAfterGreetingsKiB,
  stateP95Ms: run => run.state.p95Ms,
  turnProcessP95Ms: run => run.history.p95Ms,
  concurrentTurnsMs: run => run.concurrentTurns.totalMs,
}).map(([name, get]) => {
  const jsPoints = js.map(get)
  const goPoints = go.map(get)
  const jsMedian = median(jsPoints)
  const goMedian = median(goPoints)
  assert.ok([...jsPoints, ...goPoints].every(point => Number.isFinite(point) && point > 0))
  return [name, { js: jsPoints, go: goPoints, jsMedian, goMedian, metBaseline: goMedian <= jsMedian }]
}))
const passed = Object.values(measurements).every(row => row.metBaseline)
const { buildId, manifestSha256 } = go[0]
const summary = { passed, buildId, manifestSha256, jsBuildId: js[0].buildId, jsArchiveSha256: js[0].archiveSha256, order, measurements }
await writeFile(join(report, 'paired-summary.json'), JSON.stringify(summary, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
process.exitCode = passed ? 0 : 1
