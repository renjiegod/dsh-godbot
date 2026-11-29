// Modified for Godbot. See THIRD_PARTY_NOTICES.
import { createElement as h, Fragment, useEffect, useRef, useState } from 'react'
import { isMainOf } from './sources.js'
import { HEADER, currentPart, runStatsOf, stripHeader, usageOf } from './text.js'
import { AlertIcon, PlusIcon, ShareIcon, CloseIcon, ChevronLeftIcon, GearIcon } from './icons.js'
import { botState, BotMark, BotAvatar } from './mark.js'
import { GlobeIcon, Favicon, PanelMenu, menuItemFor } from './browser-pane.js'
import { drawerMenuKeys } from './side-model.js'
import { useEscape } from './overlay-hooks.js'
import { BotAvatarControl, BotManagementSettings, BotRuntimeSettings, InlineText } from './bot-settings.js'
import { GroupSettingsForm, GroupTodos, ROOM_MODES, roomSubtitle, shownMode } from './group-settings.js'
import { ModelMenu, modelOf } from './model-menu.js'
import { FolderMenu } from './folder-menu.js'
import { MemoryRow } from './memory-panel.js'
import { ScheduleSummary } from './schedules.js'
import { useGlide, useMorph } from './motion.js'
import { MemberApprovals, MemberState, MemberWorkButton, StopMemberWork, StopRoomWork, useMemberWork, workState } from './member-status.js'
import { canSetGoal, goalView, hasGoalAdmin } from './goal.js'
import { PermissionPicker, presetDanger, presetName } from './permission-picker.js'
import { TaskBoard } from './task-board.js'
import { BotConnectors } from './connectors.js'
import { ComputerDrawerPane } from './computer.js'
import { NewSessionButton } from './new-session.js'
import { sessionLabel, sessionMeta, sessionTime, useBotSessionRows, worksInBackground } from './bot-sessions.js'
import { CopyIdButton, SessionIdLine } from './copy-id.js'
import { t } from './i18n.js'
import { nativeMode } from '../native-agent-target.js'
import { useTurnFacts } from './btw.js'
import { lastClosedTurn } from './btw-model.js'

function transcriptOf(list, id, name, hiddenTurns = []) {
  const outline = list.projectionsBySession?.[id]?.values?.turnOutline ?? list.byId[id]?.projectionValues?.turnOutline
  if (!Array.isArray(outline)) return ''
  const lines = []
  for (const entry of outline) {
    if (hiddenTurns.includes(entry.turn)) continue
    if (entry.prompt && !HEADER.test(entry.prompt)) lines.push(`**${t('You')}:** ${entry.prompt.trim()}`)
    if (entry.response) lines.push(`**${name}:** ${stripHeader(entry.response).trim()}`)
  }
  return lines.join('\n\n')
}

const TAB_LABELS = { details: 'Details', browser: 'Browser', computer: 'Computer' }

