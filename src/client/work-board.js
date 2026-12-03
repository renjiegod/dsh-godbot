import { createElement as h, useEffect, useRef, useState } from 'react'
import { call } from './team-ui/api.js'
import { dateLocale, hostText, t } from './team-ui/i18n.js'
import { CloseIcon, PlusIcon } from './team-ui/icons.js'
import { writeClipboard } from './team-ui/dsh-primitives.js'
import { MIN_CHAT, RAIL_WIDTH } from './team-ui/frame-layout.js'
import {
  actionNames,
  boardInput,
  currentReview,
  defaultFilters,
  phaseNames,
  sourceNames,
  useWorkBoard,
} from '../host/team-runtime/shared/work-board.js'
import style from './work-board.css'
import { BoardAnchor } from './work-board-anchor.js'
import { assigneeChoices, BoardLayouts, PlanningFields, useBoardControls } from './work-board-management.js'
import { MiniIcon } from './work-board-ui.js'
import { FilterBar } from './work-board-search.js'
import { BoardLists, dropCommand, dropTargets, quickCreateStatus, WorkCard } from './work-board-lists.js'
import { WorkItemDetail } from './work-board-drawer.js'
import { filterLink, priorities, viewDisplay } from '../team/work-board-planning.js'
import { botNativeTarget, nativeTabs } from './native-agent-target.js'

const button = (label, onClick, props = {}) => h('button', { type: 'button', onClick, ...props }, label)
const option = (value, label) => h('option', { key: value, value }, label)
const label = (dict, key) => t(dict[key] ?? key ?? 'Unknown')
const when = (value) => (value ? new Date(value).toLocaleString(dateLocale()) : '—')
const storageKey = 'godbot.work-board.preferences.v1'
// Device-local presentation, like an issue board's view options: what cards show, folded
// lists, focus mode, the drawer width and how the activity stream reads.
const uiDefaults = { showLabels: true, showHint: true, collapsed: {}, focus: false, wide: false, activity: { filter: 'all', order: 'asc' } }
function uiPrefs(value) {
  const ui = { ...uiDefaults, ...(value && typeof value === 'object' ? value : {}) }
  return {
    showLabels: ui.showLabels !== false,
    showHint: ui.showHint !== false,
    collapsed: ui.collapsed && typeof ui.collapsed === 'object' ? ui.collapsed : {},
    focus: ui.focus === true,
    wide: ui.wide === true,
    activity: {
      filter: ['all', 'comments', 'history'].includes(ui.activity?.filter) ? ui.activity.filter : 'all',
      order: ui.activity?.order === 'desc' ? 'desc' : 'asc',
    },
  }
}

function prefs() {
  try {
    return JSON.parse(localStorage.getItem(storageKey)) ?? {}
  } catch {
    return {}
  }
}
function subscribe(fn) {
  const events = new EventSource('api/godbot/team/feed')
  for (const topic of ['work-board', 'revision', 'hello', 'live', 'work-board-discussion']) {
    events.addEventListener(topic, (event) => fn(topic, topic === 'work-board-discussion' ? JSON.parse(event.data) : undefined))
  }
  return () => events.close()
}

