// A Bot's chat sessions as the session lists show them: the details panel's list and the
// menu in the chat's top bar (session-menu.js).
import { currentPart, relativeShort } from './text.js'
import { t } from './i18n.js'

// Every part of a Bot's own chat, whichever is current: the current one, each one going
// on in the background, and the earlier ones of every chain.
export const ownPartIds = bot => [currentPart(bot), ...(bot.openParts ?? []).map(part => part.sessionId), ...(bot.parts ?? []), ...(bot.openParts ?? []).flatMap(part => part.parts ?? [])]
  .filter((id, index, list) => typeof id === 'string' && id !== '' && list.indexOf(id) === index)

// Whether a part of a Bot's own chat works with no turn of its own running: work it
// started goes on by itself (its CLI's background tasks, DSH subagents) and a reply is
// still to come. The host's `partsRunning` names every part that works, a turn running
// or not; `turns` (its `work.turns`, from the same answer) names the parts a turn runs
// in, so the two agree on every poll. A part whose turn runs reads as false here: DSH's
// own status shows that turn. With no `turns` at all the two cannot be told apart, and
// the part counts as running a turn.
export const worksInBackground = (roster, turns, sessionId) => roster.partsRunning?.[sessionId] === true && turns !== undefined && turns[sessionId] === undefined

// How many parts of a Bot's own chat run with no turn on screen: each one going on
// beside the current part, and the current part itself while only its background work
// goes on. The sidebar names this count; the session lists mark the same parts Running.
export function backgroundRunning(bot, roster, turns) {
  const current = currentPart(bot)
  const beside = (bot.openParts ?? []).filter(part => part.sessionId !== current && roster.partsRunning?.[part.sessionId] === true).length
  return beside + (worksInBackground(roster, turns, current) ? 1 : 0)
}

// When a Bot was last active, for the sidebar's order: the latest activity in any of its
// sessions (`stamps`: session id → DSH's updatedAt), else when the Bot was made. Opening
// an older session changes which one is current, not this, so the Bot stays in place.
export const lastActivity = (bot, stamps) => Math.max(0, ...ownPartIds(bot).map(id => stamps[id] ?? 0)) || bot.createdAt

// The conversations of a Bot's own chat, as the host groups its parts
// (`bot.conversations`): each with its ID (its first part's, which stays the same when
// Godbot moves the conversation on to a fresh part), its head (the part it goes on in)
// and its parts, oldest first. A host that sends none lists every part on its own.
export function botConversations(bot) {
  if (Array.isArray(bot?.conversations)) return bot.conversations
  return ownPartIds(bot).map(id => ({ id, head: id, parts: [id] }))
}

// The conversation a part belongs to, whichever of its parts it is.
export const conversationOfPart = (bot, sessionId) => (bot === undefined || sessionId === undefined ? undefined
  : botConversations(bot).find(conversation => conversation.parts.includes(sessionId)))

// Where a card a Bot raised (a key or a connector it asked for) was asked, seen from the
// conversation on screen (`sessionId`). Such a card waits in whichever conversation of the
// Bot is open, but its answer goes back to the one that asked (`askedIn`, the part that
// asked). None when that is the one on screen, or for a card kept before cards named
// their part; else the asking conversation's `head` to open and `title`, or `closed`.
export function cardOrigin(bot, roster, askedIn, sessionId) {
  if (!Array.isArray(bot?.conversations) || typeof askedIn !== 'string' || askedIn === '') return undefined
  const asked = conversationOfPart(bot, askedIn)
  if (asked !== undefined && asked.id === conversationOfPart(bot, sessionId)?.id) return undefined
  if (asked === undefined || !(asked.current || asked.background)) return { closed: true }
  return { head: asked.head, title: conversationTitle(asked.head, { bot, roster }) }
}

// Every session of a Bot's own chat, one per conversation: the current one, each one
// going on in the background, and the earlier ones of every chain, in reverse creation
// order. A conversation Godbot moved on to a fresh part is one session. One nobody
// talked in is left out, unless it is current or still running.
// `id` is the conversation's, to copy; `head` the part to open. `number` counts sessions
// in the order they were made; `title` is the first thing the user asked in it, as the
// host reads it (`roster.partTitles`).
export function botSessions(bot, roster) {
  const current = currentPart(bot)
  const empty = new Set(roster.emptyParts?.[bot.id] ?? [])
  const running = roster.partsRunning ?? {}
  const background = new Set((bot.openParts ?? []).map(part => part.sessionId))
  const conversations = botConversations(bot)
  const ids = new Set(conversations.map(conversation => conversation.id))
  // The host orders parts by when DSH made them; one it has not ordered yet comes last.
  const order = [...(bot.partOrder ?? []), ...ownPartIds(bot).toReversed()]
    .filter((id, index, list) => ids.has(id) && list.indexOf(id) === index)
  const numbers = new Map(order.map((id, index) => [id, index + 1]))
  return conversations
    .filter(({ parts }) => parts.includes(current) || parts.some(id => running[id] === true || !empty.has(id)))
    .map(({ id, head, parts }) => ({
      id,
      head,
      parts,
      number: numbers.get(id),
      current: parts.includes(current),
      background: background.has(head),
      running: parts.some(part => running[part] === true),
      waiting: parts.some(part => roster.questions?.[part] !== undefined),
      title: parts.map(part => roster.partTitles?.[part]).find(title => typeof title === 'string' && title !== '') ?? '',
    }))
    .sort((a, b) => (b.number ?? 0) - (a.number ?? 0))
}

