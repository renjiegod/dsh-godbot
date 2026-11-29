import assert from 'node:assert/strict'
import { test } from 'node:test'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { install as installSecrets } from '../../src/host/team-runtime/core/secrets.js'
import { install as installConnectors } from '../../src/host/team-runtime/core/connectors/index.js'
import { liveConversationHead, replacesCard } from '../../src/host/team-runtime/core/threads.js'

// The report: the user read one conversation of a Bot (cur) while another one went on in
// the background (bg1) and asked for a key. The card waited above the composer of the
// conversation on screen, the user canceled it there, and the note went to cur: bg1 never
// heard, and went on waiting for the key. A card's note goes back to the conversation
// that asked, in whichever part it goes on in now, whichever conversation is on screen.
// Only a conversation that was closed has nowhere to answer, and leaves it to the current
// one.

// cur is on screen; old was closed by New session; bg1 goes on beside cur.
const makeBot = () => ({
  id: 'bot',
  name: 'Claude',
  sessionId: 'cur',
  segments: [{ sessionId: 'old', manual: true }],
  openParts: [{ sessionId: 'bg1', segments: [] }],
})

// A Godbot context handoff moves bg1's conversation on to a fresh part, bg2.
const handOff = (bot) => { bot.openParts[0] = { sessionId: 'bg2', segments: [{ sessionId: 'bg1' }] } }

async function runtime(t, bot) {
  const home = await mkdtemp(join(tmpdir(), 'godbot-card-notes-'))
  t.after(() => rm(home, { recursive: true, force: true }))
  const state = { bots: { [bot.id]: bot }, rooms: {} }
  const delivered = []
  const parts = new Set(['old', 'cur', 'bg1', 'bg2'])
  const rt = {
    ctx: { on() {}, effect() {}, get: () => undefined },
    home,
    state,
    config: {},
    teamTools: [],
    load: async () => {},
    save: async () => {},
    hasLoaded: () => true,
    readOnly: () => undefined,
    warn: () => {},
    botOf: id => state.bots[id],
    selfOf: id => (parts.has(id) ? bot.id : undefined),
    chatOf: id => state.bots[id]?.sessionId,
    groupOwners: new Map(),
    // The parts a card may be asked in: the live head of each conversation.
    chatOwners: { has: id => liveConversationHead(bot, id) === id },
    deliver: async (message) => { delivered.push(message) },
  }
  installSecrets(rt)
  installConnectors(rt)
  const tool = name => rt.teamTools.find(entry => entry.name === name)
  const ask = (name, args, part, callId = `${name}-${part}`) => tool(name).execute(args, { agent: { id: part }, callId, concludeTurn() {} })
  const requests = kind => state[kind]?.[bot.id] ?? []
  return { rt, state, delivered, ask, requests }
}

test('a key card answers in the background conversation that asked, not the one on screen', async t => {
  const bot = makeBot()
  const { rt, delivered, ask, requests } = await runtime(t, bot)
  const shown = await ask('request_secret', { name: 'ANDROID_KEYSTORE', purpose: 'sign the APK here' }, 'bg1')
  assert.match(String(shown), /card asking the user for ANDROID_KEYSTORE is on screen/)
  const [request] = requests('secretRequests')
  assert.equal(request.sessionId, 'bg1')

  await rt.secretEndpoint('secret-cancel', { requestId: request.id })
  assert.equal(delivered.length, 1)
  assert.equal(delivered[0].sessionId, 'bg1', 'the conversation that asked, while cur is on screen')
  assert.equal(delivered[0].role, 'secret')
  assert.match(delivered[0].text, /canceled your request for ANDROID_KEYSTORE/)
})

test('a key card answers in the part its conversation went on to after a handoff', async t => {
  const bot = makeBot()
  const { rt, delivered, ask, requests } = await runtime(t, bot)
  await ask('request_secret', { name: 'ANDROID_KEYSTORE', purpose: 'sign the APK here' }, 'bg1')
  handOff(bot)
  const [request] = requests('secretRequests')
  await rt.secretEndpoint('secret-set', { requestId: request.id, value: 'not-a-real-key', scope: 'bot' })
  assert.equal(delivered.length, 1)
  assert.equal(delivered[0].sessionId, 'bg2', 'bg1 went on in bg2')
  assert.match(delivered[0].text, /The user saved ANDROID_KEYSTORE/)
  assert.equal(request.status, 'saved')
})

