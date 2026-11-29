import { createElement as h, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { GodbotModal } from './modal.js'
import { writeText } from './team-ui/copy-id.js'
import { t } from './team-ui/i18n.js'
import { elapsedLabel } from './team-ui/text.js'
import { backgroundKindLabel, backgroundTaskTitle, backgroundTasks, outputSize } from '../team/background-tasks.js'

// The background work of one chat part, task by task (the host's `work.background`):
// what each task is, the command that started it, how long it has run, the end of its
// output while it runs, and its stop. The chat's status line opens it
// (activity-row.js); the phone shows the same list in a sheet.

// The output is read again while its section is open; the CLI keeps its last 8 KiB.
const OUTPUT_POLL_MS = 2000
const COPIED_MS = 1600
// A view this close to the end of the output follows what the command prints.
const STICK_PX = 24

export const backgroundTasksStyle = `
.gb-background { display: grid; gap: 12px; min-width: 0; color: var(--bt-ink); font-size: 13px; line-height: 1.5; }
.gb-background-note { margin: 0; color: var(--bt-ink-2); font-size: 12px; }
.gb-background-list { display: grid; gap: 10px; margin: 0; padding: 0; list-style: none; }
.gb-background-task { display: grid; gap: 8px; min-width: 0; padding: 10px 12px; border: 1px solid var(--bt-line); border-radius: 8px; }
.gb-background-head { display: flex; align-items: baseline; flex-wrap: wrap; gap: 4px 8px; min-width: 0; }
.gb-background-kind { flex: none; padding: 0 6px; border-radius: 4px; background: var(--bt-hover); color: var(--bt-ink-2); font-size: 12px; line-height: 20px; }
.gb-background-title { flex: 1 1 12rem; min-width: 0; font-weight: 600; overflow-wrap: anywhere; }
.gb-background-agent { flex: none; color: var(--bt-ink-2); font-size: 12px; }
.gb-background-clock { flex: none; margin-inline-start: auto; color: var(--bt-ink-2); font-size: 12px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.gb-background-section { display: grid; gap: 4px; min-width: 0; }
.gb-background-section > header { display: flex; align-items: center; justify-content: space-between; gap: 8px; min-height: 26px; }
.gb-background-section h4, .gb-background-output > summary { margin: 0; color: var(--bt-ink-2); font-size: 12px; font-weight: 600; }
.gb-background-output { min-width: 0; }
.gb-background-output > summary { cursor: pointer; padding: 2px 0; }
.gb-background-output > summary:focus-visible, .gb-background-action:focus-visible { outline: 2px solid var(--bt-accent); outline-offset: 1px; }
.gb-background-output > .gb-execution-code { margin-top: 4px; max-height: 18rem; }
.gb-background-action { min-height: 26px; padding: 2px 8px; border: 0; border-radius: 5px; background: transparent; color: var(--bt-accent); font: inherit; font-size: 12px; cursor: pointer; }
.gb-background-action:hover:not(:disabled) { background: var(--bt-hover); }
.gb-background-action:disabled { color: var(--bt-ink-3); cursor: default; }
.gb-background-action[data-danger] { color: var(--bt-danger); }
.gb-background-stop { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 8px; }
.gb-background-stop > p { flex: 1 1 14rem; margin: 0; color: var(--bt-ink-2); font-size: 12px; }
.gb-background-error { margin: 0; color: var(--bt-danger); font-size: 12px; overflow-wrap: anywhere; }
`

// A running task's clock, moving every second.
function RunningFor({ since }) {
  const [now, setNow] = useState(Date.now)
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [])
  if (!Number.isFinite(since)) return null
  return h('span', { className: 'gb-background-clock', title: new Date(since).toLocaleString() },
    t('Running for {time}', { time: elapsedLabel(Math.max(1000, now - since)) }))
}

function CopyButton({ text, label }) {
  const [copied, setCopied] = useState(false)
  useEffect(() => {
    if (!copied) return undefined
    const timer = setTimeout(() => setCopied(false), COPIED_MS)
    return () => clearTimeout(timer)
  }, [copied])
  return h('button', { type: 'button', className: 'gb-background-action', onClick: () => { writeText(text).then(() => setCopied(true), () => {}) } },
    copied ? t('Copied') : label)
}

