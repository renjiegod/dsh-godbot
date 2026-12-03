import { createElement as h, Fragment, useMemo, useRef, useSyncExternalStore } from 'react'

function createObservable(initial) {
  let value = initial
  const listeners = new Set()
  return {
    getSnapshot: () => value,
    subscribe: (listener) => {
      listeners.add(listener)
      return () => listeners.delete(listener)
    },
    set(next) {
      const resolved = typeof next === 'function' ? next(value) : next
      if (Object.is(resolved, value)) return
      value = resolved
      for (const listener of [...listeners]) listener()
    },
  }
}

// A selector is read again when the store changes and on every render: an inline
// selector can close over other state (another store's value), and an answer cached
// for the store's snapshot alone would keep that state from before.
export function createStoreHook(store) {
  return function useStore(selector = value => value, equals = Object.is) {
    const cache = useRef({ has: false, snap: undefined, selector: undefined, out: undefined })
    const getSnapshot = () => {
      const snap = store.getSnapshot()
      if (cache.current.has && Object.is(cache.current.snap, snap) && cache.current.selector === selector) {
        return cache.current.out
      }
      const nextOut = selector(snap)
      if (cache.current.has && equals(cache.current.out, nextOut)) {
        cache.current.snap = snap
        cache.current.selector = selector
        return cache.current.out
      }
      cache.current = { has: true, snap, selector, out: nextOut }
      return nextOut
    }
    return useSyncExternalStore(store.subscribe, getSnapshot, getSnapshot)
  }
}

function capitalize(word) {
  return word ? word[0].toUpperCase() + word.slice(1) : ''
}

function createSlotRegistry() {
  const declarations = new Map()
  const entriesBySlot = new Map()
  const versions = new Map()
  const slotListeners = new Map()
  let version = 0

  const bump = (name) => {
    version += 1
    versions.set(name, (versions.get(name) ?? 0) + 1)
    for (const fn of [...(slotListeners.get(name) ?? [])]) {
      try { fn() } catch { /* isolate slot subscriber */ }
    }
  }

  return {
    declare(name, spec = { kind: 'list', scope: 'root' }) {
      declarations.set(name, spec)
      bump(name)
      return () => {
        declarations.delete(name)
        bump(name)
      }
    },
    spec(name) {
      return declarations.get(name)
    },
    entries(name) {
      return [...(entriesBySlot.get(name) ?? [])]
    },
    getVersion(name) {
      return versions.get(name) ?? version
    },
    subscribe(name, listener) {
      let set = slotListeners.get(name)
      if (!set) slotListeners.set(name, set = new Set())
      set.add(listener)
      return () => set.delete(listener)
    },
    register(options, component) {
      const name = typeof options === 'string' ? options : options.name
      const opts = typeof options === 'string' ? { name } : { ...options }
      if (opts.children) {
        for (const [childName, childSpec] of Object.entries(opts.children)) {
          if (!declarations.has(childName)) declarations.set(childName, childSpec)
        }
      }
      const entry = {
        name,
        options: opts,
        priority: opts.priority ?? 0,
        order: opts.order ?? 0,
        component,
        store: opts.store,
        inject: opts.inject,
      }
      let list = entriesBySlot.get(name)
      if (!list) entriesBySlot.set(name, list = [])
      list.push(entry)
      list.sort((a, b) => (a.priority - b.priority) || (a.order - b.order))
      bump(name)
      return () => {
        const current = entriesBySlot.get(name)
        if (!current) return
        const idx = current.indexOf(entry)
        if (idx >= 0) current.splice(idx, 1)
        bump(name)
      }
    },
    inject(name, factory) {
      let off
      try {
        off = factory()
      } catch (error) {
        console.warn(`[Godbot] slot inject failed (${name})`, error)
        return () => {}
      }
      return () => {
        if (typeof off === 'function') off()
      }
    },
  }
}