function Editor({ form, setForm, view, busy, offline, onSubmit, onBack, item }) {
  const { op, base, child } = form
  const patch = (key, value) => setForm((f) => ({ ...f, [key]: value }))
  const field = (name, control) => h('label', { className: 'wb-field' }, t(name), control)
  const writing = ['create', 'edit', 'edit-fields', 'dispatch'].includes(op)
  const planning = op === 'create' || op === 'edit-fields'
  const owners = assigneeChoices(view?.catalog, { execution: op === 'dispatch' || op === 'transfer' })
    .map(([id, name]) => [id.startsWith('bot/') ? id.slice(4) : id, name])
  const different = base && item && base.version !== item.version
  const review = op === 'approve' || op === 'reject'
  const updated = currentReview(form, item)
  const needsText = ['reject', 'note'].includes(op) || !!child
  return h(
    'form',
    {
      className: 'wb-editor',
      onSubmit: (e) => {
        e.preventDefault()
        onSubmit()
      },
    },
    h('h2', null, label(actionNames, op)),
    base && !writing ? h('p', { className: 'wb-editor-target' }, h('span', { className: 'wb-card-id' }, base.id), ' ', base.title) : null,
    writing
      ? h(
          'div',
          null,
          field(
            'Title',
            h('input', {
              required: true,
              maxLength: 160,
              value: form.title,
              readOnly: op === 'dispatch',
              onChange: (e) => patch('title', e.target.value),
            }),
          ),
          op !== 'edit-fields' || base?.source === 'draft' ? field(
            'Owner',
            h(
              'select',
              { value: form.owner, required: op === 'dispatch', onChange: (e) => patch('owner', e.target.value) },
              option('', t('Unassigned')),
              ...owners.map(([id, name]) => option(id, name)),
            ),
          ) : null,
          field(
            'Acceptance criteria',
            h('textarea', {
              value: form.criteria,
              required: op === 'dispatch',
              maxLength: 8000,
              onChange: (e) => patch('criteria', e.target.value),
            }),
          ),
          field(
            'Priority',
            h(
              'select',
              { value: form.priority, onChange: (e) => patch('priority', Number(e.target.value)) },
              ...Object.entries(priorities).map(([id, label]) => option(id, t(label))),
            ),
          ),
          planning ? h(PlanningFields, { form, setForm, catalog: view?.catalog }) : null,
          op === 'dispatch'
            ? h(
                'p',
                { className: 'wb-callout', 'data-tone': 'info' },
                form.origin?.botId === form.owner
                  ? t('Dispatch to the source conversation')
                  : t('Dispatch to a dedicated task conversation'),
              )
            : null,
        )
      : null,
    op === 'transfer'
      ? field(
          'New owner',
          h(
            'select',
            { value: form.owner, required: true, onChange: (e) => patch('owner', e.target.value) },
            option('', t('Choose a Bot')),
            ...owners.filter(([id]) => id !== base.owner).map(([id, name]) => option(id, name)),
          ),
        )
      : null,
    review
      ? h(
          'section',
          { className: 'wb-section-card' },
          h('h3', null, t('Evidence'), ' · v', child?.evidenceRevision ?? base?.evidenceRevision),
          h('div', { className: 'wb-mono-block' }, child?.evidence ?? base?.evidence),
        )
      : null,
    review || op === 'note'
      ? field(
          op === 'note' ? 'Message to the group' : 'Review feedback',
          h('textarea', {
            required: needsText,
            maxLength: op === 'note' ? 500 : 8000,
            value: form.text,
            onChange: (e) => patch('text', e.target.value),
          }),
        )
      : null,
    op === 'note' ? h('p', { className: 'wb-subtext' }, t('This posts a message to the source group and mentions the owner.')) : null,
    different
      ? h(
          'p',
          { className: 'gb-alert', role: 'alert' },
          updated
            ? [
                t('Evidence changed from v{old} to v{current}.', {
                  old: child?.evidenceRevision ?? base.evidenceRevision,
                  current: updated.child?.evidenceRevision ?? item.evidenceRevision,
                }),
                ' ',
                button(t('Review current evidence'), () => setForm(updated), { key: 'review', className: 'wb-btn' }),
              ]
            : t('This work item changed. Reopen the action to review the current evidence.'),
        )
      : null,
    h(
      'footer',
      null,
      button(t('Back'), onBack, { className: 'wb-btn' }),
      h(
        'button',
        { className: 'wb-primary', type: 'submit', disabled: busy || offline || different },
        t('Confirm'),
      ),
    ),
  )
}

