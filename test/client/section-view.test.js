import assert from 'node:assert/strict'
import { test } from 'node:test'
import { foldSection, viewedSections } from '../../src/client/team-ui/section-view.js'
import { teamActions } from '../../src/client/team-ui/team-actions.js'

const sections = [
  { id: 'sec-a', name: 'A', collapsed: true },
  { id: 'sec-b', name: 'B', collapsed: false },
]

function source(value) {
  let current = value
  return {
    getSnapshot: () => current,
    set: (next) => { current = typeof next === 'function' ? next(current) : next },
  }
}

function harness(readOnly) {
  const calls = []
  const roster = source({ readOnly, sections, roomsById: {} })
  const ui = source({ details: null })
  const actions = teamActions({
    call: async (name, body) => { calls.push([name, body]); return { ok: true } },
    after: promise => promise,
    partFor: id => id,
    roster,
    ui,
    live: source({}),
    cards: source({}),
    heldCards: source({}),
    turnClock: source({}),
    panelFolded: () => false,
  })
  return { actions, calls, roster, ui }
}

test('a writable host shows its own section folds', () => {
  assert.equal(viewedSections(sections, null, { 'sec-a': false }), sections)
  assert.equal(viewedSections(sections, undefined, undefined), sections)
  assert.deepEqual(viewedSections(undefined, null, undefined), [])
})

test('a read-only host shows this window\'s folds over the stored ones', () => {
  const view = viewedSections(sections, 'imported team is read-only', { 'sec-a': false, 'sec-b': true, missing: false })
  assert.deepEqual(view.map(s => [s.id, s.collapsed]), [['sec-a', false], ['sec-b', true]])
  assert.equal(sections[0].collapsed, true, 'the host sections stay as stored')
  assert.equal(viewedSections(sections, 'ro', { 'sec-a': true }), sections, 'no change keeps the same list')
  assert.equal(viewedSections(sections, 'ro', { 'sec-a': 'yes' }), sections, 'only booleans fold a section')
})

test('folding the same way twice keeps the view', () => {
  const view = foldSection(undefined, 'sec-a', false)
  assert.deepEqual(view, { 'sec-a': false })
  assert.equal(foldSection(view, 'sec-a', false), view)
  assert.deepEqual(foldSection(view, 'sec-a', true), { 'sec-a': true })
})

test('a read-only host folds and opens a section in this window without a request', async () => {
  const { actions, calls, ui } = harness('imported team is read-only')
  await actions.toggleSection('sec-a', false)
  assert.deepEqual(ui.getSnapshot().sectionView, { 'sec-a': false })
  await actions.toggleSection('sec-a', true)
  assert.deepEqual(ui.getSnapshot().sectionView, { 'sec-a': true })
  assert.deepEqual(calls, [])
})

test('a writable host saves the fold for every window', async () => {
  const { actions, calls, ui } = harness(null)
  await actions.toggleSection('sec-a', false)
  assert.deepEqual(calls, [['section-save', { id: 'sec-a', collapsed: false }]])
  assert.equal(ui.getSnapshot().sectionView, undefined)
})
