// A fake Claude Code that reports each written message the way Claude Code 2.1.330
// does (command_lifecycle queued/started/completed) and also runs turns nobody sent
// it, in the order the real CLI emits them:
// - resuming a session id that starts with "orphan-": before the first prompt runs,
//   a task-notification turn for the task the previous process left running, which
//   ends at once with a result of its own (num_turns 0, origin task-notification);
// - "BACKGROUND": the reply starts a background task, which ends a moment later (or
//   after "BACKGROUND <ms>") and wakes the model into a turn of its own
//   ("BACKGROUND SLOW": that turn streams slowly);
// - "TASK <ms>": the reply starts a background task reported the way Claude Code does
//   (the Bash call with run_in_background, background_tasks_changed with every live
//   task, task_started naming that call, its tool_result, then task_updated and
//   task_notification) that ends <ms> later and wakes the model; without <ms> it never
//   ends (`sleep infinity`). It prints a line every 200 ms, which get_task_output reads;
//   stop_task kills it and wakes the model the same way. "MONITOR <ms>" starts one from
//   a Monitor call. "AMBIENT" and "OFF_HOST" start one the CLI marks so, which never
//   ends either;
// - "MERGE": a foreground tool runs until a second message arrives, which joins the
//   running turn (its completed comes before the turn's result);
// - "STREAM": the reply streams slowly; a message sent meanwhile cannot join it and
//   runs as the next turn.
// Any other message is answered with "reply: <its last line>".
import { randomUUID } from 'node:crypto'
import { appendFile, readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'

const resumeAt = process.argv.indexOf('--resume')
const sessionId = resumeAt === -1 ? randomUUID() : process.argv[resumeAt + 1]
let orphan = sessionId.startsWith('orphan-')
const send = message => process.stdout.write(`${JSON.stringify({ ...message, session_id: sessionId })}\n`)
const lifecycle = (uuid, state) => send({ type: 'command_lifecycle', command_uuid: uuid, state, uuid: randomUUID() })
const init = () => send({ type: 'system', subtype: 'init', model: 'claude-fixture' })
const requesting = uuids => send({ type: 'system', subtype: 'status', status: 'requesting', uuid: randomUUID(), ...(uuids ? { user_message_uuids: uuids } : {}) })
const result = (extra = {}) => send({ type: 'result', subtype: 'success', is_error: false, num_turns: 1, result: '', usage: { input_tokens: 3, output_tokens: 2 }, ...extra })
const notification = summary => send({ type: 'system', subtype: 'task_notification', task_id: 'task-1', status: 'completed', summary, uuid: randomUUID() })

async function say(text, pause = 0) {
  const id = `msg_${randomUUID()}`
  send({ type: 'stream_event', event: { type: 'message_start', message: { id } } })
  for (const piece of text.match(/[\s\S]{1,6}/gu)) {
    send({ type: 'stream_event', event: { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: piece } } })
    if (pause) await delay(pause)
  }
  send({ type: 'assistant', message: { id, content: [{ type: 'text', text }] } })
}

const queue = [] // messages written to stdin, waiting for a turn
const wakeups = [] // turns the CLI starts by itself
const tasks = new Map() // task_id -> its background_tasks_changed entry
const outputs = new Map() // task_id -> what its command printed, kept after it ends
const timers = new Map() // task_id -> its timers
let working = false
let arrived

const tasksChanged = () => send({ type: 'system', subtype: 'background_tasks_changed', tasks: [...tasks.values()], uuid: randomUUID() })