export function WorkBoard({ initial, actions, roster, column = 0 }) {
  const [filter, setFilter] = useState(() => ({ ...defaultFilters, ...prefs().filters, ...initial.filters }))
  const [display, setDisplay] = useState(() => viewDisplay(prefs()))
  const [ui, setUi] = useState(() => uiPrefs(prefs().ui))
  const { layout } = display
  const [viewId, setViewId] = useState(initial.viewId ?? '')
  const [selecting, setSelecting] = useState(false)
  const [checked, setChecked] = useState(() => new Map())
  const [managementError, setManagementError] = useState('')
  const [selection, setSelection] = useState(
    () => initial.id ?? (initial.taskId ? { taskId: initial.taskId } : null),
  )
  const createForm = (seed = {}) => ({
    op: 'create',
    title: seed.title ?? '',
    criteria: '',
    priority: 0,
    owner: filter.owner === 'unassigned' ? '' : filter.owner,
    fields: seed.parent ? { parent: seed.parent } : {},
    commentId: seed.commentId,
    room: filter.room || seed.origin?.roomId || '',
    origin: seed.origin,
    text: '',
  })
  const [form, setForm] = useState(() => (initial.seed ? createForm(initial.seed) : null))
  const [anchor, setAnchor] = useState(null)
  const [commentFocus, setCommentFocus] = useState(initial.comment)
  const [quote, setQuote] = useState(null)
  const [drag, setDrag] = useState(null)
  const [notice, setNotice] = useState('')
  const panel = useRef(null),
    opener = useRef(null),
    last = useRef(null)
  const { view, item, error, busy, reachable, accessGone, refresh, refreshAt, more, earlier, act } = useWorkBoard({
    call,
    subscribe,
    online: true,
    identity: roster.dataPath,
    filters: filter,
    selected: selection,
  })
  useEffect(() => {
    if (accessGone) {
      setForm(null)
      setAnchor(null)
    }
  }, [accessGone])
  useEffect(() => {
    if (!notice) return
    const timer = setTimeout(() => setNotice(''), 2200)
    return () => clearTimeout(timer)
  }, [notice])
  const readOnly = !!(roster.readOnly || view?.readOnly || !reachable)
  const resetFilters = () => {
    setViewId('')
    setFilter({ ...defaultFilters })
  }
  const applyView = saved => {
    setViewId(saved?.id ?? '')
    setFilter({ ...defaultFilters, ...saved?.filters })
    setDisplay(viewDisplay(saved?.display))
    history.replaceState(history.state, '', saved?.visibility === 'shared' ? filterLink(saved.id) : '#/godbot/work')
  }
  useEffect(() => {
    if (!initial.viewId || !view?.catalog || last.current === initial.viewId) return
    last.current = initial.viewId
    const saved = view.catalog.views.find(row => row.id === initial.viewId && row.visibility === 'shared')
    if (saved) applyView(saved)
    else setManagementError(t('The saved view is unavailable.'))
  }, [view?.catalog, initial.viewId])
  useEffect(() => {
    try {
      localStorage.setItem(storageKey, JSON.stringify({ ...display, ui, filters: { ...filter, search: '' } }))
    } catch {}
  }, [display, filter, ui])
  const route = (id, comment = null) =>
    history.replaceState(
      history.state,
      '',
      location.pathname + location.search + (id ? '#/godbot/work/' + id + (comment ? '/comment/' + comment : '') : viewId ? filterLink(viewId) : '#/godbot/work'),
    )
  const pick = (id, focus = true) => {
    if (focus && !panel.current?.contains(document.activeElement)) opener.current = document.activeElement
    setForm(null)
    setAnchor(null)
    setSelection(id)
    setQuote(null)
    setCommentFocus(null)
    route(typeof id === 'string' ? id : null)
  }
  const closeDetail = () => {
    if (anchor) {
      setAnchor(null)
      return
    }
    if (form && selection) {
      setForm(null)
      return
    }
    setForm(null)
    setSelection(null)
    setQuote(null)
    setCommentFocus(null)
    route(null)
    requestAnimationFrame(() => {
      const card = opener.current?.dataset?.workId
        ? document.querySelector('.wb-shell [data-work-id="' + opener.current.dataset.workId + '"]') ?? opener.current
        : opener.current
      card?.focus?.()
    })
  }
  const open = !!(selection || form)
  useEffect(() => {
    if (!open) return
    const node = panel.current
    if (!node?.contains(document.activeElement)) node?.focus({ preventScroll: true })
    const keys = (e) => {
      if (e.key !== 'Escape' || e.defaultPrevented) return
      const inside = node?.contains(e.target)
      // Escape on the board closes the drawer, but not while a menu or a field there is in use.
      if (!inside && (e.target.closest?.('.wb-popover, .wb-filterbar, .wb-quick-create, .wb-dropdown, .wb-management')
        || ['INPUT', 'TEXTAREA', 'SELECT'].includes(e.target.tagName))) return
      e.stopPropagation()
      closeDetail()
    }
    window.addEventListener('keydown', keys)
    return () => window.removeEventListener('keydown', keys)
  }, [open, selection, form?.op, anchor])
  const begin = (op, base = item, child = null) => {
    setAnchor(null)
    setForm({
      op,
      base,
      child,
      title: base?.title || '',
      criteria: base?.criteria || '',
      owner: op === 'transfer' ? '' : base?.fields?.assignee?.startsWith('bot/') ? base.fields.assignee.slice(4)
        : base?.fields?.assignee || base?.owner || '',
      fields: op === 'edit-fields' ? { ...base?.fields, statusId: base?.statusId ?? '', assignee: undefined,
        customValues: Object.fromEntries(Object.entries(base?.fields?.customValues ?? {})
          .filter(([id]) => view?.catalog?.properties.some(property => property.id === id && !property.archived))) } : {},
      priority: base?.priority || 0,
      origin: base?.origin,
      text: '',
    })
    requestAnimationFrame(() => panel.current?.querySelector('.wb-detail-scroll')?.scrollTo?.({ top: 0 }))
  }
  async function submit() {
    const request = boardInput(form)
    if (['create', 'edit-fields', 'dispatch', 'transfer'].includes(form.op)) {
      const owner = form.owner
      if (owner && /^(room|person)\//.test(owner)) {
        request.assignee = owner
        delete request.owner
      } else if (form.op === 'edit-fields' && form.base.source === 'draft') {
        request.assignee = owner ? 'bot/' + owner : ''
      }
      if (form.op === 'edit-fields' && form.base.source !== 'draft') delete request.assignee
    }
    const result = await act(request, () => crypto.randomUUID())
    if (result) {
      setForm(null)
      setSelection(result.id)
      route(result.id)
    }
  }
  const edit = input => act(input, () => crypto.randomUUID())
  function original(target) {
    const id = target?.sessionId || target?.roomId
    if (!id) return
    setAnchor(target)
  }
  const terminalTarget = item?.canContinueInTerminal && item.execution
    ? botNativeTarget(roster.bots?.find(bot => bot.id === item.execution.botId), item.execution.sessionId, roster)
    : null
  const continueInTerminal = () => {
    actions.openSession(terminalTarget.sessionId)
    actions.showDetails(terminalTarget.sessionId, nativeTabs.terminal, item.id)
  }
  const toggle = card => setChecked(old => {
    const next = new Map(old)
    if (next.has(card.id)) next.delete(card.id)
    else if (next.size < 100) next.set(card.id, card.version)
    return next
  })
  const seed = options => {
    if (!panel.current?.contains(document.activeElement)) opener.current = document.activeElement
    setAnchor(null)
    setForm(createForm(options))
  }
  function openComment(id, commentId) {
    if (item?.id !== id) pick(id)
    setCommentFocus(commentId)
    history.replaceState(history.state, '', '#/godbot/work/' + id + '/comment/' + commentId)
  }
  function annotate(selected) {
    setQuote(selected)
    requestAnimationFrame(() => panel.current?.querySelector('.wb-activity')?.scrollIntoView({ block: 'start', behavior: 'smooth' }))
  }
  async function copy(kind) {
    if (!item) return
    try {
      await writeClipboard(kind === 'id' ? item.id : new URL('#/godbot/work/' + item.id, location.href).href)
      setNotice(t(kind === 'id' ? 'Copied {id}' : 'Link copied', { id: item.id }))
    } catch (cause) {
      setNotice(cause.message)
    }
  }
  const addLabelFilter = label => setFilter(old => ({ ...old, label }))
  async function quickCreate(phase, title) {
    const owner = filter.assignee?.startsWith('bot/') ? filter.assignee.slice(4)
      : filter.owner && filter.owner !== 'unassigned' ? filter.owner : ''
    const assignee = filter.assignee && /^(room|person)\//.test(filter.assignee) ? filter.assignee : undefined
    const result = await act({
      op: 'create', title,
      ...(owner ? { owner } : {}), ...(assignee ? { assignee } : {}),
      ...(filter.room ? { room: filter.room } : {}),
      ...(quickCreateStatus[phase] ? { statusId: quickCreateStatus[phase] } : {}),
      ...(filter.label ? { labels: [filter.label] } : {}),
    }, () => crypto.randomUUID())
    if (result) setNotice(t('Created {id}', { id: result.id }))
    return Boolean(result)
  }
  async function drop(e, phase) {
    e.preventDefault()
    const id = e.dataTransfer.getData('application/x-godbot-work')
    setDrag(null)
    if (!/^GB-\d+$/.test(id) || readOnly) return
    try {
      const base = await call('board-item', { id })
      const command = dropCommand(base, phase)
      if (!command) {
        setNotice(t('This work item cannot move to {list} from here.', { list: label(phaseNames, phase) }))
        return
      }
      if (command.form) {
        pick(id)
        begin(command.form, base)
        return
      }
      const result = await act({ op: 'edit-fields', id, version: base.version, statusId: command.status }, () => crypto.randomUUID())
      if (result) setNotice(t('Moved {id} to {list}', { id, list: label(phaseNames, phase) }))
    } catch (cause) {
      actions.reportError?.(cause, 'work board')
    }
  }
  const renderCard = c => h(WorkCard, {
    key: c.id, card: c, view, roster, catalog: view?.catalog,
    selected: !!item && item.id === c.id && open,
    selecting, checked: checked.has(c.id), onToggle: toggle, onOpen: pick, onLabel: addLabelFilter,
    showLabels: ui.showLabels, showHint: ui.showHint, readOnly,
    onDragStart: card => setDrag({ card, targets: dropTargets(card) }),
    onDragEnd: () => setDrag(null),
  })

  const boardMgmt = useBoardControls({
    catalog: view?.catalog, filters: filter, display, setDisplay, setFilter, onApplyView: applyView, refresh, readOnly,
    selection: viewId, selectedItems: Array.from(checked, ([id, version]) => ({ id, version })),
    enabled: selecting, setEnabled: setSelecting, clearSelection: ids => setChecked(old => {
      const latest = new Map((view?.columns ?? []).flatMap(col => col.items).map(row => [row.id, row.version]))
      return new Map(ids.map(id => [id, latest.get(id) ?? old.get(id)]))
    }),
    error: managementError, setError: setManagementError, ui, setUi,
  })

  const cards = view?.columns ?? []
  const freshBoard =
    Object.keys(defaultFilters).every((k) => filter[k] === defaultFilters[k]) && !view?.counts.history
  useEffect(() => {
    if (!selection || !item || last.current === item.id) return
    last.current = item.id
    route(item.id, commentFocus)
  }, [selection, item, commentFocus])
  const toggleList = phase => setUi(old => ({ ...old, collapsed: { ...old.collapsed, [phase]: !old.collapsed[phase] } }))
  const statusLists = ['list', 'board'].includes(layout) && display.groupBy === 'phase'
  // The viewport can resize before the sidebar publishes its new column width.
  const left = ui.focus ? 0 : `min(${column}px, max(${RAIL_WIDTH}px, calc(100% - ${MIN_CHAT}px)))`

  return h(
    'section',
    { className: 'wb-shell', style: { left }, 'aria-label': t('Work board'), 'data-focus': ui.focus || undefined,
      'data-drawer': open || undefined, 'data-wide-drawer': open && ui.wide || undefined },
    h('style', null, style),
    h(
      'div',
      { className: 'wb-main', 'data-fill': statusLists && layout === 'board' || undefined },
      h(
        'header',
        { className: 'wb-head' },
        h('div', { className: 'wb-head-left' },
          h('h1', null, t('Work board')),
          h(
            'nav',
            { className: 'wb-tabs' },
            ...Object.entries({ all: 'All work', mine: 'Needs my action', history: 'History' }).map(([k, v]) =>
              button(
                [h('span', { key: 't' }, t(v)), h('span', { key: 'c', className: 'wb-tab-badge' }, view?.counts[k] ?? '…')],
                () => setFilter(old => ({ ...old, tab: k })),
                { key: k, 'aria-pressed': filter.tab === k },
              ),
            ),
          )),
        h('div', { className: 'wb-head-right' },
          !readOnly && actions?.godbot?.clusterButton?.({ cardId: item?.id, requirementsRevision: item?.requirementsRevision }),
          button(
            [h(PlusIcon, { key: 'i' }), h('span', { key: 'l' }, t('New work item'))],
            () => {
              if (!panel.current?.contains(document.activeElement)) opener.current = document.activeElement
              setAnchor(null)
              setForm(createForm())
            },
            { className: 'wb-primary', disabled: readOnly },
          ),
          button(h(CloseIcon), actions.closeWorkBoard, { className: 'wb-icon-close', 'aria-label': t('Close work board') })),
      ),
      h(
        'div',
        { className: 'wb-toolbar' },
        boardMgmt.switcher,
        h(FilterBar, { filter, setFilter, view, catalog: view?.catalog, sections: roster.sections }),
        boardMgmt.controls,
      ),
      boardMgmt.popover,
      roster.readOnly || view?.readOnly ? h('p', { role: 'status', className: 'wb-callout', 'data-tone': 'info' }, t('Read only')) : null,
      !view && !error ? h('div', { role: 'status', className: 'wb-loading' },
        ...['todo', 'doing', 'attention', 'review', 'done'].map(phase => h('div', { key: phase, className: 'wb-skeleton-lane', 'aria-hidden': true },
          h('span', null), h('span', null), h('span', null))),
        h('span', { className: 'wb-visually-hidden' }, t('Loading…'))) : null,
      view && cards.every((c) => !c.total)
        ? h(
            'div',
            { className: 'wb-empty-state' },
            h('span', null, freshBoard ? t('No work items yet') : t('No matching work items')),
            freshBoard
              ? button(t('Create the first work item'), () => setForm(createForm()), { className: 'wb-btn', disabled: readOnly })
              : button(t('Clear filters'), resetFilters, { className: 'wb-btn' }),
          )
        : null,
      view ? statusLists ? h(BoardLists, {
        columns: cards, layout, collapsed: ui.collapsed, toggle: toggleList, renderCard, more, readOnly, busy,
        onCreate: quickCreate, drag, onDrop: drop,
      }) : h(BoardLayouts, { display, columns: cards, catalog: view?.catalog, view, roster, renderCard,
        open: pick, more, toggle, enabled: selecting, selected: checked }) : null,
    ),
    open
      ? h(
          'section',
          {
            className: 'wb-detail',
            ref: panel,
            role: 'dialog',
            'aria-label': item?.id && !form ? t('Work item {id}', { id: item.id }) : t('Work item'),
            'data-wide': ui.wide || undefined,
            tabIndex: -1,
          },
          h(
            'header',
            null,
            h('div', { className: 'wb-detail-head-meta' },
              item?.id && !form?.op?.startsWith('create')
                ? button([h('span', { key: 'i' }, item.id)], () => void copy('id'), {
                    className: 'wb-ref', title: t('Copy work item ID'), 'aria-label': t('Copy work item ID {id}', { id: item.id }) })
                : h('span', { className: 'wb-card-id' }, t('Work item')),
              item && !form ? button(h(MiniIcon, { kind: 'link' }), () => void copy('link'), {
                className: 'wb-icon-btn', title: t('Copy link'), 'aria-label': t('Copy link') }) : null,
              item && !form ? h('span', { className: 'wb-chip' }, label(sourceNames, item.source)) : null,
              notice ? h('span', { className: 'wb-copied', role: 'status' }, notice) : null),
            h('div', { className: 'wb-detail-head-tools' },
              button(h(MiniIcon, { kind: ui.wide ? 'collapse' : 'expand' }), () => setUi(old => ({ ...old, wide: !old.wide })), {
                className: 'wb-icon-btn wb-expand', title: t(ui.wide ? 'Collapse panel' : 'Expand panel'),
                'aria-label': t(ui.wide ? 'Collapse panel' : 'Expand panel'), 'aria-pressed': ui.wide }),
              button(h(CloseIcon), closeDetail, { className: 'wb-icon-close', 'aria-label': t('Close') })),
          ),
          h('div', { className: 'wb-detail-scroll' },
            anchor && item
              ? h('div', { className: 'wb-detail-anchor' }, h(BoardAnchor, { anchor, actions, back: () => setAnchor(null) }))
              : form
                ? h(Editor, {
                    form,
                    setForm,
                    view,
                    busy,
                    offline: readOnly,
                    onSubmit: submit,
                    onBack: closeDetail,
                    item,
                  })
                : !item
                  ? h('p', { className: 'wb-subtext' }, t('Loading…'))
                  : h(WorkItemDetail, {
                      item, view, roster, readOnly, busy, wide: ui.wide, act: edit, begin, pick, seed, openComment,
                      original, actions, terminalTarget, continueInTerminal, earlier, subscribe, commentFocus, quote,
                      annotate, addLabelFilter, copy, activity: ui.activity,
                      setActivity: activity => setUi(old => ({ ...old, activity })),
                    }),
          ),
        )
      : null,
    !open && notice ? h('div', { className: 'wb-toast', role: 'status' }, notice) : null,
    error
      ? h(
          'div',
          { className: 'wb-error', role: 'alert' },
          h('span', null, hostText(error), refreshAt ? ' · ' + when(refreshAt) : ''),
          button(t('Refresh'), refresh, { className: 'wb-btn' }),
        )
      : null,
  )
}
