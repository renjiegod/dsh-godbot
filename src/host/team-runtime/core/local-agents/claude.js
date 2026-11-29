// Modified for Godbot. See THIRD_PARTY_NOTICES.
// The Claude Code engine: one process per session, stream-json both ways.
// stdin takes user/control JSON messages; stdout streams the assistant's
// events until the `result` of the turn that ran the prompt ends it.
import { randomUUID } from 'node:crypto'
import { execFile } from 'node:child_process'
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { cleanEnv, findEngineExecutable, launchOf, spawnAgent } from '../../../../drivers/external/discover.js'
import { ClaudeTurns } from '../../../../drivers/external/claude-turns.js'
import { ClaudeTaskBook } from '../../../../drivers/external/claude-tasks.js'
import { claudeSchedulingDenial } from '../../../../drivers/external/native-schedulers.js'
import { claudeResultFailed, claudeResultInterrupted, claudeTurnError } from '../../../../drivers/external/agent-errors.js'

// Whether a Claude Code takes `--append-system-prompt-file`, asked once per
// executable from its help. The instructions then stay off the command line,
// out of `ps` and clear of the length a command line may have; a CLI that does
// not know the flag gets the text itself, as before.
const promptFileSupport = new Map()
export function takesPromptFile(bin, args = [], env = process.env) {
  const key = JSON.stringify([bin, args])
  let known = promptFileSupport.get(key)
  if (known === undefined) {
    known = new Promise((resolve) => {
      try {
        const launch = launchOf(bin, [...args, '--help'])
        const child = execFile(launch.file, launch.args, { encoding: 'utf8', timeout: 10_000, maxBuffer: 4 * 1024 * 1024, env, windowsHide: true, ...launch.options },
          (_error, stdout) => resolve(/--append-system-prompt(?:-file|\[-file\])/.test(String(stdout ?? ''))))
        child.stdin?.end()
      } catch {
        resolve(false)
      }
    })
    promptFileSupport.set(key, known)
  }
  return known
}

// The instructions in a file only this user can read, in a folder of its own.
function writePromptFile(system) {
  try {
    const dir = mkdtempSync(join(tmpdir(), 'godbot-claude-'))
    const path = join(dir, 'instructions.md')
    writeFileSync(path, system, { mode: 0o600 })
    return { dir, path }
  } catch {
    return undefined
  }
}

const removePromptFile = (file) => {
  if (file !== undefined) try { rmSync(file.dir, { recursive: true, force: true }) } catch { /* already gone */ }
}

// Claude Code tools that only read; the rest may change files or run something.
const READ_TOOLS = new Set(['Read', 'Glob', 'Grep', 'LS', 'WebFetch', 'WebSearch', 'TodoWrite', 'NotebookRead'])

export class ClaudeEngine {
  constructor(route, engine, { findExecutable }) {
    this.route = route
    this.engine = engine
    this.findExecutable = findExecutable
    this.sessions = new Map()
  }

  // A live process holds its own event queue; the adapter drains it.
  open(dshSessionId, options) {
    let session = this.sessions.get(dshSessionId)
    if (session !== undefined && session.dead) session = undefined
    if (session === undefined) {
      session = new ClaudeSession(this, dshSessionId)
      this.sessions.set(dshSessionId, session)
    }
    return session.start(options)
  }

  prompt(session, blocks) {
    return session.prompt(blocks)
  }

  canSteer(session) {
    return session.running === true
  }

  steer(session, text) {
    return session.prompt([{ type: 'text', text }], { steer: true })
  }

  cancel(session) {
    session.cancel()
  }

  // Background tasks the CLI runs in the session's process, which end with it.
  backgroundTasks(session) {
    return session.dead ? [] : session.backgroundTasks
  }

  // The same tasks as the chat lists them (claude-tasks.js ClaudeTaskBook.view).
  backgroundTaskView(session) {
    return session.dead ? [] : session.tasks.view()
  }

  compact(session) {
    return session.compact()
  }

  // The adapter stopped reading this session. A process takes its model and tool
  // server when it starts, so it leaves too; a later open resumes the CLI session.
  forget(dshSessionId) {
    this.sessions.get(dshSessionId)?.kill()
    this.sessions.delete(dshSessionId)
  }

  async listModels() {
    return ['default', 'opus', 'sonnet', 'haiku'].map(id => ({ id, name: id === 'default' ? 'CLI default' : id }))
  }

  async close() {
    for (const session of this.sessions.values()) session.kill()
  }
}

class ClaudeSession {
  constructor(engine, dshSessionId) {
    this.engine = engine
    this.dshSessionId = dshSessionId
    this.events = []
    this.waiters = []
    this.dead = false
    this.idWaiters = []
    this.turns = new ClaudeTurns()
    this.tasks = new ClaudeTaskBook()
  }