const hostOf = (url) => { try { return new URL(url).hostname.replace(/^www\./, '') } catch { return '' } }
const shortUrl = url => String(url ?? '').replace(/^https?:\/\//i, '').replace(/^www\./i, '').replace(/\/$/, '')
const EMPTY_TABS = { ids: [], active: null }

// The Bot's permission preset, from the presets DeepSeek Harness offers.
function PermissionRow({ bot, roster, actions, run }) {
  const catalog = roster.permissions
  if (!catalog?.options?.length) return null
  const saved = bot.permission ?? catalog.defaultPreset
  return h('div', { className: 'bt-drawer-permission' },
    h('div', { className: 'bt-section-title' }, t('Permissions')),
    // A Bot without its own preset may run on another one set in DSH, so its first pick always applies.
    roster.readOnly ? h('span', null, presetName(saved, catalog))
      : h(PermissionPicker, { catalog, saved, repick: bot.permission === undefined, onPick: permission => run(actions.updateBot(bot.id, { permission })) }))
}

// The current part's turns, speed, cache hits and context. They settle when a turn of the
// chat closes, so that is when they are read again. The session's busy flag is not the
// signal: it also blinks for work that ends no turn, and a re-render of the panel is none
// either. The chat's turns arriving after the first read, or leaving, change nothing.
export function RunStats({ bot, part, actions }) {
  const scope = `${bot.id}:${part ?? ''}`
  const closed = lastClosedTurn(useTurnFacts(part, actions).turns)
  const [read, setRead] = useState(null)
  const last = useRef(null)
  const reads = useRef(0)
  useEffect(() => {
    if (!actions.runStats) return
    const before = last.current
    last.current = { scope, closed }
    // Turns that are not known (yet, or any more) say nothing about the figures.
    if (before !== null && before.scope === scope && (before.closed === closed || before.closed === undefined || closed === undefined)) return
    const order = ++reads.current
    actions.runStats(bot.id).then(
      // Only the newest read shows; a slower earlier one does not overwrite it.
      (values) => { if (order === reads.current) setRead({ scope, values }) },
      // The line stays as it was until the next read works.
      () => {},
    )
  }, [scope, closed, actions])
  const shown = runStatsOf(read?.scope === scope ? read.values : null)
  if (shown.length === 0) return null
  return h('div', { className: 'bt-run-stats' },
    shown.map((entry, index) => h(Fragment, { key: entry.key },
      index > 0 ? h('span', { className: 'bt-run-sep', 'aria-hidden': true }, '·') : null,
      h('span', { title: entry.title }, entry.text))))
}

// The Bot's browser inside the details page: its tabs as small window cards in the
// desktop apps, a pointer there on web.
function BrowserCards({ bot, sessionId, roster, actions, useBrowserTabs, useBrowserPages }) {
  const state = useBrowserTabs(map => map[bot.id] ?? EMPTY_TABS)
  const pages = useBrowserPages(map => map)
  useEffect(() => { actions.browserEnsure?.(bot.id) }, [bot.id])
  if (roster.browser !== true || !actions.browserShow) {
    return h('div', { className: 'bt-browser-empty-mark' },
      h(BotMark, { bot, size: 40, state: 'idle', live: true }),
      h('div', { className: 'bt-browser-empty-title' }, t("{name}'s browser", { name: bot.name })),
      h('div', { className: 'bt-muted' }, t('Open a page here and {name} can read it with you. Logins and cookies stay with {name}; other Bots never see them.', { name: bot.name })),
      h('button', { type: 'button', className: 'bt-browser-retry', onClick: () => (actions.openBrowser ? actions.openBrowser(sessionId) : (actions.showDetails ? actions.showDetails(sessionId, 'browser') : undefined)) }, t('Open browser')))
  }
  if (state.ids.length === 0) {
    return h('div', { className: 'bt-browser-empty-mark' },
      h(BotMark, { bot, size: 40, state: 'idle', live: true }),
      h('div', { className: 'bt-browser-empty-title' }, t("{name}'s browser", { name: bot.name })),
      h('div', { className: 'bt-muted' }, t('Open a page here and {name} can read it with you. Logins and cookies stay with {name}; other Bots never see them.', { name: bot.name })),
      h('button', { type: 'button', className: 'bt-browser-retry', onClick: () => actions.openBrowser(sessionId) }, t('Open browser')))
  }
  return h('div', { className: 'bt-bcards' },
    state.ids.map((tabId, index) => {
      const page = pages[tabId] ?? {}
      const label = page.title || shortUrl(page.url) || t('New tab')
      return h('div', { key: tabId, className: 'bt-bcard', 'data-active': state.active === tabId || undefined, style: { animationDelay: `${index * 30}ms` } },
        h('button', { type: 'button', className: 'bt-bcard-shot', 'aria-label': t('Open {title}', { title: label }), title: page.url, onClick: () => actions.browserPick(sessionId, tabId) },
          page.excerpt
            ? h('span', { className: 'bt-bcard-preview' },
                h('span', { className: 'bt-bcard-ptitle' }, label),
                h('span', { className: 'bt-bcard-excerpt' }, page.excerpt))
            : h('span', { className: 'bt-bcard-blank' }, h(GlobeIcon), h('span', null, label))),
        h('button', {
          type: 'button', className: 'bt-bcard-x', 'aria-label': t('Close tab'), title: t('Close tab'),
          onClick: () => { void actions.browserCloseTab(bot.id, tabId) },
        }, '×'),
        h('div', { className: 'bt-bcard-row' },
          h(Favicon, { src: page.favicon, className: 'bt-bcard-fav' }),
          h('span', { className: 'bt-bcard-title' }, label),
          page.url ? h('span', { className: 'bt-bcard-host' }, hostOf(page.url)) : null))
    }),
    h('button', { type: 'button', className: 'bt-bcard-new', style: { animationDelay: `${state.ids.length * 30}ms` }, onClick: () => actions.browserNewTab(sessionId) }, h(PlusIcon), t('New tab')))
}

// A saved value shows as soon as it is typed and until the host has answered, so the
// old text does not flash back between the blur and the roster update. `save` returns
// the promise of the save.
function useSaved(value, save) {
  const [pending, setPending] = useState(null)
  const commit = (next) => {
    setPending({ next })
    return Promise.resolve(save(next)).then(
      (ok) => { setPending(null); return ok },
      () => { setPending(null); return false },
    )
  }
  return [pending ? pending.next : value, commit]
}

// The Bot's label under its name, a field that reads as plain text until it is hovered.
function BotLabel({ bot, actions, run }) {
  const [role, save] = useSaved(bot.role ?? '', next => run(actions.updateBot(bot.id, { role: next })))
  return h(InlineText, { label: t('Label'), value: role, placeholder: t('Add a label'), maxLength: 24, className: 'bt-drawer-role-input', onSave: save })
}

// About: a Bot's instructions or a group's notice in the overview, folded to five lines.
// With `onSave` the Bot's text is edited in place: a click turns it into a field, and an
// empty one is a field already.
function About({ text, title = 'About', label, placeholder, onSave }) {
  const [open, setOpen] = useState(false)
  const [editing, setEditing] = useState(false)
  const [shown, save] = useSaved(text, next => onSave(next))
  const long = shown.split('\n').length > 5 || shown.length > 240
  const body = useRef(null)
  useMorph(body, open)
  const field = onSave !== undefined && (editing || shown === '')
  // A click that ends a text selection is a copy, not an edit.
  const edit = () => { if (!window.getSelection?.()?.toString()) setEditing(true) }
  return h('div', null,
    h('div', { className: 'bt-section-title' }, t(title)),
    field
      ? h(InlineText, { label, value: shown, multiline: true, placeholder, autoFocus: editing, className: 'bt-input bt-input-area', onSave: save, onDone: () => setEditing(false) })
      : h('div', {
          ref: body, className: 'bt-about', 'data-open': open || undefined,
          ...(onSave ? { role: 'button', tabIndex: 0, title: t('Edit'), 'data-editable': '', onClick: edit, onKeyDown: (event) => { if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); setEditing(true) } } } : {}),
        }, shown),
    long && !field ? h('button', { type: 'button', className: 'bt-more', onClick: () => setOpen(value => !value) }, open ? t('Show less') : t('Show more')) : null)
}

