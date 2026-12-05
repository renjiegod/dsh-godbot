// The standalone shell's writable composer, without React: which composer a
// conversation gets, the per-chat drafts, the "@" and "/" menus, what a send
// carries, and the queue the host reports. The DSH shell draws its own composer;
// this one speaks the team channel (`send`, `stage-image`, `stop-chat`) and the
// session controller methods (`session/state`, `session/updateQueue`) directly.
import { mentionRows } from '../../../src/client/team-ui/at-menu.js'
import { commandEntries } from '../../../src/client/team-ui/command-actions.js'
import { sendsOnEnter } from '../../../src/client/team-ui/enter-key.js'
import { t } from '../../../src/client/team-ui/i18n.js'
import { parseSideLine, sideQueryMatches, sideSurface, SIDE_TOKEN } from '../../../src/client/team-ui/side-model.js'
import { slashQuery } from '../../../src/client/slash-input.js'

// The photo types `stage-image` keeps (internal/host stagedTypes, core/channel.js).
export const STAGED_TYPES = new Set(['image/jpeg', 'image/png', 'image/webp', 'image/gif'])
// A team request body is capped at 2 MiB (internal/httpapi maxBody); its base64
// grows a photo by a third, so a larger photo is scaled down before it is staged.
export const MAX_STAGE_BYTES = 1_450_000
export const MAX_DRAFT_IMAGES = 8

// Which composer a conversation shows: a host that names a read-only reason keeps the
// read-only badge; an earlier part, a DSH Agent session and a missing target read only.
export function composerMode(roster, target) {
  if (!roster?.ready || !target) return 'none'
  if (roster.readOnly) return 'read-only'
  if (target.kind === 'agent') return 'agent'
  if (target.isArchivedPart) return 'archived'
  return 'writable'
}

// The conversation the composer writes to and the ids its requests name.
export function composerTarget(target) {
  if (!target) return null
  if (target.kind === 'room') return { kind: 'room', sessionId: target.sessionId, roomId: target.roomId, ownerId: target.roomId }
  return { kind: 'bot', sessionId: target.sessionId, botId: target.botId, ownerId: target.botId }
}

// Whether a turn runs in the conversation: the host's partsRunning for a Bot's chat,
// its group work for a group.
export function isRunning(roster, work, target) {
  if (!target) return false
  if (roster?.partsRunning?.[target.sessionId] === true) return true
  if (target.kind === 'bot') return work?.turns?.[target.sessionId] !== undefined
  const here = work?.rooms?.[target.roomId]
  return Array.isArray(here) && here.length > 0
}

// The approval cards this conversation waits on.
export function approvalsFor(work, target) {
  if (!target) return []
  const all = Array.isArray(work?.approvals) ? work.approvals : []
  return target.kind === 'room'
    ? all.filter(entry => entry?.roomId === target.roomId)
    : all.filter(entry => entry?.roomId === undefined && (entry?.sessionId === target.sessionId || (entry?.sessionId === undefined && entry?.botId === target.botId)))
}

// --- drafts --------------------------------------------------------------------------

const EMPTY_DRAFT = Object.freeze({ text: '', images: Object.freeze([]) })

// One draft per conversation, kept while the window is open: text and photos stay
// when the user opens another chat and comes back (DRAFT-ATTACHMENTS).
export function createDraftStore() {
  const drafts = new Map()
  const listeners = new Set()
  const notify = () => { for (const fn of [...listeners]) fn() }
  return {
    get: id => drafts.get(id) ?? EMPTY_DRAFT,
    set(id, patch) {
      if (!id) return
      const prev = drafts.get(id) ?? EMPTY_DRAFT
      const next = { ...prev, ...(typeof patch === 'function' ? patch(prev) : patch) }
      if (next.text === '' && next.images.length === 0) drafts.delete(id)
      else drafts.set(id, next)
      notify()
    },
    clear(id) {
      if (!drafts.has(id)) return
      drafts.delete(id)
      notify()
    },
    subscribe(fn) {
      listeners.add(fn)
      return () => listeners.delete(fn)
    },
  }
}

export const draftEmpty = draft => (draft?.text ?? '').trim() === '' && (draft?.images?.length ?? 0) === 0

// --- the "@" and "/" menus -------------------------------------------------------------

// The menu the caret is in: "@query" after a space or at the start, or a draft that is
// only a leading "/command".
export function triggerAt(beforeCaret, draft) {
  const slash = slashQuery(draft)
  if (slash !== null) return { trigger: '/', query: slash }
  const mention = /(^|\s)@([^\s@]*)$/u.exec(beforeCaret ?? '')
  if (mention) return { trigger: '@', query: mention[2], length: mention[2].length + 1 }
  return null
}

