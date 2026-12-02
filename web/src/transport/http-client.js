const TEAM_ROUTE = '/api/godbot/team'
const FEED_ROUTE = '/api/godbot/team/feed?view=standalone'
const SESSION_ROUTE = '/api/godbot/session'
const RPC_PREFIX = '/api/godbot/rpc/'
const PLUGIN_METHODS = new Set(['snapshot', 'machine', 'machineHost', 'slashCommands', 'claudeStats', 'claudeReportSession',
  'terminalStatus', 'terminalOpen', 'terminalRead', 'terminalWrite', 'terminalResize', 'terminalClose', 'dispatch'])

export function extractLoginToken(rawInput) {
  const trimmed = String(rawInput ?? '').trim()
  if (!trimmed) return ''
  try {
    const parsed = new URL(trimmed, 'http://127.0.0.1')
    const token = parsed.searchParams.get('token')
    if (token) return token.trim()
  } catch { /* Treat input as raw token below. */ }
  return trimmed
}

export async function checkSession(signal) {
  const response = await fetch(SESSION_ROUTE, {
    method: 'GET',
    credentials: 'same-origin',
    cache: 'no-store',
    signal,
  })
  if (response.status === 204) return true
  if (response.status === 401) return false
  throw new Error(`HTTP ${response.status}`)
}

export async function redeemLoginToken(rawInput, signal) {
  const token = extractLoginToken(rawInput)
  if (!token) throw new Error('请输入一次性登录链接或令牌。')
  const response = await fetch(`/?token=${encodeURIComponent(token)}`, {
    method: 'GET',
    credentials: 'same-origin',
    redirect: 'follow',
    cache: 'no-store',
    signal,
  })
  if (!response.ok) {
    const message = (await response.text().catch(() => '')).trim()
    throw new Error(message || `登录失败 (HTTP ${response.status})`)
  }
  const authed = await checkSession(signal)
  if (!authed) {
    throw new Error('登录令牌无效或已被使用。')
  }
  return true
}

export class TeamHttpError extends Error {
  constructor(code, message) {
    super(message || code || 'Request failed')
    this.code = code || 'bot/error'
  }
}

export async function callTeam(endpoint, payload = null, signal) {
  const response = await fetch(TEAM_ROUTE, {
    method: 'POST',
    credentials: 'same-origin',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ endpoint, payload: payload ?? null }),
    signal,
  })
  if (response.status === 401) {
    throw new TeamHttpError('HTTP_401', 'Sign in to Godbot.')
  }
  if (!response.ok) {
    throw new TeamHttpError(`HTTP_${response.status}`, `HTTP ${response.status}`)
  }
  const result = await response.json()
  if (!result?.ok) {
    throw new TeamHttpError(result?.error?.code ?? 'bot/error', result?.error?.message ?? 'Request failed')
  }
  return result.value
}

function normalizeTurnProcessEvents(events) {
  if (!Array.isArray(events)) return []
  return events.map(event => (event && typeof event === 'object' && event.toolId && !event.id
    ? { ...event, id: event.toolId }
    : event))
}

async function handleExecutionHistory(request, signal) {
  const { botId, sessionId, turn, turns, toolId, scope } = request
  if (typeof toolId === 'string' && toolId !== '') {
    const detail = await callTeam('chat-tool', {
      botId,
      sessionId,
      turn,
      toolId,
      ...(scope ? { scope } : {}),
    }, signal)
    return { events: [{ id: toolId, type: 'tool', ...detail }] }
  }
  if (Array.isArray(turns)) {
    const byTurn = {}
    await Promise.all(turns.map(async (turnNumber) => {
      try {
        const res = await callTeam('turn-process', {
          botId,
          sessionId,
          turn: turnNumber,
          ...(scope ? { scope } : {}),
        }, signal)
        byTurn[turnNumber] = {
          running: Boolean(res?.running),
          events: normalizeTurnProcessEvents(res?.events),
        }
      } catch {
        byTurn[turnNumber] = { running: false, events: [] }
      }
    }))
    return { byTurn }
  }
  const res = await callTeam('turn-process', {
    botId,
    sessionId,
    turn,
    ...(scope ? { scope } : {}),
  }, signal)
  return {
    running: Boolean(res?.running),
    events: normalizeTurnProcessEvents(res?.events),
  }
}