// A group's face in its details: its first members side by side, each on a disc that
// cuts into the one before, and how many more there are.
const PILE_MAX = 4
function MemberPile({ room, roster }) {
  const members = room.members.map(id => roster.byId[id]).filter(Boolean)
  const shown = members.length > PILE_MAX ? members.slice(0, PILE_MAX - 1) : members
  const more = members.length - shown.length
  return h('span', { className: 'bt-pile', 'aria-hidden': true },
    shown.map((bot, index) => h('span', { key: bot.id, className: 'bt-pile-face', style: { animationDelay: `${index * 40}ms` } }, h(BotMark, { bot, size: 44, live: true }))),
    more > 0 ? h('span', { key: 'more', className: 'bt-pile-face bt-pile-more', style: { animationDelay: `${shown.length * 40}ms` } }, `+${more}`) : null)
}

const markOf = entry => (entry?.state === 'ask' ? 'alert' : entry?.state === 'work' ? workState(entry.doing) : 'idle')

// One member: its mark, name and what it is doing on one surface that opens its chat;
// Stop beside it while it works here, and the approvals it waits on below.
function MemberRow({ member, entry, room, roster, actions }) {
  return h('div', { role: 'listitem', className: 'bt-member' },
    h('div', { className: 'bt-member-row' },
      h('button', { type: 'button', className: 'bt-member-open', title: t("Open {name}'s chat", { name: member.name }), onClick: () => actions.openSession(member.id) },
        h(BotMark, { bot: member, size: 32, state: markOf(entry) }),
        h('span', { className: 'bt-member-text' },
          h('span', { className: 'bt-member-line' },
            h('span', { className: 'bt-member-name' }, member.name),
            room.admin === member.id ? h('span', { className: 'bt-tag' }, t('Admin')) : null),
          h(MemberState, { entry, bot: member, room, roster }))),
      h(MemberWorkButton, { entry, bot: member, room, actions }),
      h(StopMemberWork, { entry, bot: member, room, actions })),
    h(MemberApprovals, { entry, bot: member, actions }))
}