function startTask({ command, tool: toolName = 'Bash', ...entry }, ms) {
  const id = `b${randomUUID().slice(0, 8)}`
  // The model's call comes first; the task joins the set before its task_started, which
  // names that call, and the call's result follows.
  const tool = command === undefined ? undefined : `toolu_${randomUUID()}`
  if (tool !== undefined) send({ type: 'assistant', message: { id: `msg_${randomUUID()}`, content: [{ type: 'tool_use', id: tool, name: toolName,
    input: { command, description: entry.description, ...(toolName === 'Bash' ? { run_in_background: true } : {}) } }] } })
  tasks.set(id, { task_id: id, ...entry })
  tasksChanged()
  send({ type: 'system', subtype: 'task_started', task_id: id, ...(tool === undefined ? {} : { tool_use_id: tool }), description: entry.description, task_type: entry.task_type, is_backgrounded: true, uuid: randomUUID() })
  if (tool !== undefined) send({ type: 'user', message: { content: [{ type: 'tool_result', tool_use_id: tool, content: `Command running in background with ID: ${id}.` }] } })
  if (entry.task_type === 'local_bash') {
    let line = 0
    outputs.set(id, '')
    const print = setInterval(() => outputs.set(id, `${outputs.get(id)}\u001b[32mline ${++line}\u001b[0m\n`), 200)
    timers.set(id, [print])
  }
  if (ms === undefined) return
  timers.set(id, [...(timers.get(id) ?? []), setTimeout(() => endTask(id, 'completed'), ms)])
}

// A task leaves the set after its task_updated and task_notification, and the model
// wakes into a turn of its own.
function endTask(id, status) {
  const entry = tasks.get(id)
  if (entry === undefined) return
  for (const timer of timers.get(id) ?? []) clearTimeout(timer)
  timers.delete(id)
  if (status === 'killed') outputs.set(id, `${outputs.get(id) ?? ''}\n[killed]\n`)
  send({ type: 'system', subtype: 'task_updated', task_id: id, patch: { status, end_time: Date.now() }, uuid: randomUUID() })
  send({ type: 'system', subtype: 'task_notification', task_id: id, status: status === 'killed' ? 'stopped' : status, summary: `${entry.description} finished`, uuid: randomUUID() })
  tasks.delete(id)
  tasksChanged()
  wakeups.push({ text: status === 'killed' ? 'autonomous: the background task was stopped' : 'autonomous: the background task finished', notified: true })
  void pump()
}

// The CLI's control requests: the end of a task's output, a task's stop; anything else
// is acknowledged.
function control(message) {
  const request = message.request ?? {}
  const answer = response => send({ type: 'control_response', response: { subtype: 'success', request_id: message.request_id, response } })
  const refuse = error => send({ type: 'control_response', response: { subtype: 'error', request_id: message.request_id, error } })
  if (request.subtype === 'get_task_output') {
    const output = outputs.get(request.task_id)
    if (output === undefined) return refuse('get_task_output: no shell or Monitor task with that task_id in this session')
    const tail = output.slice(-8192)
    return answer({ output: tail, total_bytes: Buffer.byteLength(output), truncated: tail.length < output.length })
  }
  if (request.subtype === 'stop_task') {
    if (!tasks.has(request.task_id)) return refuse('stop_task: no running task with that task_id')
    endTask(request.task_id, 'killed')
    return answer({})
  }
  answer({})
}

function restartTool(command) {
  const tool = 'toolu_' + randomUUID()
  send({ type: 'assistant', message: { id: 'msg_' + randomUUID(), stop_reason: 'tool_use', content: [
    { type: 'tool_use', id: tool, name: 'Bash', input: { command } },
  ] } })
  send({ type: 'user', message: { content: [
    { type: 'tool_result', tool_use_id: tool, is_error: false, content: 'Fixture completed the check.' },
  ] } })
}

