// Modified for Godbot. See THIRD_PARTY_NOTICES.
import { createElement as h, Fragment, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { currentPart, latestMemoryChange } from './text.js'
import { ArrowUpIcon, CloseIcon, ArrowDownIcon, GaugeIcon, GoalIcon, MemoryIcon, SearchIcon } from './icons.js'
import { botState, BotAvatar, RoomAvatar } from './mark.js'
import { AgentBadge } from './agent-badge.js'
import { Caret, modelOf, servedOf, useEfforts } from './model-menu.js'
import { SpeedMark, effortName, speedOf } from './model-options.js'
import { isLocalRoute, routeOf } from './agent-routes.js'
import { ActivityIndicator } from './activity-row.js'
import { clockLabel, openingTurn, unseenSince } from './cells.js'
import { GoalIsland, goalView } from './goal.js'
import { NewSessionButton } from './new-session.js'
import { FailoverActivity } from './bot-failover.js'
import { SessionAgentRoute } from './agent-routing.js'
import { SessionMenu } from './session-menu.js'
import { CopyIdButton } from './copy-id.js'
import { conversationOfPart, conversationTitle, documentTitle, worksInBackground } from './bot-sessions.js'
import { GodbotModal } from '../modal.js'
import { nativeTabs } from '../native-agent-target.js'
import { viewBottom } from './motion.js'
import { t } from './i18n.js'
import { usesConversationLayout } from './themes.js'

// -------------------------------------------------------------------------
// Conversation header

// The pill's tail: a → that springs in on hover, flipping to ← while details are open.
const GoArrow = () => h('svg', { width: 14, height: 14, viewBox: '-12 -12 24 24', fill: 'none', stroke: 'currentColor', strokeWidth: 2.2, strokeLinecap: 'round', strokeLinejoin: 'round', 'aria-hidden': true }, h('path', { d: 'M-7 0H7M2 -5L7 0L2 5' }))

// How long the pill says "Memory updated" after the change reaches this window.
const MEMORY_NOTICE_MS = 3_200
const noNews = select => select({})

// True while the latest memory change of the Bots in this conversation is news.
function useMemoryNotice(ids, useMemoryNews) {
  const seen = useMemoryNews(map => Math.max(0, ...ids.map(id => map?.[id]?.seen ?? 0)))
  const [shown, setShown] = useState(false)
  useEffect(() => {
    const left = seen + MEMORY_NOTICE_MS - Date.now()
    setShown(seen > 0 && left > 0)
    if (seen === 0 || left <= 0) return undefined
    const timer = setTimeout(() => setShown(false), left)
    return () => clearTimeout(timer)
  }, [seen])
  return shown
}

// The notice the pill stretches to show. Its width is measured, so the pill's spring
// runs between two real widths.
function MemoryNotice({ shown }) {
  const inner = useRef(null)
  const [width, setWidth] = useState(0)
  const label = t('Memory updated')
  useLayoutEffect(() => { if (shown) setWidth(inner.current?.scrollWidth ?? 0) }, [label, shown])
  return h('span', { className: 'bt-pill-mem', 'aria-hidden': true, style: { '--bt-mem-w': `${width}px` } },
    h('span', { className: 'bt-pill-mem-in', ref: inner }, h('span', { className: 'bt-pill-mem-ico' }, h(MemoryIcon)), label))
}

function BotHeaderModel({ bot, roster, actions, sessionId }) {
  const ref = bot.appliedModel ?? bot.model
  const model = modelOf({ model: ref }, roster)
  const local = isLocalRoute(ref)
  const served = servedOf(roster, ref)
  const reasoning = useEfforts(served, local ? undefined : ref, actions)
  const effort = (bot.appliedModel ? bot.appliedEffort : bot.effort) ?? reasoning?.defaultEffort
  const level = effortName(reasoning?.efforts?.find(item => item.id === effort)) ?? effort ?? t('Default')
  // A faster speed shows as bolts after the level; standard shows nothing.
  const speed = speedOf(served?.options, bot.modelOptions)
  const fast = speed !== undefined && speed.bolts > 0
  const name = model && local && ref.endsWith('/default') ? model.provider + ' · ' + t('CLI default') : model?.name
  const label = name
    ? [t('Model: {model}', { model: name }), t('Thinking level'), level, ...(fast ? [t('Speed: {speed}', { speed: speed.name })] : [])].join(' · ')
    : t('Choose a model')
  if (!model && roster.readOnly) return null
  return h(roster.readOnly ? 'span' : 'button', {
    className: 'gb-bot-model', 'data-gb-bot-model': '', title: label,
    ...(roster.readOnly ? {} : { type: 'button', 'aria-label': label, onClick: () => actions.showDetails(sessionId) }),
  },
  h('span', { className: 'gb-bot-model-copy' },
    h('span', { className: 'gb-bot-model-name' }, name ?? label),
    model ? h('span', { className: 'gb-bot-model-effort' }, level, fast ? h(SpeedMark, { speed }) : null) : null),
  !roster.readOnly && h(Caret))
}

// This Bot's own local agent usage. Every agent's stays in Settings → Local agents.
function BotUsageButton({ bot, actions }) {
  const [open, setOpen] = useState(false)
  const label = t('{name}\'s local agent usage', { name: bot.name })
  return h(Fragment, null,
    h('button', {
      type: 'button', className: 'bt-icon-btn gb-usage-button', title: label,
      'aria-label': label, 'aria-haspopup': 'dialog', 'aria-expanded': open, onClick: () => setOpen(true),
    }, h(GaugeIcon)),
    open ? createPortal(h(GodbotModal, {
      title: label, close: () => setOpen(false), closeLabel: t('Close'), dismissOnBackdrop: true,
    }, actions.godbot.botAgentUsage({ botId: bot.id, openAll: () => {
      setOpen(false)
      actions.openSettings('local-agents', 'usage')
    } })), document.body) : null)
}

export function HeaderPill({ sessionId, useRoster, useSessions, useSessionStatus, useSession, useActivity, useMemoryNews, useTurnClock, useUi, useLive, useWork, useStore, useConversationViews, selectView, actions, useComputer }) {
  const roster = useRoster(value => value)
  const selectedView = useStore?.(state => state.view)
  const away = useConversationViews?.(views => views.some(view => view.id === selectedView && view.id !== 'chat')) === true
    && typeof selectView === 'function'
  const title = useSessions((list) => {
    const row = list.byId[sessionId]
    return row?.blank === true ? '' : (row?.displayTitle ?? row?.title ?? '')
  })
  const firstTurns = useSessions((list) => {
    const outline = list.projectionsBySession?.[sessionId]?.values?.turnOutline ?? list.byId[sessionId]?.projectionValues?.turnOutline
    return Array.isArray(outline) ? outline.slice(0, 8).map(entry => entry.turn).join(',') : ''
  })
  const hiddenTurns = roster.exchangeTurns?.[sessionId]
  const visit = useUi(state => state.visits?.[sessionId])
  // The opening separator has no turn before it, so the transcript column draws it,
  // unless the opening is unread: then the first trigger draws it under the divider.
  const opening = useTurnClock((state) => {
    const first = openingTurn(state[sessionId], firstTurns, hiddenTurns)
    return first && !unseenSince(visit, first.start) ? clockLabel(first.start) : ''
  })
  useEffect(() => {
    if (opening) document.body.style.setProperty('--bt-first-sep', JSON.stringify(opening))
    else document.body.style.removeProperty('--bt-first-sep')
    return () => document.body.style.removeProperty('--bt-first-sep')
  }, [opening])
  const running = useSessionStatus(map => map.get(sessionId)?.running === true)
  // A part whose turn ended while work it started goes on by itself still works.
  const background = useWork?.(work => worksInBackground(roster, work.turns, sessionId)) === true
  const owner = roster.byId[sessionId]?.id ?? sessionId
  const doing = useActivity(map => map[owner])
  const bot = roster.byId[sessionId]
  const room = roster.roomsById[sessionId]
  const conversation = usesConversationLayout(roster, sessionId)
  useLayoutEffect(() => {
    document.body.toggleAttribute('data-gb-conversation', conversation)
    return () => document.body.removeAttribute('data-gb-conversation')
  }, [conversation])
  const terminalActive = actions.godbot.useNativeTerminalActive(bot, sessionId, roster, running)
  const failover = bot?.failoverHistory?.find(row => row.sessionId === sessionId)
  const route = roster.agentRoutes?.[sessionId]
  const autoRoute = roster.agentRoutingAvailable && bot?.agentRouting?.mode === 'auto'
  const engine = autoRoute ? routeOf(route?.model) : bot?.engine
  const goal = room?.goal
  // Goal panels are keyed by the group, never by its current Session: `composeGoal` and
  // `toggleGoal` store `room.id`, and a group's Session moves to a fresh part when its
  // folder changes, so the two differ for every group whose folder was changed.
  const goalCompose = useUi(state => room !== undefined && state.goalCompose === room.id)
  const goalOpen = useUi(state => room !== undefined && state.goalOpen === room.id)
  // The island's live faces: who is at work in this group right now. Non-group
  // chats subscribe to a constant so their header does not redraw on work.
  const roomWorkKey = useWork?.(work => (room ? JSON.stringify(work.rooms?.[sessionId] ?? []) : '')) ?? '[]'
  const roomWork = room ? JSON.parse(roomWorkKey || '[]') : []
  const view = goal ? goalView(goal, { roster, roomWork }) : null
  const goalShown = room !== undefined && !away && goal !== undefined
  const showGoal = room !== undefined && !away && (goal !== undefined || goalCompose)
  const detailsOpen = useUi(state => state.details === sessionId)
  const name = bot?.name ?? room?.name ?? ''
  const conversationTitleValue = useMemo(
    () => conversationTitle(sessionId, { bot, room, roster, title }),
    [sessionId, bot, room, roster, title],
  )
  const docTitle = useMemo(
    () => documentTitle({
      ready: roster?.ready, showGoal, goalTitle: view?.title, conversationTitle: conversationTitleValue, name, title,
    }),
    [roster?.ready, showGoal, view?.title, conversationTitleValue, name, title],
  )
  useEffect(() => {
    if (!docTitle) return undefined
    const prev = document.title
    document.title = docTitle
    return () => { document.title = prev }
  }, [docTitle])
  const useNews = useMemoryNews ?? noNews
  const memoryIds = bot ? [bot.id] : room ? [room.id, ...room.members] : []
  const notice = useMemoryNotice(memoryIds, useNews)
  // While the notice shows, the pill opens the memory that changed: a Bot's, or the group's.
  const changed = useNews(map => latestMemoryChange(map, memoryIds))
  // The composer placeholder is not localizable per Session, so CSS reads it from here.
  useEffect(() => {
    document.body.style.setProperty('--bt-placeholder', JSON.stringify(name ? t('Message {name}', { name }) : t('Message')))
  }, [name, t('Message')])
  // The unread label under a pending steering bubble reads its text from here.
  useEffect(() => {
    document.body.style.setProperty('--bt-steer-unread', JSON.stringify(t('Not read yet')))
  }, [t('Not read yet')])
  useEffect(() => {
    actions.beginVisit(sessionId)
    return () => actions.endVisit(sessionId)
  }, [sessionId])
  // Group chats have no voice mode, so the composer CSS needs to know the Session kind.
  useEffect(() => {
    if (room) document.body.dataset.btRoom = ''
    else delete document.body.dataset.btRoom
    return () => { delete document.body.dataset.btRoom }
  }, [Boolean(room)])
  const memoryNotice = !away && notice && changed !== null && roster.memory !== false
  // The goal island pads the transcript so its pod does not cover the first message.
  useEffect(() => {
    if (showGoal) document.body.dataset.btGoal = ''
    else delete document.body.dataset.btGoal
    return () => { delete document.body.dataset.btGoal }
  }, [showGoal])
  const pill = h('button', {
    type: 'button', className: 'bt-pill', 'aria-expanded': away ? undefined : detailsOpen, 'data-memory': memoryNotice ? 'updated' : undefined,
    'aria-label': away ? t('Back to chat') : memoryNotice ? t('Memory updated. Open {name}\'s memory', { name: roster.byId[changed]?.name ?? name }) : t('View conversation details'),
    title: away ? name : undefined,
    onClick: () => (away ? selectView('chat') : memoryNotice ? actions.openMemory(changed) : actions.toggleDetails(sessionId)),
  },
    bot ? h(BotAvatar, { bot, size: 24, state: botState(running || background, doing, roster.questions?.[currentPart(bot)] !== undefined), badge: false })
      : room ? h(RoomAvatar, { room, roster, size: 24 }) : null,
    goalShown
      ? h('span', { className: 'bt-pill-swap' },
        h('span', { className: 'bt-pill-goal' }, h('span', { className: 'bt-pill-ico', 'aria-hidden': true }, h(GoalIcon)), h('span', { className: 'bt-pill-title' }, view.title)),
        h('span', { className: 'bt-pill-name' }, name))
      : h('span', { className: 'bt-pill-name' }, away ? t('Back to chat') : bot?.name ?? room?.name ?? (title || t('New chat')), !away && engine ? h(AgentBadge, { engine }) : null),
    goalShown && view?.number !== undefined ? h('span', { className: 'bt-pill-count' }, `${view.number}/${view.count}`) : null,
    h(MemoryNotice, { shown: memoryNotice }),
    h('span', { className: 'bt-pill-go', 'aria-hidden': true }, h(GoArrow)))
  const search = room !== undefined && !away
    ? h('button', {
      type: 'button', className: 'bt-icon-btn bt-head-search', 'aria-label': t('Search this group'), title: t('Search this group'),
      onClick: () => actions.openGroupSearch(room.id),
    }, h(SearchIcon))
    : null
  // Godbot: who this is, its model and the conversation tools share one bar at the
  // top-right, so the transcript's leading edge stays clear. A goal keeps its island.
  return h('div', { className: 'bt-head' },
    showGoal
      ? h(Fragment, null, h(GoalIsland, { room, goal, view, open: goalOpen, composing: goalCompose, roomWork, roster, actions, pill }), search)
      : h('div', { className: 'gb-chat-bar' },
        h('div', { className: 'gb-chat-heading' }, pill,
          !away && bot && (autoRoute || route?.status === 'needs-recovery')
            ? h(SessionAgentRoute, { key: sessionId, bot, route, roster, actions, sessionId, running })
            : !away && bot && currentPart(bot) === sessionId
            ? h(BotHeaderModel, { key: bot.appliedModel ?? bot.model, bot, roster, actions, sessionId })
            : null,
          !away && failover ? h(FailoverActivity, { row: failover, roster, actions }) : null),
        // The open conversation's ID, to copy when reporting a problem with it. A Bot's
        // conversation keeps its first part's ID when Godbot moves it on to a fresh part.
        !away && roster?.ready !== false
          ? h('div', { className: 'gb-chat-title', title: conversationTitleValue || undefined },
            conversationTitleValue ? h('span', { className: 'gb-chat-title-text' }, conversationTitleValue) : null,
            h(CopyIdButton, { id: (bot && conversationOfPart(bot, sessionId)?.id) ?? sessionId }))
          : null,
        !away && h('div', { className: 'gb-chat-tools' },
          // Start a fresh conversation with this Bot.
          bot && currentPart(bot) === sessionId
            ? h(NewSessionButton, { key: 'new-session', bot, roster, actions, sessionId, variant: 'bar' })
            : null,
          // Its other sessions, as a list to switch to.
          bot && currentPart(bot) === sessionId
            ? h(SessionMenu, { key: 'sessions', bot, roster, actions, useSessions, useWork })
            : null,
          search,
          actions.godbot?.computerButton ? actions.godbot.computerButton(bot, sessionId, roster, actions, useComputer) : null,
          actions.godbot.browserButton(bot, sessionId, roster),
          actions.godbot.nativeButton(bot, sessionId, roster, actions, terminalActive),
          // Only a Bot on a local agent has local agent usage of its own.
          engine && !roster.readOnly ? h(BotUsageButton, { key: sessionId, bot, actions }) : null)),
    h('span', { className: 'bt-sr', role: 'status' }, memoryNotice ? t('Memory updated') : ''),
    h(NewMessagePills, { key: sessionId, sessionId, useSessions, useUi, useTurnClock }),
    h(ActivityIndicator, { key: `activity:${sessionId}`, sessionId, useRoster, useSessionStatus, useSession, useLive, useWork, actions,
      terminalActive, openTerminal: () => actions.showDetails(sessionId, nativeTabs.terminal) }))
}

// New-message pills. "N new messages ↓" takes Back to bottom's place when
// replies land while the user is scrolled up; "N new messages ↑" points at an unread
// divider above the viewport until it has been seen. The shell shows Back to bottom
// only while unpinned, so its presence is the pinned signal.
function useTranscriptView() {
  const [view, setView] = useState(null)
  useEffect(() => {
    let frame = 0
    let watched = null
    const observer = new MutationObserver(() => schedule())
    const measure = () => {
      frame = 0
      const scroller = document.querySelector('[data-conversation-scroll]')
      if (scroller !== watched) {
        observer.disconnect()
        watched = scroller
        if (scroller) observer.observe(scroller, { childList: true, subtree: true })
      }
      if (!scroller) { setView(null); return }
      const box = scroller.getBoundingClientRect()
      const headerBottom = document.querySelector('header[class*="_header"]')?.getBoundingClientRect().bottom ?? box.top + 50
      const sep = scroller.querySelector('.bt-new-sep')
      let divider = null
      if (sep) {
        const at = sep.getBoundingClientRect()
        divider = at.bottom <= headerBottom ? 'above' : at.top >= box.bottom ? 'below' : 'in-view'
      }
      const composer = parseFloat(getComputedStyle(scroller).getPropertyValue('--dsh-composer-height')) || 152
      const next = {
        unpinned: scroller.querySelector('[class*="_toBottomSlot"]>button') !== null,
        divider,
        center: Math.round(box.left + box.width / 2),
        top: Math.round(headerBottom + 8),
        bottom: Math.round(viewBottom() - box.bottom + composer + 8),
      }
      setView(prev => (prev && Object.keys(next).every(key => prev[key] === next[key]) ? prev : next))
    }
    const schedule = () => { if (!frame) frame = requestAnimationFrame(measure) }
    document.addEventListener('scroll', schedule, true)
    window.addEventListener('resize', schedule)
    window.visualViewport?.addEventListener('resize', schedule)
    window.visualViewport?.addEventListener('scroll', schedule)
    schedule()
    return () => {
      cancelAnimationFrame(frame)
      observer.disconnect()
      document.removeEventListener('scroll', schedule, true)
      window.removeEventListener('resize', schedule)
      window.visualViewport?.removeEventListener('resize', schedule)
      window.visualViewport?.removeEventListener('scroll', schedule)
    }
  }, [])
  return view
}

function NewMessagePills({ sessionId, useSessions, useUi, useTurnClock }) {
  const replies = useSessions((list) => {
    const outline = list.projectionsBySession?.[sessionId]?.values?.turnOutline ?? list.byId[sessionId]?.projectionValues?.turnOutline
    return Array.isArray(outline) ? outline.reduce((count, entry) => count + (entry.response ? 1 : 0), 0) : 0
  })
  const visit = useUi(state => state.visits?.[sessionId])
  const unread = useTurnClock((state) => {
    if (typeof visit?.seen !== 'number') return 0
    let count = 0
    for (const entry of Object.values(state[sessionId] ?? {})) {
      if (entry.first !== undefined && entry.first > visit.seen && entry.first <= visit.entered) count += 1
    }
    return count
  })
  const view = useTranscriptView()
  const unpinned = view?.unpinned === true
  const [release, setRelease] = useState({ base: null, dismissed: false })
  const [above, setAbove] = useState({ seen: false, dismissed: false })
  useEffect(() => { setRelease({ base: unpinned ? replies : null, dismissed: false }) }, [unpinned])
  useEffect(() => { if (view?.divider === 'in-view') setAbove(state => (state.seen ? state : { ...state, seen: true })) }, [view?.divider])
  const fresh = release.base === null ? 0 : replies - release.base
  const showDown = unpinned && fresh > 0 && !release.dismissed
  const showUp = view?.divider === 'above' && !above.seen && !above.dismissed
  useEffect(() => {
    const scroller = document.querySelector('[data-conversation-scroll]')
    if (!scroller) return undefined
    scroller.toggleAttribute('data-bt-news', showDown)
    return () => scroller.removeAttribute('data-bt-news')
  }, [showDown])
  if (!view || (!showDown && !showUp)) return null
  const label = count => (count === 1 ? t('1 new message') : count > 0 ? t('{count} new messages', { count }) : t('New messages'))
  const pill = (direction, count, style, onJump, onDismiss) => h('div', { className: 'bt-news', 'data-direction': direction, style },
    h('button', { type: 'button', className: 'bt-news-jump', onClick: onJump },
      h('span', { className: 'bt-news-ico' }, h(direction === 'up' ? ArrowUpIcon : ArrowDownIcon)), label(count)),
    h('button', {
      type: 'button', className: 'bt-news-x', 'aria-label': t('Dismiss new messages'),
      onClick: (event) => { event.stopPropagation(); onDismiss() },
    }, h(CloseIcon)))
  const toLatest = () => {
    const scroller = document.querySelector('[data-conversation-scroll]')
    const back = scroller?.querySelector('[class*="_toBottomSlot"]>button')
    if (back) back.click()
    else scroller?.scrollTo({ top: scroller.scrollHeight, behavior: 'smooth' })
  }
  const toDivider = () => document.querySelector('[data-conversation-scroll] .bt-new-sep')?.scrollIntoView({ block: 'center', behavior: 'smooth' })
  return createPortal(h(Fragment, null,
    showUp ? pill('up', unread, { left: view.center, top: view.top }, toDivider, () => setAbove(state => ({ ...state, dismissed: true }))) : null,
    showDown ? pill('down', fresh, { left: view.center, bottom: view.bottom }, toLatest, () => setRelease(state => ({ ...state, dismissed: true }))) : null),
  document.body)
}
