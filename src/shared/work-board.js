// Presentation labels and request/refresh handling are shared with the paired Android client.
import { useCallback, useEffect, useRef, useState } from 'react'

export const phaseNames = {
  todo: 'To do',
  doing: 'In progress',
  attention: 'Needs attention',
  review: 'Awaiting review',
  done: 'Done',
  history: 'History',
}
export const sourceNames = {
  draft: 'Draft',
  task: 'Bot assignment',
  room: 'Group chat',
  workflow: 'Workflow',
  run: 'Team run',
  chat: 'Bot chat',
  delegation: 'Bot delegation',
  group: 'Group work',
  goal: 'Goal',
  schedule: 'Scheduled work',
  terminal: 'Native terminal',
}
export const markNames = {
  draft: 'Draft',
  archived: 'Archived',
  duplicate: 'Duplicate work item',
  manual: 'Manual task',
  manualDone: 'Completed manually',
  queued: 'Queued',
  sent: 'Delivered',
  dependencies: 'Waiting for prerequisites',
  waiting: 'Waiting',
  selfActive: 'Group progress',
  roomReview: 'Group confirmation',
  selfDone: 'Reported complete by Bot',
  cancelled: 'Cancelled',
  accepted: 'Accepted',
  reported: 'Awaiting review',
  working: 'Working',
  awaitingReport: 'Waiting for a report',
  transferring: 'Transferring',
  blocked: 'Blocked',
  failed: 'Failed',
  unknown: 'Receipt needs checking',
  interrupted: 'Interrupted',
  stopped: 'Stopped',
  skipped: 'Skipped',
  interaction: 'Pending interaction',
  budget: 'Waiting for budget',
}
export const actionNames = {
  create: 'Save as draft',
  edit: 'Edit draft',
  'edit-fields': 'Edit work item',
  complete: 'Mark complete',
  reopen: 'Reopen work item',
  withdraw: 'Withdraw queued assignment',
  'run-stop': 'Stop this run',
  'run-retry': 'Retry this run',
  dispatch: 'Assign to Bot',
  archive: 'Archive draft',
  approve: 'Accept evidence',
  reject: 'Request changes',
  retry: 'Retry assignment',
  transfer: 'Transfer assignment',
  note: 'Send note and mention owner',
  cancel: 'Cancel group task',
}
// The work item history, read alike by the desktop drawer and the Android detail page. Keys
// are what the host writes into the history; values are English source text.
export const lifecycleNames = {
  planned: 'Planned', queued: 'Queued', running: 'Running', waiting: 'Waiting', blocked: 'Blocked',
  review: 'In review', done: 'Done', cancelled: 'Cancelled',
}
// The verb that follows the actor in a history note ("Codex reported progress").
export const eventPhrases = {
  created: 'created this work item', 'goal-revised': 'revised the goal', interaction: 'is waiting for an answer or approval',
  progress: 'reported progress', submitted: 'submitted evidence', budget: 'is waiting for budget',
  'budget-released': 'released the budget hold', failover: 'moved the work to another engine', 'goal-rework': 'requested goal rework',
  'prerequisites-resolved': 'cleared the prerequisites', terminal: 'continued in the native terminal', 'goal-settled': 'settled the goal',
  interrupted: 'was interrupted', paused: 'paused the work', 'terminal-closed': 'closed the native terminal',
  'background-ended': 'saw the background work end', 'restart-settled': 'found nothing to resume after the restart',
  dependency: 'updated the subtask status', requirements: 'updated the requirements',
  approve: 'accepted the evidence', block: 'marked the work blocked', cancel: 'cancelled the work', queue: 'queued the work',
  report: 'reported a result', start: 'started the work', wait: 'is waiting', reject: 'requested changes', reopen: 'reopened the work',
  retry: 'retried the work', transfer: 'transferred the work', dispatch: 'assigned the work', assignment: 'assigned the work',
  ack: 'acknowledged the assignment', failure: 'reported a failure', review: 'reviewed the evidence', rework: 'requested changes',
  note: 'left a note', 'note-delivery-unconfirmed': 'left a note that still needs a delivery check',
}
// A blocked move records its failure code as the kind, so a kind without a phrase reads by
// the state the work moved to, and one that moved nothing reads as a plain update.
const movePhrases = {
  planned: 'reopened the work', queued: 'queued the work', running: 'started the work', waiting: 'is waiting',
  blocked: 'marked the work blocked', review: 'reported a result', done: 'accepted the evidence', cancelled: 'cancelled the work',
}
export const otherEventPhrase = 'updated the work'
export function eventPhrase(event) {
  if (Object.hasOwn(eventPhrases, event?.kind)) return eventPhrases[event.kind]
  if (event?.from && event.from !== event.state && Object.hasOwn(movePhrases, event.state)) return movePhrases[event.state]
  return otherEventPhrase
}
export const auditFields = {
  description: 'Task description', title: 'Title', criteria: 'Acceptance criteria', priority: 'Priority',
  labels: 'Labels', startDate: 'Start date', dueDate: 'Due date', statusId: 'Task status',
  assignee: 'Owner', parent: 'Parent work item', stage: 'Stage', blockedBy: 'Waits for',
  duplicateOf: 'Duplicate of', customValues: 'Custom property', archived: 'Archived', pendingDispatch: 'Queued',
}
export const phaseIcons = { todo: '○', doing: '◐', attention: '!', review: '◇', done: '✓', history: '◷' }
export const defaultFilters = { tab: 'all', search: '', owner: '', room: '', source: '', section: '' }

