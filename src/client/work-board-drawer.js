import { createElement as h, useEffect, useRef, useState } from 'react'
import { call } from './team-ui/api.js'
import { dateLocale, mdLabels, t } from './team-ui/i18n.js'
import { MarkdownText } from './team-ui/dsh-primitives.js'
import { actionNames, phaseIcons, sourceNames, useBoardLookup } from '../host/team-runtime/shared/work-board.js'
import { historyEntries, manualStatuses, priorities } from '../team/work-board-planning.js'
import { quoteRanges } from '../team/work-board-discussion-format.js'
import { WorkBoardDiscussionPanel } from './work-board-discussion.js'
import { assigneeChoices, boardGroupName, PropertyInput } from './work-board-management.js'
import { BoardArtifactsPanel, BoardRunsPanel, downloadBoardFile } from './work-board-detail.js'
import { DateChip, LabelPill, MiniIcon, OwnerMark, PriorityBadge, StatusPill, statusLabel } from './work-board-ui.js'

const button = (label, onClick, props = {}) => h('button', { type: 'button', onClick, ...props }, label)
const option = (value, label) => h('option', { key: value, value }, label)
const millis = value => typeof value === 'number' ? value : Date.parse(value) || 0
const stamp = value => value ? new Date(millis(value)).toLocaleString(dateLocale(), { dateStyle: 'medium', timeStyle: 'short' }) : '—'
// Lifecycle moves stay visible under the title; rarer commands live in the "More actions" menu.
export const MENU_OPS = new Set(['edit', 'edit-fields', 'archive', 'transfer', 'cancel'])
const DANGER_OPS = new Set(['reject', 'cancel', 'archive'])
const opClass = op => ['approve', 'dispatch', 'complete'].includes(op) ? 'wb-primary'
  : DANGER_OPS.has(op) ? 'wb-btn wb-btn-danger' : 'wb-btn wb-btn-soft'

const lifecycleNames = {
  planned: 'Planned', queued: 'Queued', running: 'Running', waiting: 'Waiting', blocked: 'Blocked',
  review: 'In review', done: 'Done', cancelled: 'Cancelled',
}
// The verb that follows the actor in a history note ("Codex reported progress").
const eventPhrases = {
  created: 'created this work item', 'goal-revised': 'revised the goal', interaction: 'is waiting for an answer or approval',
  progress: 'reported progress', submitted: 'submitted evidence', budget: 'is waiting for budget',
  'budget-released': 'released the budget hold', failover: 'moved the work to another engine', 'goal-rework': 'requested goal rework',
  'prerequisites-resolved': 'cleared the prerequisites', terminal: 'continued in the native terminal', 'goal-settled': 'settled the goal',
  interrupted: 'was interrupted', paused: 'paused the work', 'terminal-closed': 'closed the native terminal',
  approve: 'accepted the evidence', block: 'marked the work blocked', cancel: 'cancelled the work', queue: 'queued the work',
  report: 'reported a result', start: 'started the work', wait: 'is waiting', reject: 'requested changes', reopen: 'reopened the work',
  retry: 'retried the work', transfer: 'transferred the work', dispatch: 'assigned the work', assignment: 'assigned the work',
  ack: 'acknowledged the assignment', failure: 'reported a failure', review: 'reviewed the evidence', rework: 'requested changes',
  note: 'left a note', 'note-delivery-unconfirmed': 'left a note that still needs a delivery check',
}
const auditFields = {
  description: 'Task description', title: 'Title', criteria: 'Acceptance criteria', priority: 'Priority',
  labels: 'Labels', startDate: 'Start date', dueDate: 'Due date', statusId: 'Task status',
  assignee: 'Owner', parent: 'Parent work item', stage: 'Stage', blockedBy: 'Waits for',
  duplicateOf: 'Duplicate of', customValues: 'Custom property', archived: 'Archived', pendingDispatch: 'Queued',
}

function actorName(actor, roster) {
  if (!actor || actor === 'host') return 'Godbot'
  if (actor === 'user') return t('You')
  return roster?.byId?.[actor]?.name ?? roster?.bots?.find(bot => bot.id === actor)?.name ?? t('Bot')
}

function auditValue(value, field, catalog) {
  if (value == null || value === '' || (Array.isArray(value) && !value.length)) return '—'
  if (field === 'priority') return t(priorities[value] ?? String(value))
  if (field === 'statusId') return boardGroupName(value, 'status', catalog)
  if (field === 'assignee') return boardGroupName(value, 'assignee', catalog)
  if (typeof value === 'object') return Array.isArray(value) ? value.join(', ') : JSON.stringify(value)
  return String(value)
}

function ExpandableText({ text }) {
  const [open, setOpen] = useState(false)
  const long = text.length > 420 || text.split('\n').length > 6
  return h('div', { className: 'wb-note-text', 'data-clamped': long && !open || undefined },
    h('div', { className: 'wb-mono-block' }, text),
    long ? button(t(open ? 'Show less' : 'Show more'), () => setOpen(!open), { className: 'wb-link-btn' }) : null)
}

