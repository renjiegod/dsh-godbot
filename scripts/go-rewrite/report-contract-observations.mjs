#!/usr/bin/env node
// Inventory the cases that exercised each frozen team endpoint. An observed
// response is a lead for a comparison, not proof of behavioral parity.
import assert from 'node:assert/strict'
import { readdir, readFile, writeFile } from 'node:fs/promises'
import { join, resolve, relative, isAbsolute } from 'node:path'
import { fileURLToPath } from 'node:url'
import { parseArgs } from 'node:util'
import { gunzipSync } from 'node:zlib'
import { releaseCalls } from '../../test/go-rewrite/read-only/reference.mjs'

const { values } = parseArgs({ options: {
  'report-dir': { type: 'string', multiple: true }, dispatch: { type: 'string' }, output: { type: 'string' },
} })
if (!values.dispatch || !values.output) throw new Error('Usage: report-contract-observations.mjs --dispatch DISPATCH_JSON [--report-dir GO_E2E_DIR ...] --output FILE')
const fromContract = name => new URL('../../contracts/' + name, import.meta.url)
const inventory = JSON.parse(await readFile(values.dispatch, 'utf8'))
assert.equal(inventory.rows.length, inventory.endpoints.frozen)
const baselineReference = JSON.parse(await readFile(fromContract('read-only/coverage-v0.2.71.json'), 'utf8'))
const feedContract = JSON.parse(await readFile(fromContract('feed-events.json'), 'utf8'))
const baselineDir = fileURLToPath(fromContract('golden/release-v0.2.71/'))
const js = releaseCalls(baselineDir)
const feedEvents = new Set(feedContract.events.map(row => row.name))
const feedSources = new Set(['sse', 'phone', 'typert', 'push'])
const feed = new Map()

function collectFeed(tape, side) {
  for (const { source: transport, event, data } of tape.entries) {
    if (!feedSources.has(transport)) continue
    const push = transport === 'push' && event === 'notification'
    if (!push && !feedEvents.has(event)) continue
    const kind = (event === 'notice' || push) && typeof data?.kind === 'string' ? data.kind : undefined
    const key = JSON.stringify([transport, event, kind])
    if (!feed.has(key)) feed.set(key, { transport, event, kind, baseline: new Set(), candidate: new Set() })
    feed.get(key)[side].add(tape.scenario)
  }
}

for (const name of (await readdir(baselineDir)).filter(name => name.endsWith('.json.gz'))) {
  collectFeed(JSON.parse(gunzipSync(await readFile(join(baselineDir, name)))), 'baseline')
}

const observations = new Map()
const omitted = []
let identity
for (const dir of values['report-dir'] ?? []) {
  const report = JSON.parse(await readFile(join(dir, 'report.json'), 'utf8'))
  assert.equal(report.host, 'go')
  assert.ok(report.goBuild?.manifestSha256, 'need a verified archive report')
  assert.equal(report.golden?.mode, 'capture')
  assert.equal(report.revision, inventory.sourceRevision, 'dispatch and traces must use the same source revision')
  identity ??= { revision: report.revision, ...report.goBuild }
  assert.deepEqual({ revision: report.revision, ...report.goBuild }, identity, 'reports must use the same candidate')
  for (const scenario of report.cases) {
    const attempt = scenario.attempts?.findLast(row => row.status === 'passed' && row.golden?.file)
    if (!attempt || ['E12', 'UPGRADE-PREVIOUS', 'UPDATE'].includes(scenario.id)) {
      omitted.push({ id: scenario.id, status: scenario.status, ...(attempt && { mixedArtifacts: true }) })
      continue
    }
    const tracePath = resolve(dir, attempt.golden.file)
    const local = relative(resolve(dir), tracePath)
    assert.ok(local !== '' && !isAbsolute(local) && !local.startsWith('..'))
    const tape = JSON.parse(gunzipSync(await readFile(tracePath)))
    assert.equal(tape.scenario, scenario.id)
    collectFeed(tape, 'candidate')
    for (const { request, response } of tape.entries) {
      const endpoint = request?.body?.endpoint ?? request?.body?.payload?.args?.endpoint ??
        (request?.method === 'bot' ? request.args?.endpoint : undefined)
      if (typeof endpoint !== 'string' || response === undefined) continue
      const outcome = response.body ?? response
      if (!outcome?.ok && !outcome?.error?.code) continue
      if (!observations.has(endpoint)) observations.set(endpoint, { passed: new Set(), errors: new Map() })
      const row = observations.get(endpoint)
      if (outcome.ok === true) row.passed.add(scenario.id)
      else {
        const code = outcome.error.code
        if (!row.errors.has(code)) row.errors.set(code, new Set())
        row.errors.get(code).add(scenario.id)
      }
    }
  }
}
const references = new Map(baselineReference.endpoints.map(row => [row.name, row.reference]))
const endpoints = inventory.rows.map(({ endpoint: name, android, declaredAt }) => {
  const candidate = observations.get(name)
  return {
    name,
    android,
    registered: declaredAt.length > 0,
    baselineCases: [...(js.get(name) ?? [])].sort(),
    baselineReference: references.get(name) ?? [],
    candidateCases: [...(candidate?.passed ?? [])].sort(),
    candidateErrors: Object.fromEntries([...(candidate?.errors ?? [])].sort(([a], [b]) => a.localeCompare(b)).map(([code, ids]) => [code, [...ids].sort()])),
  }
})
const summary = {
  frozen: endpoints.length,
  recordedBaseline: endpoints.filter(row => row.baselineCases.length || row.baselineReference.length).length,
  candidateSuccessful: endpoints.filter(row => row.candidateCases.length).length,
  candidateObserved: endpoints.filter(row => row.candidateCases.length || Object.keys(row.candidateErrors).length).length,
}
const feedEvidence = {
  frozenEvents: [...feedEvents].sort(),
  frozenTransports: feedContract.transports,
  observations: [...feed.entries()].sort(([a], [b]) => a.localeCompare(b)).map(([, row]) => ({
    ...row, baseline: [...row.baseline].sort(), candidate: [...row.candidate].sort(),
  })),
}
await writeFile(values.output, JSON.stringify({ summary, contractRevision: inventory.contractRevision, identity, omitted, endpoints, feed: feedEvidence }, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