export function buildSlotProps(entry, callerProps = {}, baseHooks = {}) {
  const injected = typeof entry.inject === 'function'
    ? (entry.inject(callerProps) ?? {})
    : (entry.inject && typeof entry.inject === 'object' ? entry.inject : {})
  const { hooks: injectedHooks, ...restInjected } = injected
  const mergedHooks = { ...baseHooks, ...(injectedHooks ?? {}) }
  const hookProps = {}
  for (const [key, store] of Object.entries(mergedHooks)) {
    if (store && typeof store.getSnapshot === 'function' && typeof store.subscribe === 'function') {
      hookProps[`use${capitalize(key)}`] = createStoreHook(store)
    } else if (typeof store === 'function') {
      hookProps[key] = store
    }
  }
  return {
    ...restInjected,
    ...hookProps,
    ...callerProps,
  }
}

function SlotEntry({ entry, callerProps, baseHooks }) {
  const props = buildSlotProps(entry, callerProps, baseHooks)
  const Comp = entry.component
  return typeof Comp === 'function' ? h(Comp, props) : null
}

export function createSlotRenderer(slots, baseHooks) {
  return function renderSlot(name, props = {}, options = {}) {
    const all = slots.entries(name)
    const spec = slots.spec(name)
    let matched = all
    if (options.only !== undefined) {
      matched = all.filter(entry => (entry.options.id ?? entry.options.key) === options.only)
    } else if (spec?.kind === 'single' || options.single === true) {
      matched = all.length > 0 ? [all[0]] : []
    } else if (spec?.kind === 'keyed' && options.key !== undefined) {
      matched = all.filter(entry => entry.options.key === options.key)
    }
    if (matched.length === 0) return options.fallback ?? null
    if (matched.length === 1) {
      const entry = matched[0]
      return h(SlotEntry, {
        key: entry.options.id ?? entry.options.key ?? `${name}:0`,
        entry,
        callerProps: props,
        baseHooks,
      })
    }
    return h(Fragment, null, matched.map((entry, index) => h(SlotEntry, {
      key: entry.options.id ?? entry.options.key ?? `${name}:${index}`,
      entry,
      callerProps: props,
      baseHooks,
    })))
  }
}

export function SlotOutlet({ slots, name, baseHooks, props = {}, options = {} }) {
  const version = useSyncExternalStore(
    listener => slots.subscribe(name, listener),
    () => slots.getVersion(name),
    () => slots.getVersion(name),
  )
  const locale = slots._locale
  const localeRev = useSyncExternalStore(
    listener => (locale ? locale.subscribe(listener) : () => {}),
    () => (locale ? locale.getLocale().revision : 0),
    () => (locale ? locale.getLocale().revision : 0),
  )
  const render = useMemo(() => createSlotRenderer(slots, baseHooks), [slots, baseHooks])
  return useMemo(() => render(name, props, options), [render, name, props, options, version, localeRev])
}

const LOCALE_STORAGE_KEY = 'godbot.web.locale.v1'

function detectInitialLang() {
  try {
    const saved = localStorage.getItem(LOCALE_STORAGE_KEY)
    if (saved) return saved
  } catch { /* ignore */ }
  const nav = typeof navigator !== 'undefined' ? String(navigator.language ?? 'zh-CN').toLowerCase() : 'zh-cn'
  if (nav === 'zh-tw' || nav === 'zh-hk' || nav === 'zh-hant' || nav.startsWith('zh-hant')) return 'zh-TW'
  if (nav.startsWith('zh')) return 'zh'
  return nav.split('-')[0] || 'en'
}