// Like an issue's "changed the description", long text edits name the field and keep both
// versions behind a toggle instead of repeating the whole text in the stream.
const longFields = new Set(['description', 'criteria'])
function LongChange({ change }) {
  const [open, setOpen] = useState(false)
  return h('li', { className: 'wb-note-long' },
    h('strong', null, t(auditFields[change.field] ?? change.field)), ' ',
    button(t(open ? 'Hide changes' : 'Show changes'), () => setOpen(!open), { className: 'wb-link-btn', 'aria-expanded': open }),
    open ? h('div', { className: 'wb-note-versions' },
      h('div', { className: 'wb-mono-block wb-note-before' }, String(change.before ?? '') || '—'),
      h('div', { className: 'wb-mono-block' }, String(change.after ?? '') || '—')) : null)
}

export function HistoryNote({ entry, roster, catalog, openExecution }) {
  const { event, audit } = entry
  if (audit) {
    return h('div', { className: 'wb-note', 'data-kind': 'edit' },
      h('span', { className: 'wb-note-dot', 'aria-hidden': true }),
      h('div', { className: 'wb-note-body' },
        h('div', { className: 'wb-note-line' },
          h('span', null, t('Changed {fields}', { fields: audit.changes.map(change => t(auditFields[change.field] ?? change.field)).join(t(', ')) })),
          h('time', { dateTime: new Date(entry.at).toISOString() }, stamp(entry.at))),
        audit.reason ? h('p', { className: 'wb-note-reason' }, audit.reason) : null,
        h('ul', { className: 'wb-note-changes' }, ...audit.changes.map(change => {
          if (change.field === 'labels') {
            const before = change.before ?? [], after = change.after ?? []
            const added = after.filter(label => !before.includes(label)), removed = before.filter(label => !after.includes(label))
            return h('li', { key: change.field, className: 'wb-note-labels' },
              added.length ? [h('span', { key: 'a' }, t('Added labels')), ...added.map(label => h(LabelPill, { key: '+' + label, label }))] : null,
              removed.length ? [h('span', { key: 'r' }, t('Removed labels')), ...removed.map(label => h(LabelPill, { key: '-' + label, label }))] : null)
          }
          if (longFields.has(change.field)) return h(LongChange, { key: change.field, change })
          return h('li', { key: change.field },
            h('strong', null, t(auditFields[change.field] ?? change.field)), ' ',
            h('span', { className: 'wb-note-before' }, auditValue(change.before, change.field, catalog)), ' ',
            h('span', null, '→ ' + auditValue(change.after, change.field, catalog)))
        }))))
  }
  const phrase = eventPhrases[event.kind]
  const moved = event.from && event.state && event.from !== event.state
  return h('div', { className: 'wb-note', 'data-kind': event.kind },
    h('span', { className: 'wb-note-dot', 'aria-hidden': true }),
    h('div', { className: 'wb-note-body' },
      h('div', { className: 'wb-note-line' },
        h('strong', null, actorName(event.actor, roster)), ' ',
        h('span', null, phrase ? t(phrase) : String(event.kind ?? '').replaceAll('-', ' ')),
        moved ? h('span', { className: 'wb-note-move' },
          t(lifecycleNames[event.from] ?? event.from), ' → ', t(lifecycleNames[event.state] ?? event.state)) : null,
        event.attempt ? h('span', { className: 'wb-chip' }, t('Attempt {number}', { number: event.attempt })) : null,
        event.version ? h('span', { className: 'wb-chip' }, 'v' + event.version) : null,
        h('time', { dateTime: new Date(entry.at || Date.now()).toISOString() }, stamp(entry.at))),
      event.text ? h(ExpandableText, { text: String(event.text) }) : null,
      event.execution ? button(t('Open execution conversation'), () => openExecution(event.execution), { className: 'wb-link-btn' }) : null))
}

function Section({ title, count, actions, children, className = '', id }) {
  return h('section', { className: 'wb-section ' + className, id },
    h('div', { className: 'wb-section-head' },
      h('h3', null, title, count != null ? h('span', { className: 'wb-tab-badge' }, count) : null),
      actions ? h('div', { className: 'wb-section-tools' }, actions) : null),
    children)
}

/** A section whose body mounts on demand; its header button keeps a stable accessible name. */
function Fold({ title, count, open, setOpen, children }) {
  return h('section', { className: 'wb-section wb-fold', 'data-open': open || undefined },
    h('div', { className: 'wb-section-head' },
      h('h3', null,
        button([h(MiniIcon, { key: 'i', kind: 'chevron' }), h('span', { key: 't' }, title)], () => setOpen(!open),
          { className: 'wb-fold-toggle', 'aria-expanded': open }),
        count ? h('span', { className: 'wb-tab-badge' }, count) : null)),
    open ? children : null)
}

