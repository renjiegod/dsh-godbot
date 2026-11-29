import { createElement as h, useEffect, useRef, useState } from 'react'
import { hostText, t } from './team-ui/i18n.js'
import { PlusIcon } from './team-ui/icons.js'
import { phaseIcons, phaseNames } from '../host/team-runtime/shared/work-board.js'
import { DateChip, LabelPill, MiniIcon, OwnerMark, PriorityBadge, StatusPill, statusLabel } from './work-board-ui.js'

// Lists that accept a new work item typed straight into them, like an issue board list.
// The manual status of the list becomes the new draft's status; "To do" keeps a plain draft
// so it can still be assigned to a Bot.
export const quickCreateStatus = { todo: '', doing: 'doing', attention: 'attention', review: 'review' }

/**
 * The lists a dragged card can land on. This only lights up the lists while dragging; the
 * drop reads the work item again and the host decides whether the move is allowed.
 */
export function dropTargets(card) {
  const targets = new Set()
  if (!card) return targets
  const draft = card.source === 'draft' && !['archived', 'duplicate'].includes(card.mark)
  if (draft) {
    for (const phase of ['todo', 'doing', 'attention', 'review', 'done']) if (phase !== card.phase) targets.add(phase)
  }
  if (card.phase === 'review' && !['run', 'room'].includes(card.source)) targets.add('done').add('todo')
  if (card.lifecycleState === 'planned') targets.add('doing')
  if (card.phase === 'attention' && (card.lifecycleState === 'blocked' || card.mark === 'failed')) targets.add('doing')
  if (card.phase === 'done' && (card.source === 'draft' || card.lifecycleState)) targets.add('todo')
  targets.delete(card.phase)
  return targets
}

/** The command a drop resolves to, given the fresh work item from the host. */
export function dropCommand(item, phase) {
  const has = op => item.actions?.includes(op)
  const draft = item.source === 'draft'
  if (phase === item.phase) return null
  if (phase === 'doing') {
    if (has('dispatch')) return { form: 'dispatch' }
    if (has('retry')) return { form: 'retry' }
    if (draft && has('edit')) return { status: 'doing' }
  }
  if (phase === 'done') {
    if (has('approve') && item.source !== 'run') return { form: 'approve' }
    if (has('complete')) return { form: 'complete' }
  }
  if (phase === 'todo') {
    if (has('reopen')) return { form: 'reopen' }
    if (has('reject') && item.source !== 'run') return { form: 'reject' }
    if (draft && has('edit')) return { status: '' }
  }
  if ((phase === 'attention' || phase === 'review') && draft && has('edit')) return { status: phase }
  return null
}

export function WorkCard({ card: c, view, roster, catalog, selected, selecting, checked, onToggle, onOpen, onLabel,
  showLabels = true, showHint = true, readOnly, onDragStart, onDragEnd }) {
  const labels = showLabels ? c.labels ?? [] : []
  const due = c.dueDate ? h(DateChip, { value: c.dueDate, phase: c.phase })
    : c.startDate ? h(DateChip, { value: c.startDate, phase: c.phase, prefix: 'start' }) : null
  const movable = !readOnly && dropTargets(c).size > 0
  return h('div', { key: c.id, className: selecting ? 'wb-select-card' : 'wb-card-slot' },
    selecting ? h('input', { type: 'checkbox', 'aria-label': t('Select') + ' ' + c.id, checked, onChange: () => onToggle(c) }) : null,
    h('button', {
      type: 'button',
      className: 'wb-card',
      'data-work-id': c.id,
      'data-phase': c.phase,
      'data-selected': selected || undefined,
      'aria-current': selected ? 'true' : undefined,
      draggable: movable && !selecting,
      onDragStart: event => {
        event.dataTransfer.setData('application/x-godbot-work', c.id)
        event.dataTransfer.effectAllowed = 'move'
        onDragStart?.(c)
      },
      onDragEnd: () => onDragEnd?.(),
      onClick: event => {
        if (selecting) return onToggle(c)
        const label = event.target.closest?.('[data-label]')?.dataset.label
        if (label && onLabel) return onLabel(label)
        onOpen(c.id)
      },
    },
    h('span', { className: 'wb-card-title' }, c.title),
    h('span', { className: 'wb-card-labels' },
      h(StatusPill, { phase: c.phase, label: statusLabel(c, catalog) }),
      h(PriorityBadge, { priority: c.priority }),
      ...labels.slice(0, 6).map(label => h(LabelPill, { key: label, label })),
      labels.length > 6 ? h('span', { className: 'wb-chip' }, '+' + (labels.length - 6)) : null),
    showHint && c.hint ? h('span', { className: 'wb-hint' }, hostText(c.hint)) : null,
    h('span', { className: 'wb-card-foot' },
      h('span', { className: 'wb-card-meta' },
        h('span', { className: 'wb-card-id' }, c.id),
        due,
        c.children ? h('span', { className: 'wb-card-count', title: t('Subtasks') },
          h(MiniIcon, { kind: 'subtasks' }), c.children.done + '/' + c.children.total) : null,
        c.comments ? h('span', { className: 'wb-card-count', title: t('Comments') },
          h(MiniIcon, { kind: 'comments' }), c.comments) : null),
      h(OwnerMark, { target: c, view, roster, size: 18 }))))
}