// A group's overview: what members read, who is in it, who answers, and what it
// remembers. Changes are made in its settings.
function GroupOverview({ room, roster, actions, usage, useWork, openSettings }) {
  const members = room.members.map(id => roster.byId[id]).filter(Boolean)
  const { entries } = useMemberWork(room, useWork)
  return [
    room.notice
      ? h(About, { key: 'notice', title: 'Notice', text: room.notice })
      : h('button', { key: 'notice', type: 'button', className: 'bt-more', onClick: openSettings }, t('Add a notice in group settings')),
    h(GroupTodos, { key: 'todos', room, actions }),
    h('div', { key: 'members' },
      h('div', { className: 'bt-members-head' },
        h('div', { className: 'bt-section-title' }, t('Members · {count}', { count: members.length })),
        h(StopRoomWork, { room, entries, actions })),
      h('div', { className: 'bt-members', role: 'list' }, members.map(member => h(MemberRow, {
        key: member.id, member, entry: entries.find(item => item.id === member.id), room, roster, actions,
      })))),
    h('div', { key: 'tasks' }, h('button',{type:'button',className:'bt-soft',onClick:()=>actions.openWorkBoard({filters:{room:room.id}})},t('Show group board')), h(TaskBoard, { room, roster, actions })),
    h('div', { key: 'goal' }, h('div', { className: 'bt-section-title' }, t('Goal')),
      h('div', { className: 'bt-kv' },
        room.goal
          ? [h('span', { key: 't' }, room.goal.title, ' ', h('span', { className: 'bt-note' }, goalView(room.goal, { roster })?.barLabel ?? '')),
            h('button', {
              key: 's', type: 'button', className: 'bt-soft bt-soft-sm',
              onClick: () => {
                actions.toggleGoal(room.id)
                // On a narrow layout the panel is a drawer over the header: leave it.
                if (typeof document !== 'undefined' && document.querySelector('[data-rightbar-fullscreen]')) actions.closeOverlay()
              },
            }, t('Show'))]
          : h('button', {
            type: 'button', className: 'bt-soft bt-soft-sm', disabled: !canSetGoal(room, roster),
            title: hasGoalAdmin(room, roster) ? undefined : t('This group has no admin'),
            onClick: () => actions.composeGoal(room.id),
          }, t('Set a goal')))),
    h('div', { key: 'mode' }, h('div', { className: 'bt-section-title' }, t('Who answers')),
      h('div', { className: 'bt-kv' }, h('span', null, t(ROOM_MODES.find(([id]) => id === shownMode(room, roster))?.[1] ?? 'Everyone')))),
    room.permission ? h('div', { key: 'permission' }, h('div', { className: 'bt-section-title' }, t('Permissions')),
      h('div', { className: 'bt-kv' }, h('span', { className: presetDanger(room.permission) ? 'bt-perm-danger' : undefined }, presetName(room.permission, roster.permissions)))) : null,
    roster.memory === false ? null : h(MemoryRow, { key: 'memory', owner: { id: room.id, name: room.name, group: true }, actions }),
    usage ? h('div', { key: 'usage' }, h('div', { className: 'bt-section-title' }, t('Usage')),
      h('div', { className: 'bt-kv' }, h('span', null, room.name), h('span', null, usage))) : null,
  ]
}