// "@" rows: the other Bots in a Bot's chat, a group's members and Everyone.
export function mentionMenu(roster, sessionId, query) {
  return (mentionRows(roster, sessionId, query) ?? []).map(row => ({
    key: row.bot ? `bot:${row.bot.id}` : 'everyone',
    label: row.bot ? row.bot.name : t('Everyone'),
    description: row.bot?.role || (row.room ? t('{count} members', { count: row.room.members.length }) : ''),
    bot: row.bot,
    insert: row.text,
  }))
}

// "/" rows: Godbot's own actions in a Bot's chat or a group chat, as the DSH shell's
// menu adds them (command-actions.js, side-chat.js). Each row either fills the
// composer (`insert`) or acts at once (`run`).
export function slashMenu({ roster, actions, sessionId, query }) {
  const snapshot = roster.getSnapshot()
  const needle = String(query ?? '').toLowerCase()
  const session = { sessionId }
  const rows = []
  // A Bot conversation's own goal leads the menu: picking it puts the goal command
  // in the composer, and what is typed after it is the objective (agent-commands.js).
  if (goalSurface(snapshot, sessionId) && 'goal'.startsWith(needle)) {
    rows.push({ key: 'goal', label: t('Goal'), description: t('Set or view this Bot conversation’s goal'), command: 'goal' })
  }
  if (sideSurface(snapshot, sessionId) === 'bot' && sideQueryMatches(needle)) {
    rows.push({ key: 'side', label: '/side', description: t('Ask without interrupting'), insert: SIDE_TOKEN })
  }
  const entries = commandEntries({ roster, actions })
  for (const entry of entries.contributions) {
    if (!entry.available(session) || !entry.name.startsWith(needle)) continue
    rows.push({ key: entry.name, label: '/' + entry.name, description: entry.description(), run: () => entry.ui.run(session) })
  }
  for (const entry of entries.decorations) {
    if (!entry.available(session) || !entry.name.startsWith(needle)) continue
    rows.push({ key: entry.name, label: '/' + entry.name, description: t('Set a goal'), run: () => entry.ui.run(session) })
  }
  return rows
}

// Whether a composer writes to a Bot's own conversation, where /goal is the Bot's.
export function goalSurface(snapshot, sessionId) {
  return Boolean(snapshot?.byId?.[sessionId]) && !snapshot?.roomsById?.[sessionId]
}

// A typed `/goal …` in a Bot's conversation: the command's input, or null.
export function goalInvocation(text) {
  const match = /^\/goal(?:\s+([\s\S]*))?$/u.exec(String(text ?? '').trim())
  return match ? (match[1] ?? '').trim() : null
}

// What `/goal` did, for the composer's note (agent-commands.js goalResult).
const GOAL_DONE = { start: 'Goal started', edit: 'Goal updated', pause: 'Goal paused', resume: 'Goal resumed', stop: 'Goal ended' }
export function goalNote(input, goal) {
  if (!goal) return t('No goal yet. Use /goal <objective> to start one.')
  const action = /^edit\s/iu.test(input) ? 'edit' : ['pause', 'resume', 'stop'].includes(input.trim().toLowerCase()) ? input.trim().toLowerCase() : input.trim() === '' ? '' : 'start'
  return t(GOAL_DONE[action] ?? 'Goal')
}

// Arrow keys move, Enter and Tab pick, Escape closes; a key the menu does not own goes
// to the composer.
export function menuKey(event, count) {
  if (event.isComposing || event.keyCode === 229 || event.altKey || event.ctrlKey || event.metaKey) return null
  if (event.key === 'Escape') return 'dismiss'
  if (count === 0) return null
  if (event.key === 'ArrowDown') return 'next'
  if (event.key === 'ArrowUp') return 'previous'
  if (event.key === 'Tab' || (event.key === 'Enter' && !event.shiftKey)) return 'pick'
  return null
}

// --- sending ---------------------------------------------------------------------------

// Plain Enter sends while the preference sends on Enter; Shift+Enter, IME confirmation
// and a modified Enter never do.
export function enterSends(event, prefs) {
  return event.key === 'Enter' && !event.shiftKey && !event.altKey && !event.ctrlKey && !event.metaKey &&
    !event.isComposing && event.keyCode !== 229 && sendsOnEnter(prefs)
}