function QuickCreate({ phase, busy, onCreate, onCancel }) {
  const [title, setTitle] = useState('')
  const input = useRef(null)
  useEffect(() => { input.current?.focus() }, [])
  return h('form', {
    className: 'wb-quick-create',
    onSubmit: async event => {
      event.preventDefault()
      const value = title.trim()
      if (!value || busy) return
      if (await onCreate(value)) {
        setTitle('')
        input.current?.focus()
      }
    },
  },
  h('input', {
    ref: input, value: title, maxLength: 160, required: true,
    'aria-label': t('Title of the new work item in {list}', { list: t(phaseNames[phase]) }),
    placeholder: t('Enter a title'),
    onChange: event => setTitle(event.target.value),
    onKeyDown: event => { if (event.key === 'Escape') { event.stopPropagation(); onCancel() } },
  }),
  h('div', { className: 'wb-quick-actions' },
    h('button', { type: 'submit', className: 'wb-primary', disabled: busy || !title.trim() }, t('Create work item')),
    h('button', { type: 'button', className: 'wb-btn', onClick: onCancel }, t('Cancel'))))
}

function Lane({ column, layout, collapsed, toggle, renderCard, more, readOnly, busy, quick, setQuick, onCreate, drag, onDrop }) {
  const { phase } = column
  const name = t(phaseNames[phase] ?? phase)
  const scroller = useRef(null)
  const sentinel = useRef(null)
  const loading = useRef(false)
  const [over, setOver] = useState(false)
  // Load the next page as the end of the list scrolls into view.
  useEffect(() => {
    if (collapsed || !column.next || !sentinel.current || typeof IntersectionObserver === 'undefined') return
    const observer = new IntersectionObserver(entries => {
      if (!entries.some(entry => entry.isIntersecting) || loading.current) return
      loading.current = true
      Promise.resolve(more(column)).finally(() => { loading.current = false })
    }, { root: layout === 'board' ? scroller.current : null, rootMargin: '120px' })
    observer.observe(sentinel.current)
    return () => observer.disconnect()
  }, [collapsed, column, more, layout])
  const target = drag ? drag.targets.has(phase) ? 'allowed' : drag.card.phase === phase ? undefined : 'blocked' : undefined
  const canCreate = !readOnly && Object.hasOwn(quickCreateStatus, phase)
  return h('section', {
    className: 'wb-lane',
    'data-phase': phase,
    'data-collapsed': collapsed || undefined,
    'data-drop': target,
    'data-over': over && target === 'allowed' || undefined,
    'aria-label': name,
    onDragOver: event => {
      if (target === 'allowed' && event.dataTransfer.types.includes('application/x-godbot-work')) {
        event.preventDefault()
        event.dataTransfer.dropEffect = 'move'
        if (!over) setOver(true)
      }
    },
    onDragLeave: event => { if (!event.currentTarget.contains(event.relatedTarget)) setOver(false) },
    onDrop: event => { setOver(false); onDrop(event, phase) },
  },
  h('header', { className: 'wb-lane-head' },
    h('button', {
      type: 'button', className: 'wb-lane-toggle', 'aria-expanded': !collapsed,
      'aria-label': t(collapsed ? 'Expand {name}' : 'Collapse {name}', { name }), onClick: () => toggle(phase),
    }, h(MiniIcon, { kind: 'chevron' })),
    h('h2', null,
      h('span', { className: 'wb-lane-glyph', 'aria-hidden': true }, phaseIcons[phase]),
      h('span', { className: 'wb-lane-name' }, name)),
    h('span', { className: 'wb-lane-count', title: t('{count} work items', { count: column.total }) }, column.total),
    canCreate && !collapsed ? h('button', {
      type: 'button', className: 'wb-lane-add', 'aria-label': t('Add a work item to {list}', { list: name }),
      title: t('Add a work item to {list}', { list: name }), 'aria-expanded': quick === phase,
      onClick: () => setQuick(quick === phase ? null : phase),
    }, h(PlusIcon)) : null),
  collapsed ? null : h('div', { className: 'wb-lane-cards', ref: scroller },
    quick === phase ? h(QuickCreate, { phase, busy, onCreate: title => onCreate(phase, title), onCancel: () => setQuick(null) }) : null,
    ...column.items.map(renderCard),
    !column.items.length && quick !== phase ? h('p', { className: 'wb-lane-empty' }, t('No work items')) : null,
    column.next ? h('div', { ref: sentinel, className: 'wb-lane-sentinel' },
      h('button', { type: 'button', className: 'wb-btn wb-btn-soft', onClick: () => more(column) }, t('Load more'))) : null))
}

/** Status lists of the board and list layouts. */
export function BoardLists({ columns, layout, collapsed, toggle, renderCard, more, readOnly, busy, onCreate, drag, onDrop }) {
  const [quick, setQuick] = useState(null)
  return h('div', { className: 'wb-lanes', 'data-layout': layout },
    ...columns.map(column => h(Lane, {
      key: column.phase, column, layout, collapsed: !!collapsed[column.phase], toggle,
      renderCard, more, readOnly, busy, quick, setQuick, onCreate, drag, onDrop,
    })))
}
