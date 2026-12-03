import { createElement as h, Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { ChatRows, DelegatedToolsButton, PartStart, ThinkingRow } from '../../../src/client/team-ui/cells.js'
import { MemberDock } from '../../../src/client/team-ui/member-status.js'
import { conversationOfPart } from '../../../src/client/team-ui/bot-sessions.js'
import { FailureCell } from '../../../src/client/team-ui/turn-error.js'
import { ExecutionProcess, ExecutionRows, useExecutionTools } from '../../../src/client/execution-history.js'
import { ChevronDownIcon, ChevronRightIcon } from '../../../src/client/team-ui/icons.js'
import { hostText, mdLabels, t } from '../../../src/client/team-ui/i18n.js'
import { clockLabel, elapsedLabel, messageClock } from '../../../src/client/team-ui/text.js'
import { layoutOf, thinkingShown, usesConversationLayout } from '../../../src/client/team-ui/themes.js'
import { MarkdownText } from '../shims/dsh-primitives.js'
import { callTeam } from '../transport/http-client.js'
import {
  paginateRequestFor,
  resolveSessionTarget,
  splitRenderSegments,
} from './session-helpers.js'
import { ComposerSeat, ReadOnlyComposer, WritableComposer } from './Composer.js'
import { composerMode, composerTarget, createDraftStore, isRunning } from './composer-model.js'
import { createLiveSession } from './live-session.js'
import { RoomRows } from './room-rows.js'

export { paginateRequestFor, resolveSessionTarget, splitRenderSegments }

const STICK_PX = 64
// Drafts live as long as the window: switching chats keeps each one's words and photos.
const drafts = createDraftStore()
const NO_WORK = Object.freeze({ bots: {}, rooms: {}, approvals: [], turns: {} })

function statusLabel(item) {
  switch (item.status) {
    case 'stopped': return t('Stopped')
    case 'failed': return item.code ? `${t('Failed')} (${item.code})` : t('Failed')
    case 'interrupted':
      if (item.cause === 'update-restart') {
        if (item.restart?.phase === 'resumed') return t('Interrupted by restart · Resumed in turn {turn}', { turn: item.restart.turn })
        if (item.restart?.phase === 'retry') return t('Interrupted by restart · Needs retry')
        return t('Interrupted by restart')
      }
      if (item.cause === 'steered') return t('Interrupted to steer')
      if (item.cause === 'output-limit') return t('Stopped at output limit')
      return t('Interrupted')
    default:
      return item.status || t('Settled')
  }
}

function TurnOutcome({ item, client, botId, sessionId }) {
  const [open, setOpen] = useState(false)
  const outcome = item.status === 'interrupted' || item.status === 'stopped'
  const attempt = outcome && item.status === 'interrupted' && botId &&
    (item.restart || ['LOCAL_AGENT_INTERRUPTED', 'LOCAL_AGENT_EXIT'].includes(item.code))
  const label = item.status === 'stopped' ? t('Turn stopped') : t('Turn interrupted')
  const detail = outcome && (item.cause === 'steered' || item.cause === 'output-limit' || item.cause === 'update-restart')
    ? statusLabel(item) : null
  return h(Fragment, null,
    h('div', { className: outcome ? 'gb-turn-outcome' : 'gb-sv-turnstatus',
      'data-status': item.status, 'data-outcome': item.status, role: 'status' },
    h('span', { className: outcome ? 'gb-turn-outcome-label' : 'gb-sv-turnstatus-label' }, outcome ? label : statusLabel(item)),
    detail ? h('span', null, detail) : null,
    Number.isFinite(item.time) ? h('span', { className: 'gb-sv-turnstatus-time', title: clockLabel(item.time) }, messageClock(item.time)) : null),
    attempt ? h('details', { className: 'gb-turn-attempt', onToggle: event => setOpen(event.currentTarget.open) },
      h('summary', null, t('Work before the interruption')),
      open ? h(ExecutionProcess, { client, botId, sessionId, turn: item.turn, running: false }) : null) : null)
}

function loadChatPage(req) {
  return callTeam(req.endpoint, req.endpoint === 'chat' ? { ...req.payload, turnDurations: true } : req.payload)
}

// A trace row is anchored by the chat timeline. Its lightweight receipt can
// enrich that row without changing its place among the Bot's messages.
function InlineTools({ client, items, botId, sessionId, openWork, running, privateTurn, writable, roster, actions }) {
  const turn = items[0]?.turn
  const owner = items[0]?.botId ?? botId
  const part = items[0]?.sessionId ?? sessionId
  const canProcess = Boolean(owner && part && Number.isSafeInteger(turn))
  const receipts = useExecutionTools(client, owner, part, turn, canProcess)
  const receiptById = new Map(receipts.map(receipt => [receipt.id, receipt]))
  const target = { client, botId: owner, sessionId: part, turn, openWorkItem: openWork, scope: writable ? 'inline' : undefined }
  const groups = []
  for (const item of items) {
    const source = { type: 'tool', id: item.toolId, name: item.name, text: item.text, status: item.status, workItemId: item.workItemId }
    const receipt = receiptById.get(item.toolId)
    const event = receipt ? { ...source, ...receipt } : source
    const peer = item.botTarget?.replace(/^@/, '')
    const other = peer && actions?.openExchange && (roster.byId[peer]
      ?? roster.bots.find(bot => bot.name.toLowerCase() === peer.toLowerCase()))
    if (other) {
      groups.push({ message: { kind: 'event', role: event.status === 'failed' ? 'message-failed' : 'messaged', botId: other.id } })
    } else if (event.workItemId) groups.push({ work: event })
    else if (groups.at(-1)?.events) groups.at(-1).events.push(event)
    else groups.push({ events: [event] })
  }
  return h(Fragment, null, groups.map((group, index) => group.message
    ? h(ChatRows, { key: `exchange-${index}`, items: [group.message], sessionId: owner, roster, actions })
    : group.work
    ? h(ExecutionRows, { key: group.work.id ?? index, events: [group.work], target, running })
    : h(InlineToolCluster, { key: group.events[0].id ?? index, events: group.events, target, running, canProcess: canProcess && !privateTurn })))
}

function InlineToolCluster({ events, target, running, canProcess }) {
  const grouped = events.length > 1
  const [open, setOpen] = useState(false)
  const expanded = !grouped || open
  const [showProcess, setShowProcess] = useState(false)
  const active = running ? events.filter(event => event.status === 'running' || event.status === 'pending').length : 0

  return h('div', { className: 'gb-execution-inline gb-sv-toolcluster', 'data-gb-tool-count': events.length },
    grouped ? h('button', {
      type: 'button',
      className: 'gb-execution-button gb-tool-group',
      'data-gb-tool-group': '',
      'aria-expanded': expanded,
      onClick: () => setOpen(value => !value),
    },
    h(expanded ? ChevronDownIcon : ChevronRightIcon),
    h('span', null, t('{count} tool calls', { count: events.length })),
    active > 0 ? h('span', { className: 'gb-execution-meta' }, t('{count} running', { count: active })) : null) : null,
    h(ExecutionRows, { events, target, running, visible: expanded }),
    canProcess ? h('button', {
      type: 'button',
      className: 'gb-soft gb-soft-sm gb-sv-process-btn',
      'aria-expanded': showProcess,
      onClick: () => setShowProcess(value => !value),
    }, showProcess ? '收起工作过程' : '工作过程') : null,
    showProcess && canProcess ? h('div', { className: 'gb-sv-turnprocess' }, h(ExecutionProcess, { ...target, running })) : null)
}

// Inject Connection-less execution client wrapper so Inline/ExecutionProcess reuses
// our standalone RPC bridge (`godbot/dispatch` action `execution.history` -> `turn-process` / `chat-tool`).
function TurnProcessViewer({ client, botId, sessionId, turn }) {
  const [open, setOpen] = useState(false)
  if (!botId || !sessionId || !Number.isSafeInteger(turn)) return null
  return h('div', { className: 'gb-sv-turnprocess-wrap' },
    h('button', {
      type: 'button',
      className: 'gb-sv-turnprocess-toggle',
      'aria-expanded': open,
      onClick: () => setOpen(v => !v),
    }, h(open ? ChevronDownIcon : ChevronRightIcon), open ? '收起本轮工作过程' : `查看第 ${turn} 轮工作过程 (turn-process)`),
    open ? h('div', { className: 'gb-sv-turnprocess' },
      h(ExecutionProcess, { client, botId, sessionId, turn, running: false })) : null)
}

// Messages this window sent that the chat does not show yet; a queued one sits in the
// queue dock instead.
function PendingRows({ pending, sessionId, roster, actions, useUi }) {
  const rows = pending.filter(entry => entry.placement === 'transcript')
  if (rows.length === 0) return null
  return h('div', { className: 'gb-sv-pending', 'data-pending-sends': rows.length },
    h(ChatRows, {
      items: rows.map(entry => ({ kind: 'user', text: entry.text, time: entry.at, pending: true })),
      sessionId,
      roster,
      actions,
      useUi,
    }))
}

export function SessionView({ roster, activeTarget, client, actions, useUi, feed, onResetPart, rosterStore, hooks = {} }) {
  const target = useMemo(() => resolveSessionTarget(roster, activeTarget), [roster, activeTarget])
  const [items, setItems] = useState([])
  const [partStart, setPartStart] = useState(null)
  const [cursor, setCursor] = useState(null)
  const [loadingInitial, setLoadingInitial] = useState(false)
  const [loadingMore, setLoadingMore] = useState(false)
  const [error, setError] = useState('')
  // The reply a Bot is writing, from the feed's stream frames: kept after its end until
  // the chat read that holds it lands, so the words never blink out between the two.
  const [stream, setStream] = useState(null)
  // The chat read shows the step under way as far as it has spoken (live rows); the
  // stream shows only what it said since.
  const streamText = unshownStream(stream?.text ?? '', items)
  const [unpinned, setUnpinned] = useState(false)
  const workStore = hooks.workStore
  const work = useSyncExternalStore(
    workStore?.subscribe ?? noSubscribe,
    () => workStore?.getSnapshot() ?? NO_WORK,
    () => workStore?.getSnapshot() ?? NO_WORK,
  )
  const mode = composerMode(roster, target)
  const showReasoning = target?.kind === 'bot' && layoutOf(roster.prefs) === 'conversation' && thinkingShown(roster.prefs)
  const writable = mode === 'writable' && typeof hooks.useWork === 'function' && typeof hooks.useRoster === 'function'
  const writeTarget = useMemo(() => (writable ? composerTarget(target) : null), [writable, target?.kind, target?.sessionId, target?.botId, target?.roomId])
  const draftId = writeTarget?.kind === 'bot'
    ? conversationOfPart(roster.byId?.[writeTarget.botId], writeTarget.sessionId)?.id ?? writeTarget.sessionId
    : writeTarget?.roomId ?? writeTarget?.sessionId

  const scrollerRef = useRef(null)
  const topSentinelRef = useRef(null)
  const generationRef = useRef(0)
  const targetRef = useRef(target)
  targetRef.current = target
  const liveRef = useRef(null)
  const pinnedRef = useRef(true)
  const restoreScrollRef = useRef(null)

  const targetKey = target
    ? `${target.kind}:${target.botId ?? target.roomId ?? target.agentId}:${target.sessionId}`
    : ''
  const live = useMemo(() => (writeTarget ? createLiveSession(writeTarget.sessionId) : null), [writeTarget?.sessionId, writable])
  const pending = useSyncExternalStore(
    live?.store.subscribe ?? noSubscribe,
    () => live?.store.getSnapshot().pendingSubmissions ?? NO_PENDING,
    () => live?.store.getSnapshot().pendingSubmissions ?? NO_PENDING,
  )
  const running = writeTarget ? isRunning(roster, work, writeTarget) : false
  liveRef.current = live
  useEffect(() => { live?.setRunning(running) }, [live, running])
  useEffect(() => {
    if (!live) return undefined
    void live.refresh()
    return () => live.close()
  }, [live])
  useEffect(() => { if (live && items.length > 0) live.settle(items) }, [live, items])
  // A reply the chat never shows (stopped before it was saved) does not stay on screen.
  useEffect(() => {
    if (!stream?.ended) return undefined
    const timer = setTimeout(() => setStream(prev => (prev?.ended ? null : prev)), 5000)
    return () => clearTimeout(timer)
  }, [stream?.ended, stream?.attempt])

  const loadInitial = useCallback(async (silent = false) => {
    const cur = targetRef.current
    if (!cur) return
    if (cur.kind === 'agent') {
      setItems([])
      setCursor(null)
      setError('Imported DSH Agent sessions are listed in the sidebar as read-only metadata in P1.')
      setLoadingInitial(false)
      return
    }
    const gen = generationRef.current
    if (!silent) {
      setLoadingInitial(true)
      setError('')
    }
    try {
      const req = paginateRequestFor({ target: cur, cursor: null, includeDelegated: writable, showReasoning, backgroundEvents: true })
      const res = await loadChatPage(req)
      if (gen !== generationRef.current) return
      const incoming = Array.isArray(res?.items) ? res.items : []
      setItems((prev) => {
        if (silent && prev.length > 0 && incoming.length > 0) {
          const prevLast = prev.at(-1)
          const incLast = incoming.at(-1)
          if (
            prev.length >= incoming.length &&
            prevLast?.timelineId === incLast?.timelineId &&
            prevLast?.seq === incLast?.seq &&
            prevLast?.text === incLast?.text &&
            prevLast?.status === incLast?.status
          ) {
            return prev
          }
          // Preserve earlier prepended items if a tail refresh appends newer messages.
          const firstIncSeq = incoming[0]?.seq
          if (typeof firstIncSeq === 'number') {
            const older = prev.filter(it => typeof it?.seq === 'number' && it.seq < firstIncSeq)
            if (older.length > 0) return [...older, ...incoming]
          }
        }
        return incoming
      })
      const nextCursor = cur.isArchivedPart && res?.cursor && res.cursor.beforeSeq === undefined
        ? null
        : (res?.cursor ?? null)
      setCursor(nextCursor)
      setPartStart(res?.partStart ? { ...res.partStart, sessionId: cur.sessionId } : null)
      setError('')
      // A finished reply's streamed words give way to the chat once it holds them.
      setStream(prev => (prev?.ended && streamLanded(incoming, prev.text) ? null : prev))
      // A Bot's parts sort by the host's partActivity, the DSH session-list time a reply
      // does not move; only a group chat takes its last message's time from here.
      const stamped = [...incoming].reverse().find(it => typeof it?.time === 'number' && it.time > 0)?.time
      if (stamped && cur.sessionId && cur.kind !== 'bot') {
        actions.godbot?.updateSessionMeta?.(cur.sessionId, { updatedAt: stamped })
      }
      if (!silent) {
        pinnedRef.current = true
        setUnpinned(false)
      }
    } catch (err) {
      if (gen !== generationRef.current) return
      if (!silent) setError(hostText(err?.message ?? 'Could not load conversation history'))
    } finally {
      if (gen === generationRef.current && !silent) setLoadingInitial(false)
    }
  }, [actions, writable, showReasoning])

  const delegatedTurn = work.delegated?.[target?.sessionId]?.turn
  useEffect(() => {
    if (!writable || !Number.isSafeInteger(delegatedTurn)) return undefined
    let reading = false
    const timer = setInterval(async () => {
      if (reading) return
      reading = true
      try { await loadInitial(true) } finally { reading = false }
    }, 350)
    return () => clearInterval(timer)
  }, [delegatedTurn, loadInitial, targetKey, writable])

  useEffect(() => {
    generationRef.current += 1
    setItems([])
    setCursor(null)
    setStream(null)
    setError('')
    if (target) void loadInitial(false)
    return () => { generationRef.current += 1 }
  }, [targetKey])

  const loadEarlier = useCallback(async () => {
    const cur = targetRef.current
    if (!cur || !cursor || loadingMore || cur.kind === 'agent') return
    const gen = generationRef.current
    const scroller = scrollerRef.current
    if (scroller) {
      restoreScrollRef.current = { scroller, fromEnd: scroller.scrollHeight - scroller.scrollTop }
    }
    setLoadingMore(true)
    setError('')
    try {
      const req = paginateRequestFor({ target: cur, cursor, includeDelegated: writable, showReasoning, backgroundEvents: true })
      const res = await loadChatPage(req)
      if (gen !== generationRef.current) return
      const older = Array.isArray(res?.items) ? res.items : []
      setItems(prev => [...older, ...prev])
      const nextCursor = cur.isArchivedPart && res?.cursor && res.cursor.beforeSeq === undefined
        ? null
        : (res?.cursor ?? null)
      setCursor(nextCursor)
    } catch (err) {
      if (gen !== generationRef.current) return
      setError(hostText(err?.message ?? 'Couldn’t load earlier messages'))
    } finally {
      if (gen === generationRef.current) setLoadingMore(false)
    }
  }, [cursor, loadingMore, writable, showReasoning])

  useLayoutEffect(() => {
    const pending = restoreScrollRef.current
    if (pending) {
      restoreScrollRef.current = null
      pending.scroller.scrollTop = Math.max(0, pending.scroller.scrollHeight - pending.fromEnd)
      return
    }
    if (pinnedRef.current && scrollerRef.current && items.length > 0 && !loadingMore) {
      scrollerRef.current.scrollTop = scrollerRef.current.scrollHeight
    }
  }, [items, streamText, pending.length])

  // Auto-load earlier messages when the user unpins and scrolls near the top.
  useEffect(() => {
    const sentinel = topSentinelRef.current
    const root = scrollerRef.current
    if (!sentinel || !root || !cursor || loadingInitial || loadingMore || typeof IntersectionObserver !== 'function') return undefined
    const observer = new IntersectionObserver((entries) => {
      if (pinnedRef.current || root.scrollHeight <= root.clientHeight + 48 || root.scrollTop > 120) return
      if (entries.some(e => e.isIntersecting)) void loadEarlier()
    }, { root, rootMargin: '120px 0px 0px 0px' })
    observer.observe(sentinel)
    return () => observer.disconnect()
  }, [cursor, loadingInitial, loadingMore, loadEarlier])

  // Subscribe to SSE feed for live push updates on the viewed session.
  useEffect(() => {
    if (!feed) return undefined
    let refreshTimer = null
    const scheduleTailRefresh = () => {
      clearTimeout(refreshTimer)
      refreshTimer = setTimeout(() => { void loadInitial(true) }, 120)
    }
    let queueTimer = null
    const scheduleQueueRefresh = () => {
      clearTimeout(queueTimer)
      queueTimer = setTimeout(() => { void liveRef.current?.refresh() }, 150)
    }
    let seenHello = false
    const unsub = feed.subscribe(['message', 'stream', 'chat-timeline', 'room', 'hello', 'revision', 'live', 'turn-end'], (payload, topic) => {
      const cur = targetRef.current
      if (!cur) return
      if (topic === 'live') {
        scheduleQueueRefresh()
        return
      }
      if (topic === 'hello') {
        if (!seenHello) {
          seenHello = true
          return
        }
        scheduleTailRefresh()
        scheduleQueueRefresh()
        return
      }
      if (topic === 'revision') {
        scheduleTailRefresh()
        scheduleQueueRefresh()
        return
      }
      if ((topic === 'chat-timeline' || topic === 'turn-end') && payload?.sessionId === cur.sessionId) {
        scheduleTailRefresh()
        scheduleQueueRefresh()
        return
      }
      if (topic === 'room' && (payload?.roomId === cur.roomId || payload?.sessionId === cur.sessionId)) {
        scheduleTailRefresh()
        return
      }
      if (topic === 'message' && (payload?.sessionId === cur.sessionId || payload?.botId === cur.botId)) {
        if (payload?.item) {
          setStream(null)
          setItems(prev => {
            const item = payload.item
            if (item.seq != null && prev.some(existing => existing.seq === item.seq && existing.kind === item.kind)) {
              return prev
            }
            return [...prev, item]
          })
        } else {
          scheduleTailRefresh()
        }
        return
      }
      if (topic === 'stream' && payload?.sessionId === cur.sessionId) {
        const attempt = payload.attemptId ?? null
        if (payload.phase === 'start') setStream({ attempt, text: '', ended: false })
        else if (typeof payload.text === 'string') {
          setStream(prev => (prev && prev.attempt === attempt && !prev.ended
            ? { ...prev, text: prev.text + payload.text }
            : { attempt, text: payload.text, ended: false }))
        } else if (payload.phase === 'end') {
          setStream(prev => (prev && prev.text !== '' ? { ...prev, ended: true, endedAt: Date.now() } : null))
          scheduleTailRefresh()
        }
      }
    })
    return () => {
      clearTimeout(refreshTimer)
      clearTimeout(queueTimer)
      unsub()
    }
  }, [feed, loadInitial])

  const onScroll = () => {
    const el = scrollerRef.current
    if (!el) return
    const dist = el.scrollHeight - el.scrollTop - el.clientHeight
    const nearBottom = dist < STICK_PX
    pinnedRef.current = nearBottom
    setUnpinned(!nearBottom)
  }

  const scrollToBottom = () => {
    const el = scrollerRef.current
    if (!el) return
    pinnedRef.current = true
    setUnpinned(false)
    el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' })
  }

  const segments = useMemo(() => splitRenderSegments(items), [items])
  // The turns this chat holds, as the repair card's turn clock reads them: a card a
  // later turn moved past settles.
  const turnClock = useMemo(() => {
    const turns = {}
    for (const item of items) {
      if (Number.isSafeInteger(item?.turn) && item.kind !== 'turn-status') turns[item.turn] = true
    }
    const state = target ? { [target.sessionId]: turns } : {}
    return selector => selector(state)
  }, [items, target?.sessionId])
  const lastTurnWithTools = useMemo(() => {
    const turns = new Set()
    for (const item of items) {
      if (item?.kind === 'tool' && Number.isSafeInteger(item.turn)) turns.add(item.turn)
    }
    return turns
  }, [items])

  if (!roster?.ready) {
    return h('div', { className: 'gb-sv-empty', role: 'status' }, '正在加载团队状态…')
  }
  if (!target) {
    return h('div', { className: 'gb-sv-empty' }, '请从左侧选择 Bot 或群聊以查看会话历史。')
  }

  const displayItemsCount = items.length + (streamText ? 1 : 0) + pending.length

  // After a send: the roster poll wakes for the running state and the chat reads its tail.
  const onSent = () => {
    if (typeof document !== 'undefined') document.dispatchEvent(new Event('visibilitychange'))
    void live?.refresh()
    void loadInitial(true)
    pinnedRef.current = true
    setUnpinned(false)
  }

  return h('div', { className: 'gb-sv-root', 'data-session-id': target.sessionId, 'data-session-kind': target.kind },
    target.isArchivedPart ? h('div', { className: 'gb-sv-archive-banner', role: 'status' },
      h('span', null, `正在只读查看历史会话片段 (${target.sessionId})`),
      h('button', { type: 'button', className: 'gb-soft gb-soft-sm', onClick: () => onResetPart?.(target.activePartId) }, '返回当前会话')) : null,
    h('div', {
      ref: scrollerRef,
      className: 'gb_scroll gb-sv-scroll',
      'data-conversation-scroll': '',
      onScroll,
    },
    h('div', { className: 'gb_scrollBody gb-sv-scrollbody' },
      h('div', { className: 'gb_column gb-sv-column', 'data-chat-flow': '', 'data-slot': 'conversation.chat.flow' },
        h('div', { ref: topSentinelRef, className: 'bt-earlier-top' },
          loadingMore ? h('span', { className: 'bt-muted', role: 'status' }, t('Loading earlier messages…'))
            : cursor ? h('button', { type: 'button', className: 'bt-soft bt-soft-sm', onClick: loadEarlier }, t('Load earlier')) : null),
        loadingInitial ? h('div', { className: 'gb-sv-status', role: 'status' }, '正在读取会话内容…') : null,
        error ? h('div', { className: 'bt-error gb-sv-error', role: 'alert' }, error,
          curRetryButton(target, () => void loadInitial(false))) : null,
        target.kind === 'bot' && partStart?.sessionId === target.sessionId && cursor?.beforeSeq === undefined
          ? h(PartStart, { sessionId: target.sessionId, source: partStart, time: partStart.time, roster, bot: target.bot })
          : null,
        !loadingInitial && !error && partStart?.sessionId !== target.sessionId && displayItemsCount === 0
          ? h('div', { className: 'gb-sv-empty-chat', role: 'status' }, '此会话暂无可显示的聊天记录。')
          : null,
        segments.map((seg, idx) => {
          const anchorKey = seg.items?.[0]?.timelineId ?? seg.items?.[0]?.seq ?? seg.items?.[0]?.toolId ?? seg.items?.[0]?.turn ?? idx
          if (seg.kind === 'tools') {
            const part = seg.items[0]?.sessionId ?? target.sessionId
            const activeTurn = work.turns?.[part]?.turn ?? work.delegated?.[part]?.turn
            return h(InlineTools, {
              key: `tools-${anchorKey}`,
              client,
              items: seg.items,
              running: activeTurn === seg.items[0]?.turn,
              privateTurn: roster.exchangeTurns?.[part]?.includes(seg.items[0]?.turn),
              writable,
              roster,
              actions,
              botId: target.botId,
              sessionId: target.sessionId,
              openWork: actions?.openWorkBoard ? id => actions.openWorkBoard({ id }) : undefined,
            })
          }
          if (seg.kind === 'turn-status') {
            const it = seg.item
            // A failed turn of a Bot's chat shows what the user can do about it (the
            // repair card the DSH shell draws, turn-error.js): sign a local agent in,
            // set a key, retry.
            if (it.status === 'failed' && it.code && target.kind === 'bot' && hooks.useRoster) {
              return h('div', { key: `ts-${it.timelineId ?? it.seq ?? idx}`, className: 'gb-sv-turnfailure', 'data-status': it.status },
                h(FailureCell, { node: { data: { ...it, turn: it.turn } }, sessionId: target.sessionId, useRoster: hooks.useRoster,
                  useTurnClock: turnClock, actions }))
            }
            return h(TurnOutcome, { key: `ts-${it.timelineId ?? it.seq ?? idx}`, item: it, client,
              botId: target.botId, sessionId: target.sessionId })
          }
          if (seg.kind === 'turn-completion') {
            const it = seg.item
            return usesConversationLayout(roster, target.botId)
              ? h('div', { key: it.timelineId, className: 'gb-turn-duration' },
                t('Completed in {duration}', { duration: elapsedLabel(Math.max(1000, it.durationMs)) }))
              : null
          }
          if (seg.kind === 'reasoning') {
            const it = seg.item
            return showReasoning ? h(ThinkingRow, { key: it.timelineId, viewKey: it.timelineId, text: it.text, preview: true, live: it.live }) : null
          }
          const rowsTurn = target.kind === 'bot' ? [...new Set(seg.items.map(it => it.turn).filter(Number.isSafeInteger))].at(-1) : undefined
          return h(Fragment, { key: `std-${anchorKey}` },
            // A group chat draws its rows as the DSH shell draws its group Session.
            target.kind === 'room' ? h(RoomRows, {
              items: seg.items,
              sessionId: target.sessionId,
              roster,
              actions,
              useUi,
              useRoster: hooks.useRoster,
            }) : h(ChatRows, {
              items: seg.items,
              sessionId: target.sessionId,
              roster,
              actions,
              useUi,
              clock: true,
            }),
            // A private request another Bot had this chat run keeps its reply hidden; the
            // profile owner opens the tool calls it ran (the DSH shell's turn cell).
            target.kind === 'bot' && !roster.readOnly ? seg.items.filter(it => it.kind === 'event' && it.delegatedTools).map(it =>
              h('div', { key: `delegated-${it.delegatedTools.turn}`, className: 'gb-turn-duration' },
                h(DelegatedToolsButton, { actions, ...it.delegatedTools }))) : null,
            rowsTurn && target.botId && !lastTurnWithTools.has(rowsTurn) && seg.items.some(it => it.kind === 'bot')
              ? h(TurnProcessViewer, { client, botId: target.botId, sessionId: target.sessionId, turn: rowsTurn })
              : null)
        }),
        writeTarget ? h(PendingRows, { pending, sessionId: target.sessionId, roster, actions, useUi }) : null,
        streamText ? h('div', { className: 'bt-astack gb-sv-streaming', 'data-streaming': stream?.ended ? 'ended' : 'live' },
          h('div', { className: 'bt-msg' },
            h('div', { className: 'bt-msg-line' },
              h('div', { className: 'bt-bubble' },
                h(MarkdownText, { text: streamText, streaming: !stream?.ended, labels: mdLabels(), variant: 'compact' }))))) : null,
        h('div', { 'data-chat-activity': '' }))),
      unpinned ? h('div', { className: 'gb_toBottomSlot' },
        h('button', { type: 'button', 'aria-label': t('Scroll to bottom'), title: t('Scroll to bottom'), onClick: scrollToBottom })) : null),
    h(ComposerSeat, { mode },
      writeTarget && actions?.showMemberWork ? h(MemberDock, {
        sessionId: target.roomId ?? target.botId,
        useRoster: hooks.useRoster,
        useWork: hooks.useWork,
        actions,
      }) : null,
      writeTarget && live
        ? h(WritableComposer, {
          key: draftId,
          target: writeTarget,
          draftId,
          roster,
          rosterStore,
          actions,
          useRoster: hooks.useRoster,
          useUi,
          useWork: hooks.useWork,
          useCards: hooks.useCards,
          useHeldCards: hooks.useHeldCards,
          drafts,
          live,
          onSent,
        })
        : h(ReadOnlyComposer, { mode, roster })))
}

// Whether the chat now holds a streamed reply: a Bot row with the same opening words.
export function streamLanded(items, text) {
  const head = String(text ?? '').trim().slice(0, 120)
  if (head === '') return true
  return (items ?? []).some(item => item?.kind === 'bot' && typeof item.text === 'string' && item.text.trim().slice(0, 120) === head)
}

// What a stream said past the live rows of the chat read, which hold its earlier
// blocks: their texts, in order, open the stream.
export function unshownStream(text, items) {
  const live = (items ?? []).filter(item => item?.live && item.kind === 'bot' && typeof item.text === 'string' && item.text !== '')
  if (live.length === 0 || !text) return text
  let rest = text
  for (const item of live) {
    const at = rest.indexOf(item.text)
    if (at === -1) return text
    rest = rest.slice(at + item.text.length)
  }
  return rest.trim()
}

const NO_PENDING = Object.freeze([])
function noSubscribe() { return () => {} }

function curRetryButton(target, onRetry) {
  if (!target || target.kind === 'agent') return null
  return h('button', { type: 'button', className: 'bt-soft bt-soft-sm', style: { marginLeft: 8 }, onClick: onRetry }, t('Retry'))
}