// What a submitted draft does: nothing, a side question, or a message. A message sent
// while a turn runs waits in the queue; otherwise it starts the next turn.
export function submission(draft, { sessionId, running }) {
  const text = String(draft?.text ?? '').replace(/\s+$/u, '')
  const images = draft?.images ?? []
  if (text.trim() === '' && images.length === 0) return { kind: 'empty' }
  const side = parseSideLine(text)
  if (side) return { kind: 'side', sessionId, args: side.args, attachments: images }
  return { kind: 'send', sessionId, text, images, placement: running ? 'queued' : 'transcript' }
}

// The `send` payload once the photos are staged. The request id makes a retried send
// count once (SEM-REQ-006).
export function sendPayload({ sessionId, text, requestId }, imageIds = []) {
  return {
    sessionId,
    text,
    requestId,
    ...(imageIds.length > 0 ? { images: imageIds } : {}),
  }
}

// --- the queue ------------------------------------------------------------------------

// session/state's waiting inputs as the inbox projection the queue dock reads.
export function queueProjection(state) {
  const queue = state?.queue ?? {}
  const rows = [...(Array.isArray(queue.nextTurn) ? queue.nextTurn : [])]
  return { 'next-turn': rows.map(row => ({ ...row, content: Array.isArray(row?.content) ? row.content : [] })) }
}

// An idle inbox can briefly hold the first send before the turn claims it. The
// transcript preview stays until chat shows it or an active turn confirms a queue.
export function settleSubmissions(pending, { queue = [], items = [], turnRunning = true } = {}) {
  const queued = new Set(queue.flatMap(row => (row?.source?.rpcId ? [row.source.rpcId] : [])))
  return pending.filter((entry) => {
    if (!entry.sent) return true
    if (queued.has(entry.requestId) && (entry.placement === 'queued' || turnRunning)) return false
    const shown = items.some(item => {
      if (item?.kind !== 'user') return false
      if (item.requestId) return item.requestId === entry.requestId
      // Group chat and older hosts can report a transcript row without a request ID.
      return typeof item.text === 'string' && item.text.trim() === entry.text.trim() &&
        (!Number.isFinite(entry.at) || !Number.isFinite(item.time) || item.time >= entry.at - 5000)
    })
    return !shown
  })
}

// A new request id; crypto.randomUUID where the browser has it.
export function newRequestId() {
  const uuid = globalThis.crypto?.randomUUID?.()
  return uuid ?? `web-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`
}

// --- photos ------------------------------------------------------------------------------

export function acceptsImage(file) {
  return Boolean(file) && STAGED_TYPES.has(file.type)
}

// Base64 of a byte array, in chunks so a large photo does not overflow the call stack.
export function bytesToBase64(bytes) {
  let binary = ''
  for (let i = 0; i < bytes.length; i += 0x8000) binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000))
  return btoa(binary)
}

// The size a photo is drawn at so it fits under the stage limit: scaled by the
// square root of the byte ratio, never up, and to at most 2048 px on its long side.
export function scaledSize(width, height, bytes, limit = MAX_STAGE_BYTES) {
  const long = Math.max(width, height)
  let scale = Math.min(1, 2048 / Math.max(1, long))
  if (bytes > limit) scale = Math.min(scale, Math.sqrt(limit / bytes) * 0.9)
  return { width: Math.max(1, Math.round(width * scale)), height: Math.max(1, Math.round(height * scale)) }
}

// A name typed out in full after "@" is a mention the composer marks (the DSH
// composer's text reference); a run ends at a space or punctuation.
const MENTION_END = '(?=$|[\\s,.;:!?，。；：！？、)）\\]】])'

function escapeRegExp(text) {
  return text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

// The pattern of a typed mention of one of these names, the longest first.
export function mentionPattern(names) {
  const list = [...new Set(names.filter(name => typeof name === 'string' && name.trim() !== ''))]
    .sort((a, b) => b.length - a.length)
  return list.length === 0 ? null : new RegExp('@(?:' + list.map(escapeRegExp).join('|') + ')' + MENTION_END, 'gu')
}

// Typed text split into plain runs and mention references.
export function mentionRuns(text, pattern) {
  if (!pattern || !text) return text ? [{ text }] : []
  const runs = []
  let last = 0
  pattern.lastIndex = 0
  for (const match of text.matchAll(pattern)) {
    if (match.index > last) runs.push({ text: text.slice(last, match.index) })
    runs.push({ text: match[0], ref: true })
    last = match.index + match[0].length
  }
  if (last < text.length) runs.push({ text: text.slice(last) })
  return runs
}
