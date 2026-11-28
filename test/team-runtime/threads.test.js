import assert from 'node:assert/strict'
import { test } from 'node:test'
import { conversationHead, conversationOf, earlierPlace, focusOpenPart, openArchivedConversation, ownChatParts, ownConversations, pushThreadPart, reopenBackgroundConversation, startOpenPart, threadStart } from '../../src/host/team-runtime/core/threads.js'

const botWith = () => ({
  id: 'bot', createdAt: 1_000, sessionId: 'part-3',
  segments: [{ sessionId: 'bot', endedAt: 2_000 }, { sessionId: 'part-2', endedAt: 3_000 }],
})

test('a part opened while the Bot was busy begins its own thread at the time it was made', () => {
  const bot = botWith()
  assert.equal(threadStart(bot, 'part-3'), undefined, 'the Bot\'s first thread began with the Bot')
  startOpenPart(bot, 'fresh', 5_000)
  assert.equal(bot.sessionId, 'fresh')
  assert.deepEqual(bot.segments, [])
  assert.equal(threadStart(bot, 'fresh'), 5_000)
  assert.deepEqual(bot.openParts, [{ sessionId: 'part-3', segments: [{ sessionId: 'bot', endedAt: 2_000 }, { sessionId: 'part-2', endedAt: 3_000 }], startedAt: 5_000 }])
  assert.equal(threadStart(bot, 'part-3'), undefined, 'the thread left in the background still began with the Bot')
  assert.equal(threadStart(bot, 'part-2'), undefined, 'an earlier part reads its own thread')
})

test('a thread keeps its start time when it swaps places with the current one', () => {
  const bot = botWith()
  startOpenPart(bot, 'fresh', 5_000)
  assert.equal(focusOpenPart(bot, 'part-3'), true)
  assert.equal(bot.sessionId, 'part-3')
  assert.equal(bot.threadStartedAt, undefined)
  assert.equal(threadStart(bot, 'part-3'), undefined)
  assert.equal(threadStart(bot, 'fresh'), 5_000, 'the busy-time thread keeps its start in the background')
  assert.equal(focusOpenPart(bot, 'fresh'), true)
  assert.equal(threadStart(bot, 'fresh'), 5_000)
  assert.equal(threadStart(bot, 'part-3'), undefined)
  // A second busy-time part from the busy-time thread pushes that thread, start and all.
  startOpenPart(bot, 'second', 9_000)
  assert.equal(threadStart(bot, 'second'), 9_000)
  assert.equal(threadStart(bot, 'fresh'), 5_000)
  assert.equal(threadStart(bot, 'nowhere'), undefined)
})

test('an open part saved before thread starts were kept reads as begun with the Bot', () => {
  const bot = { id: 'bot', createdAt: 1_000, sessionId: 'fresh', segments: [], openParts: [{ sessionId: 'old', segments: [], startedAt: 4_000 }] }
  assert.equal(threadStart(bot, 'old'), undefined)
  assert.equal(focusOpenPart(bot, 'old'), true)
  assert.equal(threadStart(bot, 'old'), undefined)
  assert.equal(threadStart(bot, 'fresh'), undefined)
})

// The Codex Bot from the report: three earlier sessions, the current one running, and a
// busy-time part nobody talked in.
const codexBot = () => ({
  id: 'p1', createdAt: 1_000, sessionId: 'p4',
  segments: [
    { sessionId: 'p1', endedAt: 2_000, note: '## Goals' },
    { sessionId: 'p2', endedAt: 3_000, fallback: 'manual', manual: true },
    { sessionId: 'p3', endedAt: 4_000, fallback: 'manual', manual: true },
  ],
  openParts: [{ sessionId: 'p5', segments: [], threadStartedAt: 4_500 }],
})

test('automatic routing reopens an archived conversation with its own contiguous parts', () => {
  const bot = codexBot()
  assert.equal(conversationHead(bot, 'p1'), 'p2')
  assert.equal(conversationHead(bot, 'p3'), 'p3')
  assert.ok(reopenBackgroundConversation(bot, 'p2', 6_000))
  assert.equal(bot.sessionId, 'p4')
  assert.deepEqual(bot.segments.map(part => part.sessionId), ['p3'])
  assert.deepEqual(ownConversations(bot).map(({ parts }) => parts), [['p4'], ['p1', 'p2'], ['p5'], ['p3']])
  assert.equal(conversationHead(bot, 'p1'), 'p2')
  assert.equal(conversationHead(bot, 'missing'), undefined)
})

