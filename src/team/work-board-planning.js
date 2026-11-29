// Scalar values and stable IDs used by both work board clients and the host.
export const priorities = {
  0: 'Normal',
  1: 'High',
  2: 'Urgent',
  3: 'Low',
  4: 'No priority',
}
export const priorityRank = [2, 3, 4, 1, 0]
export const manualStatuses = {
  backlog: { name: 'Backlog', phase: 'todo' },
  todo: { name: 'To do', phase: 'todo' },
  doing: { name: 'In progress', phase: 'doing' },
  attention: { name: 'Blocked', phase: 'attention' },
  review: { name: 'Awaiting review', phase: 'review' },
  done: { name: 'Done', phase: 'done' },
  cancelled: { name: 'Cancelled', phase: 'history' },
}

export const boardLayouts = {
  board: 'Board view',
  list: 'List view',
  table: 'Table view',
  swimlane: 'Swimlane view',
  gantt: 'Timeline view',
}
export const boardSorts = {
  priority: 'Priority',
  updated: 'Recently updated',
  dueDate: 'Due date',
  startDate: 'Start date',
  title: 'Title',
}
export const boardPropertyTypes = {
  text: 'Text',
  number: 'Number',
  select: 'Single choice',
  multiSelect: 'Multiple choices',
  date: 'Date',
  checkbox: 'Checkbox',
  url: 'Link',
  person: 'Person',
  people: 'People',
  textList: 'Text list',
  urlList: 'Link list',
}
export const planningDefaults = {
  description: '',
  labels: [],
  startDate: '',
  dueDate: '',
  statusId: '',
  assignee: '',
  parent: '',
  stage: 0,
  blockedBy: [],
  duplicateOf: '',
  customValues: {},
}

export const boardSortField = (kind) =>
  Object.hasOwn(boardSorts, kind) || /^property\/[\w-]{1,64}$/.test(kind ?? '') ? kind : 'priority'

export function viewFilters(value) {
  const filters = {}
  for (const [key, limit] of Object.entries({
    tab: 12, search: 160, owner: 200, assignee: 210, room: 200, source: 16, section: 200,
    phase: 16, statusId: 70, label: 64, priority: 1, startBefore: 10, dueBefore: 10,
    property: 64, propertyValue: 250,
  })) {
    if (typeof value?.[key] === 'string') filters[key] = value[key].slice(0, limit)
  }
  filters.sort = boardSortField(value?.sort)
  return filters
}

export function viewDisplay(value) {
  const layout = Object.hasOwn(boardLayouts, value?.layout) ? value.layout : 'board'
  const requested = value?.groupBy
  const groupBy = ['phase', 'assignee', 'parent', 'label', 'priority', 'source', 'status'].includes(requested)
    || /^property\/[\w-]{1,64}$/.test(requested ?? '') ? requested : 'phase'
  return { layout, groupBy }
}

// Labels follow the issue board convention: "scope::value" is a scoped label shown as two
// parts. Every label gets a stable hue from its name, so the same label looks the same on
// each card, in the filter bar and on another device.
export function labelParts(label) {
  const text = String(label ?? '')
  const at = text.indexOf('::')
  if (at <= 0 || at + 2 >= text.length) return { scope: '', value: text }
  return { scope: text.slice(0, at), value: text.slice(at + 2) }
}

export function labelHue(label) {
  const key = labelParts(label).scope || String(label ?? '')
  let hash = 2166136261
  for (const char of key) hash = Math.imul(hash ^ char.codePointAt(0), 16777619)
  // 24 evenly spaced hues keep neighbours distinguishable in both themes.
  return ((hash >>> 0) % 24) * 15
}

// The history half of a work item's activity stream: host events (state changes, reports,
// notes) and planning edits, oldest first.
export function historyEntries(item) {
  const at = value => typeof value === 'number' ? value : Date.parse(value) || 0
  const entries = (item.events ?? []).map((event, index) => ({ id: 'event/' + index + '/' + at(event.at), at: at(event.at), event }))
  for (const audit of item.planning?.audit ?? []) entries.push({ id: 'audit/' + audit.id, at: at(audit.at), audit })
  return entries.sort((a, b) => a.at - b.at)
}

// A Bot's activity comment (started, progress, blocker, submitted) and the lifecycle event
// written with it tell the same thing; the stream keeps the comment. Event text may be a
// shortened copy of the comment body.
export function mirroredHistory(comments) {
  const at = value => typeof value === 'number' ? value : Date.parse(value) || 0
  const activity = (comments ?? []).filter(entry => entry.activity && !entry.deleted)
  const bodies = activity.map(entry => String(entry.body ?? '').trim()).filter(Boolean)
  const starts = activity.filter(entry => entry.activity === 'started').map(entry => at(entry.createdAt))
  return note => {
    const event = note?.event
    if (!event) return false
    const text = String(event.text ?? '').trim()
    if (text) return bodies.some(body => body === text || body.startsWith(text))
    return event.kind === 'start' && starts.some(time => Math.abs(time - note.at) < 60_000)
  }
}

export function filterLink(id) {
  return '#/godbot/work/view/' + encodeURIComponent(id)
}

export function cardGroups(columns, groupBy) {
  const groups = new Map()
  for (const column of columns) {
    for (const card of column.items) {
      const value = groupBy === 'phase' ? column.phase
        : groupBy === 'status' ? card.statusId || column.phase
        : groupBy === 'assignee' ? card.assignee || (card.owner && 'bot/' + card.owner)
        : groupBy === 'label' ? card.labels?.[0]
        : groupBy.startsWith('property/') ? card.customValues?.[groupBy.slice(9)]
        : card[groupBy]
      const key = String(value ?? '')
      if (!groups.has(key)) groups.set(key, [])
      groups.get(key).push(card)
    }
  }
  return [...groups].map(([key, items]) => ({ key, items }))
}

export function timelineBars(cards) {
  const day = 86_400_000
  const dates = cards.flatMap(card => [card.startDate, card.dueDate].filter(Boolean).map(Date.parse))
    .filter(Number.isFinite)
  if (!dates.length) return { bars: [], unscheduled: cards, first: '', last: '' }
  const min = Math.min(...dates)
  const max = Math.max(min + 6 * day, ...dates)
  const span = max - min + day
  const bars = [], unscheduled = []
  for (const card of cards) {
    const start = Date.parse(card.startDate || card.dueDate)
    if (!Number.isFinite(start)) {
      unscheduled.push(card)
      continue
    }
    const end = Date.parse(card.dueDate || card.startDate)
    bars.push({ card, left: (start - min) / span, width: (end - start + day) / span })
  }
  const iso = ms => new Date(ms).toISOString().slice(0, 10)
  return { bars, unscheduled, first: iso(min), last: iso(max) }
}
