// Modified for Godbot. See THIRD_PARTY_NOTICES.
// Local agents: ordinary Bots whose model route is a local agent CLI (Devin
// CLI, Claude Code, Codex, ACP agents). install() scans for the CLIs, registers
// one DSH LLM adapter for the routes it found, keeps the custom agents and the
// Session→CLI-session map in state, and serves the Settings page.
import { mkdtempSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { once } from 'node:events'
import { randomUUID } from 'node:crypto'
import { claimTeamTerminal, TerminalLeases } from './terminal-lease.js'
import { SandboxTeamAgents, sandboxRouteInfo } from './sandbox-agents.js'
import { sandboxTeamEngine } from './sandbox-engines.js'
import { commandLabel, toolActivity } from '../../shared/tool-activity.js'
import { toolReference } from '../../shared/tool-timeline.js'
import { skillNameFromPath, toolKind } from '../../shared/tool-kind.js'
import { readBoundCodexDelivery, readBoundCodexHistory } from './codex-execution-history.js'
import { acpToolExitCode, acpToolStatus } from '../../drivers/external/tool-results.js'
import { defineTool } from '@deepseek-ai/dsh-tools'
import { LoopbackMcp } from '../../team/mcp.js'
import { serviceOf } from './core/services.js'
import { FAILOVER_NATIVE } from './core/failover.js'
import { splitRef } from './core/text.js'
import { output } from './core/tools.js'
import { BOT_SKILLS_CONTEXT } from './core/bot-skills.js'
import { LocalAgentAdapter, DEFAULT_CONTEXT_WINDOW, nativeInputModalities } from './core/local-agents/adapter.js'
import { AcpEngine, ownToolCall } from './core/local-agents/acp.js'
import { CodexEngine } from './core/local-agents/codex.js'
import { createWorkspaceClaudeEngine } from '../workspace-agent-controls.js'
import { CodexEngine as NativeCodexEngine, consumeCodexCommandNotice } from '../../drivers/external/codex.js'
import { listSlashCommands } from '../slash-catalog.js'
import { resolveSlash, slashInput, teamSlashMessage } from '../slash.js'
import { ENGINES, customRoute, isLocalAgentRoute as isBaseLocalRoute, validateCustom } from '../../shared/local-agent-engines.js'
import { cleanEnv, findEngineExecutable, findExecutable, probeSignIn, probeVersion, refreshSearchDirs } from '../../drivers/external/discover.js'
import { createLocalSignIn } from './core/local-agents/sign-in.js'
import { TerminalService } from '../terminal-service.js'

const isLocalAgentRoute = route => isBaseLocalRoute(route) || Boolean(sandboxRouteInfo(route))

// What a local agent CLI keeps of a DSH prompt assembly. Sections: Godbot's
// instructions only. Contexts: the working folder and Godbot's own, plus the
// memory, which leaves the instructions for the runtime context.
const LOCAL_AGENT_SECTIONS = new Set(['bot-identity'])
const LOCAL_AGENT_CONTEXTS = new Set(['working-directory:current', 'godbot-learning', BOT_SKILLS_CONTEXT])
const MEMORY_SECTION = 'bot-memory'
export const MEMORY_CONTEXT = 'godbot-memory'

export function localAgentPresentation(assembly) {
  const memory = assembly.sections.find(section => section.name === MEMORY_SECTION)
  const contexts = assembly.contexts.filter(entry => LOCAL_AGENT_CONTEXTS.has(entry.name))
  if (memory !== undefined && memory.text !== '') contexts.push({ name: MEMORY_CONTEXT, text: memory.text, interpolate: false })
  return {
    ...assembly,
    sections: assembly.sections.filter(section => LOCAL_AGENT_SECTIONS.has(section.name)),
    contexts,
  }
}

const SIGNED_IN_TTL_MS = 60_000

function spawnEngine(kind, route, spec) {
  if (kind === 'acp') {
    // Antigravity's Auto mode forcibly enables its terminal sandbox. Use the
    // normal native mode; the adapter already answers prompts for full access.
    const engine = route === 'local-antigravity'
      ? { ...spec, modes: { ...spec.modes, 'danger-full-access': ['default'] } }
      : spec
    return new WorkspaceAcpEngine(route, engine, { findExecutable })
  }
  return kind === 'codex' ? new WorkspaceCodexEngine(route, spec, { findExecutable })
    : createWorkspaceClaudeEngine(route, spec, { findExecutable })
}

const toolPaths = items => Array.isArray(items)
  ? items.map(item => item?.path).filter(path => typeof path === 'string' && path !== '').slice(0, 3).join(', ')
  : ''

// Godbot uses an array of command names for compaction. Retain the associated
// ACP descriptors for exactly as long as that session's name array is live.
const acpMenus = new WeakMap()
const acpToolNames = { read: 'Read', edit: 'Edit', delete: 'Delete', move: 'Move', search: 'Search', execute: 'Shell', fetch: 'Fetch', think: 'Think' }
const acpToolKinds = new Map(Object.entries({
  execute: 'command', read: 'read', edit: 'edit', delete: 'edit', move: 'edit', search: 'search', fetch: 'webFetch', think: 'plan',
}))

function acpExecution(id, name, call, status, exitCode) {
  if (typeof id !== 'string' || id === '') return undefined
  const blocks = Array.isArray(call.content) ? call.content : []
  const changes = blocks.filter(block => block?.type === 'diff')
  const content = blocks.filter(block => block?.type !== 'diff')
  const output = call.rawOutput != null && content.length ? { result: call.rawOutput, content }
    : call.rawOutput ?? (content.length ? content : undefined)
  return { type: 'tool', id, name, status, input: call.rawInput ?? call.args, output,
    ...(changes.length ? { changes } : {}), locations: call.locations, cwd: call.cwd ?? call.rawInput?.cwd,
    exitCode, durationMs: call.durationMs, parentId: call.parentToolCallId }
}

function recordAcpTool(sessions, { sessionId, update }) {
  const session = [...sessions.values()].find(entry => entry.acpSessionId === sessionId)
  if (!session) return
  const id = update.toolCallId
  const known = update.sessionUpdate === 'tool_call' ? undefined : session.toolCalls.get(id)
  // The workspace permission handler uses the same merged call to resolve partial updates.
  const call = { ...known, ...Object.fromEntries(Object.entries(update).filter(([key, value]) => key !== 'sessionUpdate' && value != null)) }
  if (id !== undefined) session.toolCalls.set(id, call)
  const exitCode = acpToolExitCode(call)
  const reportedStatus = acpToolStatus(call, exitCode)
  const status = ['failed', 'completed', 'declined', 'interrupted'].includes(reportedStatus) ? reportedStatus : 'started'
  const name = call.name ?? call.toolName ?? acpToolNames[call.kind] ?? '工具'
  const input = call.rawInput ?? call.args
  const path = call.locations?.[0]?.path ?? input?.file_path ?? input?.path ?? input?.Path ?? input?.TargetFile
  const activityKind = toolKind(name, path) ?? toolKind(name, path, acpToolKinds.get(call.kind))
  const trace = acpExecution(id, name, call, reportedStatus, exitCode)
  if (trace) trace.activityKind = activityKind
  const bridged = ownToolCall(call)
  // The loopback bridge publishes its own live DSH node. Keep provider
  // failures as well, since a failed transport may never reach the bridge.
  if (bridged && (status === 'started' || status === 'completed')) return
  if (known && (!bridged || acpToolStatus(known, acpToolExitCode(known)) === status)) {
    if (trace) session.push({ type: 'execution-trace', trace })
    return
  }
  const target = (activityKind === 'skill' ? input?.skill ?? input?.name ?? skillNameFromPath(path) : undefined)
    ?? (toolPaths(call.locations) || (activityKind === 'command'
      ? input?.toolSummary ?? input?.description ?? commandLabel(input?.command ?? input?.cmd ?? input?.CommandLine)
      : path))
  session.push({ ...toolActivity(name, target, status), trace })
}

export class WorkspaceAcpEngine extends AcpEngine {
  spawnWorker(cwd) {
    const worker = super.spawnWorker(cwd)
    worker.onNotice = this.onNotice
    worker.loadSession = this.loadSession
    worker.handedToTerminal = this.handedToTerminal
    return worker
  }
  async loadSession(peer, options) {
    if (!this.handedToTerminal?.(options.resumeId)) return super.loadSession(peer, options)
    // The workspace normally falls back to session/new on a failed load. Preserve
    // its MCP transport ladder but never change the post-terminal conversation.
    const strict = Object.create(this)
    strict.newSession = () => { throw new Error('Antigravity 无法恢复该原生会话。') }
    const result = await super.loadSession.call(strict, peer, options)
    if (result.reply?.sessionId && result.reply.sessionId !== options.resumeId)
      throw new Error('Antigravity 返回了其他原生会话。')
    return result
  }
  onNotice(method, params) {
    const update = params?.update
    if (method === 'session/update' && ['tool_call', 'tool_call_update'].includes(update?.sessionUpdate)) {
      recordAcpTool(this.sessions, params)
      return
    }
    if (method === 'session/update' && update?.sessionUpdate === 'plan') {
      const session = [...this.sessions.values()].find(entry => entry.acpSessionId === params.sessionId)
      if (Array.isArray(update.entries) && update.entries.length) session?.push({
        ...toolActivity('Plan', undefined, 'completed'),
        trace: { type: 'tool', id: randomUUID(), name: 'Plan', activityKind: 'plan', status: 'completed', output: update.entries },
      })
      return
    }
    super.onNotice(method, params)
    if (params?.update?.sessionUpdate === 'available_commands_update') {
      const names = this.commands.get(params.sessionId)
      if (names) acpMenus.set(names, params.update.availableCommands ?? [])
    }
  }
}

const codexCommandKinds = new Map([['read', 'read'], ['listFiles', 'read'], ['search', 'search']])

function codexTool({ type, tool, changes, commandActions, command, scriptPath, path, arguments: args }) {
  switch (type) {
    case 'commandExecution': {
      const actions = Array.isArray(commandActions) ? commandActions : []
      const parsed = actions.find(action => typeof action?.command === 'string')?.command
      const action = actions.length === 1 ? actions[0] : undefined
      const kind = codexCommandKinds.get(action?.type)
      const activityKind = toolKind('Shell', action?.path, kind)
      return ['Shell', (activityKind === 'skill' && skillNameFromPath(action?.path)) ||
        toolPaths(actions) || scriptPath || commandLabel(parsed ?? command), kind === undefined ? undefined : activityKind]
    }
    case 'fileChange': return ['Edit', toolPaths(changes), 'edit']
    case 'mcpToolCall':
    case 'dynamicToolCall': {
      const activityKind = toolKind(tool, args?.file_path ?? args?.path)
      const target = activityKind === 'skill' ? args?.skill ?? args?.name ?? skillNameFromPath(args?.path ?? args?.file_path) : undefined
      return [tool ?? type, target, activityKind]
    }
    case 'collabAgentToolCall':
    case 'subAgentActivity': return [tool ?? type, undefined, 'agent']
    case 'webSearch': return ['WebSearch', undefined, 'webSearch']
    case 'imageView': return ['ImageView', path, 'read']
    case 'imageGeneration': return ['ImageGeneration', undefined, 'image']
    default: return undefined
  }
}

function codexToolStatus(method, item) {
  if (method === 'item/started') return 'started'
  if (item.status === 'declined' || item.status === 'interrupted') return item.status
  if (item.status === 'failed' || item.error != null || item.success === false || (typeof item.exitCode === 'number' && item.exitCode !== 0)) return 'failed'
  return 'completed'
}

function codexExecution(item, name, status, activityKind) {
  if (typeof item.id !== 'string' || item.id === '') return undefined
  const input = item.command ?? item.arguments ?? item.prompt ?? item.query ?? item.path
  const output = item.aggregatedOutput ?? item.error ?? item.result ?? item.contentItems ?? item.agentsStates ?? item.action
  return { type: 'tool', id: item.id, name, activityKind, status: status === 'started' ? 'running' : status,
    input, output, cwd: item.cwd, changes: item.changes, exitCode: item.exitCode, durationMs: item.durationMs }
}

function codexExecutionUpdate(method, params) {
  const id = params?.itemId
  if (typeof id !== 'string' || id === '') return undefined
  switch (method) {
    case 'item/commandExecution/outputDelta':
    case 'item/fileChange/outputDelta':
      if (typeof params.delta === 'string' && params.delta !== '')
        return { type: 'tool', id, outputDelta: params.delta }
      break
    case 'item/fileChange/patchUpdated':
      if (Array.isArray(params.changes)) return { type: 'tool', id, changes: params.changes }
      break
    case 'item/mcpToolCall/progress':
      if (typeof params.message === 'string' && params.message !== '')
        return { type: 'tool', id, outputDelta: `${params.message}\n` }
      break
    default: break
  }
}

function codexTurnItems(thread, turnId) {
  const turns = thread.noticeItems ??= new Map()
  let items = turns.get(turnId)
  if (!items) {
    items = { messages: new Map(), thoughts: new Map(), tools: new Set(), bridgedTools: new Set() }
    turns.set(turnId, items)
  }
  return items
}

function codexThought(thread, turnId, index, text, parts) {
  if (!text) return
  const length = parts.get(index)
  const separator = length === undefined && parts.size ? '\n\n' : ''
  parts.set(index, (length ?? 0) + text.length)
  thread.push({ type: 'thought', text: separator + text, turnId })
}

// Keep the team's sandbox, approvals and session lifecycle. Share the native
// app-server input encoder so selected skills reach turn/start and turn/steer.
export class WorkspaceCodexEngine extends CodexEngine {
  async open(id, options) {
    const { resumeId, cwd, mode, mcp, model } = options
    if (!resumeId || !this.handedToTerminal?.(resumeId)) return super.open(id, options)
    const peer = await this.ensure()
    await this.whenReleased(resumeId)
    const reply = await peer.request('thread/resume', { threadId: resumeId, cwd,
      ...(model && model !== 'default' ? { model } : {}),
      ...(mode ? { sandbox: mode, approvalPolicy: mode === 'danger-full-access' ? 'never' : 'on-request' } : {}),
      ...(mcp ? { config: { mcp_servers: { godbot: { url: mcp.url, http_headers: { Authorization: 'Bearer ' + mcp.token } } } } } : {}),
    }, { timeout: 30_000 })
    if (reply?.thread?.id !== resumeId) throw new Error('Codex 未恢复该原生会话。')
    const thread = this.threadFor(id)
    thread.threadId = resumeId
    thread.cwd = cwd
    return thread
  }
  onNotice(method, params) {
    if (consumeCodexCommandNotice(this, method, params)) return
    const thread = [...this.threads.values()].find(entry => entry.threadId === params?.threadId)
    if (!thread) return super.onNotice(method, params)
    if (method === 'turn/completed') thread.noticeItems?.delete(params?.turn?.id)
    const { item, turnId } = params ?? {}
    if (method === 'item/reasoning/summaryTextDelta') {
      const { itemId, summaryIndex, delta } = params
      if (typeof itemId === 'string' && Number.isSafeInteger(summaryIndex) && typeof delta === 'string' && delta) {
        const thoughts = codexTurnItems(thread, turnId).thoughts
        const parts = thoughts.get(itemId)
        if (parts === null) return
        const streamed = parts ?? new Map()
        thoughts.set(itemId, streamed)
        codexThought(thread, turnId, summaryIndex, delta, streamed)
      }
      return
    }
    if (method === 'item/agentMessage/delta' || method === 'item/plan/delta') {
      const { itemId, delta } = params ?? {}
      if (typeof itemId === 'string' && typeof delta === 'string' && delta !== '') {
        const messages = codexTurnItems(thread, turnId).messages
        const streamed = messages.get(itemId)
        if (streamed !== null) {
          messages.set(itemId, (streamed ?? 0) + delta.length)
          thread.push({ type: 'text', text: delta, textKey: itemId, turnId })
        }
      }
      return
    }
    const update = codexExecutionUpdate(method, params)
    if (update) {
      if (!thread.noticeItems?.get(turnId)?.bridgedTools.has(update.id))
        thread.push({ type: 'execution-trace', trace: update, turnId })
      return
    }
    if ((method === 'item/started' || method === 'item/completed') && item) {
      if (item.type === 'reasoning') {
        if (method === 'item/completed') {
          const thoughts = codexTurnItems(thread, turnId).thoughts
          const streamed = thoughts.get(item.id)
          if (streamed === null) return
          if (typeof item.id === 'string') thoughts.set(item.id, null)
          const summary = Array.isArray(item.summary) && item.summary.some(part => typeof part === 'string' && part !== '')
            ? item.summary : streamed ? [] : Array.isArray(item.content) && item.content.length ? item.content : [item.text]
          const parts = streamed ?? new Map()
          summary.forEach((part, index) => {
            if (typeof part === 'string') codexThought(thread, turnId, index, part.slice(parts.get(index) ?? 0), parts)
          })
        }
        return
      }
      if (item.type === 'agentMessage' || item.type === 'agent_message' || item.type === 'plan') {
        if (method === 'item/completed') {
          const messages = codexTurnItems(thread, turnId).messages
          const streamed = messages.get(item.id)
          if (streamed !== null) {
            if (typeof item.id === 'string') messages.set(item.id, null)
            // A completion repeats the streamed prefix. Some backends report
            // a final suffix here even when a text delta did not arrive.
            const text = typeof item.text === 'string' ? item.text.slice(streamed ?? 0) : undefined
            if (text) thread.push({ type: 'text', text, textKey: item.id, turnId })
          }
        }
        return
      }
      const tool = codexTool(item)
      if (tool) {
        const [name, target, activityKind] = tool
        const status = codexToolStatus(method, item)
        // The `godbot` loopback sends its own DSH tool/call and tool/result
        // events. Codex reports transport errors separately from MCP results.
        const bridged = item.type === 'mcpToolCall' && item.server === 'godbot'
        const items = codexTurnItems(thread, turnId)
        if (bridged && typeof item.id === 'string') items.bridgedTools.add(item.id)
        const transportFailed = method === 'item/completed' && item.error != null && item.result == null
        if (bridged && !transportFailed) return
        const trace = codexExecution(item, name, status, activityKind)
        if (trace && items.tools.has(trace.id)) {
          thread.push({ type: 'execution-trace', trace, turnId })
          return
        }
        if (trace) items.tools.add(trace.id)
        thread.push({ ...toolActivity(name, target, status), trace, turnId })
        return
      }
      if (method === 'item/started' && !['reasoning', 'contextCompaction'].includes(item.type)) return
    }
    super.onNotice(method, params)
  }
  prompt = NativeCodexEngine.prototype.prompt
  steer = NativeCodexEngine.prototype.steer
}

// Antigravity eagerly loads ACP MCP tools and drops the largest declarations
// when they exceed its context budget. Keep message_bot small while preserving
// its input schema and the host's normal authorization and delivery path.
const antigravityMessageHints = {
  to: 'Exact name from list_bots.',
  conversation: 'Existing recipient session ID.',
  work_item_id: 'Existing work item for follow-up.',
  reply_to: 'me replies here. user replies to the user.',
  when: 'queue starts a separate turn.',
  request_id: 'Same ID and content checks delivery without resending.',
}

function antigravityTool(tool) {
  if (tool.name !== 'message_bot' || !tool.parameters?.properties) return tool
  const { parameters } = tool
  const properties = Object.fromEntries(Object.entries(parameters.properties).map(([name, schema]) => [
    name, { ...schema, description: antigravityMessageHints[name] },
  ]))
  return { ...tool, description: 'Send a message to another Bot. Follow the team handoff rules.',
    parameters: { ...parameters, properties } }
}

export class WorkspaceAgentAdapter extends LocalAgentAdapter {
  slashInputs = new WeakMap()
  terminalLeases = new TerminalLeases()
  fallbackAdapters = new Map()

  fallbackAgent(key, ref) {
    let routes = this.fallbackAdapters.get(key)
    if (!routes) this.fallbackAdapters.set(key, routes = new Map())
    let adapter = routes.get(ref)
    if (!adapter) {
      const records = new Map()
      adapter = new WorkspaceAgentAdapter({
        ...this.deps,
        record: id => records.get(id),
        saveRecord: (id, record) => records.set(id, record),
        patchRecord: (id, patch) => {
          const record = records.get(id)
          if (record) Object.assign(record, patch)
        },
        onBackground: () => false,
      })
      routes.set(ref, adapter)
    }
    return adapter
  }

  async closeFallbackAgents(key) {
    const routes = this.fallbackAdapters.get(key)
    if (!routes) return
    this.fallbackAdapters.delete(key)
    await Promise.all([...routes.values()].map(adapter => adapter.dispose()))
  }

  async ensureMcp(live, toolsForStep) {
    const admitted = toolsForStep()
    const catalog = this.deps.rt.connectorTools
    live.tools = () => catalog.current(admitted, live.sessionId)
    if (live.mcp) return live.mcp
    const bridge = new LoopbackMcp(() => {
      const tools = live.tools()
      catalog.listed(live.sessionId, this.deps.exposedRoute ?? live.route, tools)
      return live.route === 'local-antigravity' ? tools.map(antigravityTool) : tools
    }, ({ name, arguments: args, callId }) => {
      const tool = live.tools().find(entry => entry.name === name)
      // A turn the CLI runs by itself may call before the Session turn that shows it
      // starts; that turn hands the call to the loop, which checks it like any other.
      if (live.dead || (live.state === 'idle' && live.background === undefined) || !tool) {
        return Promise.resolve({ text: '该工具未获当前会话授权。', isError: true })
      }
      const dshCallId = 'godbot-' + callId
      if (tool.connector) catalog.calls.set(dshCallId, { tool, sessionId: live.sessionId, botId: catalog.rt.selfOf(live.sessionId) })
      return new Promise(resolve => {
        live.pending.set(dshCallId, { name, mcpCallId: callId, resolve })
        live.push({ type: 'call', name, args, dshCallId })
      }).finally(() => catalog.calls.delete(dshCallId))
    })
    await bridge.listen()
    live.mcp = bridge
    return bridge
  }

  providerInfo(route) {
    const account = sandboxRouteInfo(route)
    if (account) return { id: route, name: this.sandboxes?.routes().find(row => row.route === route)?.name ?? account.accountId }
    return super.providerInfo(route)
  }
  async *stream(options) {
    const sandbox = sandboxRouteInfo(options.provider)
    if (sandbox && this.sandboxes) {
      const nested = this.sandboxes.get(options.sessionId, options.provider, this.deps)
      const release = this.terminalLeases.enter(String(options.sessionId))
      try { yield* nested.streamChat({ ...options, provider: sandbox.base }) } finally { release() }
      return
    }
    if (this.sandboxes && options.sessionId) {
      const part = String(options.sessionId)
      const binding = this.deps.record(part)
      const bot = this.sandboxes.botFor(part)
      if (binding?.accountProfileId || bot?.accountProfileId || this.sandboxes.changes.has(bot?.id))
        throw new Error('当前 Bot 已绑定沙箱账号，无法从本机打开此会话。')
    }
    const release = this.terminalLeases.enter(String(options.sessionId))
    const fallback = options[FAILOVER_NATIVE]
    const adapter = fallback ? this.fallbackAgent(fallback, `${options.provider}/${options.model}`) : this
    try { yield* adapter.streamChat(options) } finally { release() }
  }
  observe(live, event) {
    if (event.late === true && event.trace?.type === 'tool') {
      this.deps.rt?.executionHistory?.recordLateTool(live.sessionId, event.trace)
      return true
    }
    return super.observe(live, event)
  }
  async *drain(live, options) {
    const rt = this.deps.rt
    const history = rt?.executionHistory
    if (!history && !rt?.noteNativeTool) {
      yield* super.drain(live, options)
      return
    }
    const next = live.next
    live.next = () => {
      const wait = next()
      return { drop: wait.drop, event: wait.event.then(event => {
        // Match the workspace drain's turn fence. Trace-only events produce no model chunks.
        if (event.trace && !options.signal?.aborted && !live.dead &&
            (event.turnId === undefined || live.turnTag === undefined || event.turnId === live.turnTag)) {
          // The CLI's own tools run inside this one model request: the turn's live work
          // (the group's member status included) follows them as they start and end.
          try { rt.noteNativeTool?.(live.sessionId, event.trace) } catch (error) { rt.warn?.('godbot: native tool progress: %s', error) }
          if (history) {
            history.record(live.sessionId, event.trace)
            if (event.type === 'activity') return { ...event, text: toolReference(event.text, event.trace.id) }
          }
        }
        return event
      }) }
    }
    try { yield* super.drain(live, options) } finally { live.next = next }
  }
  async maintain(id, signal, work) {
    const release = this.terminalLeases.enter(String(id))
    try { return await super.maintain(id, signal, work) } finally { release() }
  }
  async dispose(options) {
    if (options?.recover) {
      // Stop the DSH driver before its native transport closes. On disposal,
      // the inbox and the work's reply route belong to the next runtime.
      for (const live of this.live.values()) {
        if (live.state === 'idle') continue
        try {
          this.deps.rt?.ctx.get('agents')?.get(live.sessionId)?.cancel({ kind: 'disposed' }, { keepInbox: true })
        } catch { /* The typed adapter outcome covers a driver already detaching. */ }
      }
    }
    await Promise.all([this.terminalLeases.dispose(), super.dispose(options),
      ...[...this.fallbackAdapters.keys()].map(key => this.closeFallbackAgents(key)),
    ])
  }
  readCodexExecutionHistory(binding) {
    return this.withCodexHistory(binding, [], (peer, signal) => readBoundCodexHistory(peer, binding, { signal, toolOf: item => {
      const tool = codexTool(item)
      if (!tool) return
      const status = item.status === 'inProgress' ? 'started' : codexToolStatus('item/completed', item)
      return codexExecution(item, tool[0], status, tool[2])
    } }))
  }
  readCodexInboxDelivery(binding, id) {
    return this.withCodexHistory(binding, undefined, (peer, signal) => readBoundCodexDelivery(peer, binding, id, signal))
  }
  async withCodexHistory(binding, fallback, read) {
    if (this.disposed || binding?.route !== 'local-codex-cli' || !binding.cliSessionId || !binding.cwd) return fallback
    const engine = this.engine(binding.route)
    // Keep the read-only probe from closing a live or newly opened thread.
    const request = { engine, controller: new AbortController(), done: Promise.withResolvers() }
    this.sideRequests.add(request)
    const signal = AbortSignal.any([request.controller.signal, AbortSignal.timeout(4000)])
    let onAbort
    const aborted = new Promise((_, reject) => {
      onAbort = () => reject(signal.reason)
      signal.addEventListener('abort', onAbort, { once: true })
    })
    try {
      const peer = await Promise.race([engine.ensure(), aborted])
      return await read(peer, signal)
    } catch {
      return fallback
    } finally {
      signal.removeEventListener('abort', onAbort)
      if (!this.engineInUse(engine, request)) await engine.close?.().catch(() => {})
      this.sideRequests.delete(request)
      request.done.resolve()
    }
  }
  async detachForTerminal(live) {
    const session = live.engineSession
    clearTimeout(live.idle)
    // Unsubscribe only this Bot when other threads share the native process.
    if (session && live.spec.kind === 'codex' && live.engine.peer) {
      await live.engine.peer.request('thread/unsubscribe', { threadId: live.cliSessionId }, { timeout: 10_000 })
    }
    if (session && live.spec.kind === 'acp') {
      const worker = live.engine.workerOf(session) ?? live.engine
      if (worker.caps.close) {
        await worker.peer.request('session/close', { sessionId: live.cliSessionId }, { timeout: 10_000 })
      } else if (worker.sessions.size > 1) {
        throw new Error('该 ACP 进程尚在服务其他会话，无法独立释放此会话。')
      }
    }
    const child = session?.child
    const exited = child && child.exitCode === null && child.signalCode === null
      ? once(child, 'exit', { signal: AbortSignal.timeout(10_000) }) : undefined
    await Promise.all([exited, this.closeLive(live, { idle: true, cause: 'terminal-handoff' })])
  }
  recordOf(live, extra) {
    const record = super.recordOf(live, extra)
    const bound = this.deps.record(live.sessionId)?.terminalSessionId
    if (bound) record.terminalSessionId = bound
    return record
  }
  rollbackUnread(live, id) {
    const expected = this.deps.record(id)?.terminalSessionId
    if (live.engineSession?.resumeMissing && (this.deps.sandbox || (expected && live.cliSessionId === expected))) {
      live.handed = live.handedBefore
      this.deps.saveRecord(id, this.recordOf(live))
      return
    }
    super.rollbackUnread(live, id)
  }
  async *streamChat(options) {
    const request = teamSlashMessage(options.messages)
    if (!request || ['session-title', 'compaction'].includes(options.purpose)) {
      yield* super.stream(options)
      return
    }
    if ((this.deps.exposedRoute ?? options.provider) !== request.route) throw new Error('Bot 切换了 Agent，请重新选择命令。')
    // A fresh signal isolates simultaneous/private conversations, including
    // nested or retried calls that happen to share the same outer signal.
    const signal = options.signal ? AbortSignal.any([options.signal]) : new AbortController().signal
    const cwd = await this.deps.cwdFor(String(options.sessionId))
    const commands = await this.deps.slashCatalog(request.route, cwd, options.sessionId)
    const delivery = { command: resolveSlash(commands, request.name, request.args) }
    this.slashInputs.set(signal, delivery)
    try {
      let sessionUsage
      for await (const chunk of super.stream({ ...options, signal })) {
        if (chunk.type === 'block-end' && chunk.block.type === 'text' && delivery.report?.text === chunk.block.text)
          sessionUsage = delivery.report.sessionUsage
        if (chunk.type === 'finish' && chunk.reason.kind === 'stop' && sessionUsage) {
          // Persist a structured receipt on this assistant message. Never add
          // numbers to the model prompt or append markup to the CLI's stdout.
          yield { ...chunk, replayState: { response: { godbotClaudeSessionUsage: sessionUsage } } }
        } else yield chunk
      }
    } finally {
      this.slashInputs.delete(signal)
      if (delivery.control?.usageDelivery === delivery) delete delivery.control.usageDelivery
      const live = delivery.refreshInstructions
      if (live && !live.dead) {
        // The workspace marked its runtime preamble as delivered, but a raw native
        // command cannot carry it. Reattach the team instructions to the next
        // ordinary input without rewinding tool acknowledgements or user turns.
        live.promptHash = undefined
        this.deps.saveRecord(live.sessionId, this.recordOf(live))
      }
    }
  }

  sendInput(live, input, signal, effort, settled, inboxDelivery) {
    const delivery = this.slashInputs.get(signal)
    if (!delivery) return super.sendInput(live, input, signal, effort, settled, inboxDelivery)
    // Godbot prepends replay and runtime context, so forwarding that string
    // would make the CLI read a slash command as prose. Codex accepts metadata
    // alongside its ordinary text and retains the entire replay in that case.
    this.slashInputs.delete(signal)
    const { command } = delivery
    if (live.spec.kind === 'claude' && ['usage', 'cost', 'stats'].includes(command.name)) {
      delivery.control = live.engine.controls.get(live.engineSession)
      if (delivery.control) delivery.control.usageDelivery = delivery
    }
    if (!command.skillPath && Array.isArray(input) &&
      (input.length !== 1 || input[0]?.text !== command.text)) delivery.refreshInstructions = live
    return super.sendInput(live, slashInput(command, input), signal, effort, settled, inboxDelivery)
  }

  async listModels(route) {
    if (this.sandboxes && sandboxRouteInfo(route)) {
      const target = sandboxRouteInfo(route)
      if (!this.sandboxes.routes().some(row => row.route === 'local-sandbox-' + target.kind + '-' + target.accountId)) return []
      const { rows: reported = [], supportsImages } = this.sandboxes.models.get(route) ?? {}
      const ids = new Set(['default', ...reported.map(row => row.id), ...this.deps.usedModels(route)])
      return [...ids].map(id => {
        const row = reported.find(row => row.id === id) ?? { id, provider: route, name: id === 'default' ? 'CLI default' : id }
        const inputModalities = nativeInputModalities(row.inputModalities, supportsImages)
        return inputModalities === undefined ? row : { ...row, inputModalities }
      })
    }
    const rows = await super.listModels(route)
    const reasoning = this.modelCache.has(route) && this.engines.get(route)?.defaultReasoning
    return reasoning ? rows.map(row => row.id === 'default' ? { ...row, reasoning } : row) : rows
  }

  async resolveModel(route, model) {
    if (this.sandboxes && sandboxRouteInfo(route)) {
      const rows = await this.listModels(route)
      if (!rows.length) throw new Error('该沙箱账号当前不可用。')
      const selected = rows.find(row => row.id === model)
      const inputModalities = selected === undefined
        ? nativeInputModalities(undefined, this.sandboxes.models.get(route)?.supportsImages)
        : selected.inputModalities
      return { ...selected, provider: route, id: model, name: selected?.name ?? model,
        ...(inputModalities === undefined ? {} : { inputModalities }),
        context: { contextWindow: DEFAULT_CONTEXT_WINDOW } }
    }
    if (ENGINES[route]?.kind === 'claude' && !this.modelCache.has(route)) await this.probeModels(route)
    return super.resolveModel(route, model)
  }
}

export function install(rt) {
  const { ctx, state } = rt
  // state.localAgents is replaced by the state load after install; read it
  // each time instead of holding the pre-load object.
  const store = () => {
    const live = state.localAgents ??= { custom: [], sessions: {} }
    live.custom ??= []
    live.sessions ??= {}
    return live
  }

  const customAgents = () => store().custom
  const customRouteId = () => store().custom.map(agent => customRoute(agent.id))
  const sandboxes = new SandboxTeamAgents(rt, { adapterFor: deps => new WorkspaceAgentAdapter(deps),
    engineFor: (...args) => sandboxTeamEngine(...args, { Acp: WorkspaceAcpEngine, Codex: WorkspaceCodexEngine }),
  })
  const allRoutes = () => [...Object.keys(ENGINES), ...customRouteId(), ...sandboxes.routes().map(row => row.route)]

  // Only CLIs found on this machine get a route; the scan result feeds the page.
  const found = new Map()
  let disposed = false
  async function scan() {
    await refreshSearchDirs()
    if (disposed) return []
    for (const route of Object.keys(ENGINES)) {
      const spec = ENGINES[route]
      const path = findEngineExecutable(spec, findExecutable)
      if (path === undefined) found.delete(route)
      else if (found.get(route)?.path !== path) found.set(route, { route, name: spec.name, path, version: undefined, signIn: spec.signIn })
    }
    applyRoutes()
    return [...found.values()]
  }
  async function probeVersions() {
    await Promise.all([...found.values()].map(async (entry) => {
      if (entry.version !== undefined) return
      const spec = ENGINES[entry.route]
      const result = await probeVersion(entry.path, spec.version ?? ['--version'], cleanEnv(spec.env ?? {})).catch(() => undefined)
      entry.version = result?.version
    }))
  }
  // Asked only when the list of CLIs is about to show, never at start or for a menu.
  async function probeSignIns() {
    await Promise.all([...found.values()].map(async (entry) => {
      if (entry.signedIn !== undefined && Date.now() - entry.signedInAt < SIGNED_IN_TTL_MS) return
      entry.signedIn = await probeSignIn(entry.path, ENGINES[entry.route].signedIn)
      entry.signedInAt = Date.now()
    }))
  }
  // A signed-out CLI or a slow one never holds back the list for long: each check is bounded.
  async function freshList() {
    await Promise.all([probeVersions(), probeSignIns()])
    return { available: supported(), detected: [...detected(), ...sandboxes.routes()], custom: customView() }
  }

  async function slashCatalog(route, cwd, sessionId) {
    const sandbox = sandboxRouteInfo(route)
    if (sandbox) sandboxes.validate(sandboxes.botFor(sessionId), route, { part: sessionId })
    const options = { agent: sandbox?.base ?? route, cwd, executable: found.get(route)?.path, liveOnly: Boolean(sandbox) }
    const live = sandbox ? sandboxes.parts.get(String(sessionId))?.adapter.live.get(sessionId) : adapter.live.get(sessionId)
    const session = live?.engineSession
    if (session && !session.dead && live.route === (sandbox?.base ?? route) && live.cwd === cwd) {
      const control = live.engine.controls?.get(session)
      if (control) {
        await control.readMetadata()
        if (control.commands?.length) return listSlashCommands({ ...options, commands: control.commands })
      }
      if (live.spec.kind === 'acp') {
        const worker = live.engine.workerOf(session) ?? live.engine
        const names = worker.commands.get(session.acpSessionId)
        const commands = names && acpMenus.get(names)
        if (commands?.length) return listSlashCommands({ ...options, commands })
      }
    }
    return listSlashCommands(options)
  }
  const adapter = new WorkspaceAgentAdapter({
    slashCatalog,
    rt,
    customAgents,
    findExecutable,
    spawnEngine: (...args) => {
      const engine = spawnEngine(...args)
      engine.handedToTerminal = nativeId => Object.values(store().sessions).some(record => record.terminalSessionId === nativeId)
      return engine
    },
    usedModels: route => usedRefs().map(ref => splitRef(ref)).filter(used => used?.provider === route).map(used => used.model),
    // The Bot's own picks for its model's options (speed and the like), read at the
    // start of every turn, in its own chat and in its groups alike.
    modelOptions: sessionId => rt.botOf(rt.selfOf(sessionId))?.modelOptions,
    record: sessionId => store().sessions[sessionId],
    saveRecord: (sessionId, record) => {
      store().sessions[sessionId] = record
      void rt.save().catch(() => {})
    },
    recordUsage: entry => rt.recordUsage?.(entry),
    // What a Bot's CLI says by itself shows in a turn of its own (delivery.js); sandbox
    // parts get this with the rest of these deps.
    onBackground: (sessionId, background) => rt.deliverBackground?.(sessionId, background) ?? false,
    // A change to a CLI's background tasks changes `work.background` with no Session
    // event of its own: the feed tells the windows and the phone to read the team again.
    onBackgroundTasks: () => rt.liveChanged?.(),
    // A change that rides along with the next save: the CLI reports its context on
    // every model call.
    patchRecord: (sessionId, patch) => {
      const record = store().sessions[sessionId]
      if (record !== undefined) Object.assign(record, patch)
    },
    presetFor: (sessionId, { terminal = false } = {}) => {
      const bot = rt.botOf(rt.selfOf(sessionId))
      const room = rt.roomOf(rt.groupOwners.get(sessionId)?.roomId)
      const assigned = room?.permission ?? bot?.permission
      if (assigned === 'read-only') return assigned
      const enforced = terminal ? undefined : rt.governance?.nativePreset(sessionId)
      if (enforced === 'read-only') return enforced

      // DSH pins policy to the chat when it creates or restores the session.
      // Read that policy on launch and approval, including for inherited Bots.
      try {
        const session = serviceOf(ctx, 'sessions')?.get(sessionId)
        const permissions = serviceOf(ctx, 'permissionPresets')
        const effective = session && permissions?.current(session)
        if (effective === 'read-only') return effective
        if (effective && effective !== 'custom' && effective !== 'auto') {
          const { sandbox, approval } = permissions.resolve(effective)
          if (sandbox === 'read-only') return sandbox
          if (sandbox === 'workspace-write' && approval === 'ask') return sandbox
          // A narrower Bot or room assignment can still be applying. Only a
          // verified full-access bundle without such an assignment can auto-approve.
          if (enforced === undefined && effective === 'danger-full-access' && (!assigned || assigned === effective) &&
              sandbox === effective && approval === 'never') return effective
        }
        if (session && serviceOf(ctx, 'sandboxPolicy')?.resolve({ session }).mode === 'read-only') return 'read-only'
      } catch { /* An unavailable policy cannot authorize automatic approval. */ }
      // The standard workspace mode keeps tool requests on the host approval
      // path. A detached terminal cannot represent that path for custom policies.
      return terminal ? 'custom' : 'workspace-write'
    },
    cwdFor: async (sessionId) => {
      try {
        const agent = await rt.resolveAgent(sessionId)
        return agent.session.header?.cwd ?? rt.workDirOf?.({ botId: rt.selfOf(sessionId), roomId: rt.groupOwners.get(sessionId)?.roomId }) ?? rt.teamFolder?.() ?? tmpdir()
      } catch {
        return rt.teamFolder?.() ?? tmpdir()
      }
    },
    probeCwd: () => mkdtempSync(join(tmpdir(), 'godbot-probe-')),
    toolsFor: (options) => {
      const names = new Set([...rt.teamTools.map(def => def.name), 'approve_agent_action'])
      return rt.connectorTools.forStep(options, names)
    },
  })

  adapter.sandboxes = sandboxes
  rt.closeFailoverAgent = async (turn, backup) => {
    let deadline
    try {
      const close = backup ? adapter.closeFallbackAgents(turn.nativeKey) : adapter.closeSession(turn.id, 'Agent failover')
      return await Promise.race([
        close.then(() => true, () => false),
        new Promise(resolve => { deadline = setTimeout(() => resolve(false), 1500) }),
      ])
    } finally { clearTimeout(deadline) }
  }
  rt.disposeFailoverAgent = turn => adapter.closeFallbackAgents(turn.nativeKey).catch(() => {})
  rt.refreshPrimaryAfterFailover = (id, provider) => {
    const record = store().sessions[id]
    if (record?.route !== provider) return
    delete record.handedId
    void rt.save().catch(() => {})
  }
  // A native terminal someone has taken over dies with the plugin: an automatic
  // update waits until every one has been handed back.
  rt.addUpdateBlocker?.(() => {
    const terminals = adapter.terminalLeases.claims.size
    return terminals > 0 ? { kind: 'terminals', count: terminals } : null
  })
  rt.restartNativeWork = () => {
    const adapters = [adapter, ...Array.from(sandboxes.parts.values(), entry => entry.adapter),
      ...Array.from(adapter.fallbackAdapters.values()).flatMap(routes => [...routes.values()])]
    const work = []
    for (const current of adapters) {
      for (const sessionId of current.terminalLeases.claims.keys()) work.push({ kind: 'terminal', sessionId })
      for (const [sessionId, live] of current.live) {
        if (!current.backgroundWork(sessionId)) continue
        const count = live.engineSession === undefined ? 0 : live.engine.backgroundTasks?.(live.engineSession)?.length ?? 0
        work.push({ kind: 'background', sessionId, count: count || 1 })
      }
    }
    return work
  }
  let registration
  // A message that arrives during handoff stays in its original DSH step, even
  // if its source is another agent or a scheduled job. Release resumes it once.
  ctx.on('agent/pre-step', async ({ agent, signal }, next) => {
    await adapter.terminalLeases.waitForChat(agent.session?.id ?? agent.id, signal)
    return next()
  }, { prepend: true })
  ctx.on('session/event', (session, event) => {
    if (!['permission/preset', 'sandbox/mode', 'approval/policy'].includes(event.type)) return
    const owner = sandboxes.parts.get(String(session.id))?.adapter ?? adapter
    const live = owner.live.get(session.id)
    if (live?.preset !== 'danger-full-access') return
    // The native process can retain full access while its turn is open. Allow
    // the synchronous preset writes to settle before checking the new bundle.
    queueMicrotask(() => {
      if (disposed || owner.live.get(session.id) !== live || owner.deps.presetFor(session.id) === live.preset) return
      void owner.closeSession(session.id, '会话权限已收紧，请在新的权限下重新运行。').catch(error =>
        rt.warn?.('Godbot could not close a native session after permission changed: %s', error.message))
    })
  })
  // A local agent CLI reads only Godbot's part of the prompt: DSH's own sections and
  // contexts describe DSH's tools, approvals and sandbox, which the CLI does not
  // have; it keeps its own. The memory moves to the runtime context, which reaches
  // the CLI as a note with its next input whenever it changes, so the instructions
  // stay the same for the whole conversation.
  ctx.on('system-prompt/assemble', async (_assembly, context, next) => {
    const assembly = await next()
    const provider = context?.modelSelection?.provider
    if (typeof provider !== 'string' || !isLocalAgentRoute(provider)) return assembly
    return localAgentPresentation(assembly)
  }, { prepend: true })
  const llm = () => serviceOf(ctx, 'llm')
  const supported = () => typeof llm()?.registerAdapter === 'function'
  const usedRefs = () => [...new Set(Object.values(state.bots ?? {}).flatMap(bot => [bot.model, bot.appliedModel, ...(bot.failover?.agents ?? [])]).filter(Boolean))]
  // A route a Bot runs on stays registered when its CLI goes away: the turn then fails
  // with the repair card, and nothing moves the Bot to another run mode by itself.
  const servedRoutes = () => [...new Set([...found.keys(), ...customRouteId(), ...sandboxes.routes().map(row => row.route), ...sandboxes.pendingRoutes, ...usedRefs().map(ref => splitRef(ref)?.provider).filter(isLocalAgentRoute)])]
  // DSH announces every registration and every `replace` as `llm/adapters-updated`, and
  // each open window answers it by reading the model catalog and the settings again. A
  // scan (the Local agents page, the phone, usage) finds the same routes almost always,
  // so the routes are handed over only when the set differs from the one registered.
  let registered
  function applyRoutes() {
    if (!supported()) return
    const routes = servedRoutes()
    const key = JSON.stringify([...routes].sort())
    if (registration !== undefined && key === registered) return
    // The initial registration needs at least one provider; an empty replace
    // is legal and keeps the adapter registered with zero routes.
    if (registration === undefined) {
      if (routes.length === 0) return
      registration = llm().registerAdapter(routes, adapter)
    } else registration.replace(routes)
    registered = key
  }
  // Custom agents hold a route whether or not their command resolves yet; a
  // missing one fails at prompt time with a typed error.
  applyRoutes()
  const initialScan = scan()
  // Custom agents arrive with the state load; their routes register then too.
  void rt.load?.().then(() => { if (!disposed) applyRoutes() }).catch(() => {})
  // The callback returns the disposer: running adapter.dispose() inside the
  // setup would leave the adapter disposed from the moment it installs.
  // Signing a CLI in from the page (sign-in.js). Its sign-in terminals are its own,
  // apart from the Bots' terminals.
  let loginTerminals
  const signIns = createLocalSignIn({
    target: (route) => {
      const entry = found.get(route)
      return entry === undefined ? undefined : { route, spec: ENGINES[route], path: entry.path }
    },
    probe: async (route) => {
      const entry = found.get(route)
      if (entry === undefined) return null
      const result = await probeSignIn(entry.path, ENGINES[route].signedIn)
      entry.signedIn = result
      entry.signedInAt = Date.now()
      return result
    },
    signedIn: async (route) => {
      // A CLI process that ran before the sign-in may still hold the old credential.
      for (const live of [...adapter.live.values()]) {
        if (live.route === route && live.state === 'idle' && live.pending.size === 0) await adapter.closeLive(live, { idle: true }).catch(() => {})
      }
      rt.unblockBots?.({ localSignedIn: route })
    },
    terminals: () => {
      const subprocess = ctx.get?.('subprocess')
      if (!subprocess?.spawnTerminal) return undefined
      loginTerminals ??= new TerminalService(subprocess, { replayBytes: 256 * 1024, scrollback: 500 })
      return loginTerminals
    },
  })

  ctx.effect(() => async () => {
    disposed = true
    registration?.()
    await signIns.dispose()
    await Promise.all([initialScan, adapter.dispose({ recover: true }), sandboxes.dispose({ recover: true }),
      loginTerminals?.dispose().catch(() => {})])
  }, 'godbot: local agents')

  // ---------------------------------------------------------------------------
  // Helpers the rest of the host asks.

  const isLocalAgentRef = ref => isLocalAgentRoute(splitRef(ref)?.provider ?? '')
  // What a ref runs on: the local agent's route, or 'model' for Godbot's own models.
  // Two refs with the same answer share a conversation; two with different ones never do.
  const engineOf = (ref) => {
    if (!ref) return undefined
    return isLocalAgentRef(ref) || rt.isRemoteAgentRef?.(ref) ? splitRef(ref).provider : 'model'
  }
  // The model the Bot asked for decides, not the one last applied, which lags behind it.
  const engineOfBot = bot => engineOf(bot?.model ?? bot?.appliedModel)
  const localAgentOf = (bot) => {
    const ref = bot?.model ?? bot?.appliedModel
    return ref !== undefined && isLocalAgentRef(ref) ? ref : undefined
  }
  const isLocalAgentSession = (sessionId) => {
    const bot = rt.botOf(rt.selfOf(sessionId))
    return bot !== undefined && localAgentOf(bot) !== undefined
  }

  // ---------------------------------------------------------------------------
  // approve_agent_action: served only to abot sessions; the CLI's permission
  // prompts arrive through it as an ordinary approval card. It stays off
  // rt.teamTools (the catalog every Bot gets) and joins the scope only for a
  // local-agent Bot.

  rt.localAgentTools = [defineTool({
    name: 'approve_agent_action',
    description: 'Ask the user to approve an action you want to take: running a command, changing files, or reaching the network. The agent runtime asks this on your behalf when its own permission system wants a decision.',
    parameters: {
      action: { type: 'string', required: true, description: 'What the action does, in one line' },
      detail: { type: 'string', description: 'The exact command, paths, or arguments, when it helps the decision' },
    },
    output,
    localAgentOnly: true,
    async execute(args, exec) {
      const approval = ctx.get?.('approval')
      if (approval === undefined || exec.agent?.session === undefined) return 'denied: approvals are not available here'
      const text = `${args.action}${args.detail ? `\n${args.detail}` : ''}`
      const outcome = await approval.request({
        agent: exec.agent,
        toolName: exec.name,
        ...(exec.callId !== undefined ? { callId: exec.callId } : {}),
        reason: text.slice(0, 500),
        displayReason: { en: text.slice(0, 500) },
        ...(exec.signal ? { signal: exec.signal } : {}),
      })
      // The adapter decides the CLI's option from this structured result;
      // only an explicit {"decision":"allow"} counts.
      return JSON.stringify({ decision: outcome === 'allowed-once' ? 'allow' : 'deny' })
    },
  })]

  // ---------------------------------------------------------------------------
  // The Settings page's endpoints.

  const detected = () => [...found.values()].map(entry => ({ route: entry.route, name: entry.name, path: entry.path, version: entry.version ?? null, signIn: entry.signIn, signedIn: entry.signedIn ?? null, signInMethods: signIns.methodsOf(ENGINES[entry.route]) }))
  const customView = () => store().custom.map(agent => ({ ...agent, route: customRoute(agent.id) }))

  async function localAgentUsageCatalog() {
    await scan()
    return [
      ...Object.entries(ENGINES).map(([route, { name }]) => ({ route, name, installed: found.has(route) })),
      ...customView().map(({ route, name, command }) => ({ route, name, installed: Boolean(findExecutable(command)) })),
    ]
  }

  // The options one model of a local agent offers (core/local-agents/model-options.js),
  // or undefined for another kind of model. `probe` reads the CLI's catalog when
  // Godbot has not yet: a pick is checked against what the CLI lists.
  async function localModelOptions(ref, { probe = false } = {}) {
    const route = splitRef(ref)
    if (!route || !isBaseLocalRoute(route.provider) || sandboxRouteInfo(route.provider)) return undefined
    if (probe && !adapter.modelCache.has(route.provider) && servedRoutes().includes(route.provider))
      await adapter.probeModels(route.provider).catch(() => {})
    return adapter.optionsOf(route.provider, route.model)
  }

  // One CLI's models: the first look starts that CLI, later ones read what it said.
  const localAgentModels = async route => {
    const target = sandboxRouteInfo(route)
    if (!target) return servedRoutes().includes(route) ? adapter.probeModels(route) : []
    await sandboxes.probeModels(route, ENGINES[target.base])
    return adapter.listModels(route)
  }

  async function localAgentsEndpoint(endpoint, body) {
    switch (endpoint) {
      case 'local-agents': {
        await scan()
        return freshList()
      }
      case 'local-agent-refresh': {
        adapter.dropModelCache()
        sandboxes.models.clear()
        for (const entry of found.values()) delete entry.signedIn
        await scan()
        await rt.catalog?.({ fresh: true })
        return freshList()
      }
      case 'local-agent-login-start': {
        if (ENGINES[body.route] === undefined) throw new Error('This agent has no sign-in Godbot can run. Sign in the way its documentation describes.')
        await scan()
        return signIns.start({ route: body.route, method: body.method, cols: body.cols, rows: body.rows })
      }
      case 'local-agent-login-wait': return signIns.wait({ loginId: body.loginId, version: body.version, waitMs: body.waitMs })
      case 'local-agent-login-input': return signIns.input({ loginId: body.loginId, text: body.text })
      case 'local-agent-login-check': return signIns.check({ loginId: body.loginId })
      case 'local-agent-login-cancel': return signIns.cancel({ loginId: body.loginId })
      // The page's view of a sign-in terminal: the same calls as a Bot's terminal.
      case 'local-agent-login-term-read': {
        const { service, terminalId } = signIns.terminalOf(body.loginId)
        return service.read(terminalId, { cursor: Number(body.cursor) || 0, waitMs: Math.min(Number(body.waitMs) || 0, 5_000) })
      }
      case 'local-agent-login-term-write': {
        const { service, terminalId } = signIns.terminalOf(body.loginId)
        return service.write(terminalId, String(body.data ?? ''))
      }
      case 'local-agent-login-term-resize': {
        const { service, terminalId } = signIns.terminalOf(body.loginId)
        return service.resize(terminalId, Number(body.cols), Number(body.rows))
      }
      case 'local-agent-models': {
        const models = await localAgentModels(String(body.route ?? ''))
        await rt.catalog?.({ fresh: true })
        return models
      }
      case 'local-agent-add': {
        const clean = validateCustom(body)
        await refreshSearchDirs()
        if (findExecutable(clean.command) === undefined && !clean.command.includes('/') && !clean.command.includes('\\')) {
          throw new Error(`No program named ${clean.command} was found`)
        }
        const entry = { id: `agent-${Date.now().toString(36)}`, ...clean }
        store().custom.push(entry)
        applyRoutes()
        await rt.save()
        return { ...entry, route: customRoute(entry.id) }
      }
      case 'local-agent-update': {
        const entry = store().custom.find(agent => agent.id === body.id)
        if (entry === undefined) throw new Error('Unknown agent')
        const clean = validateCustom({ name: body.name ?? entry.name, command: body.command ?? entry.command, args: body.args ?? entry.args })
        Object.assign(entry, clean)
        adapter.dropModelCache(customRoute(entry.id))
        await rt.save()
        return { ...entry, route: customRoute(entry.id) }
      }
      case 'local-agent-remove': {
        const at = store().custom.findIndex(agent => agent.id === body.id)
        if (at === -1) throw new Error('Unknown agent')
        store().custom.splice(at, 1)
        applyRoutes()
        await rt.save()
        return customView()
      }
      default:
        throw new Error(`Unknown endpoint ${endpoint}`)
    }
  }

  const partAdapter = id => sandboxes.parts.get(String(id))?.adapter ?? adapter
  const isSandboxPart = id => Boolean(store().sessions[String(id)]?.accountProfileId || sandboxes.botFor(String(id))?.accountProfileId)
  const maintenance = (method, id, ...args) => {
    if (!isSandboxPart(id)) return adapter[method](String(id), ...args)
    // ACP native resume and its authenticated bridge are owned by normal chat.
    // Never let background host probes or a fallback model operate on this part.
    throw new Error('该账号的后台上下文操作尚未开放，请在沙箱对话中继续。')
  }
  Object.assign(rt, {
    sandboxBotFields: (model, cwd) => sandboxes.savedBotFields(model, cwd),
    bindSandboxBot: req => sandboxes.bind(req),
    registerSandboxRoutes: applyRoutes,
    syncSandboxRoutes: async () => {
      sandboxes.models.clear()
      applyRoutes()
      if (!sandboxes.enabled()) {
        for (const [key, claim] of adapter.terminalLeases.claims) {
          if (isSandboxPart(key)) claim.controller.abort(new Error('沙箱账号已关闭。'))
        }
        await sandboxes.dispose()
      }
      await rt.catalog?.({ fresh: true })
    },
    assertSandboxBotIdle: id => {
      const keys = new Set([rt.chatOf(id), ...adapter.live.keys(), ...sandboxes.parts.keys(),
        ...adapter.terminalLeases.claims.keys(), ...adapter.terminalLeases.writers.keys(), ...(rt.groupOwners?.keys() ?? [])])
      for (const key of keys) {
        if (key !== rt.chatOf(id) && rt.selfOf(key) !== id) continue
        const live = partAdapter(key).live.get(key)
        const agent = rt.ctx.get?.('agents')?.get(key)
        if (adapter.terminalLeases.claims.has(key) || adapter.terminalLeases.writers.has(key) ||
            (live && (live.state !== 'idle' || live.pending.size || live.queue.length)) ||
            (agent && (agent.status && agent.status !== 'idle' || agent.inbox?.nextTurn?.length || agent.inbox?.nextStep?.length)) ||
            rt.waitsForApproval?.(key) || rt.live?.get(key)?.turn != null || rt.state.switching?.[key])
          throw new Error('请先结束该 Bot 的运行、队列、审批或终端，再切换账号。')
      }
    },
    validateSandboxPart: (bot, route, part) => sandboxes.validate(bot, route, { part }),
    localModelOptions,
    isLocalAgentRoute, isLocalAgentRef, engineOf, engineOfBot, localAgentOf, isLocalAgentSession,
    localAgentRoutes: allRoutes, localAgentsEndpoint, localAgentModels, localAgentUsageCatalog, slashCatalog,
    claimAgentTerminal: (botId, part) => claimTeamTerminal(rt, adapter, botId, part, partAdapter(part)),
    engineNameOf: ref => (isLocalAgentRef(ref) ? adapter.providerInfo(splitRef(ref).provider).name : `the model ${ref}`),
    closeLocalAgentSession: (sessionId, reason) => sandboxes.parts.has(String(sessionId)) ? sandboxes.closePart(sessionId, reason) : adapter.closeSession(sessionId, reason),
    readCodexExecutionHistory: binding => adapter.readCodexExecutionHistory(binding),
    nativeInboxBusy: id => partAdapter(id).inboxBusy(id),
    isCodexInboxRoute: provider => provider === 'local-codex-cli' || sandboxRouteInfo(provider)?.base === 'local-codex-cli',
    refreshInboxEfforts: async provider => {
      if (!isLocalAgentRoute(provider)) return
      adapter.dropModelCache(provider)
      if (sandboxRouteInfo(provider)) return localAgentModels(provider)
      await adapter.probeModels(provider)
    },
    codexInboxTarget: id => partAdapter(id).inboxTarget(id),
    readCodexInboxDelivery(id, binding, messageId) {
      // A native history lookup is pinned to the original account's adapter.
      if (binding.accountRoute) {
        try {
          const sandbox = sandboxes.get(id, binding.accountRoute, adapter.deps)
          return sandbox.readCodexInboxDelivery(binding, messageId)
        } catch { return }
      }
      if (!isSandboxPart(id)) return adapter.readCodexInboxDelivery(binding, messageId)
    },
    // The parts module's view of a CLI session's context, and the requests it makes of
    // the CLI when the conversation grows long: condense, write the handoff note, and
    // answer the context steward when the team has no model of its own.
    localAgentContext: sessionId => partAdapter(sessionId).contextOf(String(sessionId)),
    // A part whose CLI still works in the background (adapter.backgroundWork) is not
    // idle, though no turn of its Session runs.
    localAgentBackground: sessionId => partAdapter(sessionId).backgroundWork(String(sessionId)),
    // What that background work is (its CLI's background tasks, adapter.backgroundTaskView),
    // the end of one task's output, and one task's stop.
    localAgentBackgroundTasks: sessionId => partAdapter(sessionId).backgroundTaskView(String(sessionId)),
    localAgentTaskOutput: (sessionId, taskId) => partAdapter(sessionId).backgroundTaskOutput(String(sessionId), String(taskId)),
    localAgentStopTask: (sessionId, taskId) => partAdapter(sessionId).stopBackgroundTask(String(sessionId), String(taskId)),
    localAgentCompact: (sessionId, signal) => maintenance('compact', sessionId, signal),
    localAgentNote: (sessionId, text, signal) => maintenance('note', sessionId, text, signal),
    localAgentAsk: (sessionId, request) => maintenance('ask', sessionId, request),
    localAgentBadge: (ref) => {
      const provider = splitRef(ref)?.provider
      return provider !== undefined && isLocalAgentRoute(provider) ? provider : undefined
    },
  })
}