// Cards in the current view keep their original version for bulk mutations.
export function boardInput(form) {
  const { op, base, child, title, owner, criteria, priority, origin, text, room, fields, commentId } = form
  return {
    op, id: base?.id, version: base?.version, childId: child?.id,
    evidenceRevision: child?.evidenceRevision ?? base?.evidenceRevision,
    title, owner, criteria, priority, origin, text, room, commentId, ...fields,
  }
}

export function useBoardRead({ call, endpoint, id, active, online = true, subscribe, query }) {
  const key = JSON.stringify({ id, ...query })
  const [state, setState] = useState({ key: '', data: null, error: '' })
  const refreshRef = useRef(null)
  useEffect(() => {
    if (!active || !id || !online) return
    let disposed = false
    let reading = false, pending = false, timer
    const refresh = async () => {
      if (disposed) return
      if (reading) { pending = true; return }
      reading = true
      try {
        const data = await call(endpoint, JSON.parse(key))
        if (!disposed) setState({ key, data, error: '' })
      } catch (cause) {
        if (!disposed) setState(previous => ({ key, data: previous.key === key ? previous.data : null, error: cause.message ?? String(cause) }))
      } finally {
        reading = false
        if (pending && !disposed) { pending = false; plan() }
      }
    }
    const plan = () => {
      if (timer) return
      timer = setTimeout(() => { timer = null; void refresh() }, 650)
    }
    refreshRef.current = refresh
    void refresh()
    const off = subscribe?.((topic, event) => {
      if (topic === 'work-board' || topic === 'revision' || topic === 'hello' ||
        (topic === 'live' && endpoint === 'board-runs') ||
        (topic === 'work-board-discussion' && event?.id === id)) plan()
    })
    const poll = endpoint === 'board-runs' ? setInterval(plan, 2500) : null
    return () => {
      disposed = true
      refreshRef.current = null
      clearTimeout(timer)
      clearInterval(poll)
      off?.()
    }
  }, [active, call, endpoint, id, key, online, subscribe])
  return {
    data: state.key === key ? state.data : null,
    error: state.key === key ? state.error : '',
    refresh: () => refreshRef.current?.(),
  }
}

export function useBoardLookup(call, search, enabled) {
  const [result, setResult] = useState({ search: '', choices: [] })
  useEffect(() => {
    const value = search.trim()
    if (!enabled || !value) return
    let open = true
    const timer = setTimeout(async () => {
      try {
        const views = await Promise.all(['all', 'history'].map(tab => call('board-view', { tab, search: value, limit: 6 })))
        if (open) setResult({ search, choices: views.flatMap(view => view.columns.flatMap(col => col.items)) })
      } catch { if (open) setResult({ search, choices: [] }) }
    }, 180)
    return () => { open = false; clearTimeout(timer) }
  }, [call, search, enabled])
  return result.search === search ? result.choices : []
}

// A stale review can be reopened against the new evidence without losing the reviewer's draft.
export function currentReview(form, item) {
  if (
    !form?.base ||
    !item ||
    form.base.id !== item.id ||
    form.base.version === item.version ||
    !['approve', 'reject'].includes(form.op) ||
    !item.actions.includes(form.op)
  )
    return null
  const child = form.child && item.children.find((c) => c.id === form.child.id && c.status === 'reported')
  if (form.child && !child) return null
  return { ...form, base: item, child }
}

export function activityByAttempt(events) {
  const groups = new Map()
  for (const event of events) {
    const attempt = event.attempt || 0
    if (!groups.has(attempt)) groups.set(attempt, { attempt, events: [] })
    groups.get(attempt).events.push(event)
  }
  return [...groups.values()]
}

export function anchoredItems(items, messageId, turnId) {
  if (messageId != null) {
    const key = String(messageId)
    const seq = /^(?:[a-z]+:)?(\d+)$/i.exec(key)?.[1]
    return items.filter((i) => (i.id != null && String(i.id) === key) || (seq != null && String(i.seq) === seq))
  }
  return turnId == null ? [] : items.filter((i) => i.turn === turnId)
}