  get backgroundTasks() {
    return this.tasks.live
  }

  // A prompt is still unanswered. A turn the CLI started by itself does not count.
  get running() {
    return this.turns.busy
  }

  emit(event) {
    event = this.turns.tag(event)
    const waiter = this.waiters.shift()
    if (waiter !== undefined) waiter(event)
    else this.events.push(event)
  }
  next() {
    if (this.events.length > 0) return Promise.resolve(this.events.shift())
    return new Promise(resolve => this.waiters.push(resolve))
  }

  write(message) {
    try { this.child?.stdin.write(`${JSON.stringify(message)}\n`) } catch { this.dead = true }
  }

  async start({ cwd, resumeId, system, mode, mcp, model, onDiagnostic }) {
    if (this.child !== undefined) return this
    this.noteDiagnostic = (text, fields) => onDiagnostic?.(text, { nativeSessionId: this.cliSessionId ?? resumeId, ...fields })
    const bin = findEngineExecutable(this.engine.engine, name => this.engine.findExecutable(name))
    if (bin === undefined) throw Object.assign(new Error(`${this.engine.engine.name} is not installed`), { code: 'NO_ADAPTER' })
    // Fixture scripts in tests ride in spec.args ahead of the real CLI flags.
    // The stream-json formats only exist in print mode: without `--print` the
    // CLI starts an interactive session and never speaks this protocol.
    const env = cleanEnv(this.engine.env ?? {})
    const promptFile = system !== undefined && await takesPromptFile(bin, this.engine.engine.args ?? [], env) ? writePromptFile(system) : undefined
    // Another start spawned the process while this one asked the CLI.
    if (this.child !== undefined) {
      removePromptFile(promptFile)
      return this
    }
    const args = [...(this.engine.engine.args ?? []), '--print', '--input-format', 'stream-json', '--output-format', 'stream-json', '--verbose']
    if (resumeId !== undefined) args.push('--resume', resumeId)
    if (promptFile !== undefined) args.push('--append-system-prompt-file', promptFile.path)
    else if (system !== undefined) args.push('--append-system-prompt', system)
    if (mode !== undefined) args.push('--permission-mode', mode)
    if (model !== undefined && model !== 'default') args.push('--model', model)
    // Print mode has no one to ask: without a prompt tool a call that needs
    // permission is refused outright. `stdio` sends it here as a
    // control_request, which becomes the Bot's approval card.
    args.push('--permission-prompt-tool', 'stdio')
    // Its own timers would die with this process; the Bot schedules with automation.
    args.push(...claudeSchedulingDenial())
    if (mcp !== undefined) {
      args.push('--mcp-config', JSON.stringify({
        mcpServers: { godbot: { type: 'http', url: mcp.url, headers: { Authorization: `Bearer ${mcp.token}` } } },
      }))
      // Godbot's own team tools need no approval, as for a model-backed Bot:
      // toolsFor() already narrowed what this Bot may call.
      args.push('--allowedTools', 'mcp__godbot')
    }
    this.resumeId = resumeId
    const child = this.child = spawnAgent(bin, args, {
      env,
      cwd,
      stdio: ['pipe', 'pipe', 'pipe'],
      windowsHide: true,
    })
    // stderr is not part of the protocol, but it is where a CLI that cannot
    // start says why; its tail goes into the error the turn shows.
    let stderr = ''
    child.stderr.setEncoding('utf8')
    child.stderr.on('data', (chunk) => { stderr = `${stderr}${chunk}`.slice(-4_000) })
    const fail = (message) => Object.assign(
      new Error(stderr.trim() === '' ? message : `${message}: ${stderr.trim().split('\n').slice(-5).join(' ')}`),
      { code: 'LOCAL_AGENT_EXIT' },
    )
    let rest = ''
    child.stdout.setEncoding('utf8')
    child.stdout.on('data', (chunk) => {
      rest += chunk
      let at
      while ((at = rest.indexOf('\n')) !== -1) {
        const line = rest.slice(0, at).trim()
        rest = rest.slice(at + 1)
        if (line !== '') this.onLine(line)
      }
    })
    // Writing to a CLI that has already exited fails asynchronously on stdin,
    // not on the child: without this listener the host dies with an unhandled
    // stream error. The failure goes into the session queue instead.
    child.stdin.on('error', (error) => {
      this.dead = true
      const failure = fail(`${this.engine.engine.name} stopped reading input: ${error.message}`)
      this.rejectStart?.(failure)
      this.rejectStart = undefined
      this.emit({ type: 'error', error: failure })
    })
    child.on('error', (error) => {
      this.dead = true
      removePromptFile(promptFile)
      const failure = fail(`${this.engine.engine.name} could not start: ${error.message}`)
      this.rejectStart?.(failure)
      this.rejectStart = undefined
      this.emit({ type: 'error', error: failure })
    })
    child.on('exit', (code, signal) => {
      if (!this.dead || this.turns.busy) this.noteDiagnostic('Claude Code process exited', {
        nativeEvent: 'process-exit', nativeTurnId: this.turns.owner(), processId: child.pid, processExitCode: code, signal,
      })
      this.dead = true
      removePromptFile(promptFile)
      // Claude Code deletes old conversations; resuming one that is gone exits
      // before init with this line on stderr.
      if (this.resumeId !== undefined && this.cliSessionId === undefined && /no conversation found/i.test(stderr)) this.resumeMissing = true
      for (const resolve of this.idWaiters.splice(0)) resolve(undefined)
      this.emit({ type: 'error', error: fail(`${this.engine.engine.name} exited ${signal === null ? `with code ${code}` : `on ${signal}`}`) })
    })
    // The CLI sends `system/init` only once the first message arrives on stdin,
    // and this engine writes that message after start resolves: waiting for init
    // here would deadlock every turn. A spawned process counts as started; a CLI
    // that cannot start reports it through 'error' instead.
    this.started = new Promise((resolve, reject) => {
      this.rejectStart = reject
      child.once('spawn', () => { this.rejectStart = undefined; resolve() })
    })
    return this.started.then(() => this)
  }