// The end of a task's output, read while its section is open. The view follows the
// newest lines unless the user scrolled up to read earlier ones.
function TaskOutput({ actions, sessionId, task, open: initiallyOpen }) {
  const [open, setOpen] = useState(initiallyOpen)
  const [reading, setReading] = useState({})
  const [retry, setRetry] = useState(0)
  const view = useRef(null)
  const stick = useRef(true)
  useEffect(() => {
    if (!open) return undefined
    let timer = 0
    const controller = new AbortController()
    const read = async () => {
      try {
        const answer = await actions.backgroundOutput(sessionId, task.id, controller.signal)
        setReading({ answer })
      } catch (error) {
        if (controller.signal.aborted) return
        setReading(previous => ({ answer: previous.answer, failed: error?.message || t('Could not read the output') }))
        return
      }
      if (!controller.signal.aborted) timer = setTimeout(read, OUTPUT_POLL_MS)
    }
    read()
    return () => { controller.abort(); clearTimeout(timer) }
  }, [open, sessionId, task.id, retry])
  useLayoutEffect(() => {
    const element = view.current
    if (element && stick.current) element.scrollTop = element.scrollHeight
  }, [reading.answer?.output])
  const answer = reading.answer
  return h('details', { className: 'gb-background-output', open, onToggle: event => setOpen(event.currentTarget.open) },
    h('summary', null, t('Recent output')),
    open && (answer === undefined && !reading.failed
      ? h('p', { className: 'gb-background-note', role: 'status' }, t('Loading…'))
      : h('div', { className: 'gb-background-section' },
        answer !== undefined && h('pre', {
          ref: view, className: 'gb-execution-code', tabIndex: 0, 'data-gb-background-output': task.id,
          onScroll: (event) => {
            const element = event.currentTarget
            stick.current = element.scrollHeight - element.scrollTop - element.clientHeight < STICK_PX
          },
        }, answer.output === '' ? t('No output yet') : answer.output),
        answer?.truncated && h('p', { className: 'gb-background-note' },
          t('Showing the last {size} of {total}', { size: outputSize(answer.shownBytes), total: outputSize(answer.totalBytes) })),
        reading.failed && h('p', { className: 'gb-background-error', role: 'alert' }, reading.failed, ' ',
          h('button', { type: 'button', className: 'gb-background-action', onClick: () => setRetry(value => value + 1) }, t('Retry'))))))
}

// A task's stop asks once more first: the Bot hears that its command was stopped.
function StopTask({ actions, sessionId, task }) {
  const [phase, setPhase] = useState('idle')
  const [error, setError] = useState('')
  const stop = async () => {
    setPhase('stopping')
    setError('')
    try {
      await actions.stopBackgroundTask(sessionId, task.id)
      // The task leaves the list with the team read that follows the stop.
    } catch (failure) {
      setError(failure?.message || t('Could not stop the task'))
      setPhase('idle')
    }
  }
  return h('div', { className: 'gb-background-stop' },
    phase === 'confirm' && h('p', null, t('Stopping ends the command. The Bot is told and may reply.')),
    phase === 'idle' && h('button', { type: 'button', className: 'gb-background-action', 'data-danger': '', 'data-gb-background-stop': task.id, onClick: () => setPhase('confirm') }, t('Stop task')),
    phase === 'confirm' && h('button', { type: 'button', className: 'gb-background-action', 'data-danger': '', 'data-gb-background-confirm': task.id, onClick: stop }, t('Confirm stop')),
    phase === 'confirm' && h('button', { type: 'button', className: 'gb-background-action', onClick: () => setPhase('idle') }, t('Cancel')),
    phase === 'stopping' && h('button', { type: 'button', className: 'gb-background-action', disabled: true }, t('Stopping…')),
    error && h('p', { className: 'gb-background-error', role: 'alert' }, error))
}

function TaskCard({ actions, sessionId, task, outputOpen, readOnly }) {
  const kind = backgroundKindLabel(task.kind, t)
  const title = backgroundTaskTitle(task, t)
  return h('li', { className: 'gb-background-task', 'data-kind': task.kind, 'data-gb-background-task': task.id },
    h('div', { className: 'gb-background-head' },
      h('span', { className: 'gb-background-kind' }, kind),
      h('span', { className: 'gb-background-title' }, title),
      task.agent && h('span', { className: 'gb-background-agent' }, task.agent),
      h(RunningFor, { since: task.since })),
    task.command && h('section', { className: 'gb-background-section' },
      h('header', null, h('h4', null, t('Command')), h(CopyButton, { text: task.command, label: t('Copy command') })),
      h('pre', { className: 'gb-execution-code', tabIndex: 0, 'data-gb-background-command': task.id }, task.command)),
    task.output && h(TaskOutput, { actions, sessionId, task, open: outputOpen }),
    task.stop && !readOnly && h(StopTask, { key: task.id, actions, sessionId, task }))
}

export function BackgroundTasksDialog({ sessionId, useWork, readOnly, actions }) {
  const key = useWork(work => JSON.stringify(work.background?.[sessionId] ?? []))
  const tasks = useMemo(() => backgroundTasks({ background: { [sessionId]: JSON.parse(key) } }, sessionId), [key, sessionId])
  // One task opens its output at once; with several, each opens on its own.
  const single = tasks.length === 1
  return h(GodbotModal, { title: t('Background tasks'), close: actions.closeBackgroundTasks, closeLabel: t('Close'), wide: true },
    h('div', { className: 'gb-background', 'data-gb-background-tasks': sessionId },
      h('p', { className: 'gb-background-note', role: 'status' }, tasks.length === 0 ? t('All background tasks have ended') : t('Replies when done')),
      tasks.length > 0 && h('ul', { className: 'gb-background-list' },
        tasks.map(task => h(TaskCard, { key: task.id, actions, sessionId, task, outputOpen: single, readOnly })))))
}
