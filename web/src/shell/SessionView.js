import { createElement as h, Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { ChatRows } from '../../../src/client/team-ui/cells.js'
import { ExecutionProcess } from '../../../src/client/execution-history.js'
import { ProcessIcon, processLabel } from '../../../src/client/team-ui/process-activity.js'
import { toolKind } from '../../../src/host/team-runtime/shared/tool-kind.js'
import { ChevronDownIcon, ChevronRightIcon } from '../../../src/client/team-ui/icons.js'
import { hostText, mdLabels, t } from '../../../src/client/team-ui/i18n.js'
import { clockLabel, messageClock } from '../../../src/client/team-ui/text.js'
import { MarkdownText } from '../shims/dsh-primitives.js'
import { callTeam } from '../transport/http-client.js'
import {
  paginateRequestFor,
  resolveSessionTarget,
  splitRenderSegments,
} from './session-helpers.js'

export { paginateRequestFor, resolveSessionTarget, splitRenderSegments }

const STICK_PX = 64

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

function InlineToolCard({ item, defaultBotId, defaultSessionId }) {
  const [open, setOpen] = useState(false)
  const [detail, setDetail] = useState(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const botId = item.botId || defaultBotId
  const sessionId = item.sessionId || defaultSessionId
  const kind = toolKind(item.name, item.text)

  const loadDetail = useCallback(async () => {
    if (!botId || !sessionId || !item.toolId || !Number.isSafeInteger(item.turn)) return
    setLoading(true)
    setError('')
    try {
      const value = await callTeam('chat-tool', {
        botId,
        sessionId,
        turn: item.turn,
        toolId: item.toolId,
      })
      setDetail(value ?? {})
    } catch (err) {
      setError(hostText(err?.message ?? 'Could not load tool details'))
    } finally {
      setLoading(false)
    }
  }, [botId, sessionId, item.turn, item.toolId])

  const onToggle = (event) => {
    const next = event.currentTarget.open
    setOpen(next)
    if (next && detail === null && !loading) void loadDetail()
  }

  return h('details', {
    className: 'gb-execution-tool',
    open,
    'data-status': item.status ?? 'completed',
    'data-gb-execution-tool': item.toolId ?? '',
    onToggle,
  },
  h('summary', null,
    h('span', { className: 'gb-execution-action' }, h(ProcessIcon, { kind }), processLabel(kind)),
    h('span', { className: 'gb-execution-name' }, item.name || item.toolId || 'tool'),
    item.text ? h('span', { className: 'gb-execution-meta gb-execution-target', title: item.text }, h('bdi', null, item.text)) : null,
    h('span', { className: 'gb-execution-trail' },
      h('span', { className: 'gb-execution-state' }, item.status === 'failed' ? '失败' : item.status === 'running' ? '运行中' : '完成'))),
  open ? h('div', { className: 'gb-execution-body' },
    loading ? h('p', { className: 'gb-execution-note', role: 'status' }, '正在读取工具详情…') : null,
    error ? h('p', { className: 'gb-execution-error', role: 'alert' }, error) : null,
    detail ? h('div', { className: 'gb-execution-list' },
      detail.cwd ? h('div', null, h('h4', null, '工作目录'), h('pre', { className: 'gb-execution-code' }, detail.cwd)) : null,
      detail.input !== undefined ? h('div', null, h('h4', null, '输入'), h('pre', { className: 'gb-execution-code' }, typeof detail.input === 'string' ? detail.input : JSON.stringify(detail.input, null, 2))) : null,
      detail.output !== undefined ? h('div', null, h('h4', null, '输出'), h('pre', { className: 'gb-execution-code' }, typeof detail.output === 'string' ? detail.output : JSON.stringify(detail.output, null, 2))) : null,
      detail.error !== undefined ? h('div', null, h('h4', null, '错误'), h('pre', { className: 'gb-execution-code' }, typeof detail.error === 'string' ? detail.error : JSON.stringify(detail.error, null, 2))) : null) : null) : null)
}

function InlineToolCluster({ client, items, botId, sessionId }) {
  const [expanded, setExpanded] = useState(false)
  const turn = items[0]?.turn
  const [showProcess, setShowProcess] = useState(false)
  const canProcess = Boolean(botId && sessionId && Number.isSafeInteger(turn))

  return h('div', { className: 'gb-execution-inline gb-sv-toolcluster', 'data-gb-tool-count': items.length },
    h('div', { className: 'gb-sv-toolhead' },
      h('button', {
        type: 'button',
        className: 'gb-execution-button gb-tool-group',
        'aria-expanded': expanded,
        onClick: () => setExpanded(v => !v),
      },
      h(expanded ? ChevronDownIcon : ChevronRightIcon),
      h('span', null, t('{count} tool calls', { count: items.length }))),
      canProcess ? h('button', {
        type: 'button',
        className: 'gb-soft gb-soft-sm gb-sv-process-btn',
        'aria-expanded': showProcess,
        onClick: () => setShowProcess(v => !v),
      }, showProcess ? '收起工作过程' : '工作过程') : null),
    expanded ? h('div', { className: 'gb-execution-list' },
      items.map((item, idx) => h(InlineToolCard, {
        key: item.timelineId ?? item.toolId ?? `tool-${idx}`,
        item,
        defaultBotId: botId,
        defaultSessionId: sessionId,
      }))) : null,
    showProcess && canProcess ? h('div', { className: 'gb-sv-turnprocess' },
      h(ExecutionProcess, {
        client,
        botId,
        sessionId,
        turn,
        running: false,
      })) : null)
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

export function SessionView({ roster, activeTarget, client, actions, useUi, feed, onResetPart }) {
  const target = useMemo(() => resolveSessionTarget(roster, activeTarget), [roster, activeTarget])
  const [items, setItems] = useState([])
  const [cursor, setCursor] = useState(null)
  const [loadingInitial, setLoadingInitial] = useState(false)
  const [loadingMore, setLoadingMore] = useState(false)
  const [error, setError] = useState('')
  const [streamText, setStreamText] = useState('')
  const [unpinned, setUnpinned] = useState(false)

  const scrollerRef = useRef(null)
  const topSentinelRef = useRef(null)
  const generationRef = useRef(0)
  const targetRef = useRef(target)
  targetRef.current = target
  const pinnedRef = useRef(true)
  const restoreScrollRef = useRef(null)

  const targetKey = target
    ? `${target.kind}:${target.botId ?? target.roomId ?? target.agentId}:${target.sessionId}`
    : ''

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
      const req = paginateRequestFor({ target: cur, cursor: null })
      const res = await callTeam(req.endpoint, req.payload)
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
      setError('')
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
  }, [actions])

  useEffect(() => {
    generationRef.current += 1
    setItems([])
    setCursor(null)
    setStreamText('')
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
      const req = paginateRequestFor({ target: cur, cursor })
      const res = await callTeam(req.endpoint, req.payload)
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
  }, [cursor, loadingMore])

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
  }, [items, streamText])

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
    let seenHello = false
    const unsub = feed.subscribe(['message', 'stream', 'chat-timeline', 'room', 'hello', 'revision'], (payload, topic) => {
      const cur = targetRef.current
      if (!cur) return
      if (topic === 'hello') {
        if (!seenHello) {
          seenHello = true
          return
        }
        scheduleTailRefresh()
        return
      }
      if (topic === 'revision') {
        scheduleTailRefresh()
        return
      }
      if (topic === 'chat-timeline' && payload?.sessionId === cur.sessionId) {
        scheduleTailRefresh()
        return
      }
      if (topic === 'room' && (payload?.roomId === cur.roomId || payload?.sessionId === cur.sessionId)) {
        scheduleTailRefresh()
        return
      }
      if (topic === 'message' && (payload?.sessionId === cur.sessionId || payload?.botId === cur.botId)) {
        if (payload?.item) {
          setStreamText('')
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
        if (payload.phase === 'start') setStreamText('')
        else if (typeof payload.text === 'string') setStreamText(prev => prev + payload.text)
        else if (payload.phase === 'end') {
          setStreamText('')
          scheduleTailRefresh()
        }
      }
    })
    return () => {
      clearTimeout(refreshTimer)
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

  const displayItemsCount = items.length + (streamText ? 1 : 0)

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
      h('div', { className: 'gb_column gb-sv-column', 'data-chat-flow': '' },
        h('div', { ref: topSentinelRef, className: 'bt-earlier-top' },
          loadingMore ? h('span', { className: 'bt-muted', role: 'status' }, t('Loading earlier messages…'))
            : cursor ? h('button', { type: 'button', className: 'bt-soft bt-soft-sm', onClick: loadEarlier }, t('Load earlier')) : null),
        loadingInitial ? h('div', { className: 'gb-sv-status', role: 'status' }, '正在读取会话内容…') : null,
        error ? h('div', { className: 'bt-error gb-sv-error', role: 'alert' }, error,
          curRetryButton(target, () => void loadInitial(false))) : null,
        !loadingInitial && !error && displayItemsCount === 0
          ? h('div', { className: 'gb-sv-empty-chat', role: 'status' }, '此会话暂无可显示的聊天记录。')
          : null,
        segments.map((seg, idx) => {
          const anchorKey = seg.items?.[0]?.timelineId ?? seg.items?.[0]?.seq ?? seg.items?.[0]?.toolId ?? seg.items?.[0]?.turn ?? idx
          if (seg.kind === 'tools') {
            return h(InlineToolCluster, {
              key: `tools-${anchorKey}`,
              client,
              items: seg.items,
              botId: target.botId,
              sessionId: target.sessionId,
            })
          }
          if (seg.kind === 'turn-status') {
            const it = seg.item
            return h('div', { key: `ts-${it.timelineId ?? it.seq ?? idx}`, className: 'gb-sv-turnstatus', 'data-status': it.status },
              h('span', { className: 'gb-sv-turnstatus-label' }, statusLabel(it)),
              Number.isFinite(it.time) ? h('span', { className: 'gb-sv-turnstatus-time', title: clockLabel(it.time) }, messageClock(it.time)) : null)
          }
          const rowsTurn = target.kind === 'bot' ? [...new Set(seg.items.map(it => it.turn).filter(Number.isSafeInteger))].at(-1) : undefined
          return h(Fragment, { key: `std-${anchorKey}` },
            h(ChatRows, {
              items: seg.items,
              sessionId: target.sessionId,
              roster,
              actions,
              useUi,
              clock: true,
            }),
            rowsTurn && target.botId && !lastTurnWithTools.has(rowsTurn) && seg.items.some(it => it.kind === 'bot')
              ? h(TurnProcessViewer, { client, botId: target.botId, sessionId: target.sessionId, turn: rowsTurn })
              : null)
        }),
        streamText ? h('div', { className: 'bt-astack gb-sv-streaming' },
          h('div', { className: 'bt-msg' },
            h('div', { className: 'bt-msg-line' },
              h('div', { className: 'bt-bubble' },
                h(MarkdownText, { text: streamText, streaming: true, labels: mdLabels(), variant: 'compact' }))))) : null)),
      unpinned ? h('div', { className: 'gb_toBottomSlot' },
        h('button', { type: 'button', 'aria-label': t('Scroll to bottom'), title: t('Scroll to bottom'), onClick: scrollToBottom })) : null),
    h('div', { className: 'gb_root gb-sv-composer-wrap', 'data-composer-seat': '' },
      h('div', { className: 'gb_card gb-sv-composer-card', 'data-composer-card': '' },
        h('div', { className: 'gb-sv-readonly-row' },
          h('span', { className: 'gb-sv-readonly-badge' }, '只读模式'),
          h('span', { className: 'gb-sv-readonly-note' },
            roster.readOnly ? hostText(roster.readOnly) : '当前工作台为只读预览模式，P2 阶段接入对话写入能力。')))))
}

function curRetryButton(target, onRetry) {
  if (!target || target.kind === 'agent') return null
  return h('button', { type: 'button', className: 'bt-soft bt-soft-sm', style: { marginLeft: 8 }, onClick: onRetry }, t('Retry'))
}
