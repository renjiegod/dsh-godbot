// Claude Code runs shells, Monitors and subagents in the background, inside its own
// process, so they end with it: a process closed while one runs kills it, and the
// next process only reports that it did not finish. After each change to them (one
// starts, ends or is killed, or a foreground one moves to the background) the CLI
// sends `system/background_tasks_changed` with every one still live, which replaces
// what it said before. A new process has none until it says otherwise. Two kinds do
// not need the process: an `off_host` task works outside it, and an `ambient` one
// (the CLI's own housekeeping, a live-update watcher) is not activity.

// The tasks of a `background_tasks_changed` that need the CLI's process to stay up.
export function tasksNeedingProcess(tasks) {
  if (!Array.isArray(tasks)) return []
  return tasks.filter(task => task != null && task.off_host !== true && task.ambient !== true)
}

// The kinds the chat names, by the CLI's task_type. A Monitor is a `local_bash` task on
// the wire; the Monitor call that started it tells it apart.
const KINDS = {
  local_bash: 'shell', local_agent: 'agent', local_workflow: 'workflow', mcp_task: 'mcp',
  remote_agent: 'remote', in_process_teammate: 'teammate', monitor_mcp: 'monitor', monitor_ws: 'monitor',
}
const TITLE_MAX = 200
const COMMAND_MAX = 4_000
// Tool calls a later task_started can still name: a task starts within the call that
// asked for it, so the newest calls are enough.
const CALLS_KEPT = 64
const STARTS_KEPT = 64

const clip = (text, max) => {
  if (typeof text !== 'string') return undefined
  const value = text.trim()
  if (value === '') return undefined
  return value.length > max ? `${value.slice(0, max - 1)}…` : value
}
const remember = (map, key, value, limit) => {
  map.delete(key)
  map.set(key, value)
  while (map.size > limit) map.delete(map.keys().next().value)
}

// What the host can tell about each background task a Claude Code process runs, for
// the chat's list of them: the task's entry in `background_tasks_changed`, the
// `task_started` that names the tool call it came from, and that call's input (the
// command of a Bash or Monitor call). `live` is the set that needs the process, which
// keeps the part working (adapter.backgroundWork). The CLI sends a task's level entry
// before its task_started, and a foreground task moved to the background has had its
// task_started long before, so the two are joined when the list is read.
export class ClaudeTaskBook {
  constructor(now = Date.now) {
    this.now = now
    this.live = []
    this.calls = new Map() // tool_use_id -> { name, input }
    this.starts = new Map() // task_id -> what its task_started said
    this.since = new Map() // task_id -> when the host first saw it
  }

  // A tool call of the model's, which a background task's task_started may name.
  noteCall(block) {
    if (block?.type !== 'tool_use' || typeof block.id !== 'string' || block.id === '') return
    remember(this.calls, block.id, { name: typeof block.name === 'string' ? block.name : undefined, input: block.input }, CALLS_KEPT)
  }

  // A system event of the CLI's. True when the live set changed.
  observe(event) {
    if (event?.type !== 'system') return false
    const id = typeof event.task_id === 'string' && event.task_id !== '' ? event.task_id : undefined
    if (event.subtype === 'task_started' && id !== undefined) {
      remember(this.starts, id, {
        toolUseId: typeof event.tool_use_id === 'string' ? event.tool_use_id : undefined,
        description: event.description,
        agent: event.subagent_type ?? event.workflow_name,
      }, STARTS_KEPT)
      if (!this.since.has(id)) remember(this.since, id, this.now(), STARTS_KEPT)
      return false
    }
    if (event.subtype === 'task_updated' && id !== undefined && typeof event.patch?.description === 'string') {
      const start = this.starts.get(id)
      if (start !== undefined) start.description = event.patch.description
      return false
    }
    if (event.subtype !== 'background_tasks_changed') return false
    const before = new Set(this.live.map(task => task.task_id))
    this.live = tasksNeedingProcess(event.tasks)
    const now = new Set(this.live.map(task => task.task_id))
    for (const task of this.live) if (!this.since.has(task.task_id)) remember(this.since, task.task_id, this.now(), STARTS_KEPT)
    // A task that left the set has ended; its id is not used again.
    for (const ended of before) {
      if (now.has(ended)) continue
      this.starts.delete(ended)
      this.since.delete(ended)
    }
    return true
  }

  // The live tasks, oldest first, as the chat lists them: `kind` (shell, monitor, agent,
  // workflow, mcp, remote, teammate, task), the task's own title, the command of the call
  // that started it, the subagent type or workflow name, and when it began. `output`:
  // the CLI reads the end of its output (get_task_output reads shells and Monitors).
  view() {
    return this.live.map((task) => {
      const start = this.starts.get(task.task_id)
      const call = this.calls.get(start?.toolUseId ?? task.tool_use_id)
      const input = call?.input !== null && typeof call?.input === 'object' ? call.input : {}
      const command = ['Bash', 'Monitor'].includes(call?.name) ? clip(input.command, COMMAND_MAX) : undefined
      const agent = clip(task.subagent_type ?? start?.agent ?? input.subagent_type, TITLE_MAX)
      return {
        id: String(task.task_id),
        kind: call?.name === 'Monitor' ? 'monitor' : KINDS[task.task_type] ?? 'task',
        title: clip(start?.description, TITLE_MAX) ?? clip(task.description, TITLE_MAX) ?? clip(input.description, TITLE_MAX) ?? '',
        ...(command === undefined ? {} : { command }),
        ...(agent === undefined ? {} : { agent }),
        since: this.since.get(task.task_id) ?? this.now(),
        ...(task.task_type === 'local_bash' ? { output: true } : {}),
      }
    }).sort((a, b) => a.since - b.since)
  }
}

// What a command printed, as plain text: the CLI hands the bytes over as written,
// colours and cursor moves included. A line a progress bar redrew with carriage
// returns keeps what it last showed.
export function plainTaskOutput(text) {
  if (typeof text !== 'string' || text === '') return ''
  return text
    // eslint-disable-next-line no-control-regex
    .replace(/\u001b\][^\u0007\u001b]*(?:\u0007|\u001b\\)|\u001b\[[0-?]*[ -/]*[@-~]|\u001b[@-Z\\-_]/gu, '')
    .replace(/\r\n/gu, '\n')
    .split('\n')
    .map(line => line.includes('\r') ? line.split('\r').filter(part => part !== '').at(-1) ?? '' : line)
    .join('\n')
    // eslint-disable-next-line no-control-regex
    .replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/gu, '')
}

// A background task's output and its stop go to the process through the CLI's control
// requests, so they reach a CLI wherever it runs (a sandbox guest too). `control` is the
// session's own (ClaudeControlSession), or the one Godbot attached to it.
export async function readTaskOutput(control, taskId) {
  const reply = await control.control({ subtype: 'get_task_output', task_id: String(taskId) })
  const output = typeof reply?.output === 'string' ? reply.output : ''
  // `shownBytes` and `totalBytes` count what the command wrote, before it is made plain.
  const shownBytes = Buffer.byteLength(output)
  return {
    output: plainTaskOutput(output),
    shownBytes,
    totalBytes: Number.isSafeInteger(reply?.total_bytes) ? reply.total_bytes : shownBytes,
    truncated: reply?.truncated === true,
  }
}

export async function stopBackgroundTask(control, taskId) {
  await control.control({ subtype: 'stop_task', task_id: String(taskId) })
  return true
}