test('a card left by a closed conversation answers in the current one', async t => {
  const bot = makeBot()
  const { rt, state, delivered } = await runtime(t, bot)
  state.secretRequests = { bot: [{ id: 'r-old', sessionId: 'old', name: 'OLD_KEY', purpose: '', kind: 'fill', status: 'pending', askedAt: 1 }] }
  await rt.secretEndpoint('secret-cancel', { requestId: 'r-old' })
  assert.equal(delivered.length, 1)
  assert.equal(delivered[0].sessionId, undefined, 'no conversation to answer in: deliver falls back to the Bot\'s current one')
})

test('each live conversation keeps its own card for a key, and hears how it ends', async t => {
  const bot = makeBot()
  const { rt, delivered, ask, requests } = await runtime(t, bot)
  await ask('request_secret', { name: 'SHARED_KEY', purpose: 'first try' }, 'cur', 'c1')
  await ask('request_secret', { name: 'SHARED_KEY', purpose: 'second try' }, 'cur', 'c2')
  await ask('request_secret', { name: 'SHARED_KEY', purpose: 'also needed here' }, 'bg1', 'c3')
  const [first, second, background] = requests('secretRequests')
  assert.equal(first.status, 'canceled', 'a conversation\'s new card replaces its own earlier one')
  assert.equal(second.status, 'pending')
  assert.equal(background.status, 'pending', 'another live conversation keeps its card')

  // One card saves the key; every conversation that waited for it hears it in its own.
  await rt.secretEndpoint('secret-set', { requestId: background.id, value: 'not-a-real-key', scope: 'bot' })
  assert.deepEqual(delivered.map(message => message.sessionId).sort(), ['bg1', 'cur'])
  assert.equal(second.status, 'saved')
  assert.equal(background.status, 'saved')
})

test('a connector card answers in the conversation that asked, connected or dismissed', async t => {
  const bot = makeBot()
  const { rt, delivered, ask, requests } = await runtime(t, bot)
  const shown = await ask('request_connector', { id: 'github', purpose: 'read the release runs' }, 'bg1')
  assert.match(String(shown), /card asking the user to connect/)
  handOff(bot)
  const [request] = requests('connectorRequests')
  assert.equal(request.sessionId, 'bg1')
  await rt.connectorEndpoint('connector-request-cancel', { requestId: request.id })
  assert.equal(delivered.length, 1)
  assert.equal(delivered[0].sessionId, 'bg2')
  assert.equal(delivered[0].role, 'connector')
  assert.match(delivered[0].text, /dismissed your request to connect/)

  await ask('request_connector', { id: 'github', purpose: 'read the release runs' }, 'bg2', 'again')
  await ask('request_connector', { id: 'github', purpose: 'and here' }, 'cur', 'here')
  const waiting = requests('connectorRequests').filter(entry => entry.status === 'pending')
  assert.deepEqual(waiting.map(entry => entry.sessionId).sort(), ['bg2', 'cur'], 'each live conversation keeps its own card')
  delivered.length = 0
  await rt.connectorSettleRequests('github')
  assert.deepEqual(delivered.map(message => message.sessionId).sort(), ['bg2', 'cur'])
  assert.ok(delivered.every(message => /The user connected/.test(message.text)))
})

test('a card is replaced only by its own conversation, or when its conversation closed', () => {
  const bot = makeBot()
  handOff(bot)
  assert.equal(replacesCard(bot, 'bg1', 'bg1'), true, 'an earlier part of the same conversation')
  assert.equal(replacesCard(bot, 'bg2', 'cur'), false, 'another live conversation')
  assert.equal(replacesCard(bot, 'old', 'cur'), true, 'a closed conversation')
  assert.equal(replacesCard(bot, undefined, 'cur'), true, 'a card kept before cards named their part')
})