// A Bot's chat sessions by last activity, with running sessions first. Each row shows
// the first thing the user asked in it. Every Bot's chat has parts, whether it answers with a Godbot model or a
// local CLI. Any of them opens from here, even while another one works: the one that
// works goes on in the background, marked Running, and takes input again once opened.
function BotSessions({ bot, part, run, useSessions, actions, roster }) {
  const entries = useBotSessionRows(bot, roster, useSessions)
  // Two sessions running at once means two model calls: shown only while a background
  // part really runs, above the list rather than as a quiet footnote.
  const backgroundRunning = entries.some(entry => !entry.current && entry.running)
  return h('div', { className: 'bt-drawer-model' },
    h('div', { className: 'bt-section-title' }, t('Sessions')),
    h(NewSessionButton, { bot, roster, actions, sessionId: part, variant: 'panel' }),
    backgroundRunning
      ? h('div', { className: 'bt-agent-sessions-warn', role: 'status' },
          h(AlertIcon),
          h('span', null, t('A running session keeps using model calls in the background.')))
      : null,
    h('div', { className: 'bt-agent-sessions' }, entries.map(entry => {
      const label = sessionLabel(entry, { bot, roster, rowTitle: entry.rowTitle })
      const meta = entry.current && !entry.running && !entry.waiting ? { text: t('Current') } : sessionMeta(entry, entry.at)
      const hint = entry.current ? t('Current session') : entry.running ? t('Open this running session') : entry.background ? t('Open this session') : t('Open this earlier session')
      return h('div', { key: entry.id, className: `bt-agent-session-row${entry.current ? ' is-current' : ''}` },
        h('button', {
          type: 'button', disabled: entry.current,
          'aria-current': entry.current || undefined,
          className: `bt-agent-session${entry.current ? ' is-current' : ''}${entry.running ? ' is-running' : ''}`,
          title: [label, sessionTime(entry.at), hint].filter(Boolean).join('\n'),
          onClick: entry.current ? undefined : () => run(actions.openPart(bot.id, entry.head)),
        },
          h('span', { className: 'bt-agent-session-name' }, label),
          h('span', { className: 'bt-agent-session-meta', 'data-tone': meta.tone },
            meta.tone === 'run' ? h('span', { className: 'bt-agent-session-run', role: 'status' }, h('i', { className: 'bt-session-pulse', 'aria-hidden': true }), meta.text)
              : meta.text)),
        h(CopyIdButton, { id: entry.id }))
    })))
}

export function DetailsDrawer(props) {
  const { sessionId, startTab, roster, actions } = props
  const close = () => actions.closeOverlay()
  useEscape(close)
  const bot = roster.byId[sessionId]
  const mode = nativeMode(startTab)
  if (mode) return actions.godbot.nativePane(bot, sessionId, roster, close, mode, actions, props.terminalWorkItem)
  return h(ConversationDetails, { ...props, close })
}

