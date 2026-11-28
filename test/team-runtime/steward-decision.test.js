import assert from 'node:assert/strict'
import { test } from 'node:test'
import { parseDecision, readDecision } from '../../src/host/team-runtime/core/steward.js'

test('the steward decision keeps its reason for the diagnostics log', () => {
  assert.deepEqual(readDecision('{"action":"switch","reason":"The plan is done."}'), { action: 'switch', reason: 'The plan is done.' })
  assert.deepEqual(readDecision('Quoted {"action":"switch"} then {"action":"compact","reason":"  still coding "}'), { action: 'compact', reason: 'still coding' })
  assert.deepEqual(readDecision('{"action":"compact","reason":7}'), { action: 'compact' })
  assert.equal(readDecision('{"action":"wait"}'), undefined)
  assert.equal(readDecision('ok: no JSON here'), undefined)
  assert.equal(readDecision(undefined), undefined)
  assert.equal(readDecision(`{"action":"switch","reason":"${'x'.repeat(400)}"}`).reason.length, 300)
  assert.equal(parseDecision('{"action":"switch","reason":"done"}'), 'switch')
  assert.equal(parseDecision('{"other":1} {"action":"nope"}'), undefined)
})