export function createLocaleService() {
  const dicts = new Map()
  const languages = new Map()
  const listeners = new Set()
  let active = detectInitialLang()
  let revision = 0

  const notify = () => {
    revision += 1
    for (const fn of [...listeners]) {
      try { fn() } catch { /* ignore */ }
    }
  }

  return {
    dicts,
    getLocale: () => ({
      active,
      revision,
      locales: [...languages.values()],
    }),
    setLanguage(next) {
      const tag = String(next ?? '').trim() || 'zh'
      if (tag === active) return
      active = tag
      try { localStorage.setItem(LOCALE_STORAGE_KEY, tag) } catch { /* ignore */ }
      notify()
    },
    addLanguage(def) {
      if (!def?.id) return () => {}
      languages.set(def.id.toLowerCase(), def)
      notify()
      return () => {
        languages.delete(def.id.toLowerCase())
        notify()
      }
    },
    register(namespace, langId, dict) {
      let nsMap = dicts.get(namespace)
      if (!nsMap) dicts.set(namespace, nsMap = new Map())
      const key = String(langId).toLowerCase()
      const prev = nsMap.get(key)
      nsMap.set(key, { ...(prev ?? {}), ...(dict ?? {}) })
      notify()
      return () => {
        if (prev === undefined) nsMap.delete(key)
        else nsMap.set(key, prev)
        notify()
      }
    },
    bind(namespace) {
      return (key, params) => {
        const nsMap = dicts.get(namespace)
        const activeLower = active.toLowerCase()
        const primary = activeLower.split('-')[0]
        const dict = nsMap?.get(activeLower) ?? nsMap?.get(primary) ?? nsMap?.get('en')
        const raw = dict && Object.hasOwn(dict, key) ? dict[key] : key
        return params
          ? String(raw).replace(/\{(\w+)\}/g, (m, name) => (Object.hasOwn(params, name) ? String(params[name]) : m))
          : String(raw)
      }
    },
    subscribe(listener) {
      listeners.add(listener)
      return () => listeners.delete(listener)
    },
  }
}

