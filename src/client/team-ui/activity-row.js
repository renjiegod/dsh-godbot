import { createElement as h, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { BotMark, RoomAvatar } from './mark.js'
import { DelegatedToolsButton, Elapsed, Shimmer, PHRASES } from './cells.js'
import { noteClientError } from './diagnostics.js'
import { worksInBackground } from './bot-sessions.js'
import { reducedEffects, reducedMotion } from './motion.js'
import { t } from './i18n.js'
import { messageClock } from './text.js'
import { delegatedProgressLabels } from '../../team/delegated-progress.js'
import { backgroundSummary, backgroundTasks } from '../../team/background-tasks.js'
import { ChevronRightIcon } from './icons.js'

// -------------------------------------------------------------------------
// The activity row: the Bot's mark and a shimmering phrase at the transcript
// tail while it works. It lives in the shell's running status, steps aside while a
// reply streams, and holds each phrase long enough to read. Once a turn has ended
// while work it started goes on by itself (a CLI's background task, a DSH subagent),
// the row stays and says so: the chat works, and a reply is still to come. The host
// lists that work task by task (`work.background`); the row names it and opens the
// list, with each task's command and output (background-tasks.js), whether a turn
// runs or not: a Monitor started three turns ago still runs while the Bot answers.

const PHRASE_HOLD_MS = 800
const drawPhrase = pool => t(pool[Math.min(pool.length - 1, Math.floor(Math.random() * pool.length))])
export { reducedMotion }

// A turn that streams text first and runs a tool after keeps its row once the
// tool starts: streaming alone hides it, but running work must not.
export const rowVisible = ({ running, streaming, tools, relaying, bot, room }) =>
  running && (!streaming || tools.length > 0) && !relaying && (bot !== undefined || room !== undefined)

// A queued message waits for the next turn, so only a transcript or steering
// send counts as fresh input; a steer the host saw counts from when it landed.
export const freshInputAt = (submissions, steeredAt) => Math.max(0, steeredAt ?? 0,
  ...(submissions ?? []).filter(sub => sub.placement !== 'queued').map(sub => sub.time))

// The shell's running status renders inside the flow, before its pending steering
// rows, so hosting the row there puts it above an interjection's echo and it jumps
// below the message once the echo commits. The flow is the column around the shell's
// slot: the row mounts at its end, after every row the shell draws, and stays there.
// The slot can sit under wrappers the shell adds around the flow, so the search is a
// descendant one; a flow without a slot falls back to the first flow. No flow at all
// is a mount failure, noted once per page — the observer keeps retrying in case the
// transcript is only mid-mount.
let mountMissed = false
export function findHost() {
  const node = document.querySelector('[data-chat-flow] [data-chat-running]')?.closest('[data-chat-flow]')
    ?? document.querySelector('[data-chat-flow]')
  if (node === null && !mountMissed) {
    mountMissed = true
    noteClientError('activity row', new Error('[data-chat-flow] not found'))
  }
  return node
}

function useRunningHost(active) {
  const [host, setHost] = useState(null)
  useEffect(() => {
    if (!active) { setHost(null); return undefined }
    let frame = 0
    const find = () => {
      frame = 0
      setHost(prev => {
        const node = findHost()
        return prev === node ? prev : node
      })
    }
    const observer = new MutationObserver(() => { if (!frame) frame = requestAnimationFrame(find) })
    observer.observe(document.querySelector('[data-conversation-scroll]') ?? document.body, { childList: true, subtree: true })
    find()
    return () => { cancelAnimationFrame(frame); observer.disconnect() }
  }, [active])
  return host
}

// New rows slide in. The first paint of a transcript, history
// loaded above, and bulk loads arrive without motion.
function useRowEntrances(replacing) {
  const check = useRef(replacing)
  check.current = replacing
  useEffect(() => {
    const seen = new WeakSet()
    const started = Date.now()
    let column = null
    let frame = 0
    const settle = (event) => {
      if (event.target !== event.currentTarget || !/^bt-row/.test(event.animationName)) return
      delete event.currentTarget.dataset.btEnter
      event.currentTarget.removeEventListener('animationend', settle)
    }
    const scan = () => {
      frame = 0
      const next = document.querySelector('[data-chat-flow]')
      if (next !== column) {
        observer.disconnect()
        column = next
        if (column) observer.observe(column, { childList: true, subtree: true })
      }
      if (!column) return
      const items = [...column.querySelectorAll(':scope > [data-chat-flow-key]')]
      let last = -1
      items.forEach((item, index) => { if (seen.has(item)) last = index })
      if (reducedEffects()) return
      const fresh = items.filter(item => !seen.has(item) && item.offsetHeight > 0)
      for (const item of fresh) seen.add(item)
      if (last < 0 || Date.now() - started < 800 || fresh.length > 3) return
      for (const item of fresh) {
        if (items.indexOf(item) < last) continue
        const reply = [undefined, 'assistant-step', 'tool-call'].includes(item.dataset.chatFlowKind)
        item.dataset.btEnter = reply && check.current() ? 'after-collapse' : 'new'
        item.addEventListener('animationend', settle)
      }
    }
    const observer = new MutationObserver(() => { if (!frame) frame = requestAnimationFrame(scan) })
    scan()
    return () => { cancelAnimationFrame(frame); observer.disconnect() }
  }, [])
}

export function ActivityIndicator({ sessionId, useRoster, useSessionStatus, useLive, useSession, useWork, actions, terminalActive, openTerminal }) {
  const roster = useRoster(value => value)
  const running = useSessionStatus(map => map.get(sessionId)?.running === true)
  const turnAt = useWork?.(work => work.turns?.[sessionId])
  const delegated = useWork?.(work => work.delegated?.[sessionId])
  // Until the host reports the turn's start, the clock counts from when this window
  // saw the run begin.
  const runAt = useRef(0)
  if (!running) runAt.current = 0
  else if (runAt.current === 0) runAt.current = Date.now()
  const liveKey = useLive(state => JSON.stringify(state[sessionId] ?? {}))
  const steeredAt = useWork?.(work => work.steered?.[sessionId])
  const pendingInput = useSession(snapshot => freshInputAt(snapshot?.pendingSubmissions, steeredAt))
  const bot = roster.byId[sessionId]
  const room = roster.roomsById[sessionId]
  // No turn runs, but the part works in the background, as the session lists and the
  // sidebar say (bot-sessions.js). DSH's own status covers a running turn; this is what
  // only the host knows.
  const background = useWork?.(work => !running && worksInBackground(roster, work.turns, sessionId)) === true
  const tasksKey = useWork?.(work => JSON.stringify(work.background?.[sessionId] ?? [])) ?? '[]'
  const tasks = useMemo(() => backgroundTasks({ background: { [sessionId]: JSON.parse(tasksKey) } }, sessionId), [tasksKey, sessionId])
  // The one switch the row names: a working-folder move jumps the chat to a fresh
  // part while a turn is not running, so without it the conversation just empties.
  const moveAt = useWork?.((work) => {
    const entry = bot !== undefined ? work.bots?.[bot.id]
      : room !== undefined ? work.rooms?.[room.id]?.find(item => item.self === true) : undefined
    return entry?.switching === true && entry.folder === true && entry.roomId === undefined ? entry.since : 0
  }) ?? 0
  const entries = useMemo(() => Object.values(JSON.parse(liveKey)), [liveKey])
  const streaming = entries.some(entry => entry.text)
  const tools = entries.filter(entry => !entry.text).sort((a, b) => a.at - b.at)
  // Group chats show who is typing on their own while members speak.
  const relaying = tools.some(entry => entry.relay)
  const waitingForTerminal = running && terminalActive
  const visible = !waitingForTerminal && (moveAt !== 0 || background || rowVisible({ running, streaming, tools, relaying, bot, room }))
  const tool = tools.at(-1)
  const inputRef = useRef(0)
  // A steer keeps the run going, so nothing else resets the row: fresh input is
  // the newest activity, and the phrase and the clock restart from the send.
  const inputAt = Math.max(inputRef.current, pendingInput)
  inputRef.current = inputAt
  const want = !visible ? null
    : moveAt !== 0 ? { key: 'move', label: t('Switching working folder'), state: 'thinking' }
      : background ? { key: 'background', label: t('Working in the background'), state: 'working' }
      : inputAt > (tool?.at ?? 0)
        ? { key: `input:${inputAt}`, pool: PHRASES.thinking, state: 'thinking' }
        : tool ? { key: tool.label ? `tool:${tool.label}` : 'working', label: tool.label, pool: PHRASES.working, state: tool.state ?? 'working' }
          : { key: 'thinking', pool: PHRASES.thinking, state: 'thinking' }
  const [shown, setShown] = useState(null)
  const wantKey = want?.key ?? null
  const markState = useRef('thinking')
  if (want) markState.current = want.state
  useEffect(() => {
    if (wantKey === null || shown?.key === wantKey) return undefined
    const make = () => setShown({ key: wantKey, text: want.label ?? drawPhrase(want.pool), at: Date.now() })
    const wait = shown ? shown.at + PHRASE_HOLD_MS - Date.now() : 0
    if (wait <= 0) { make(); return undefined }
    const timer = setTimeout(make, wait)
    return () => clearTimeout(timer)
  }, [wantKey, shown])
  const [phase, setPhase] = useState(null)
  const endedAt = useRef(0)
  const shift = useRef(null)
  const leaving = useRef(false)
  leaving.current = phase !== null && !visible
  useEffect(() => {
    if (visible) { setPhase('in'); return undefined }
    setPhase(current => (current === 'in' ? 'out' : current))
    const timer = setTimeout(() => {
      shift.current = document.querySelector('[data-conversation-scroll]')?.scrollTop ?? null
      setPhase(current => (current === 'out' ? null : current))
    }, reducedMotion() ? 0 : 140)
    return () => clearTimeout(timer)
  }, [visible])
  // Removing the row at a pinned tail moves the transcript down; a tail
  // shift eases that collapse instead of jumping.
  useLayoutEffect(() => {
    if (phase !== null) return
    endedAt.current = Date.now()
    setShown(null)
    const before = shift.current
    shift.current = null
    const scroller = document.querySelector('[data-conversation-scroll]')
    if (before === null || !scroller || reducedMotion()) return
    const delta = before - scroller.scrollTop
    if (delta > 0) scroller.querySelector('[data-chat-flow]')?.animate([{ transform: `translateY(${-delta}px)` }, { transform: 'none' }], { duration: 140, easing: 'cubic-bezier(.23,1,.32,1)' })
  }, [phase])
  // Cancelled tools never report a result, so their notes end with the run.
  useEffect(() => { if (!running) actions.clearLive(sessionId) }, [running, sessionId])
  // Only rows that take the activity row's place grow out of it.
  useRowEntrances(() => leaving.current || Date.now() - endedAt.current < 300)
  const host = useRunningHost(running || background || moveAt !== 0 || !!delegated)
  if (host && waitingForTerminal) return createPortal(h('div', { className: 'bt-terminal-wait' },
    h('span', { role: 'status' }, '消息正在等待。将原生终端交还聊天后继续执行。'),
    h('button', { type: 'button', className: 'bt-soft bt-soft-sm', onClick: openTerminal }, '打开终端并交还')), host)
  if (host && delegated) {
    const { activity, detail, milestone } = delegatedProgressLabels(delegated, t, messageClock)
    return createPortal(h('div', { className: 'bt-delegated-progress' },
      h('div', { role: 'status' }, h('strong', null, activity), milestone ? h('span', null, milestone) : null,
        h('small', null, detail)),
      !roster.readOnly && delegated.canInspect && h(DelegatedToolsButton, { actions, botId: bot?.id, sessionId, turn: delegated.turn })), host)
  }
  if (!host || phase === null || !shown) return null
  const inBackground = shown.key === 'background'
  // With no turn running the row names the work; beside a turn it counts it.
  const summary = inBackground ? backgroundSummary(tasks, t) : t('{count} background tasks', { count: tasks.length })
  const listed = bot !== undefined && tasks.length > 0 && shown.key !== 'move'
  // The row is decoration beside DSH's own running status, until it holds a control.
  return createPortal(h('div', { className: 'bt-typing', 'data-exiting': phase === 'out' ? '' : undefined, 'aria-hidden': listed ? undefined : true },
    bot ? h(BotMark, { bot, size: 28, state: markState.current, live: true, pokeable: true }) : h(RoomAvatar, { room, roster, size: 28 }),
    h('span', { className: 'bt-typing-text' },
      h('span', { key: `${shown.key}:${shown.at}`, className: 'bt-typing-label' }, h(Shimmer, null, `${shown.text}…`)),
      // Background work has no turn to time; the row says what comes of it instead,
      // or what the work is once the host lists it.
      inBackground ? (listed ? null : h('span', { className: 'bt-typing-time' }, t('Replies when done')))
        : h(Elapsed, { at: moveAt !== 0 ? moveAt : Math.max(turnAt ?? runAt.current, inputAt), className: 'bt-typing-time' }),
      listed && h('button', {
        type: 'button', className: 'bt-typing-tasks', 'aria-haspopup': 'dialog', 'data-gb-background-open': sessionId,
        title: t('View background tasks'), 'aria-label': `${t('View background tasks')}: ${summary}`,
        onClick: () => actions.openBackgroundTasks?.({ sessionId, botId: bot.id }),
      }, h('span', null, summary), h(ChevronRightIcon)))), host)
}