async function updateRestartFixture(text) {
  const dir = process.env.GODBOT_E2E_RESTART_DIR
  if (!dir) return false
  if (text.includes('DeepSeek Harness restarted while you were working on this')) {
    const backgroundLog = join(dir, 'restart-background.jsonl')
    const background = (await readFile(backgroundLog, 'utf8')).trim().split('\n').filter(Boolean).map(line => JSON.parse(line))
    if (background.some(row => row.sessionId === sessionId && row.event === 'started')) {
      await appendFile(backgroundLog, JSON.stringify({ sessionId, event: 'continued' }) + '\n')
      await say('Resumed work from the background task.')
      return true
    }
    const entries = (await readFile(join(dir, 'answered.jsonl'), 'utf8')).trim().split('\n').map(line => JSON.parse(line))
    const original = entries.find(row => row.sessionId === sessionId)
    await appendFile(join(dir, 'continued.jsonl'), JSON.stringify({ sessionId }) + '\n')
    await say(original?.selected === 'Proceed' ? 'Resumed the selected work without repeating its tool.' : 'The original answer or native session was missing.')
    return true
  }
  if (text.includes('answer_to_pending_question') && text.includes('Restart fixture choice')) {
    const selected = /"selected"\s*:\s*\["Proceed"\]/u.test(text) ? 'Proceed' : null
    await appendFile(join(dir, 'answered.jsonl'), JSON.stringify({ sessionId, selected }) + '\n')
    restartTool('fixture-check-before-restart')
    await delay(60_000)
    return true
  }
  if (text.includes('UPDATE-RESTART-BACKGROUND')) {
    await say('started a background task')
    setTimeout(() => {
      wakeups.push({ text: 'Checking the finished background task.', holdForRestart: true })
      void pump()
    }, 300)
    return true
  }
  if (!text.includes('UPDATE-RESTART-ASK')) return false
  const config = JSON.parse(process.argv[process.argv.indexOf('--mcp-config') + 1])
  const { rpc } = await import('../../e2e/fixtures/ticket-client.mjs')
  const asked = await rpc(config.mcpServers.godbot, 'tools/call', {
    name: 'ask_user', arguments: { question: 'Restart fixture choice', options: [{ label: 'Proceed' }, { label: 'Stop' }] },
  })
  if (asked.isError) throw new Error('The restart fixture could not open its question card')
  await say('Choose an option to continue.')
  return true
}

async function turnFor({ uuid, text }) {
  lifecycle(uuid, 'started')
  init()
  requesting([uuid])
  if (await updateRestartFixture(text)) {
    result({ stop_reason: 'end_turn' })
    lifecycle(uuid, 'completed')
    return
  }
  const last = text.trim().split('\n').at(-1)
  const outcome = Array.from(text.matchAll(/\b(OUTCOME-(?:QUIET|LATE|FAILED|RECOVERED|HOLD))\b/gu)).at(-1)?.[1]
  if (outcome !== undefined) {
    const tool = 'toolu_' + randomUUID()
    await say('Started the fixture command.')
    send({ type: 'assistant', message: { id: 'msg_' + randomUUID(), stop_reason: 'tool_use', content: [
      { type: 'tool_use', id: tool, name: 'Bash', input: { command: 'fixture-private-command', timeout: 900000 } },
    ] } })
    const failed = outcome !== 'OUTCOME-QUIET'
    if (outcome === 'OUTCOME-LATE') result({ stop_reason: 'tool_use' })
    await delay(outcome === 'OUTCOME-HOLD' ? 8000 : 300)
    send({ type: 'user', message: { content: [
      { type: 'tool_result', tool_use_id: tool, is_error: failed, content: failed ? 'Exit code 137\nfixture-private-output' : 'finished' },
    ] } })
    if (outcome === 'OUTCOME-QUIET') await say('The quiet command finished.')
    if (outcome === 'OUTCOME-RECOVERED') await say('Claude handled the tool failure.')
    if (outcome !== 'OUTCOME-LATE') result({ stop_reason: failed && outcome !== 'OUTCOME-RECOVERED' ? 'tool_use' : 'end_turn' })
    lifecycle(uuid, 'completed')
    return
  }
  const task = /\bTASK(?: (\d+))?/u.exec(text)
  const monitor = /\bMONITOR(?: (\d+))?/u.exec(text)
  if (task !== null || monitor !== null || text.includes('AMBIENT') || text.includes('OFF_HOST')) {
    if (task !== null) startTask({ task_type: 'local_bash', description: 'Run the e2e suite', command: 'npm run test:e2e' }, task[1] === undefined ? undefined : Number(task[1]))
    if (monitor !== null) startTask({ task_type: 'local_bash', description: 'Watch the release train', command: 'gh run watch 42 --exit-status', tool: 'Monitor' }, monitor[1] === undefined ? undefined : Number(monitor[1]))
    if (text.includes('AMBIENT')) startTask({ task_type: 'monitor_ws', description: 'Watch the pull request', ambient: true })
    if (text.includes('OFF_HOST')) startTask({ task_type: 'mcp_task', description: 'Poll a remote job', off_host: true, tool_use_id: `toolu_${randomUUID()}` })
    await say('started a background task')
    result()
    lifecycle(uuid, 'completed')
    return
  }
  if (text.includes('BACKGROUND')) {
    await say('started a background task')
    result()
    lifecycle(uuid, 'completed')
    setTimeout(() => {
      wakeups.push({ text: 'autonomous: the background task finished', pause: text.includes('SLOW') ? 40 : 0 })
      void pump()
    }, Number(/BACKGROUND (\d+)/u.exec(text)?.[1] ?? 30))
    return
  }
  if (text.includes('MERGE')) {
    const tool = `toolu_${randomUUID()}`
    send({ type: 'assistant', message: { id: `msg_${randomUUID()}`, content: [{ type: 'tool_use', id: tool, name: 'Bash', input: { command: 'sleep 6' } }] } })
    while (queue.length === 0) await new Promise(resolve => { arrived = resolve })
    const steer = queue.shift()
    send({ type: 'user', message: { content: [{ type: 'tool_result', tool_use_id: tool, content: '' }] } })
    lifecycle(steer.uuid, 'started')
    requesting([uuid, steer.uuid])
    await say(`merged: ${steer.text.trim()}`)
    lifecycle(steer.uuid, 'completed')
    result()
    lifecycle(uuid, 'completed')
    return
  }
  if (text.includes('STREAM')) {
    await say('a long answer that streams slowly', 40)
    result()
    lifecycle(uuid, 'completed')
    return
  }
  await say(`reply: ${last}`)
  result()
  lifecycle(uuid, 'completed')
}

