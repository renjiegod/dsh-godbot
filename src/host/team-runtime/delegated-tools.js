import { HISTORY_TIMEOUT_MS, REPLY_KIND, SOURCE_KIND } from './core/constants.js'
import { hasPrivateRequestTools } from '../../shared/inbox-delivery.js'

export function privateChatOwner(rt, sessionId) {
  if (rt.roomOwners?.has(sessionId) || rt.groupOwners?.has(sessionId)) return undefined
  const past = rt.pastOwners?.get(sessionId)
  return rt.chatOwners?.get(sessionId) ?? (past?.roomId === undefined ? past?.botId : undefined)
}

export function* delegatedOpenings(events) {
  let turn
  let pending
  let waiting = false
  for (const event of events) {
    if (event.type === 'turn/start') {
      turn = event.data?.turn
      waiting = pending === undefined
      if (hasPrivateRequestTools(pending?.data?.source)) yield [pending, turn]
      pending = undefined
    } else if (event.type === 'turn/end') {
      turn = undefined
      pending = undefined
      waiting = false
    } else if (event.type === 'user/message') {
      const source = event.data?.source
      if (!['user', 'schedule', SOURCE_KIND, REPLY_KIND].includes(source?.kind)) continue
      if (turn === undefined) pending = event
      else if (waiting) {
        waiting = false
        if (hasPrivateRequestTools(source)) yield [event, turn]
      }
    } else if (event.type === 'assistant/message' || event.type === 'assistant/attempt') {
      waiting = false
      pending = undefined
    }
  }
}

// Cache confirmed openings against the session's exchange marker list. Old
// conversations use their saved source, and a live turn needs no log read.
const confirmed = new WeakMap()
async function privateDelegatedTurn(rt, sessionId, turn, turns) {
  const live = rt.live?.get(sessionId)
  if (live?.turn === turn && live.info !== undefined) return hasPrivateRequestTools(live.info)
  let openings = confirmed.get(turns)
  if (openings === undefined) confirmed.set(turns, openings = new Map())
  const cached = openings.get(turn)
  if (cached !== undefined) return cached
  const query = rt.ctx?.get?.('sessionQuery')
  if (!query?.observeSession) return false
  const reading = query.observeSession(sessionId, { projectionMode: 'none', signal: AbortSignal.timeout(HISTORY_TIMEOUT_MS) })
    .then(observation => {
      try {
        for (const [, candidate] of delegatedOpenings(observation.events)) if (candidate === turn) return true
        return false
      } finally { observation[Symbol.dispose]() }
    }).catch(() => false)
  openings.set(turn, reading)
  const found = await reading
  if (!found) openings.delete(turn)
  return found
}

export async function readDelegatedTools(rt, { botId, sessionId, turn, toolId }) {
  const owns = () => privateChatOwner(rt, sessionId) === botId && rt.state.exchangeTurns?.[sessionId]?.includes(turn)
  if (typeof botId !== 'string' || typeof sessionId !== 'string' || !Number.isSafeInteger(turn) ||
      !owns() || !await privateDelegatedTurn(rt, sessionId, turn, rt.state.exchangeTurns[sessionId]) || !owns()) {
    throw new Error('Tool details unavailable')
  }
  const result = await rt.executionHistory.read({ botId, sessionId, turn, toolId, onlyTools: true })
  if (!owns()) throw new Error('Tool details unavailable')
  // Interactive cards and team messages have their own visibility rules.
  return { ...result, events: result.events.filter(event => event.type === 'tool' &&
    !/(?:^|__|^mcp_godbot_)(?:ask_user|request_secret|show_view|show_component|group_relay|message_bot)$/u.test(event.name ?? '')) }
}