function Attribute({ label, children, editor, onEdit, editText, editLabel, canEdit, wide }) {
  const [editing, setEditing] = useState(false)
  const toggle = onEdit ?? (() => setEditing(!editing))
  return h('div', { className: 'wb-attr', 'data-wide': wide || undefined, 'data-editing': editing || undefined },
    h('div', { className: 'wb-attr-head' },
      h('span', { className: 'wb-attr-label' }, label),
      canEdit && (editor || onEdit) ? button(editing ? t('Cancel') : editText ?? t('Edit'), toggle,
        { className: 'wb-link-btn', 'aria-label': editing ? t('Cancel') : editLabel ?? t('Edit {field}', { field: label }) }) : null),
    editing && editor ? editor(() => setEditing(false)) : h('div', { className: 'wb-attr-value' }, children))
}

/** A titled block whose body is edited in place (description, acceptance criteria). */
function EditableSection({ title, canEdit, editLabel, editor, extra, children }) {
  const [editing, setEditing] = useState(false)
  return h('section', { className: 'wb-section', 'data-editing': editing || undefined },
    h('div', { className: 'wb-section-head' },
      h('h3', null, title),
      h('div', { className: 'wb-section-tools' },
        !editing ? extra : null,
        canEdit ? button(t(editing ? 'Cancel' : 'Edit'), () => setEditing(!editing),
          { className: 'wb-link-btn', 'aria-label': editing ? t('Cancel') : editLabel }) : null)),
    editing ? editor(() => setEditing(false)) : children)
}

function SaveRow({ busy, onSave, onCancel, disabled }) {
  return h('div', { className: 'wb-inline-actions' },
    button(t('Save changes'), onSave, { className: 'wb-primary', disabled: busy || disabled }),
    button(t('Cancel'), onCancel, { className: 'wb-btn' }))
}

function SelectEditor({ value, choices, busy, onSave, done, label }) {
  const [next, setNext] = useState(value ?? '')
  return h('div', { className: 'wb-inline-editor' },
    h('select', { value: next, 'aria-label': label, autoFocus: true, onChange: event => setNext(event.target.value) },
      ...choices.map(([id, name]) => option(id, name))),
    h(SaveRow, { busy, onSave: async () => { if (await onSave(next)) done() }, onCancel: done, disabled: next === (value ?? '') }))
}

function LabelsEditor({ value, catalog, busy, onSave, done }) {
  const [labels, setLabels] = useState(value ?? [])
  const [text, setText] = useState('')
  const add = raw => {
    const name = raw.trim().slice(0, 64)
    if (name && !labels.includes(name) && labels.length < 30) setLabels([...labels, name])
    setText('')
  }
  const suggestions = (catalog?.labels ?? []).map(label => label.name)
    .filter(name => !labels.includes(name) && (!text.trim() || name.toLowerCase().includes(text.trim().toLowerCase()))).slice(0, 12)
  return h('div', { className: 'wb-inline-editor' },
    h('div', { className: 'wb-label-row' }, ...labels.map(label => h(LabelPill, {
      key: label, label, onRemove: name => setLabels(labels.filter(item => item !== name)),
    }))),
    h('input', {
      value: text, autoFocus: true, placeholder: t('Add a label'), 'aria-label': t('Add a label'), maxLength: 64,
      onChange: event => setText(event.target.value),
      onKeyDown: event => {
        if (event.nativeEvent.isComposing) return
        if (event.key === 'Enter' || event.key === ',') { event.preventDefault(); add(text) }
      },
    }),
    suggestions.length ? h('div', { className: 'wb-label-row wb-label-suggest' },
      ...suggestions.map(name => h('button', { key: name, type: 'button', className: 'wb-label-choice', onClick: () => add(name) },
        h(LabelPill, { label: name })))) : null,
    h(SaveRow, {
      busy, onCancel: done,
      onSave: async () => {
        const next = text.trim() ? [...labels, text.trim().slice(0, 64)] : labels
        if (await onSave([...new Set(next)])) done()
      },
    }))
}

function DatesEditor({ start, due, busy, onSave, done }) {
  const [range, setRange] = useState({ startDate: start ?? '', dueDate: due ?? '' })
  const invalid = range.startDate && range.dueDate && range.startDate > range.dueDate
  return h('div', { className: 'wb-inline-editor' },
    h('label', { className: 'wb-field' }, t('Start date'),
      h('input', { type: 'date', value: range.startDate, onChange: event => setRange({ ...range, startDate: event.target.value }) })),
    h('label', { className: 'wb-field' }, t('Due date'),
      h('input', { type: 'date', value: range.dueDate, onChange: event => setRange({ ...range, dueDate: event.target.value }) })),
    invalid ? h('p', { className: 'gb-alert', role: 'alert' }, t('The start date is after the due date.')) : null,
    h(SaveRow, { busy, disabled: invalid, onCancel: done, onSave: async () => { if (await onSave(range)) done() } }))
}

function TextEditor({ value, busy, onSave, done, label, rows = 6, max = 16000, required = false }) {
  const [text, setText] = useState(value ?? '')
  return h('div', { className: 'wb-inline-editor' },
    h('textarea', { value: text, rows, maxLength: max, autoFocus: true, 'aria-label': label, onChange: event => setText(event.target.value) }),
    h(SaveRow, { busy, disabled: required && !text.trim(), onCancel: done, onSave: async () => { if (await onSave(text)) done() } }))
}