test('an earlier part is found in the current chain or in a background one', () => {
  const bot = codexBot()
  assert.deepEqual(earlierPlace(bot, 'p2'), { thread: 'current', at: 1, segments: bot.segments })
  assert.equal(earlierPlace(bot, 'p4'), undefined, 'the current part is not an earlier one')
  assert.equal(earlierPlace(bot, 'p5'), undefined, 'a background part is not an earlier one')
  bot.openParts[0].segments = [{ sessionId: 'p0', endedAt: 1_500 }]
  assert.deepEqual(earlierPlace(bot, 'p0'), { thread: 'open', index: 0, at: 0, segments: bot.openParts[0].segments })
  assert.deepEqual(ownChatParts(bot), ['p4', 'p1', 'p2', 'p3', 'p5', 'p0'])
  assert.deepEqual(ownChatParts({ id: 'fresh' }), ['fresh'])
})

test('a conversation keeps the ID of its first part when Godbot moves it on', () => {
  const bot = codexBot()
  assert.deepEqual(ownConversations(bot), [
    { id: 'p4', sessionId: 'p4', parts: ['p4'], current: true },
    { id: 'p5', sessionId: 'p5', parts: ['p5'], background: true },
    { id: 'p3', sessionId: 'p3', parts: ['p3'], endedAt: 4_000 },
    { id: 'p1', sessionId: 'p2', parts: ['p1', 'p2'], endedAt: 3_000 },
  ])
  assert.equal(conversationOf(bot, 'p2').id, 'p1')
  assert.equal(conversationOf(bot, 'p1').sessionId, 'p2', 'any part names the conversation, which goes on in its head')
  assert.equal(conversationOf(bot, 'nowhere'), undefined)
  // A handoff adds a part; the conversation and its ID stay.
  assert.ok(pushThreadPart(bot, 'p4', 'p6', { sessionId: 'p4', endedAt: 5_000, note: '## Goals' }))
  assert.deepEqual(ownConversations(bot)[0], { id: 'p4', sessionId: 'p6', parts: ['p4', 'p6'], current: true })
  assert.equal(conversationHead(bot, 'p4'), 'p6')
})

test('an archived conversation opens whole while the current one is idle', () => {
  const bot = codexBot()
  assert.equal(openArchivedConversation(bot, 'p1', { now: 9_000 }), false, 'a part before the head names no archived conversation to open')
  assert.equal(openArchivedConversation(bot, 'p4', { now: 9_000 }), false, 'the current part is open already')
  assert.equal(openArchivedConversation(bot, 'p2', { now: 9_000 }), true)
  assert.equal(bot.sessionId, 'p2')
  assert.deepEqual(bot.segments.map(({ sessionId, cut }) => [sessionId, cut === true]), [['p3', false], ['p4', true], ['p1', false]])
  assert.equal(bot.threadStartedAt, 3_000, 'the chain lost its first conversation and begins where it ended')
  assert.deepEqual(ownConversations(bot).map(({ id, sessionId, parts }) => [id, sessionId, parts]), [
    ['p1', 'p2', ['p1', 'p2']], ['p5', 'p5', ['p5']], ['p4', 'p4', ['p4']], ['p3', 'p3', ['p3']],
  ])
  assert.deepEqual(ownChatParts(bot).toSorted(), ['p1', 'p2', 'p3', 'p4', 'p5'])
})

test('an archived conversation opened while the current one works leaves that one going on', () => {
  const bot = codexBot()
  assert.equal(openArchivedConversation(bot, 'p2', { busy: true, now: 9_000 }), true)
  assert.equal(bot.sessionId, 'p2')
  assert.deepEqual(bot.segments.map(segment => segment.sessionId), ['p1'], 'the conversation keeps its earlier part')
  assert.equal(bot.threadStartedAt, 1_000, 'its thread began when its first part did')
  assert.deepEqual(bot.openParts.at(-1), { sessionId: 'p4', segments: [{ sessionId: 'p3', endedAt: 4_000, fallback: 'manual', manual: true }], startedAt: 9_000, threadStartedAt: 3_000 })
  assert.deepEqual(ownConversations(bot).map(({ id, sessionId, current, background }) => [id, sessionId, current ?? background]), [
    ['p1', 'p2', true], ['p4', 'p4', true], ['p5', 'p5', true], ['p3', 'p3', undefined],
  ])
})

test('an archived conversation of a background chain opens with its parts', () => {
  const bot = codexBot()
  bot.openParts[0].segments = [{ sessionId: 'o1', endedAt: 4_100 }, { sessionId: 'o2', endedAt: 4_200, manual: true }]
  assert.equal(openArchivedConversation(bot, 'o2', { now: 9_000 }), true)
  assert.equal(bot.sessionId, 'o2')
  assert.deepEqual(bot.openParts[0].segments, [])
  assert.equal(bot.openParts[0].threadStartedAt, 4_200)
  assert.deepEqual(bot.segments.slice(-2), [{ sessionId: 'p4', endedAt: 9_000, cut: true }, { sessionId: 'o1', endedAt: 4_100 }])
  assert.deepEqual(conversationOf(bot, 'o2'), { id: 'o1', sessionId: 'o2', parts: ['o1', 'o2'], current: true })
})
