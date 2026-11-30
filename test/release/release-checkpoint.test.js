import assert from 'node:assert/strict'
import { test } from 'node:test'
import { completedCases } from '../e2e/release-checkpoint.mjs'

function fixture() {
  const current = {
    checkpointVersion: 1, strict: true, suite: 'release', revision: 'commit', platform: 'test', osRelease: 'os',
    versions: { dsh: '1' }, browser: { version: '2' }, relay: { sha256: 'relay' }, retries: 1, waived: [],
    archive: { sha256: 'archive', buildId: 'build' }, previous: { sha256: 'previous' }, legacyBaseline: { sha256: 'legacy' },
    cases: ['one', 'two', 'three'].map(id => ({ id, status: 'not-run', evidence: [] })),
  }
  const prior = structuredClone(current)
  Object.assign(prior.cases[0], { status: 'passed', attempts: [{ status: 'passed', endedAt: 'then' }],
    evidence: [{ event: 'started', buildId: 'build', clientSha256: 'client' }] })
  return { current, prior }
}

test('a strict release continues with its passed cases, with the first evidence intact', () => {
  const { prior, current } = fixture()
  for (const result of [undefined, 'interrupted']) {
    prior.result = result
    assert.deepEqual(completedCases(current, prior, 'client'), [prior.cases[0]])
  }
})

test('cases that ran side by side and passed out of suite order are all kept', () => {
  const { current, prior } = fixture()
  prior.result = 'interrupted'
  prior.jobs = 4
  prior.cases[2] = { ...structuredClone(prior.cases[0]), id: 'three' }
  Object.assign(prior.cases[1], { status: 'interrupted', attempts: [{ status: 'interrupted' }] })
  assert.deepEqual(completedCases(current, prior, 'client').map(row => row.id), ['one', 'three'])
})

test('an interrupted in-flight case is executed again and prior successful cases survive', () => {
  const { current, prior } = fixture()
  prior.result = 'interrupted'
  Object.assign(prior.cases[1], { status: 'interrupted', attempts: [{ status: 'interrupted' }] })
  assert.deepEqual(completedCases(current, prior, 'client'), [prior.cases[0]])
  prior.cases[1].attempts.unshift({ status: 'failed' })
  assert.deepEqual(completedCases(current, prior, 'client'), [])
})

test('cases still running when the suite was stopped outright run again; the passed ones are kept', () => {
  const { current, prior } = fixture()
  // No result: the process ended without writing one. Two cases were running.
  Object.assign(prior.cases[1], { status: 'not-run', attempts: [{ attempt: 1, status: 'not-run', startedAt: 'then' }] })
  Object.assign(prior.cases[2], { status: 'not-run', attempts: [{ attempt: 1, status: 'not-run', startedAt: 'then' }] })
  assert.deepEqual(completedCases(current, prior, 'client'), [prior.cases[0]])
})

test('a changed input, a partial selection or a completed or failed run starts a new full suite', () => {
  for (const change of [
    p => { p.checkpointVersion = 0 }, p => { p.suite = 'all' }, p => { p.strict = false },
    p => { p.archive.sha256 = 'different' }, p => { p.archive.buildId = 'different' }, p => { p.revision = 'different' },
    p => { p.previous.sha256 = 'different' }, p => { p.legacyBaseline.sha256 = 'different' }, p => { p.relay.sha256 = 'different' },
    p => { p.versions.dsh = 'different' }, p => { p.browser.version = 'different' }, p => { p.osRelease = 'different' },
    p => { p.retries++ }, p => { p.waived.push({ id: 'two' }) }, p => { p.cases.pop() },
    p => { p.result = 'failed' }, p => { p.result = 'passed' }, p => { p.endedAt = 'then' },
    p => { p.environmentFailure = 'interrupted host' }, p => { p.cases[0].evidence[0].clientSha256 = 'other' },
    p => { p.cases[0].attempts = [] }, p => { p.cases[0].attempts.unshift({ status: 'failed' }) },
    p => { p.cases[1].status = 'failed' }, p => { Object.assign(p.cases[2], { status: 'failed', attempts: [{ status: 'failed', endedAt: 'then' }] }) },
  ]) {
    const { current, prior } = fixture()
    change(prior)
    assert.deepEqual(completedCases(current, prior, 'client'), [], String(change))
  }
})
