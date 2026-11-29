// The background work of a chat part, as both clients show it. The host lists it per
// part in `work.background` (channel.js): each task with an `id`, a `kind`, a `title`,
// when it began (`since`), and where it has them the `command` that started it, the
// subagent type or workflow name (`agent`), and whether the host reads its output
// (`output`) and stops it (`stop`). The phone shares this file (godbot-app
// scripts/sync-godbot.mjs), so both name and summarize it the same way.

const KIND_LABELS = {
  shell: 'Shell command',
  monitor: 'Monitor',
  agent: 'Subagent',
  workflow: 'Workflow',
  mcp: 'MCP task',
  remote: 'Cloud session',
  teammate: 'Teammate',
  task: 'Background task',
}

const text = value => (typeof value === 'string' ? value.trim() : '')

// The tasks of one part, oldest first. A host that predates the list sends none; an
// entry without an id is left out.
export function backgroundTasks(work, sessionId) {
  const list = sessionId === undefined ? undefined : work?.background?.[sessionId]
  if (!Array.isArray(list)) return []
  return list
    .filter(task => task !== null && typeof task === 'object' && text(task.id) !== '')
    .map(task => ({ ...task, since: Number.isFinite(task.since) ? task.since : undefined }))
    .sort((a, b) => (a.since ?? 0) - (b.since ?? 0))
}

// What kind of work a task is, in the interface language.
export const backgroundKindLabel = (kind, t) => t(KIND_LABELS[kind] ?? KIND_LABELS.task)

// A task's name: its own title, else its kind.
export const backgroundTaskTitle = (task, t) => text(task?.title) || backgroundKindLabel(task?.kind, t)

// What the chat's status line says beside "Working in the background": the one task's
// kind and name, or how many tasks run.
export function backgroundSummary(tasks, t) {
  if (!Array.isArray(tasks) || tasks.length === 0) return ''
  if (tasks.length > 1) return t('{count} background tasks', { count: tasks.length })
  const [task] = tasks
  const kind = backgroundKindLabel(task.kind, t)
  const title = text(task.title)
  return title === '' || title === kind ? kind : `${kind} · ${title}`
}

// The size of an output in the units the details show.
export function outputSize(bytes) {
  if (!Number.isFinite(bytes) || bytes < 0) return ''
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${Math.round(bytes / 102.4) / 10} KB`
  return `${Math.round(bytes / (1024 * 102.4)) / 10} MB`
}