export function createStandaloneContext({ connection, feed, initialSnapshot }) {
  const slots = createSlotRegistry()
  for (const [name, kind] of [
    ['sidebar.panellist', 'list'],
    ['sidebar.workspaces', 'single'],
    ['sidebar.brand.mark', 'single'],
    ['sidebar.brand.name', 'single'],
    ['sidebar.footer.action', 'list'],
    ['sidebar.settings', 'single'],
    ['settings.trigger', 'single'],
    ['settings.launcher', 'single'],
    ['main', 'keyed'],
    ['shell.overlay', 'list'],
    ['conversation.session.header', 'single'],
    ['deliverables.file.actions', 'list'],
  ]) {
    slots.declare(name, { kind, scope: 'root' })
  }

  const locale = createLocaleService()
  slots._locale = locale
  const events = new Map()
  const emit = (name, ...args) => {
    for (const fn of [...(events.get(name) ?? [])]) {
      try { fn(...args) } catch { /* isolate listener */ }
    }
  }

  const panelInfo = createObservable({ activePanelId: 'dsh-godbot' })
  const sidebarCollapsed = createObservable(false)
  const layout = {
    panelInfo,
    sidebarCollapsed,
    selectPanel(id) {
      panelInfo.set({ activePanelId: id ?? null })
    },
    toggleSidebar() {
      sidebarCollapsed.set(v => !v)
    },
  }

  const sessionsState = createObservable({
    ids: [],
    byId: {},
    projectionsBySession: {},
  })
  const sessionStatusState = createObservable(new Map())
  const activeSessionStore = createObservable({
    sessionId: null,
    viewedPartByBot: {},
    pendingSubmissions: [],
    running: false,
    removed: false,
    subagent: null,
  })
  const activeTargetStore = createObservable({ sessionId: null, partId: null })
  const statusMap = new Map()

  const sessions = {
    list: sessionsState,
    statusMap: sessionStatusState,
    activeTarget: activeTargetStore,
    binding(id) {
      return id ? { id, eventSource: { getSnapshot: () => ({ entries: [] }) } } : undefined
    },
    setMainSession(id) {
      if (!id) return
      const prev = sessionsState.getSnapshot()
      const nextById = {}
      const ids = prev.ids.includes(id) ? prev.ids : [id, ...prev.ids]
      for (const existingId of ids) {
        const row = prev.byId[existingId] ?? { id: existingId, updatedAt: 0, createdAt: 0 }
        nextById[existingId] = {
          ...row,
          retainedBy: existingId === id ? { mainView: 1 } : {},
        }
      }
      sessionsState.set({ ...prev, ids, byId: nextById })
      activeSessionStore.set(s => (s.sessionId === id ? s : { ...s, sessionId: id }))
      const currentViewed = activeTargetStore.getSnapshot()
      if (currentViewed.sessionId !== id) {
        activeTargetStore.set({ sessionId: id, partId: null })
      }
    },
    setViewedPart(ownerSessionId, partId) {
      activeTargetStore.set({ sessionId: ownerSessionId, partId: partId || null })
    },
    // `activity` is the host's `partActivity`: each part of a Bot's own chat by its
    // last activity, the times DSH's session list gave the sidebar's order. The host's
    // time wins; a part it has not read yet (a restart sends `{}`) keeps the last one.
    syncFromSnapshot(bots = [], rooms = [], activity = {}, agents = [], titles = {}) {
      const prev = sessionsState.getSnapshot()
      const currentMain = Object.values(prev.byId).find(row => (row?.retainedBy?.mainView ?? 0) > 0)?.id ?? null
      const ids = []
      const nextById = { ...prev.byId }
      for (const bot of bots) {
        const current = bot.sessionId || bot.id
        const convIds = (bot.conversations ?? []).flatMap(c => [c.id, c.head, ...(c.parts ?? [])])
        const openIds = (bot.openParts ?? []).flatMap(p => [p.sessionId, ...(p.parts ?? [])])
        const allIds = [...new Set([current, bot.id, ...(bot.parts ?? []), ...convIds, ...openIds])].filter(Boolean)
        for (const sid of allIds) {
          if (!ids.includes(sid)) ids.push(sid)
          const old = nextById[sid] ?? {}
          nextById[sid] = {
            ...old,
            id: sid,
            title: old.title ?? '',
            displayTitle: old.displayTitle ?? '',
            updatedAt: Number(activity?.[sid]) > 0 ? Number(activity[sid]) : old.updatedAt || (typeof bot.createdAt === 'number' ? bot.createdAt : 0),
            createdAt: old.createdAt || (typeof bot.createdAt === 'number' ? bot.createdAt : 0),
            retainedBy: sid === currentMain ? { mainView: 1 } : {},
          }
          if (!statusMap.has(sid)) statusMap.set(sid, { running: false })
        }
      }
      for (const room of rooms) {
        const current = room.sessionId || room.id
        const allIds = [...new Set([current, room.id, ...(room.ownParts ?? []), ...(room.parts ?? [])])].filter(Boolean)
        for (const sid of allIds) {
          if (!ids.includes(sid)) ids.push(sid)
          const old = nextById[sid] ?? {}
          nextById[sid] = {
            ...old,
            id: sid,
            title: old.title ?? '',
            displayTitle: old.displayTitle ?? '',
            updatedAt: old.updatedAt || (typeof room.lastAt === 'number' ? room.lastAt : typeof room.createdAt === 'number' ? room.createdAt : 0),
            createdAt: old.createdAt || (typeof room.createdAt === 'number' ? room.createdAt : 0),
            retainedBy: sid === currentMain ? { mainView: 1 } : {},
          }
          if (!statusMap.has(sid)) statusMap.set(sid, { running: false })
        }
      }
      for (const agent of agents) {
        for (const sid of agent.sessions ?? []) {
          if (ids.includes(sid)) continue
          ids.push(sid)
          const old = nextById[sid] ?? {}
          const title = titles[sid] ?? old.title ?? ''
          nextById[sid] = {
            ...old, id: sid, title, displayTitle: title,
            updatedAt: Number(activity[sid]) || old.updatedAt || 0,
            createdAt: old.createdAt || 0,
            retainedBy: sid === currentMain ? { mainView: 1 } : {},
          }
          if (!statusMap.has(sid)) statusMap.set(sid, { running: false })
        }
      }
      sessionsState.set({ ...prev, ids, byId: nextById })
      sessionStatusState.set(new Map(statusMap))
    },
    // Whether a turn runs in each part, the shell's session status the activity row
    // reads: the host's work.turns, as DSH's own status reports a running session.
    syncRunning(turns = {}) {
      let changed = false
      for (const [sid, status] of statusMap) {
        const running = turns?.[sid] !== undefined
        if ((status?.running === true) !== running) {
          statusMap.set(sid, { ...status, running })
          changed = true
        }
      }
      if (changed) sessionStatusState.set(new Map(statusMap))
    },
    setCompletionUnread(id, unread) {
      if (!id) return
      const status = statusMap.get(id) ?? {}
      if ((status.completionUnread === true) === unread) return
      statusMap.set(id, { ...status, completionUnread: unread })
      sessionStatusState.set(new Map(statusMap))
    },
    updateSessionMeta(id, patch) {
      if (!id) return
      const prev = sessionsState.getSnapshot()
      const old = prev.byId[id] ?? { id, updatedAt: 0, createdAt: 0, retainedBy: {} }
      const nextIds = prev.ids.includes(id) ? prev.ids : [...prev.ids, id]
      sessionsState.set({
        ...prev,
        ids: nextIds,
        byId: { ...prev.byId, [id]: { ...old, ...patch } },
      })
    },
    async refresh() { return undefined },
    async refreshProjections() { return undefined },
  }

  const readOnlyPendingPart = new Map()
  const uiWorkspace = {
    openSession(target) {
      if (!target) return
      const redirectedOwner = readOnlyPendingPart.get(target)
      if (redirectedOwner) {
        readOnlyPendingPart.delete(target)
        sessions.setMainSession(redirectedOwner)
        sessions.setViewedPart(redirectedOwner, target)
        return
      }
      sessions.setMainSession(target)
      sessions.setViewedPart(target, null)
    },
    markReadOnlyPartOpen(ownerMainId, targetPartId) {
      readOnlyPendingPart.set(targetPartId, ownerMainId)
    },
  }

  // Each conversation's newest closed turn, from the host's turn-end feed: what the
  // details panel's run stats and the aside dock wait for (a turn closing). Only the
  // turn number and its end are known here; a turn without a start owns no card.
  const conversations = new Map()
  const conversationOf = (sessionId) => {
    let entry = conversations.get(sessionId)
    if (!entry) {
      entry = { chat: createObservable({ timeline: { turns: new Map([[0, { turn: 0, end: 0 }]]) } }), openTurn: createObservable(null) }
      conversations.set(sessionId, entry)
    }
    return entry
  }
  feed?.subscribe?.(['turn-end'], (payload) => {
    const sessionId = payload?.sessionId
    const turn = Number(payload?.turn)
    if (typeof sessionId !== 'string' || !Number.isFinite(turn)) return
    const entry = conversationOf(sessionId)
    const last = [...entry.chat.getSnapshot().timeline.turns.keys()].at(-1)
    if (turn <= last) return
    entry.chat.set({ timeline: { turns: new Map([[turn, { turn, end: turn }]]) } })
  })
  const uiConversation = {
    imageUrl: (sessionId, attachment) => (attachment?.attachmentId ? `#attachment:${sessionId}:${attachment.attachmentId}` : ''),
    binding: (binding) => {
      const id = typeof binding === 'string' ? binding : binding?.id
      if (!id) return { openTurn: createObservable(null), target: () => createObservable(undefined) }
      const entry = conversationOf(id)
      return { openTurn: entry.openTurn, target: name => (name === 'chat' ? entry.chat : createObservable(undefined)) }
    },
  }

  const tokenStyles = new Map()
  const theme = {
    overrideTokens(id, tokens) {
      const declarations = mode => Object.entries(tokens ?? {}).map(([name, pair]) => {
        const value = typeof pair === 'string' ? pair : pair?.[mode]
        return typeof value === 'string' ? `${name}:${value};` : ''
      }).join('')
      // Body defines its own dark tokens, so apply the palette at both levels.
      const style = document.createElement('style')
      style.textContent = `
        :root, :root > body { ${declarations('light')} }
        :root:has(> body[data-ds-dark-theme]), :root > body[data-ds-dark-theme] { ${declarations('dark')} }
      `
      tokenStyles.get(id)?.remove()
      document.head.append(style)
      tokenStyles.set(id, style)
      return () => {
        style.remove()
        if (tokenStyles.get(id) === style) tokenStyles.delete(id)
      }
    },
  }

  const workspaceReview = createObservable(null)
  const services = new Map([
    ['workspaceReview', workspaceReview],
    ['slots', slots],
    ['layout', layout],
    ['connection', connection],
    ['sessions', sessions],
    ['uiWorkspace', uiWorkspace],
    ['uiConversation', uiConversation],
    ['theme', theme],
    ['locale', locale],
  ])

  const effects = []
  const disposers = []

  const makeFork = (fn) => {
    const dispose = () => fn()
    dispose.dispose = dispose
    return dispose
  }

  const ctx = {
    slots,
    layout,
    connection,
    sessions,
    uiWorkspace,
    uiConversation,
    theme,
    get: (name) => services.get(name),
    on(name, listener) {
      let set = events.get(name)
      if (!set) events.set(name, set = new Set())
      set.add(listener)
      return () => set.delete(listener)
    },
    emit,
    effect(fn, label) {
      let stop
      let disposed = false
      try {
        stop = fn()
      } catch (error) {
        console.warn(`[Godbot] effect failed (${label ?? 'unnamed'})`, error)
        return makeFork(() => {})
      }
      const clean = () => {
        if (disposed) return
        disposed = true
        if (typeof stop === 'function') stop()
      }
      disposers.push(clean)
      return makeFork(clean)
    },
    inject(deps, cb) {
      const scope = { ...ctx }
      let missing = false
      for (const dep of deps) {
        const svc = services.get(dep)
        if (svc === undefined) missing = true
        else scope[dep] = svc
      }
      if (missing) return makeFork(() => {})
      const childEffects = []
      scope.effect = (fn, label) => {
        const fork = ctx.effect(fn, label)
        childEffects.push(fork)
        return fork
      }
      try { cb(scope) } catch (error) { console.warn('[Godbot] inject failed', deps, error) }
      return makeFork(() => {
        while (childEffects.length) childEffects.pop().dispose()
      })
    },
    plugin({ inject = [], apply }) {
      return ctx.inject(inject, scope => apply(scope))
    },
    dispose() {
      while (effects.length) effects.pop()()
      while (disposers.length) disposers.pop()()
      feed?.close?.()
    },
    baseHooks: {
      sessions: sessionsState,
      sessionStatus: sessionStatusState,
      session: activeSessionStore,
    },
    initialSnapshot,
  }

  if (initialSnapshot?.bots || initialSnapshot?.rooms) {
    sessions.syncFromSnapshot(initialSnapshot.bots, initialSnapshot.rooms, initialSnapshot.partActivity, initialSnapshot.agents, initialSnapshot.partTitles)
    const fallbackId = initialSnapshot.mainBotId
      ? (initialSnapshot.bots?.find(b => b.id === initialSnapshot.mainBotId)?.sessionId ?? initialSnapshot.mainBotId)
      : (initialSnapshot.bots?.[0]?.sessionId ?? initialSnapshot.bots?.[0]?.id ?? initialSnapshot.rooms?.[0]?.sessionId ?? initialSnapshot.rooms?.[0]?.id)
    if (fallbackId) sessions.setMainSession(fallbackId)
  }

  return ctx
}

export function buildStandaloneBaseHooks(ctx) {
  return {
    sessions: ctx.sessions.list,
    sessionStatus: ctx.sessions.statusMap,
    session: ctx.baseHooks.session,
    useSessionRetainInfo: (sessionId, selector = v => v) => {
      const store = ctx.sessions.list
      const cache = useRef({ has: false, snap: undefined, out: undefined })
      const getSnapshot = () => {
        const snap = store.getSnapshot()
        if (cache.current.has && Object.is(cache.current.snap, snap)) return cache.current.out
        const nextOut = selector(snap.byId?.[sessionId])
        if (cache.current.has && Object.is(cache.current.out, nextOut)) {
          cache.current.snap = snap
          return cache.current.out
        }
        cache.current = { has: true, snap, out: nextOut }
        return nextOut
      }
      return useSyncExternalStore(store.subscribe, getSnapshot, getSnapshot)
    },
  }
}