function PropertyEditor({ property, catalog, value, busy, onSave, done }) {
  const [next, setNext] = useState(value)
  return h('div', { className: 'wb-inline-editor' },
    h(PropertyInput, { property, catalog, value: next, change: setNext }),
    h(SaveRow, { busy, onCancel: done, onSave: async () => { if (await onSave(next)) done() } }))
}

/** Finds a work item to attach as a subtask or a prerequisite, like "Add existing" on an issue. */
function ItemPicker({ exclude, onChoose, onCancel, label }) {
  const [search, setSearch] = useState('')
  const choices = useBoardLookup(call, search, true).filter(card => !exclude.includes(card.id))
  return h('div', { className: 'wb-inline-editor wb-picker' },
    h('input', { value: search, autoFocus: true, placeholder: t('Find a work item'), 'aria-label': label, onChange: event => setSearch(event.target.value),
      onKeyDown: event => { if (event.key === 'Escape') { event.stopPropagation(); onCancel() } } }),
    search.trim() ? h('div', { className: 'wb-picks' },
      ...choices.slice(0, 8).map(card => button([
        h('span', { key: 'g', className: 'wb-related-glyph', 'data-phase': card.phase, 'aria-hidden': true }, phaseIcons[card.phase]),
        h('span', { key: 'i', className: 'wb-card-id' }, card.id),
        h('span', { key: 't', className: 'wb-related-title' }, card.title),
      ], () => onChoose(card), { key: card.id, className: 'wb-related-row' })),
      !choices.length ? h('p', { className: 'wb-subtext' }, t('No matching work items')) : null) : null,
    button(t('Cancel'), onCancel, { className: 'wb-btn' }))
}

function RelatedRow({ entry, pick, onRemove, removeLabel }) {
  return h('div', { className: 'wb-related-item' },
    button([
      h('span', { key: 'g', className: 'wb-related-glyph', 'data-phase': entry.phase, 'aria-hidden': true }, phaseIcons[entry.phase] ?? '○'),
      h('span', { key: 'i', className: 'wb-card-id' }, entry.id),
      h('span', { key: 't', className: 'wb-related-title' }, entry.title),
      entry.stage ? h('span', { key: 's', className: 'wb-chip' }, t('Stage') + ' ' + entry.stage) : null,
    ], () => pick(entry.id), { className: 'wb-related-row', title: entry.title }),
    onRemove ? button('×', onRemove, { className: 'wb-icon-btn', 'aria-label': removeLabel }) : null)
}

function MoreMenu({ items }) {
  const [open, setOpen] = useState(false)
  const root = useRef(null)
  useEffect(() => {
    if (!open) return
    const away = event => { if (!root.current?.contains(event.target)) setOpen(false) }
    const key = event => { if (event.key === 'Escape') { event.stopPropagation(); setOpen(false) } }
    document.addEventListener('mousedown', away)
    root.current?.addEventListener('keydown', key)
    const node = root.current
    return () => { document.removeEventListener('mousedown', away); node?.removeEventListener('keydown', key) }
  }, [open])
  if (!items.length) return null
  return h('div', { className: 'wb-menu-wrap', ref: root },
    button(h(MiniIcon, { kind: 'dots' }), () => setOpen(!open), {
      className: 'wb-icon-btn', 'aria-label': t('More actions'), 'aria-haspopup': 'menu', 'aria-expanded': open, title: t('More actions'),
    }),
    open ? h('div', { className: 'wb-menu', role: 'menu' }, ...items.map(entry => entry === '-'
      ? h('hr', { key: Math.random(), role: 'separator' })
      : h('button', { key: entry.key, type: 'button', role: 'menuitem', className: entry.danger ? 'wb-menu-danger' : undefined,
          onClick: () => { setOpen(false); entry.run() } }, entry.label))) : null)
}

/**
 * The work item, laid out like an issue in its drawer: title and state, then the description,
 * acceptance criteria and evidence, the attributes (each edited in place), subtasks and linked
 * items, the Bot runs and files, and one activity stream of comments and history.
 */
