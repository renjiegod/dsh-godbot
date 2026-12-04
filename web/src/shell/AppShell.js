import { createElement as h, Fragment, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { executionStyle } from '../../../src/client/execution-history.js'
import { createClient } from '../../../src/client/model.js'
import { mountTeamSurface } from '../../../src/client/team-surface.js'
import { EMPTY_ROSTER } from '../../../src/client/team-ui/sources.js'
import { installLocale, t } from '../../../src/client/team-ui/i18n.js'
import { installStyles } from '../../../src/client/team-ui/styles.js'
import controlsCss from '../../../src/client/workspace-controls.css'
import modalCss from '../../../src/client/modal.css'
import inboxCss from '../../../src/client/workspace-inbox.css'
import runtimeCss from '../../../src/client/workspace-runtime.css'
import {
  buildStandaloneBaseHooks,
  createSlotRenderer,
  createStoreHook,
  SlotOutlet,
} from './cordis-shim.js'
import { SessionView } from './SessionView.js'
import { ClusterButton } from './ClusterPanel.js'
import { ComputerControlsButton } from './ComputerControls.js'
import { WorkspaceReview } from './WorkspaceReview.js'
import { resolveSessionTarget } from './session-helpers.js'
import { isWorkBoardHash, managementHash, providerSettingsHash, sandboxSettingsHash } from '../../../src/team/workspace-routes.js'

// A work board deep link (#/godbot/work[/GB-n[/comment/<id>]|/view/<id>]) as the
// board it opens, the way the DSH shell's router reads it (navigation.js).
export function workBoardRoute(hash) {
  if (!isWorkBoardHash(hash)) return null
  const parts = hash.split('/')
  return parts[3] === 'view' ? { viewId: parts[4] } : { id: parts[3], comment: parts[5] }
}

const settingsPages = new Map([
  [managementHash, 'tasks'],
  [providerSettingsHash, 'local-agents'],
  [sandboxSettingsHash, 'sandboxes'],
])

const THEME_PREF_KEY = 'godbot.web.color-scheme.v1'
const SCHEME_LABELS = {
  en: { label: 'Color scheme', system: 'Follow system', light: 'Light', dark: 'Dark' },
  zh: { label: '显示模式', system: '跟随系统', light: '浅色', dark: '深色' },
  'zh-TW': { label: '顯示模式', system: '跟隨系統', light: '淺色', dark: '深色' },
}

export function readColorSchemePref() {
  try {
    const val = localStorage.getItem(THEME_PREF_KEY)
    if (val === 'light' || val === 'dark' || val === 'system') return val
  } catch { /* ignore */ }
  return 'system'
}

export function applyColorScheme(pref) {
  if (typeof document === 'undefined' || !document.body) return
  const resolved = pref === 'system'
    ? (window.matchMedia?.('(prefers-color-scheme: dark)').matches ? 'dark' : 'light')
    : pref
  if (resolved === 'dark') {
    document.body.setAttribute('data-ds-dark-theme', '')
    document.documentElement.style.colorScheme = 'dark'
  } else {
    document.body.removeAttribute('data-ds-dark-theme')
    document.documentElement.style.colorScheme = 'light'
  }
}

function ColorSchemeSetting({ ctx }) {
  const [scheme, setScheme] = useState(readColorSchemePref)
  const locale = ctx.get('locale')
  const activeLocale = useSyncExternalStore(
    locale.subscribe,
    () => locale.getLocale().active,
    () => locale.getLocale().active,
  )
  const labels = SCHEME_LABELS[activeLocale] ?? SCHEME_LABELS.en

  const onSchemeChange = (next) => {
    setScheme(next)
    try { localStorage.setItem(THEME_PREF_KEY, next) } catch { /* ignore */ }
    applyColorScheme(next)
    ctx.emit('theme/change')
  }

  return h('div', { className: 'bt-set-row', 'data-standalone-appearance': '' },
    h('div', { className: 'bt-set-copy' }, h('span', null, labels.label)),
    h('div', { className: 'bt-set-control' },
      h('select', {
        className: 'bt-select',
        'aria-label': labels.label,
        value: scheme,
        onChange: e => onSchemeChange(e.target.value),
      },
        h('option', { value: 'system' }, labels.system),
        h('option', { value: 'light' }, labels.light),
        h('option', { value: 'dark' }, labels.dark))))
}

function StandaloneGeneralSettings({ ctx, snapshot, hostIdentity }) {
  const locale = ctx.get('locale')
  const activeLocale = useSyncExternalStore(
    locale.subscribe,
    () => locale.getLocale().active,
    () => locale.getLocale().active,
  )

  return h(Fragment, null,
    h('div', { className: 'bt-set-row', 'data-standalone-locale': '' },
      h('div', { className: 'bt-set-copy' },
        h('span', null, '界面语言 (Language)'),
        h('span', { className: 'bt-set-hint' }, '实时切换工作台语言')),
      h('div', { className: 'bt-set-control' },
        h('select', {
          className: 'bt-select',
          'aria-label': '界面语言',
          value: activeLocale.startsWith('en') ? 'en' : activeLocale === 'zh-TW' ? 'zh-TW' : 'zh',
          onChange: e => locale.setLanguage(e.target.value),
        },
        h('option', { value: 'zh' }, '简体中文'),
        h('option', { value: 'zh-TW' }, '繁體中文'),
        h('option', { value: 'en' }, 'English')))),
    h('div', { className: 'bt-set-row', 'data-host-identity': '' },
      h('div', { className: 'bt-set-copy' },
        h('span', null, '宿主构建标识 (Host identity)'),
        h('span', { className: 'bt-set-hint' },
          `version=${hostIdentity?.version ?? snapshot?.version ?? 'unknown'} · build=${hostIdentity?.buildId ?? 'unknown'} · assets=${String(hostIdentity?.clientSha256 ?? '').slice(0, 12) || 'n/a'}`))))
}

function TeamSessionSync({ ctx, useRoster }) {
  const roster = useRoster(v => v)
  useEffect(() => {
    if (roster?.ready) {
      ctx.sessions.syncFromSnapshot(roster.bots, roster.rooms, roster.partActivity, roster.agents, roster.partTitles)
    }
  }, [ctx, roster])
  return null
}

function TeamSessionBridge({ ctx, feed, client, hostIdentity }) {
  const useRosterHook = useMemo(() => {
    const entries = ctx.slots.entries('sidebar.workspaces')
    const primary = entries[0]
    const injected = typeof primary?.inject === 'function' ? primary.inject() : null
    const rosterStore = injected?.hooks?.roster
    const uiStore = injected?.hooks?.ui
    const actions = injected?.actions
    // The team's live stores, as hooks: the composer's approval, question and queue
    // docks read them the way the DSH shell's slots do.
    const hook = name => (injected?.hooks?.[name] ? createStoreHook(injected.hooks[name]) : undefined)
    const hooks = {
      useRoster: hook('roster'),
      useWork: hook('work'),
      useCards: hook('cards'),
      useHeldCards: hook('heldCards'),
      workStore: injected?.hooks?.work,
    }
    return { rosterStore, uiStore, actions, hooks }
  }, [ctx, ctx.slots.getVersion('sidebar.workspaces')])

  const roster = useSyncExternalStore(
    useRosterHook.rosterStore?.subscribe ?? (() => () => {}),
    useRosterHook.rosterStore?.getSnapshot ?? (() => EMPTY_ROSTER),
    useRosterHook.rosterStore?.getSnapshot ?? (() => EMPTY_ROSTER),
  )

  const useUi = useMemo(() => {
    const store = useRosterHook.uiStore
    return (selector = v => v) => useSyncExternalStore(
      store?.subscribe ?? (() => () => {}),
      () => selector(store?.getSnapshot?.() ?? {}),
      () => selector(store?.getSnapshot?.() ?? {}),
    )
  }, [useRosterHook.uiStore])

  const activeTarget = useSyncExternalStore(
    ctx.sessions.activeTarget.subscribe,
    ctx.sessions.activeTarget.getSnapshot,
    ctx.sessions.activeTarget.getSnapshot,
  )

  useEffect(() => {
    if (roster?.ready) {
      ctx.sessions.syncFromSnapshot(roster.bots, roster.rooms, roster.partActivity, roster.agents, roster.partTitles)
      const list = ctx.sessions.list.getSnapshot()
      const currentMain = Object.values(list.byId).find(s => (s?.retainedBy?.mainView ?? 0) > 0)?.id
      if (!currentMain && roster.mainBotId) {
        const bot = roster.byId[roster.mainBotId]
        ctx.sessions.setMainSession(bot?.sessionId ?? roster.mainBotId)
      }
    }
  }, [ctx, roster])

  // The shell's running status follows the host's turns, so the shared activity row
  // shows the Bot at work while a turn runs and only background work after it.
  const workStore = useRosterHook.hooks.workStore
  useEffect(() => {
    if (!workStore) return undefined
    const sync = () => ctx.sessions.syncRunning(workStore.getSnapshot()?.turns)
    sync()
    return workStore.subscribe(sync)
  }, [ctx, workStore, roster?.ready])

  const viewedPart = resolveSessionTarget(roster, activeTarget)?.sessionId
  useEffect(() => { ctx.sessions.setCompletionUnread(viewedPart, false) }, [ctx, viewedPart])

  useEffect(() => {
    if (!feed || !useRosterHook.rosterStore) return undefined
    return feed.subscribe('notice', (notice) => {
      if (notice?.kind !== 'message' && notice?.kind !== 'group') return
      const selected = resolveSessionTarget(useRosterHook.rosterStore.getSnapshot(), ctx.sessions.activeTarget.getSnapshot())
      if (notice.sessionId !== selected?.sessionId) ctx.sessions.setCompletionUnread(notice.sessionId, true)
    })
  }, [ctx, feed, useRosterHook.rosterStore])

  useEffect(() => {
    if (!feed || !roster?.ready) return undefined
    let seenHello = false
    return feed.subscribe(['revision', 'live', 'hello'], (_payload, topic) => {
      // Ignore the very first `hello` on initial connect because state was just pulled;
      // refresh immediately on reconnect `hello` or any `revision`/`live` update.
      if (topic === 'hello' && !seenHello) {
        seenHello = true
        return
      }
      if (typeof document !== 'undefined') {
        document.dispatchEvent(new Event('visibilitychange'))
      }
    })
  }, [feed, roster?.ready])

  const actions = useMemo(() => ({
    ...(useRosterHook.actions ?? {}),
    godbot: {
      ...(useRosterHook.actions?.godbot ?? {}),
      updateSessionMeta: ctx.sessions.updateSessionMeta,
      hostIdentity,
    },
  }), [useRosterHook.actions, ctx, hostIdentity])

  return h(SessionView, {
    roster,
    rosterStore: useRosterHook.rosterStore,
    hooks: useRosterHook.hooks,
    activeTarget,
    client,
    actions,
    useUi,
    feed,
    onResetPart: (activePartId) => {
      const targetId = activeTarget?.sessionId || activePartId
      if (targetId) ctx.sessions.setViewedPart(targetId, null)
    },
  })
}

export function AppShell({ ctx, feed, snapshot, hostIdentity, baseHooks }) {
  const [mounted, setMounted] = useState(false)
  const localeReadyRef = useRef(false)

  // The workspace controls and dialogs (the workbench inbox among them), which the
  // DSH plugin entry installs (src/client/index.js).
  useEffect(() => {
    const style = installStyles(controlsCss + executionStyle + modalCss + inboxCss + runtimeCss, 'workspace-controls')
    return () => style.remove()
  }, [])

  const client = useMemo(() => createClient(ctx.connection), [ctx])
  const renderSlot = useMemo(() => createSlotRenderer(ctx.slots, baseHooks), [ctx.slots, baseHooks])

  // Register standalone settings and the base header before mounting the team surface.
  useEffect(() => {
    if (!localeReadyRef.current) {
      localeReadyRef.current = true
      installLocale(ctx.get('locale'))
    }
    const offHeaderBase = ctx.slots.register({
      name: 'conversation.session.header',
      priority: 0,
      inject: () => {
        const target = ctx.sessions.activeTarget.getSnapshot()
        return {
          sessionId: target?.partId || target?.sessionId || '',
          hooks: baseHooks,
        }
      },
    }, () => null)

    const offColorScheme = ctx.slots.register({
      name: 'settings.general.item',
      id: 'color-scheme',
      order: 1,
    }, () => h(ColorSchemeSetting, { ctx }))
    const offGeneral = ctx.slots.register({
      name: 'settings.general.item',
      id: 'standalone-info',
      order: 2,
    }, () => h(StandaloneGeneralSettings, { ctx, snapshot, hostIdentity }))

    const hash = window.location.hash
    const initialBoard = workBoardRoute(hash)
    const initialSettings = settingsPages.get(hash)
    const target = initialBoard ? { workBoard: initialBoard } : initialSettings ? { settings: initialSettings } : hash || undefined
    const unmountSurface = mountTeamSurface(ctx, client, {
      clusterButton: props => h(ClusterButton, props),
      computerButton: props => h(ComputerControlsButton, props),
      back: () => {
        // Standalone mode stays in Godbot; switching to agent mode would return to DSH if embedded.
        const main = ctx.sessions.list.getSnapshot().byId
        const first = Object.values(main).find(Boolean)?.id
        if (first) ctx.sessions.setMainSession(first)
      },
    }, target)
    // A deep link followed after mount waits for the team surface's actions.
    let retry
    const onHash = (_event, tries = 0) => {
      clearTimeout(retry)
      const hash = window.location.hash
      const board = workBoardRoute(hash)
      const settings = settingsPages.get(hash)
      if (!board && !settings) return
      const actions = ctx.slots.entries('sidebar.workspaces')[0]?.inject?.()?.actions
      if (board && actions?.openWorkBoard) actions.openWorkBoard(board)
      else if (settings && actions?.openSettings) actions.openSettings(settings)
      else if (tries < 100) retry = setTimeout(() => onHash(undefined, tries + 1), 100)
    }
    window.addEventListener('hashchange', onHash)

    setMounted(true)

    return () => {
      setMounted(false)
      window.removeEventListener('hashchange', onHash)
      clearTimeout(retry)
      unmountSurface?.()
      offGeneral()
      offColorScheme()
      offHeaderBase()
    }
  }, [ctx, client, baseHooks, snapshot, hostIdentity])

  const activeTarget = useSyncExternalStore(
    ctx.sessions.activeTarget.subscribe,
    ctx.sessions.activeTarget.getSnapshot,
    ctx.sessions.activeTarget.getSnapshot,
  )
  const activeSessionId = activeTarget?.partId || activeTarget?.sessionId || ''

  const workspaceSlotVersion = useSyncExternalStore(
    l => ctx.slots.subscribe('sidebar.workspaces', l),
    () => ctx.slots.getVersion('sidebar.workspaces'),
    () => ctx.slots.getVersion('sidebar.workspaces'),
  )
  const settingsSlotVersion = useSyncExternalStore(
    l => ctx.slots.subscribe('sidebar.settings', l),
    () => ctx.slots.getVersion('sidebar.settings'),
    () => ctx.slots.getVersion('sidebar.settings'),
  )
  void workspaceSlotVersion
  void settingsSlotVersion

  const sidebarEntry = ctx.slots.entries('sidebar.workspaces')[0]
  const rosterStore = sidebarEntry?.inject?.()?.hooks?.roster

  return h('div', {
    className: 'gb-root gb_frame',
    'data-sidebar-collapsed': '',
    'data-rightbar-collapsed': '',
    'data-godbot-standalone': '',
  },
  h('aside', { className: 'gb_sidebarCol' },
    h(SlotOutlet, { slots: ctx.slots, name: 'sidebar.workspaces', baseHooks, props: { wide: true } }),
    h('div', { className: 'gb_footArea' },
      h('div', { className: 'gb_footerActions' }),
      h('div', { className: 'gb_settingsArea' },
        h(SlotOutlet, {
          slots: ctx.slots,
          name: 'sidebar.settings',
          baseHooks,
          props: { wide: true, renderSlot },
        })))),
  h('main', { className: 'gb_centerCol' },
    h('header', { className: 'gb_header', 'data-window-drag': '' },
      h('div', { className: 'gb_headerLeading' }),
      activeSessionId ? h(SlotOutlet, {
        slots: ctx.slots,
        name: 'conversation.session.header',
        baseHooks,
        props: { sessionId: activeSessionId },
      }) : null),
    mounted ? h(TeamSessionBridge, { ctx, feed, client, hostIdentity }) : h('div', { className: 'gb-sv-empty', role: 'status' }, t('Setting up your Main Bot…'))),
  h(SlotOutlet, { slots: ctx.slots, name: 'shell.overlay', baseHooks }),
  h(WorkspaceReview, { state: ctx.get('workspaceReview') }),
  rosterStore ? h(TeamSessionSync, {
    ctx,
    useRoster: (sel) => useSyncExternalStore(rosterStore.subscribe, () => sel(rosterStore.getSnapshot()), () => sel(rosterStore.getSnapshot())),
  }) : null)
}

export function createAppBaseHooks(ctx) {
  return buildStandaloneBaseHooks(ctx)
}
