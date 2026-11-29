import assert from 'node:assert/strict'
import { test } from 'node:test'
import { backgroundKindLabel, backgroundSummary, backgroundTasks, backgroundTaskTitle, outputSize } from '../../src/team/background-tasks.js'

// A stand-in for the interface language: the English key with its slots filled.
const t = (key, params) => key.replace(/\{(\w+)\}/gu, (match, name) => (params && name in params ? String(params[name]) : match))

test('a part lists the tasks the host named, oldest first, and nothing from a host that predates the list', () => {
  const work = { background: { p1: [
    { id: 'b2', kind: 'shell', title: 'Build', since: 20 },
    null,
    { kind: 'shell', title: 'No id' },
    { id: 'b1', kind: 'monitor', title: 'Watch CI', since: 10 },
  ] } }
  assert.deepEqual(backgroundTasks(work, 'p1').map(task => task.id), ['b1', 'b2'])
  assert.deepEqual(backgroundTasks(work, 'p2'), [])
  assert.deepEqual(backgroundTasks({}, 'p1'), [])
  assert.deepEqual(backgroundTasks(undefined, 'p1'), [])
  assert.deepEqual(backgroundTasks({ background: { p1: 'nope' } }, 'p1'), [])
})

test('each kind has a name, and an unknown one reads as a background task', () => {
  assert.equal(backgroundKindLabel('shell', t), 'Shell command')
  assert.equal(backgroundKindLabel('monitor', t), 'Monitor')
  assert.equal(backgroundKindLabel('agent', t), 'Subagent')
  assert.equal(backgroundKindLabel('workflow', t), 'Workflow')
  assert.equal(backgroundKindLabel('mcp', t), 'MCP task')
  assert.equal(backgroundKindLabel('remote', t), 'Cloud session')
  assert.equal(backgroundKindLabel('teammate', t), 'Teammate')
  assert.equal(backgroundKindLabel('brand-new', t), 'Background task')
  assert.equal(backgroundTaskTitle({ kind: 'agent', title: '  ' }, t), 'Subagent')
  assert.equal(backgroundTaskTitle({ kind: 'shell', title: ' Build ' }, t), 'Build')
})

test('the status line names one task and counts several', () => {
  assert.equal(backgroundSummary([], t), '')
  assert.equal(backgroundSummary([{ id: 'a', kind: 'monitor', title: 'Watch the release train' }], t), 'Monitor · Watch the release train')
  assert.equal(backgroundSummary([{ id: 'a', kind: 'agent', title: '' }], t), 'Subagent')
  assert.equal(backgroundSummary([{ id: 'a', kind: 'shell' }, { id: 'b', kind: 'agent' }], t), '2 background tasks')
})

test('output sizes read in bytes, KB and MB', () => {
  assert.equal(outputSize(512), '512 B')
  assert.equal(outputSize(8192), '8 KB')
  assert.equal(outputSize(123_456), '120.6 KB')
  assert.equal(outputSize(5 * 1024 * 1024), '5 MB')
  assert.equal(outputSize(Number.NaN), '')
})