export async function callRpc(method, rawArgs = {}, signal) {
  const cleanMethod = String(method ?? '').replace(/^\/+/, '')
  const body = rawArgs && typeof rawArgs === 'object' && !Array.isArray(rawArgs) ? rawArgs : {}
  const request = body.request ?? body.args?.request
  if (cleanMethod === 'godbot/dispatch' && request?.action === 'execution.history' && request.scope !== 'inline' && (!request.onlyTools || request.toolId)) {
    try {
      const value = await handleExecutionHistory(request, signal)
      return { ok: true, value }
    } catch (error) {
      return {
        ok: false,
        error: { code: error?.code ?? 'bot/refused', message: error?.message ?? 'Work process unavailable' },
      }
    }
  }
  // The godbot plugin's own methods go where the DSH shell calls them
  // (/api/godbot/<method>, src/host/dsh-remote.js); the host's others under the RPC prefix.
  const plugin = cleanMethod.startsWith('godbot/') && PLUGIN_METHODS.has(cleanMethod.slice('godbot/'.length))
  const response = await fetch(plugin ? `/api/${cleanMethod}` : `${RPC_PREFIX}${cleanMethod}`, {
    method: 'POST',
    credentials: 'same-origin',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(body),
    signal,
    // A closing tab drops its viewer before its remote session lease expires.
    ...(cleanMethod === 'godbot/machine' && request?.action === 'leave' ? { keepalive: true } : {}),
  })
  if (response.status === 401) {
    return { ok: false, error: { code: 'bot/forbidden', message: 'Sign in to Godbot.' } }
  }
  if (!response.ok) {
    return { ok: false, error: { code: `HTTP_${response.status}`, message: `HTTP ${response.status}` } }
  }
  const payload = await response.json()
  if (cleanMethod === 'godbot/snapshot' && payload?.ok && payload.value?.workspaceRuntime?.mode === 'standalone') {
    const rawRuntime = payload.value.workspaceRuntime
    return {
      ...payload,
      value: {
        ...payload.value,
        workspaceRuntime: {
          ...rawRuntime,
          rawMode: rawRuntime.mode,
          mode: 'embedded',
        },
      },
    }
  }
  return payload
}

// Install a narrow same-origin handler so clicking an archived session in Bot Details
// or Session Menu switches the read-only viewer when `bot-open-part` answers bot/read-only.
export function installReadOnlyNavigationBridge(isReadOnly, onSelectPart) {
  if (typeof window === 'undefined' || typeof window.fetch !== 'function') return () => {}
  const origFetch = window.fetch.bind(window)
  window.fetch = async (input, init) => {
    const response = await origFetch(input, init)
    const url = typeof input === 'string' ? input : input?.url
    if (!url || !url.endsWith(TEAM_ROUTE) || String(init?.method ?? 'GET').toUpperCase() !== 'POST') {
      return response
    }
    try {
      const parsed = typeof init?.body === 'string' ? JSON.parse(init.body) : null
      if (parsed?.endpoint !== 'bot-open-part' || !isReadOnly()) return response
      const cloned = response.clone()
      const data = await cloned.json().catch(() => null)
      if (data && !data.ok && data.error?.code === 'bot/read-only') {
        const botId = parsed.payload?.botId
        const sessionId = parsed.payload?.sessionId
        if (typeof sessionId === 'string' && sessionId !== '') {
          onSelectPart(botId, sessionId)
          return new Response(JSON.stringify({ ok: true, value: true }), {
            status: 200,
            headers: { 'content-type': 'application/json' },
          })
        }
      }
    } catch { /* Preserve original response on any inspection failure. */ }
    return response
  }
  return () => { window.fetch = origFetch }
}

const FEED_TOPICS = [
  'hello', 'revision', 'live', 'message', 'stream',
  'chat-timeline', 'notice', 'room', 'work-board', 'work-board-discussion', 'turn-end',
]

export function createFeedClient({ onUnauthorized } = {}) {
  let state = 'connecting'
  let source = null
  let reconnectTimer = null
  let closed = false
  const stateListeners = new Set()
  const topicListeners = new Map()

  const setState = (next) => {
    if (state === next) return
    state = next
    for (const fn of [...stateListeners]) fn()
  }

  const emitTopic = (topic, data) => {
    const listeners = topicListeners.get(topic)
    if (!listeners) return
    for (const fn of [...listeners]) {
      try { fn(data, topic) } catch { /* isolate subscriber errors */ }
    }
  }

  const closeSource = () => {
    clearTimeout(reconnectTimer)
    reconnectTimer = null
    if (source) {
      source.close()
      source = null
    }
  }

  const connect = () => {
    if (closed || typeof EventSource !== 'function') return
    closeSource()
    setState('connecting')
    const es = new EventSource(FEED_ROUTE, { withCredentials: true })
    source = es
    es.onopen = () => {
      if (source === es) setState('connected')
    }
    for (const topic of FEED_TOPICS) {
      es.addEventListener(topic, (event) => {
        if (source !== es) return
        setState('connected')
        let payload = null
        try { payload = event.data ? JSON.parse(event.data) : null } catch { payload = null }
        emitTopic(topic, payload)
      })
    }
    es.onerror = () => {
      if (source !== es) return
      setState('disconnected')
      void checkSession().then((ok) => {
        if (!ok && typeof onUnauthorized === 'function') {
          close()
          onUnauthorized()
        }
      }).catch(() => {})
    }
  }

  const close = () => {
    closed = true
    closeSource()
  }

  connect()

  return {
    state: {
      getSnapshot: () => state,
      subscribe: (fn) => {
        stateListeners.add(fn)
        return () => stateListeners.delete(fn)
      },
    },
    reconnect: connect,
    subscribe(topics, listener) {
      const list = Array.isArray(topics) ? topics : [topics]
      for (const topic of list) {
        let set = topicListeners.get(topic)
        if (!set) topicListeners.set(topic, set = new Set())
        set.add(listener)
      }
      return () => {
        for (const topic of list) {
          topicListeners.get(topic)?.delete(listener)
        }
      }
    },
    close,
  }
}