  onLine(line) {
    let event
    try { event = JSON.parse(line) } catch { return }
    const due = this.turns.observe(event)
    if (due !== undefined) {
      this.noteDiagnostic?.('Claude Code discarded a queued prompt', { nativeEvent: 'command-lifecycle', nativeTurnId: due, disposition: 'discarded' })
      this.emit({ type: 'done', reason: 'interrupted', turnId: due })
    }
    switch (event?.type) {
      case 'system':
        if (event.subtype === 'init') {
          this.cliSessionId = event.session_id
          this.model = event.model
          for (const resolve of this.idWaiters.splice(0)) resolve(this.cliSessionId)
        } else if (event.subtype === 'compact_boundary') this.emit({ type: 'compaction', status: 'completed' })
        else if (event.subtype === 'status' && event.status === 'compacting') this.emit({ type: 'compaction', status: 'started' })
        // The change keeps the process in use and answers nothing.
        else if (this.tasks.observe(event)) this.emit({ type: 'background', of: 'tasks' })
        break
      case 'assistant': {
        // Each response carries its usage, and what it read plus what it wrote is
        // what the context holds now. A subagent's (parent_tool_use_id) is its own.
        const usage = event.message?.usage
        if (usage !== undefined && event.parent_tool_use_id == null) {
          const used = ['input_tokens', 'cache_creation_input_tokens', 'cache_read_input_tokens', 'output_tokens'].reduce((sum, key) => sum + (usage[key] ?? 0), 0)
          if (used > 0) this.emit({ type: 'context', used })
        }
        // A failed API call comes back as a synthetic message whose text is the
        // error ("Failed to authenticate: ..."): it is the turn's failure, not its answer.
        if (typeof event.error === 'string' && event.error !== '') {
          this.apiError = event.error
          break
        }
        for (const block of event.message?.content ?? []) {
          if (block.type === 'text') this.emit({ type: 'text', text: block.text ?? '' })
          else if (block.type === 'thinking') this.emit({ type: 'thought', text: block.thinking ?? '' })
          else if (block.type === 'tool_use') {
            this.tasks.noteCall(block)
            this.emit({ type: 'activity', text: `▸ ${block.name ?? 'tool'}` })
          }
        }
        break
      }
      case 'control_request': {
        const request = event.request ?? {}
        if (request.subtype === 'can_use_tool') {
          const tool = request.tool_name ?? 'tool'
          this.emit({
            type: 'permission', id: event.request_id,
            reply: (optionId) => this.write({
              type: 'control_response',
              response: { subtype: 'success', request_id: event.request_id, response: optionId === 'allow' ? { behavior: 'allow', updatedInput: request.input ?? {} } : { behavior: 'deny', message: 'The user denied this action.' } },
            }),
            action: `Run ${tool}`,
            detail: JSON.stringify(request.input ?? {}).slice(0, 4_000),
            changes: !READ_TOOLS.has(tool),
            options: [{ optionId: 'allow', kind: 'allow_once', name: 'Allow' }, { optionId: 'deny', kind: 'reject_once', name: 'Deny' }],
          })
        }
        break
      }
      case 'result':
        // A resume of a conversation the CLI no longer has ends at once, before
        // init and with no turn.
        if (this.resumeId !== undefined && this.cliSessionId === undefined && event.is_error === true && (event.num_turns ?? 0) === 0) {
          this.resumeMissing = true
          // It exits next and reads no more input.
          this.dead = true
          this.emit({ type: 'error', error: Object.assign(new Error(`${this.engine.engine.name} no longer has this conversation`), { code: 'LOCAL_AGENT_EXIT' }) })
          break
        }
        // Whether fast mode served the turn, and what kept it off when it did not.
        if (typeof event.fast_mode_state === 'string')
          this.emit({ type: 'speed', state: event.fast_mode_state, ...(typeof event.fast_mode_disabled_reason === 'string' ? { reason: event.fast_mode_disabled_reason } : {}) })
        {
          // modelUsage names each model's window; the session's own model decides.
          const models = Object.entries(event.modelUsage ?? {})
          const size = (models.find(([name]) => name === this.model) ?? models.toSorted((a, b) => (b[1]?.contextWindow ?? 0) - (a[1]?.contextWindow ?? 0))[0])?.[1]?.contextWindow
          if (typeof size === 'number' && size > 0) this.emit({ type: 'context', size })
        }
        this.settle(event)
        break
      default: break
    }
  }