export function useWorkBoard({ call, subscribe, online = true, identity, filters, selected }) {
  const [view, setView] = useState(null),
    [item, setItem] = useState(null),
    [error, setError] = useState(''),
    [writeError, setWriteError] = useState('')
  const [reachable, setReachable] = useState(false)
  const [accessGone, setAccessGone] = useState(false)
  const cached = useRef(null)
  const [busy, setBusy] = useState(false),
    [refreshAt, setRefreshAt] = useState(null)
  const generation = useRef(0),
    read = useRef(0),
    writing = useRef(false),
    pending = useRef(null)
  const filterKey = JSON.stringify(filters)
  const refresh = useCallback(async () => {
    const stamp = ++read.current,
      gen = generation.current
    if (!online) return
    try {
      const [v, detail] = await Promise.all([
        call('board-view', JSON.parse(filterKey)),
        selected
          ? call('board-item', typeof selected === 'string' ? { id: selected } : selected).then(
              (value) => ({ value }),
              (cause) => ({ cause }),
            )
          : null,
      ])
      if (gen !== generation.current || stamp !== read.current) return
      // Keep loaded pages while their host revision and authorization filters match.
      const signature = JSON.stringify([
        filterKey,
        v.revision,
        v.counts,
        v.bots,
        v.rooms,
        v.columns.map((c) => c.items.map((i) => i.id)),
      ])
      if (cached.current !== signature) {
        setView(v)
        cached.current = signature
      }
      if (detail?.cause) {
        const gone =
          /无法访问|不存在|access|refused/i.test(detail.cause.message) || detail.cause.code === 'bot/not-found'
        if (gone) setItem(null)
        setAccessGone(gone)
        setError(detail.cause.message || String(detail.cause))
      } else {
        setAccessGone(false)
        setItem((old) =>
          old &&
          old.id === detail?.value?.id &&
          old.version === detail.value.version &&
          !detail.value.readOnly &&
          !old.readOnly
            ? { ...detail.value, events: old.events, eventNext: old.eventNext }
            : (detail?.value ?? null),
        )
        setError('')
      }
      setReachable(true)
      setRefreshAt(Date.now())
    } catch (e) {
      if (gen !== generation.current || stamp !== read.current) return
      if (/无法访问|不存在|access|refused/i.test(String(e.message))) {
        setView(null)
        setItem(null)
        cached.current = null
      }
      setReachable(false)
      setError(e.message || String(e))
    }
  }, [call, filterKey, selected, online, identity])
  useEffect(() => {
    setView(null)
    setItem(null)
    setRefreshAt(null)
    setReachable(false)
    pending.current = null
    cached.current = null
  }, [identity])
  useEffect(() => {
    setItem(null)
    setWriteError('')
  }, [selected])
  useEffect(() => {
    generation.current++
    let timer
    const soon = () => {
      clearTimeout(timer)
      timer = setTimeout(refresh, 75)
    }
    void refresh()
    const off =
      online &&
      subscribe?.((event) => {
        if (['work-board', 'revision', 'hello', 'live'].includes(event)) soon()
      })
    const poll = online ? setInterval(refresh, 12000) : null
    return () => {
      generation.current++
      clearTimeout(timer)
      clearInterval(poll)
      if (typeof off === 'function') off()
    }
  }, [refresh, subscribe, online])
  async function more(column) {
    if (!column.next) return
    const gen = generation.current,
      stamp = read.current
    try {
      const result = await call('board-view', {
        ...filters,
        phase: column.phase,
        after: { [column.phase]: column.next },
      })
      if (gen !== generation.current || stamp !== read.current) return
      const next = result.columns[0]
      setView(
        (v) =>
          v && {
            ...v,
            columns: v.columns.map((c) =>
              c.phase === next.phase
                ? {
                    ...next,
                    items: [...new Map([...c.items, ...next.items].map((i) => [i.id, i])).values()],
                  }
                : c,
            ),
          },
      )
    } catch (e) {
      if (gen === generation.current) setError(e.message || String(e))
    }
  }
  async function earlier() {
    if (!item?.eventNext) return
    const gen = generation.current
    try {
      const page = await call('board-item', { id: item.id, before: item.eventNext })
      if (gen === generation.current)
        setItem((old) =>
          old?.id === page.id && old.version === page.version && old.eventNext === item.eventNext
            ? { ...old, events: [...page.events, ...old.events], eventNext: page.eventNext }
            : old,
        )
    } catch (e) {
      if (gen === generation.current) {
        await refresh()
        setError(e.message || String(e))
      }
    }
  }
  async function act(input, newId) {
    if (writing.current || !online) return null
    const json = JSON.stringify(input),
      gen = generation.current
    const request = pending.current?.json === json ? pending.current : { json, id: newId() }
    pending.current = request
    writing.current = true
    setBusy(true)
    setWriteError('')
    try {
      const result = await call('board-action', { ...input, requestId: request.id })
      if (gen !== generation.current) return null
      pending.current = null
      await refresh()
      return result
    } catch (e) {
      if (gen === generation.current) {
        await refresh()
        setWriteError(e.message || String(e))
      }
      return null
    } finally {
      writing.current = false
      setBusy(false)
    }
  }
  return {
    view,
    item,
    error: writeError || error,
    busy,
    reachable,
    accessGone,
    refreshAt,
    refresh,
    more,
    earlier,
    act,
  }
}