async function wakeupFor({ text, pause = 0, notified = false, holdForRestart = false }) {
  if (!notified) notification('Background command finished')
  init()
  requesting()
  await say(text, pause)
  if (holdForRestart) {
    await appendFile(join(process.env.GODBOT_E2E_RESTART_DIR, 'restart-background.jsonl'), JSON.stringify({ sessionId, event: 'started' }) + '\n')
    restartTool('fixture-check-background-before-restart')
    await delay(60_000)
  }
  result({ origin: { kind: 'task-notification', producer: 'session-task' } })
}

async function pump() {
  if (working) return
  working = true
  try {
    for (;;) {
      if (queue.length > 0) await turnFor(queue.shift())
      else if (wakeups.length > 0) await wakeupFor(wakeups.shift())
      else break
    }
  } finally {
    working = false
  }
}

let rest = ''
process.stdin.setEncoding('utf8')
process.stdin.on('data', chunk => {
  rest += chunk
  let at
  while ((at = rest.indexOf('\n')) !== -1) {
    const line = rest.slice(0, at).trim()
    rest = rest.slice(at + 1)
    if (line === '') continue
    let message
    try { message = JSON.parse(line) } catch { continue }
    if (message.type === 'control_request') {
      control(message)
      continue
    }
    if (message.type !== 'user') continue
    const text = (message.message?.content ?? []).filter(block => block.type === 'text').map(block => block.text).join('\n')
    if (orphan) {
      // The process before this one exited while a background task ran.
      orphan = false
      send({ type: 'system', subtype: 'task_notification', task_id: 'task-0', status: 'stopped',
        summary: "Background shell command didn't finish before the previous session ended", uuid: randomUUID() })
      lifecycle(message.uuid, 'queued')
      init()
      send({ type: 'result', subtype: 'success', is_error: false, num_turns: 0, duration_api_ms: 0, result: '', origin: { kind: 'task-notification' } })
    } else {
      lifecycle(message.uuid, 'queued')
    }
    queue.push({ uuid: message.uuid, text })
    arrived?.()
    arrived = undefined
    void pump()
  }
})