  // A `result` ends the prompt its turn answered. One for a turn the CLI started by
  // itself ends nothing; one that leaves a queued steer waiting only counts usage.
  settle(event) {
    const answer = this.turns.settle(event.origin)
    const incomplete = this.onTurnResult?.(event, answer)
    if (answer === undefined) {
      const usage = usageOf(event.usage)
      this.emit({ type: 'background', of: 'result', ...(usage === undefined ? {} : { usage }) })
      return
    }
    const { turn, finished } = answer
    const interrupted = claudeResultInterrupted(event)
    const failed = !interrupted && claudeResultFailed(event)
    const apiError = this.apiError
    this.apiError = undefined
    const usage = usageOf(event.usage)
    if (!finished.includes(turn)) {
      if (failed) this.emit({ type: 'error', error: claudeTurnError(event, apiError), turnId: turn })
      else if (usage !== undefined) this.emit({ type: 'usage', usage, turnId: turn })
    }
    for (const id of finished) {
      if (id !== turn) this.emit({ type: 'done', reason: 'stop', turnId: id })
      else this.emit(failed
        ? { type: 'error', error: claudeTurnError(event, apiError), turnId: id }
        : { type: 'done', reason: interrupted || incomplete ? 'interrupted' : 'stop', detail: incomplete, usage, turnId: id })
    }
  }

  // The CLI reports its session id with `system/init`, which arrives after
  // start() resolved: callers that must persist it wait here.
  whenSessionId() {
    if (this.cliSessionId !== undefined) return Promise.resolve(this.cliSessionId)
    if (this.dead) return Promise.resolve(undefined)
    return new Promise(resolve => { this.idWaiters.push(resolve) })
  }

  // Resolves to the prompt (turn) the message belongs to: a steer joins the prompt
  // that is still running.
  prompt(blocks, { steer = false } = {}) {
    const uuid = randomUUID()
    const turn = this.turns.write(uuid, steer)
    this.write({ type: 'user', uuid, message: { role: 'user', content: claudeContent(blocks) } })
    return Promise.resolve(turn)
  }

  async steer(thread, input) {
    this.prompt(Array.isArray(input) ? input : [{ type: 'text', text: input }], { steer: true })
  }

  // `/compact` in stream-json runs the CLI's own compaction and ends with a result.
  compact() {
    this.prompt([{ type: 'text', text: '/compact' }])
    return true
  }

  cancel() {
    // The documented interrupt asks the turn to stop cleanly.
    this.noteDiagnostic?.('Godbot requested a Claude Code interrupt', { nativeEvent: 'interrupt-request', nativeTurnId: this.turns.owner() })
    this.write({ type: 'control_request', request: { subtype: 'interrupt' } })
  }

  kill() {
    this.dead = true
    this.child?.kill('SIGTERM')
    setTimeout(() => { try { this.child?.kill('SIGKILL') } catch {} }, 5_000).unref?.()
    this.child = undefined
  }
}

function claudeContent(blocks) {
  const out = []
  for (const block of blocks) {
    if (block.type === 'image') {
      out.push({
        type: 'image',
        source: {
          type: 'base64',
          media_type: block.mediaType ?? block.mimeType ?? 'image/png',
          data: block.data,
        },
      })
    } else if ((block.text ?? '') !== '') {
      out.push({ type: 'text', text: block.text })
    }
  }
  return out.length > 0 ? out : [{ type: 'text', text: '' }]
}

const usageOf = usage => (usage === undefined ? undefined : {
  inputTokens: usage.input_tokens ?? 0,
  outputTokens: usage.output_tokens ?? 0,
  ...(usage.cache_read_input_tokens ? { cacheReadTokens: usage.cache_read_input_tokens } : {}),
  ...(usage.cache_creation_input_tokens ? { cacheWriteTokens: usage.cache_creation_input_tokens } : {}),
})