function ConversationDetails({ sessionId, startRenaming, startTab, hasStrip, roster, actions, close, useSessions, useSessionStatus, useActivity, useWork, useBrowserTabs, useBrowserPages, useComputer }) {
  const bot = roster.byId[sessionId]
  const part = bot ? currentPart(bot) : sessionId
  const room = roster.roomsById[sessionId]
  const tab = startTab === 'browser' || startTab === 'computer' ? startTab : 'details'
  const [view, setView] = useState(startTab === 'settings' && room ? 'settings' : 'overview')
  const [editing, setEditing] = useState(Boolean(startRenaming && (roster.byId[sessionId] || roster.roomsById[sessionId])))
  const [draftName, setDraftName] = useState(roster.byId[sessionId]?.name ?? (roster.roomsById[sessionId]?.named ? roster.roomsById[sessionId].name : ''))
  const [copied, setCopied] = useState(false)
  const [error, setError] = useState('')
  const glide = useGlide(tab)
  // The settings view comes in from the right and the overview back from the left; a
  // new tab clears from a blur. The first view arrives with the panel.
  const last = useRef({ view, tab, move: undefined })
  if (last.current.view !== view) last.current = { view, tab, move: view === 'settings' ? 'in' : 'out' }
  else if (last.current.tab !== tab) last.current = { view, tab, move: 'tab' }
  const move = last.current.move
  const side = move === 'tab' ? undefined : move
  const running = useSessionStatus(map => map.get(part)?.running === true)
  // Its current part works while work it started goes on with no turn running.
  const background = useWork?.(work => worksInBackground(roster, work.turns, part)) === true
  const doing = useActivity(map => map[bot?.id ?? sessionId])
  const transcript = useSessions(list => transcriptOf(list, part, bot?.name ?? room?.name ?? t('Bot'), roster.exchangeTurns[part]))
  const usage = useSessions(list => usageOf(list, [part, ...(bot?.parts ?? room?.parts ?? [])]))
  const run = promise => Promise.resolve(promise)
    .then(() => { setError(''); return true })
    .catch(failure => { setError(failure?.message ?? String(failure)); return false })
  const share = () => {
    void navigator.clipboard?.writeText(transcript).then(() => {
      setCopied(true)
      setTimeout(() => setCopied(false), 1600)
    })
  }
  const errorLine = error ? h('div', { className: 'bt-error bt-drawer-error', role: 'alert' }, error) : null
  if (room && view === 'settings') {
    return [
      h('div', { key: 'head', className: 'bt-subhead', 'data-move': move },
        h('button', { type: 'button', className: 'bt-icon-btn', 'aria-label': t('Back to details'), onClick: () => setView('overview') }, h(ChevronLeftIcon)),
        h('span', { className: 'bt-subhead-title' }, t('Group settings')),
        hasStrip ? null : h('button', { type: 'button', className: 'bt-icon-btn', 'aria-label': t('Close details'), onClick: close }, h(CloseIcon))),
      h('div', { key: 'set-body', className: 'bt-drawer-body bt-set-body', 'data-move': move }, errorLine,
        h(GroupSettingsForm, { room, roster, actions, run, onDeleted: close })),
    ]
  }
  // The `···` button holds Browser, a new side chat, and DSH's right-column
  // tabs; it hides when none of them applies.
  const more = drawerMenuKeys({
    bot: bot !== undefined,
    room: room !== undefined,
    canBrowse: bot !== undefined && roster.browser === true && actions.openBrowser !== undefined,
    canTerminal: actions.canOpenTerminal?.() === true,
    canFiles: actions.canOpenFiles?.() === true,
  }).map(key => menuItemFor(key, actions, sessionId))
  const top = h('div', { className: 'bt-drawer-top', 'data-move': side },
    room ? h('button', { type: 'button', className: 'bt-round', 'aria-label': t('Group settings'), title: t('Group settings'), 'data-info-row': 'settings', onClick: () => setView('settings') }, h(GearIcon)) : null,
    more.length > 0 ? h('span', { 'data-info-row': 'more' }, h(PanelMenu, { items: more, className: 'bt-round', 'aria-label': t('More') })) : null,
    bot || room ? h('button', { type: 'button', className: 'bt-round', 'aria-label': copied ? t('Copied conversation') : t('Share conversation'), title: copied ? t('Copied') : t('Copy conversation as Markdown'), onClick: share }, copied ? h('span', { key: 'copied', className: 'bt-pop-in' }, '✓') : h(ShareIcon)) : null,
    hasStrip ? null : h('button', { type: 'button', className: 'bt-round', 'aria-label': t('Close details'), onClick: close }, h(CloseIcon)))
  if (!bot && !room) {
    return [h(Fragment, { key: 'top' }, top),
      h('div', { key: 'body', className: 'bt-drawer-body' }, h('div', { className: 'bt-muted' }, t('This conversation is not part of your Bot team.')))]
  }
  const current = bot?.name ?? room.name
  const saveName = async () => {
    setEditing(false)
    const next = draftName.trim()
    if (next === current || (room && !room.named && next === '')) return
    if (bot && next) await run(actions.updateBot(bot.id, { name: next }))
    // An empty group name goes back to naming the group after its members.
    if (room) await run(actions.updateRoom(room.id, { name: next }))
  }
  const subtitle = bot ? undefined : roomSubtitle(room, roster)
  const mark = bot ? h(BotAvatar, { bot, size: 64, state: botState(running || background, doing, roster.questions?.[part] !== undefined),
    main: isMainOf(roster, bot.id), badge: false, gaze: true, pokeable: true }) : null
  const model = bot ? modelOf(bot, roster) : undefined
  // Tab sets: a 1:1 Bot has Details, Browser and Computer; a group has only Details.
  const tabs = bot ? ['details', 'browser', 'computer'] : ['details']
  return [h(Fragment, { key: 'top' }, top),
    h('div', { key: 'id', className: 'bt-drawer-id', 'data-move': side },
      bot ? (roster.readOnly ? mark : h(BotAvatarControl, { bot, actions, run }, mark))
        : h(MemberPile, { room, roster }),
      bot && roster.readOnly ? h('span', { className: 'bt-drawer-name' }, current) : editing
        ? h('input', {
            className: 'bt-drawer-name-input', autoFocus: true, value: draftName, 'aria-label': bot ? t('Bot name') : t('Group name'),
            placeholder: room ? t('Name after members') : undefined,
            onChange: event => setDraftName(event.target.value), onBlur: saveName,
            onKeyDown: (event) => { if (event.key === 'Enter') void saveName(); if (event.key === 'Escape') { event.stopPropagation(); setEditing(false) } },
          })
        : h('button', { type: 'button', className: 'bt-drawer-name', 'aria-label': t('Rename {name}', { name: current }), title: t('Rename'), onClick: () => { setDraftName(room && !room.named ? '' : current); setEditing(true) } }, current),
      bot
        ? (roster.readOnly
            ? (bot.role ? h('span', { className: 'bt-drawer-role' }, bot.role) : null)
            : h(BotLabel, { key: `role:${bot.id}`, bot, actions, run }))
        : subtitle ? h('span', { className: 'bt-drawer-role' }, subtitle) : null,
      h(SessionIdLine, { id: part, className: 'bt-drawer-sid' })),
    tabs.length > 1 ? h('div', { key: 'tabs', ref: glide.box, className: 'bt-tabs', role: 'tablist', 'data-move': side },
      h('span', { ref: glide.thumb, className: 'bt-thumb', 'aria-hidden': true }),
      tabs.map(key => h('button', { key, type: 'button', role: 'tab', className: 'bt-tab', 'aria-selected': tab === key, onClick: () => actions.showDetails(sessionId, key) }, t(TAB_LABELS[key])))) : null,
    h('div', { key: `body:${tab}`, className: 'bt-drawer-body', 'data-move': move },
      errorLine,
      room && tab === 'details' ? h(GroupOverview, { room, roster, actions, usage, useWork, openSettings: () => setView('settings') }) : null,
      bot && tab === 'computer' ? h(ComputerDrawerPane, { bot, sessionId, roster, actions, run, hooks: { useComputer } }) : null,
      bot && tab === 'details' ? [
        h('button', { key: 'work', type: 'button', className: 'bt-soft', onClick: () => actions.openWorkBoard({ filters: { owner: bot.id } }) }, t('View Bot work')),
        h(RunStats, { key: 'stats', bot, part, actions }),
        h('div', { key: 'model', className: 'bt-drawer-model' },
          h('div', { className: 'bt-section-title' }, t('Model')),
          roster.readOnly ? h('span', null, model?.name ?? t('No model picked yet')) : h(ModelMenu, { bot, roster, actions, run, wide: true, inline: true }),
          !roster.readOnly && !model ? h('div', { className: 'bt-note' }, t('Pick a model and {name} can start.', { name: bot.name })) : null,
          model && !model.served && roster.models?.length > 0 ? h('div', { className: 'bt-note' }, t('This model is not available now. Pick another one.')) : null,
        ),
        h(BotSessions, { key: 'sessions', bot, part, run, useSessions, actions, roster }),
        h(PermissionRow, { key: 'permission', bot, roster, actions, run }),
        h(BotConnectors, { key: 'connectors', bot, roster, actions, run }),
        actions.godbot.connectorTools(bot),
        h('div', { key: 'folder', className: 'bt-drawer-model' },
          h('div', { className: 'bt-section-title' }, t('Working folder')),
          h(FolderMenu, { value: bot.workDir, actions, run, wide: true, disabled: roster.readOnly, onPick: workDir => run(actions.updateBot(bot.id, { workDir })) })),
        h(BotRuntimeSettings, { key: 'runtime', bot, roster, actions, run }),
        roster.readOnly
          ? (bot.instructions ? h(About, { key: `about:${bot.id}`, text: bot.instructions }) : null)
          : h(About, {
              key: `about:${bot.id}`, text: bot.instructions ?? '', label: t('Instructions'), placeholder: t('What this Bot is responsible for…'),
              onSave: instructions => run(actions.updateBot(bot.id, { instructions })),
            }),
        roster.memory === false ? null : h(MemoryRow, { key: 'memory', owner: { id: bot.id, name: bot.name }, actions }),
        usage ? h('div', { key: 'usage' }, h('div', { className: 'bt-section-title' }, t('Usage')),
          h('div', { className: 'bt-kv' }, h('span', null, bot.name), h('span', null, usage))) : null,
        h(ScheduleSummary, { key: 'routines', bot, actions }),
        h(BotManagementSettings, { key: 'manage', bot, roster, actions, run, onDeleted: () => actions.closePanel(bot.id) }),
      ] : null,
      bot && tab === 'browser' ? (actions.godbot?.browserDrawerPane
        ? actions.godbot.browserDrawerPane(bot, sessionId, roster, actions, { useBrowserTabs, useBrowserPages })
        : h(BrowserCards, { bot, sessionId, roster, actions, useBrowserTabs, useBrowserPages })) : null)]
}