// A row's DSH details: the title its first part was made with, and its latest activity
// in any of its parts.
const sessionDetails = (byId, entry) => {
  const stamps = entry.parts.map(part => byId?.[part]).map(row => row?.updatedAt ?? row?.createdAt).filter(at => Number.isFinite(at) && at > 0)
  return { rowTitle: byId?.[entry.id]?.title ?? byId?.[entry.head]?.title, at: stamps.length > 0 ? Math.max(...stamps) : 0 }
}
const detailsEqual = (a, b) => a.length === b.length && a.every((row, index) => row.rowTitle === b[index].rowTitle && row.at === b[index].at)
const runningRank = entry => Number(entry.running && !entry.waiting)

// Running rows come first. Within each set, both lists sort by the DSH timestamp they
// display. The creation number breaks ties, including when there is no DSH summary.
export function useBotSessionRows(bot, roster, useSessions) {
  const entries = botSessions(bot, roster)
  const details = useSessions(list => entries.map(entry => sessionDetails(list.byId, entry)), detailsEqual)
  return entries
    .map((entry, index) => ({ ...entry, ...details[index] }))
    .sort((a, b) => runningRank(b) - runningRank(a) || b.at - a.at || b.number - a.number)
}

// A session's name: what the user first asked in it. A part is made under the Bot's
// name, which every row would repeat, so a DSH title only names it when it is its own;
// otherwise a current part nobody talked in (`roster.newSessions`) is the New session,
// and any other is numbered.
export function sessionLabel(entry, { bot, roster, rowTitle }) {
  if (entry.title !== '') return entry.title
  const own = typeof rowTitle === 'string' ? rowTitle.trim() : ''
  if (own !== '' && own !== bot.name) return own
  if (entry.current && roster.newSessions?.[bot.id] === 'empty') return t('New session')
  return t('Session {number}', { number: entry.number })
}

// Title shown in the top bar for the open conversation: the Bot session's prompt or
// session label (to pair with the Bot pill), or a group's distinct topic title.
// Non-team sessions already place their title in the header pill itself.
export function conversationTitle(sessionId, { bot, room, roster, title } = {}) {
  if (roster?.ready === false) return ''
  if (bot) {
    const sessions = botSessions(bot, roster ?? {})
    const partIndex = (bot.partOrder ?? []).indexOf(sessionId)
    const entry = sessions.find(e => e.parts.includes(sessionId)) ?? {
      id: sessionId,
      number: partIndex >= 0 ? partIndex + 1 : 1,
      current: currentPart(bot) === sessionId,
      title: roster?.partTitles?.[sessionId] ?? '',
    }
    return sessionLabel(entry, { bot, roster: roster ?? {}, rowTitle: title })
  }
  if (room) {
    const clean = typeof title === 'string' ? title.trim() : ''
    return clean !== '' && clean !== room.name ? clean : ''
  }
  return ''
}

// Browser tab title for the open conversation, keeping the Bot or group name as suffix.
export function documentTitle({ ready, showGoal, goalTitle, conversationTitle: titleValue, name, title } = {}) {
  if (ready === false) return ''
  if (showGoal && goalTitle) return name ? `${goalTitle} · ${name}` : goalTitle
  if (titleValue && name && titleValue !== name) return `${titleValue} · ${name}`
  return titleValue || name || title || t('New chat')
}

// What a row says on its right: a question waiting for the user, a turn running, else
// how long ago the session was last active.
export function sessionMeta(entry, at) {
  if (entry.waiting) return { tone: 'wait', text: t('Waiting for your answer') }
  if (entry.running) return { tone: 'run', text: t('Running') }
  return { tone: undefined, text: Number.isFinite(at) && at > 0 ? relativeShort(at) : '' }
}

// The exact time for a row's tooltip.
export const sessionTime = at => (Number.isFinite(at) && at > 0
  ? new Date(at).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })
  : '')

// The rows a short list keeps: the current session and every one running or waiting
// for the user, then the newest of the rest up to `limit`, in list order.
export function shortList(entries, limit) {
  const kept = new Set(entries.filter(entry => entry.current || entry.running || entry.waiting).map(entry => entry.id))
  for (const entry of entries) {
    if (kept.size >= limit) break
    kept.add(entry.id)
  }
  return entries.filter(entry => kept.has(entry.id))
}