export function WorkItemDetail({
  item, view, roster, readOnly, busy, wide, act, begin, pick, seed, openComment, original, actions,
  terminalTarget, continueInTerminal, earlier, subscribe, commentFocus, quote, annotate, addLabelFilter,
  activity, setActivity, copy,
}) {
  const catalog = view?.catalog
  const fields = item.fields ?? {}
  const plan = item.planning
  const [runsOpen, setRunsOpen] = useState(false)
  const [initialRun, setInitialRun] = useState(null)
  const [filesOpen, setFilesOpen] = useState(false)
  const [picking, setPicking] = useState(null)
  const [snapshotError, setSnapshotError] = useState('')
  const runsRef = useRef(null)
  const draft = item.source === 'draft'
  const canEdit = !readOnly && item.canEdit !== false
  const edit = async patch => Boolean(await act({ op: 'edit-fields', id: item.id, version: item.version, ...patch }))
  const editOther = async (card, patch) => Boolean(await act({ op: 'edit-fields', id: card.id, version: card.version, ...patch }))
  const primary = item.source !== 'run' ? item.actions.filter(op => !MENU_OPS.has(op)) : []
  const secondary = item.source !== 'run' ? item.actions.filter(op => MENU_OPS.has(op) && !['edit', 'edit-fields'].includes(op)) : []
  const statusChoices = [
    ['', t('Default status')],
    ...Object.entries(manualStatuses).filter(([, status]) => draft || status.phase === item.phase).map(([id, status]) => [id, t(status.name)]),
    ...(catalog?.statuses ?? []).filter(status => !status.archived && (draft || status.phase === item.phase)).map(status => [status.id, status.name]),
  ]
  const properties = (catalog?.properties ?? []).filter(property => !property.archived)
  const openRun = id => {
    setInitialRun(id)
    setRunsOpen(true)
    requestAnimationFrame(() => runsRef.current?.scrollIntoView({ block: 'start', behavior: 'smooth' }))
  }
  function selectQuote(event) {
    const selection = window.getSelection()
    if (readOnly || !selection || selection.isCollapsed || !event.currentTarget.contains(selection.anchorNode)
      || !event.currentTarget.contains(selection.focusNode)) return
    const text = selection.toString().trim()
    const range = text && text.length <= 4000 ? quoteRanges(fields.description, text)[0] : null
    if (range) annotate({ start: range.start, end: range.end, quote: fields.description.slice(range.start, range.end) })
  }
  async function snapshotFile(file) {
    try { await downloadBoardFile(item.id, file.id, undefined, true) } catch (cause) { setSnapshotError(cause.message) }
  }
  const owner = h(Attribute, {
    label: t('Owner'), canEdit: canEdit && (draft || item.actions.includes('transfer')),
    editLabel: draft ? t('Edit owner') : t('Transfer assignment'),
    editText: draft ? undefined : t('Transfer'),
    onEdit: draft ? undefined : () => begin('transfer', item),
    editor: draft ? done => h(SelectEditor, {
      value: fields.assignee ?? '', busy, done, label: t('Owner'),
      choices: [['', t('Unassigned')], ...assigneeChoices(catalog)],
      onSave: assignee => edit({ assignee }),
    }) : undefined,
  }, h(OwnerMark, { target: item, view, roster, size: 20, live: true }))
  const attributes = h('div', { className: 'wb-attrs', 'aria-label': t('Properties') },
    owner,
    h(Attribute, {
      label: t('Task status'), canEdit: canEdit && statusChoices.length > 1, editLabel: t('Edit task status'),
      editor: done => h(SelectEditor, { value: item.statusId ?? '', choices: statusChoices, busy, done, label: t('Task status'),
        onSave: statusId => edit({ statusId }) }),
    }, h(StatusPill, { phase: item.phase, label: statusLabel(item, catalog) })),
    h(Attribute, {
      label: t('Priority'), canEdit, editLabel: t('Edit priority'),
      editor: done => h(SelectEditor, { value: String(item.priority ?? 0), busy, done, label: t('Priority'),
        choices: Object.entries(priorities).map(([id, name]) => [id, t(name)]), onSave: value => edit({ priority: Number(value) }) }),
    }, h(PriorityBadge, { priority: item.priority, showNormal: true })),
    h(Attribute, {
      label: t('Labels'), canEdit, editLabel: t('Edit labels'), wide: true,
      editor: done => h(LabelsEditor, { value: fields.labels, catalog, busy, done, onSave: labels => edit({ labels }) }),
    }, fields.labels?.length
      ? h('div', { className: 'wb-label-row' }, ...fields.labels.map(label => h(LabelPill, {
          key: label, label, onPick: addLabelFilter,
          onRemove: canEdit ? name => edit({ labels: fields.labels.filter(entry => entry !== name) }) : undefined,
        })))
      : h('span', { className: 'wb-subtext' }, t('None'))),
    h(Attribute, {
      label: t('Parent work item'), canEdit, editLabel: t('Edit parent work item'), wide: true,
      editor: done => h(ItemPicker, { exclude: [item.id], label: t('Parent work item'), onCancel: done,
        onChoose: async card => { if (await edit({ parent: card.id })) done() } }),
    }, plan?.parent
      ? h(RelatedRow, { entry: plan.parent, pick, removeLabel: t('Remove parent work item'),
          onRemove: canEdit ? () => edit({ parent: '', stage: 0 }) : undefined })
      : h('span', { className: 'wb-subtext' }, t('None'))),
    h(Attribute, {
      label: t('Dates'), canEdit, editLabel: t('Edit dates'),
      editor: done => h(DatesEditor, { start: fields.startDate, due: fields.dueDate, busy, done, onSave: range => edit(range) }),
    }, fields.startDate || fields.dueDate
      ? h('div', { className: 'wb-attr-dates' },
          h('span', null, t('Start'), ': ', fields.startDate ? h(DateChip, { value: fields.startDate, phase: item.phase, prefix: 'start' }) : t('None')),
          h('span', null, t('Due'), ': ', fields.dueDate ? h(DateChip, { value: fields.dueDate, phase: item.phase }) : t('None')))
      : h('span', { className: 'wb-subtext' }, t('None'))),
    ...properties.map(property => {
      const value = fields.customValues?.[property.id]
      const format = v => ['person', 'people'].includes(property.kind) ? boardGroupName(v, 'assignee', catalog) : String(v)
      return h(Attribute, {
        key: property.id, label: property.name, canEdit, editLabel: t('Edit {field}', { field: property.name }),
        editor: done => h(PropertyEditor, { property, catalog, value, busy, done,
          onSave: next => edit({ customValues: { [property.id]: next ?? null } }) }),
      }, value == null || value === '' || (Array.isArray(value) && !value.length)
        ? h('span', { className: 'wb-subtext' }, t('None'))
        : Array.isArray(value) ? value.map(format).join(', ') : format(value))
    }),
    h(Attribute, { label: t('Source') }, t(sourceNames[item.source] ?? item.source)),
    h(Attribute, { label: t('Last updated') }, stamp(item.updated)),
  )
  const links = (item.origin || item.execution || terminalTarget) ? h('div', { className: 'wb-tools' },
    item.origin ? button(t('Open source conversation'), () => original(item.origin), { className: 'wb-btn' }) : null,
    item.execution ? button(t('Open execution conversation'), () => original(item.execution), { className: 'wb-btn' }) : null,
    terminalTarget ? button(t('Continue in native terminal'), continueInTerminal, { className: 'wb-btn' }) : null) : null
  const menu = [
    ...(canEdit ? [{ key: 'edit', label: t('Edit all fields'), run: () => begin('edit-fields', item) }] : []),
    ...secondary.map(op => ({ key: op, label: t(actionNames[op] ?? op), run: () => begin(op, item), danger: DANGER_OPS.has(op) })),
    ...(!readOnly ? [{ key: 'subtask', label: t('New subtask'), run: () => seed({ parent: item.id }) }] : []),
    '-',
    { key: 'copy-id', label: t('Copy work item ID'), run: () => copy('id') },
    { key: 'copy-link', label: t('Copy link'), run: () => copy('link') },
  ]
  const prerequisites = plan?.prerequisites ?? []
  const relationCount = prerequisites.length + (plan?.dependents.length ?? 0) + (plan?.duplicateOf ? 1 : 0) + (plan?.duplicates.length ?? 0)
  const pct = plan?.progress.total ? Math.round((100 * plan.progress.completed) / plan.progress.total) : 0
  const history = historyEntries(item)
  return h('div', { className: 'wb-detail-body' },
    h('div', { className: 'wb-detail-hero' },
      h('div', { className: 'wb-detail-state' },
        h(StatusPill, { phase: item.phase, label: statusLabel(item, catalog) }),
        h(PriorityBadge, { priority: item.priority }),
        h('span', { className: 'wb-subtext' }, t('Updated {time}', { time: stamp(item.updated) }))),
      h('div', { className: 'wb-detail-titlerow' },
        h('h2', null, item.title),
        h('div', { className: 'wb-detail-titletools' },
          canEdit ? button(t('Edit'), () => begin('edit-fields', item), { className: 'wb-btn wb-btn-soft', 'aria-label': t('Edit work item') }) : null,
          h(MoreMenu, { items: menu }))),
      primary.length && !readOnly ? h('div', { className: 'wb-detail-actions' },
        ...primary.map(op => button(t(actionNames[op] ?? op), () => begin(op, item), { key: op, className: opClass(op) }))) : null,
      item.conversations?.length ? h('div', { className: 'wb-detail-conversations' },
        ...item.conversations.map(conversation => button([
          h(OwnerMark, { key: 'm', target: { owner: conversation.botId }, view, roster, size: 16, showName: false }),
          h('span', { key: 'l' }, t('Open {name} conversation', { name: conversation.name })),
        ], () => actions.openWorkSession(conversation), { key: conversation.botId, className: 'wb-btn wb-btn-soft' }))) : null,
      item.pending?.length ? h('div', { className: 'wb-callout', 'data-tone': 'warn', role: 'status' },
        h('span', null, t('Waiting for you')),
        ...item.pending.map(entry => button(t(entry.type === 'question' ? 'Answer question' : 'Review approval'),
          () => actions.openWorkSession(entry), { key: entry.id, className: 'wb-primary' }))) : null,
      plan?.waiting ? h('div', { className: 'wb-callout', role: 'status', 'data-tone': 'info' }, t('Waiting for prerequisites') + ' · ' + plan.waiting) : null,
      item.reviewBlocked ? h('div', { className: 'wb-callout', role: 'status' },
        t('Evidence must match the current requirements and prerequisites. Request changes before accepting.')) : null,
      item.lifecycleState && item.nextActor && !['done', 'cancelled'].includes(item.lifecycleState)
        ? h('p', { className: 'wb-subtext' }, t('Next action by {name}', { name: item.nextActor === 'user' ? t('You') : actorName(item.nextActor, roster) }))
        : null,
      item.hint && ![item.criteria, item.evidence, fields.description].some(v => v?.replace(/\s+/g, ' ').startsWith(item.hint))
        ? h('div', { className: 'wb-callout', 'data-tone': 'info' }, item.hint) : null),
    h('div', { className: 'wb-detail-layout', 'data-wide': wide || undefined },
      h('div', { className: 'wb-detail-main' },
        h(EditableSection, {
          title: t('Task description'), canEdit, editLabel: t('Edit task description'),
          extra: !readOnly && fields.description ? button(t('Add description annotation'), () => annotate({ text: fields.description }), { className: 'wb-link-btn' }) : null,
          editor: done => h(TextEditor, { value: fields.description, busy, done, label: t('Task description'), onSave: description => edit({ description }) }),
        }, fields.description
          ? h('div', { className: 'wb-markdown', onMouseUp: selectQuote }, h(MarkdownText, { text: fields.description, labels: mdLabels() }))
          : h('span', { className: 'wb-subtext' }, t('No description'))),
        h(EditableSection, {
          title: t('Acceptance criteria'), canEdit: canEdit && item.source !== 'room' && item.source !== 'run', editLabel: t('Edit acceptance criteria'),
          editor: done => h(TextEditor, { value: item.criteria, busy, done, label: t('Acceptance criteria'), max: 8000,
            required: item.source === 'task', onSave: criteria => edit({ criteria }) }),
        }, item.criteria ? h('div', { className: 'wb-criteria-body' }, item.criteria) : h('span', { className: 'wb-subtext' }, '—')),
        item.evidence ? h(Section, { title: t('Evidence'), actions: item.evidenceRevision ? h('span', { className: 'wb-card-id' }, 'v' + item.evidenceRevision) : null },
          h('div', { className: 'wb-markdown' }, h(MarkdownText, { text: item.evidence, labels: mdLabels() })),
          item.evidenceRefs?.length ? h('ul', { className: 'wb-evidence-refs' }, ...item.evidenceRefs.map(ref => h('li', { key: ref }, ref))) : null) : null,
        item.children?.length ? h(Section, { title: t('Team run'), count: item.children.length },
          ...item.children.map(child => h('div', { key: child.id, className: 'wb-run-child' },
            h('div', { className: 'wb-section-head' },
              h('strong', null, child.target),
              h(StatusPill, { phase: child.status === 'reported' ? 'review' : child.status === 'completed' ? 'done' : 'doing',
                label: child.status + (child.evidenceRevision ? ' · v' + child.evidenceRevision : '') })),
            child.evidence ? h('div', { className: 'wb-mono-block' }, child.evidence) : null,
            child.status === 'reported' && !readOnly ? h('div', { className: 'wb-tools' },
              ...item.actions.map(op => button(t(actionNames[op] ?? op), () => begin(op, item, child), { key: op, className: opClass(op) }))) : null))) : null,
        !wide ? h(Section, { title: t('Properties'), className: 'wb-attr-section' }, attributes) : null,
        plan ? h(Section, {
          title: t('Subtasks'), count: plan.progress.total ? plan.progress.completed + '/' + plan.progress.total : null,
          actions: !readOnly ? [
            button(t('New subtask'), () => seed({ parent: item.id }), { key: 'new', className: 'wb-btn wb-btn-soft' }),
            button(t('Add existing item'), () => setPicking(picking === 'child' ? null : 'child'), { key: 'add', className: 'wb-btn wb-btn-soft', 'aria-expanded': picking === 'child' }),
          ] : null,
        },
        plan.progress.total ? h('div', { className: 'wb-progress-track', role: 'progressbar', 'aria-valuenow': pct, 'aria-valuemin': 0, 'aria-valuemax': 100 },
          h('div', { className: 'wb-progress-fill', style: { width: pct + '%' } })) : null,
        picking === 'child' ? h(ItemPicker, { exclude: [item.id, ...plan.children.map(c => c.id)], label: t('Add existing subtask'),
          onCancel: () => setPicking(null), onChoose: async card => { if (await editOther(card, { parent: item.id })) setPicking(null) } }) : null,
        plan.children.length ? h('div', { className: 'wb-related' }, ...plan.children.map(child => h(RelatedRow, {
          key: child.id, entry: child, pick,
        }))) : h('p', { className: 'wb-subtext' }, t('No subtasks yet. Break the work into smaller parts.'))) : null,
        plan ? h(Section, {
          title: t('Linked items'), count: relationCount || null,
          actions: canEdit ? button(t('Add prerequisite'), () => setPicking(picking === 'blocker' ? null : 'blocker'),
            { className: 'wb-btn wb-btn-soft', 'aria-expanded': picking === 'blocker' }) : null,
        },
        picking === 'blocker' ? h(ItemPicker, { exclude: [item.id, ...prerequisites.map(p => p.id)], label: t('Add prerequisite'),
          onCancel: () => setPicking(null),
          onChoose: async card => { if (await edit({ blockedBy: [...(fields.blockedBy ?? []), card.id] })) setPicking(null) } }) : null,
        relationCount ? h('div', { className: 'wb-relations' },
          prerequisites.length ? h('div', { className: 'wb-related' }, h('h4', null, t('Waits for')),
            ...prerequisites.map(entry => h(RelatedRow, { key: entry.id, entry, pick, removeLabel: t('Remove prerequisite {id}', { id: entry.id }),
              onRemove: canEdit && fields.blockedBy?.includes(entry.id)
                ? () => edit({ blockedBy: fields.blockedBy.filter(id => id !== entry.id) }) : undefined }))) : null,
          plan.dependents.length ? h('div', { className: 'wb-related' }, h('h4', null, t('Blocks')),
            ...plan.dependents.map(entry => h(RelatedRow, { key: entry.id, entry, pick }))) : null,
          plan.duplicateOf ? h('div', { className: 'wb-related' }, h('h4', null, t('Duplicate of')), h(RelatedRow, { entry: plan.duplicateOf, pick })) : null,
          plan.duplicates.length ? h('div', { className: 'wb-related' }, h('h4', null, t('Duplicates')),
            ...plan.duplicates.map(entry => h(RelatedRow, { key: entry.id, entry, pick }))) : null)
          : picking !== 'blocker' ? h('p', { className: 'wb-subtext' }, t('Link work items to show what this waits for.')) : null) : null,
        links || (!plan && item.dependencies?.length) ? h(Section, { title: t('Links & conversations') },
          !plan && item.dependencies?.length ? h('div', { className: 'wb-related' }, ...item.dependencies.map(dependency =>
            h(RelatedRow, { key: dependency.id, entry: { ...dependency, phase: undefined }, pick }))) : null,
          links) : null,
        h('div', { ref: runsRef }, h(Fold, { title: t('Runs'), open: runsOpen, setOpen: open => { setRunsOpen(open); if (!open) setInitialRun(null) } },
          h(BoardRunsPanel, { key: item.id + '/' + initialRun, id: item.id, initialRun, subscribe, readOnly, openExecution: original, openComment,
            modify: change => act({ ...change, id: item.id, version: item.version }) }))),
        h(Fold, { title: t('Artifacts'), open: filesOpen, setOpen: setFilesOpen },
          h(BoardArtifactsPanel, { key: item.id, id: item.id, subscribe, openComment })),
        plan?.snapshot ? h('details', { className: 'wb-section' }, h('summary', null, t('Source discussion snapshot')),
          h('div', { className: 'wb-tools' },
            button(plan.snapshot.id + ' · ' + t('Go to source comment'), () => openComment(plan.snapshot.id, plan.snapshot.commentId), { className: 'wb-btn' }),
            h('small', { className: 'wb-subtext' }, stamp(plan.snapshot.at))),
          h('strong', null, plan.snapshot.context.title),
          h('div', { className: 'wb-mono-block' }, plan.snapshot.context.description),
          ...plan.snapshot.context.comments.map((c, i) => h('blockquote', { key: i, className: 'wb-annotation' },
            h('strong', null, c.author), h('div', { className: 'wb-mono-block' }, c.text))),
          plan.snapshot.attachments.length ? h('div', { className: 'wb-tools' },
            ...plan.snapshot.attachments.map(file => button(file.name, () => void snapshotFile(file), { key: file.id, className: 'wb-btn' }))) : null,
          snapshotError ? h('p', { className: 'gb-alert', role: 'alert' }, snapshotError) : null) : null,
        h('section', { className: 'wb-section wb-activity', 'aria-label': t('Work activity') },
          h('div', { className: 'wb-section-head' },
            h('h3', null, t('Work activity')),
            h('div', { className: 'wb-section-tools' },
              h('select', { className: 'wb-pill-select', value: activity.filter, 'aria-label': t('Activity filter'),
                onChange: event => setActivity({ ...activity, filter: event.target.value }) },
                option('all', t('All activity')), option('comments', t('Comments only')), option('history', t('History only'))),
              h('select', { className: 'wb-pill-select', value: activity.order, 'aria-label': t('Activity order'),
                onChange: event => setActivity({ ...activity, order: event.target.value }) },
                option('asc', t('Oldest first')), option('desc', t('Newest first'))))),
          item.eventNext && activity.filter !== 'comments' ? button(t('Earlier activity'), earlier, { className: 'wb-btn wb-btn-soft' }) : null,
          h(WorkBoardDiscussionPanel, {
            key: item.id, id: item.id, active: true, offline: readOnly, focus: commentFocus,
            subscribe, openExecution: actions.openWorkSession, openRun, quote, roster,
            openComment: id => openComment(item.id, id),
            createSubtask: entry => seed({ parent: item.id, commentId: entry.id, title: entry.body.split('\n')[0].slice(0, 110) }),
            history, filter: activity.filter, order: activity.order,
            renderNote: entry => h(HistoryNote, { key: entry.id, entry, roster, catalog, openExecution: original }),
          }))),
      wide ? h('aside', { className: 'wb-detail-side' }, attributes) : null),
  )
}
