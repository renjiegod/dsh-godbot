import { MarkdownText } from '#godbot-client-primitives'
import { createElement as h, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { Icon } from './chat-ui.js'
import { GodbotModal } from './modal.js'
import { ChevronDownIcon, ChevronRightIcon } from './team-ui/icons.js'
import { t } from './team-ui/i18n.js'
import { observeToolGroups } from './tool-call-groups.js'
import { emptyToolStore, executionTools, toolPollDelay } from './execution-tools.js'
import { processSegments, runningCalls } from './execution-segments.js'
import { skillNameFromPath, toolKind } from '../shared/tool-kind.js'
import { ProcessIcon, processLabel } from './team-ui/process-activity.js'

const labels = {
  running: '运行中',
  pending: '等待中',
  completed: '完成',
  failed: '失败',
  declined: '已拒绝',
  interrupted: '已中断',
}
const markdownLabels = { code: { copyLabel: '复制', copiedLabel: '已复制' }, footnotes: '脚注' }
const agentActions = {
  spawnAgent: 'Call an agent',
  sendInput: 'Send input to agent',
  sendMessage: 'Send message to agent',
  followupTask: 'Send follow-up task',
  interruptAgent: 'Interrupt agent',
  listAgents: 'List agents',
  wait: 'Wait for agents',
  closeAgent: 'Close agent',
  resumeAgent: 'Resume agent',
  interacted: 'Send input to agent',
}
const agentStatuses = {
  pendingInit: 'Pending',
  pending: 'Pending',
  waiting: 'Waiting',
  running: 'Running',
  completed: 'Completed',
  interrupted: 'Interrupted',
  errored: 'Failed',
  failed: 'Failed',
  declined: 'Declined',
  shutdown: 'Closed',
  closed: 'Closed',
  notFound: 'Agent not found',
}
const activeAgentStatuses = new Set(['pending', 'pendingInit', 'waiting', 'running'])

export const executionStyle = `
.gb-execution-inline { align-self: stretch; min-width: 0; margin: 2px 0; color: var(--bt-ink); font-size: 13px; line-height: 1.5; }
.gb-execution-inline > [hidden],
:is([data-chat-flow-kind=tool-call], [data-chat-flow-kind=assistant-step]):has(> [data-slot="conversation.chat.node"] > .gb-execution-inline[hidden]:only-child) { display: none !important; }
.gb-execution-button { min-height: 28px; padding: 3px 8px; border: 0; border-radius: 6px; background: transparent; color: var(--bt-ink-2); font: inherit; cursor: pointer; }
.gb-execution-button:hover, .gb-execution-button[aria-pressed=true] { background: var(--bt-hover); color: var(--bt-ink); }
.gb-execution-button:focus-visible, .gb-execution-tool > summary:focus-visible { outline: 2px solid var(--bt-accent); outline-offset: -2px; }
.gb-tool-group.gb-execution-button {
  display: inline-flex;
  width: fit-content;
  max-width: 100%;
  align-items: center;
  gap: 7px;
  min-height: 32px;
  padding: 5px 12px 5px 10px;
  border: 0.5px solid var(--bt-line);
  border-radius: 10px;
  background: var(--bt-card);
  color: var(--bt-ink-2);
  font-size: 13px;
  line-height: 20px;
  font-weight: 500;
  box-shadow: var(--bt-card-shadow);
  text-align: start;
  transition: background-color 0.14s ease, border-color 0.14s ease, color 0.14s ease;
}
.gb-tool-group.gb-execution-button:hover,
.gb-tool-group.gb-execution-button[aria-expanded=true] {
  background: var(--bt-hover);
  border-color: var(--bt-line-2);
  color: var(--bt-ink);
}
.gb-tool-group.gb-execution-button[aria-expanded=true] { margin-bottom: 6px; }
.gb-tool-group > svg { flex: none; width: 15px; height: 15px; color: var(--bt-ink-3); }
.gb-execution-list { display: grid; gap: 6px; min-width: 0; }
.gb-execution-list:has(> :is(.gb-execution-tool, .gb-execution-work-tool)) {
  gap: 0;
  border: 0.5px solid var(--bt-glass-rim, var(--bt-line));
  border-radius: 10px;
  background: var(--bt-card);
  box-shadow: var(--bt-card-shadow);
  overflow: hidden;
}
.gb-execution-list:has(> :is(.gb-execution-tool, .gb-execution-work-tool)) > :is(.gb-execution-tool, .gb-execution-work-tool) + :is(.gb-execution-tool, .gb-execution-work-tool) {
  border-top: 0.5px solid var(--bt-line);
}
.gb-execution-tool { min-width: 0; border: 0; border-radius: 0; }
.gb-execution-work-tool {
  display: flex;
  align-items: flex-start;
  gap: 6px;
  padding-inline-end: 10px;
  transition: background-color 0.12s ease;
}
.gb-execution-work-tool:has(> .gb-execution-tool[open]) {
  display: block;
  position: relative;
  padding-inline-end: 0;
}
.gb-execution-work-tool > .gb-execution-tool { flex: 1 1 0; min-width: 0; }
.gb-execution-work-tool:has(> .gb-execution-tool > summary:hover) { background: var(--bt-hover); }
.gb-execution-work-tool:has(> .gb-execution-tool[open] > summary:hover) { background: transparent; }
.gb-execution-work-tool > .gb-execution-tool[open] > summary:hover { background: var(--bt-hover); }
.gb-execution-work-tool:not(:has(> .gb-execution-tool[open])) > .gb-execution-tool > summary:hover { background: transparent; }
.gb-execution-work-tool > button {
  flex: none;
  min-height: 24px;
  height: 24px;
  margin-top: 6px;
  padding: 0 9px;
  border: 0.5px solid color-mix(in srgb, var(--bt-accent) 28%, transparent);
  border-radius: 999px;
  background: var(--bt-accent-soft, color-mix(in srgb, var(--bt-accent) 12%, transparent));
  color: var(--bt-accent);
  font: inherit;
  font-size: 12px;
  font-weight: 600;
  line-height: 1;
  white-space: nowrap;
  cursor: pointer;
  transition: background-color 0.14s ease, border-color 0.14s ease;
}
.gb-execution-work-tool:has(> .gb-execution-tool[open]) > button {
  position: absolute;
  inset-block-start: 6px;
  inset-inline-end: 10px;
  margin-top: 0;
  z-index: 1;
}
.gb-execution-work-tool > .gb-execution-tool[open] > summary {
  padding-inline-end: 90px;
}
.gb-execution-work-tool > button:hover {
  background: color-mix(in srgb, var(--bt-accent) 20%, transparent);
  border-color: color-mix(in srgb, var(--bt-accent) 44%, transparent);
}
.gb-execution-work-tool > button:focus-visible { outline: 2px solid var(--bt-accent); outline-offset: 2px; }
.gb-execution-tool[data-child] { padding-inline-start: 14px; }
:is(.gb-execution-tool > summary, .gb-execution-legacy) {
  display: flex;
  flex-wrap: nowrap;
  align-items: center;
  gap: 8px;
  min-height: 36px;
  padding: 6px 12px;
  list-style: none;
  box-sizing: border-box;
  transition: background-color 0.12s ease;
}
.gb-execution-tool > summary { cursor: pointer; }
.gb-execution-tool > summary::-webkit-details-marker { display: none; }
.gb-execution-tool > summary::after {
  content: '';
  width: 5.5px;
  height: 5.5px;
  flex: none;
  margin-inline-start: 2px;
  border: solid currentColor;
  border-width: 0 1.5px 1.5px 0;
  color: var(--bt-ink-3);
  transform: rotate(-45deg);
  transition: transform 0.16s ease, color 0.14s ease;
}
.gb-execution-tool[open] > summary::after { transform: rotate(45deg); }
.gb-execution-tool > summary:hover { background: var(--bt-hover); }
.gb-execution-tool > summary:hover::after { color: var(--bt-ink-2); }
:is(.gb-execution-tool > summary, .gb-execution-legacy) > span { margin: 0; min-width: 0; }
:is(.gb-execution-tool > summary, .gb-execution-legacy) > .gb-execution-trail {
  flex: none;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  margin-inline-start: auto;
  white-space: nowrap;
}
.gb-execution-tool > summary:not(:has(> .gb-execution-target, > .gb-execution-trail))::after {
  margin-inline-start: auto;
}
.gb-execution-action {
  flex: none;
  display: inline-flex;
  align-items: center;
  gap: 7px;
  color: var(--bt-ink);
  font-size: 13px;
  line-height: 20px;
  font-weight: 500;
  white-space: nowrap;
}
.gb-execution-action > svg { flex: none; width: 15px; height: 15px; color: var(--bt-ink-2); }
.gb-execution-name {
  flex: none;
  padding: 1px 6px;
  border-radius: 5px;
  background: var(--bt-tag-bg);
  color: var(--bt-tag-ink);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
  line-height: 17px;
  white-space: nowrap;
}
.gb-execution-tool:not([data-gb-tool-kind=tool]) .gb-execution-name {
  position: absolute;
  width: 1px;
  height: 1px;
  overflow: hidden;
  clip-path: inset(50%);
  white-space: nowrap;
}
.gb-execution-target {
  flex: 1 1 0;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12.5px;
  line-height: 18px;
  color: var(--bt-ink-2);
}
.gb-execution-state, .gb-execution-meta, .gb-execution-note { color: var(--bt-ink-2); font-size: 12px; }
.gb-execution-state {
  flex: none;
  padding: 1px 7px;
  border-radius: 999px;
  background: var(--bt-tag-bg);
  color: var(--bt-ink-2);
  font-size: 11.5px;
  line-height: 17px;
  font-weight: 500;
}
.gb-execution-tool:is([data-status=running], [data-status=pending]) .gb-execution-trail .gb-execution-state,
.gb-execution-state:is([data-agent-status=running], [data-agent-status=pendingInit], [data-agent-status=waiting]) {
  background: var(--bt-accent-soft, color-mix(in srgb, var(--bt-accent) 12%, transparent));
  color: var(--bt-accent);
}
.gb-execution-tool:is([data-status=failed], [data-status=interrupted]) .gb-execution-trail .gb-execution-state,
.gb-execution-state:is([data-agent-status=errored], [data-agent-status=failed], [data-agent-status=interrupted], [data-agent-status=notFound]),
.gb-execution-error { color: var(--bt-danger); }
.gb-execution-tool:is([data-status=failed], [data-status=interrupted]) .gb-execution-trail .gb-execution-state,
.gb-execution-state:is([data-agent-status=errored], [data-agent-status=failed], [data-agent-status=interrupted], [data-agent-status=notFound]) {
  background: var(--bt-danger-soft, color-mix(in srgb, var(--bt-danger) 12%, transparent));
}
.gb-execution-exit {
  padding: 1px 6px;
  border-radius: 5px;
  background: var(--bt-tag-bg);
  color: var(--bt-ink-2);
  font-size: 11.5px;
  line-height: 17px;
  font-variant-numeric: tabular-nums;
}
.gb-execution-exit[data-nonzero] {
  background: var(--bt-danger-soft, color-mix(in srgb, var(--bt-danger) 12%, transparent));
  color: var(--bt-danger);
}
.gb-execution-duration {
  font-size: 12px;
  line-height: 17px;
  color: var(--bt-ink-3);
  font-variant-numeric: tabular-nums;
}
.gb-execution-body {
  display: grid;
  gap: 10px;
  padding: 10px 12px 12px;
  border-top: 0.5px solid var(--bt-line);
  background: color-mix(in srgb, var(--bt-hover) 45%, var(--bt-card));
  min-width: 0;
}
.gb-execution-body h4 { margin: 0 0 4px; font-size: 12px; font-weight: 600; color: var(--bt-ink-2); }
.gb-execution-agent { display: grid; gap: 8px; min-width: 0; }
.gb-execution-agents { display: grid; gap: 8px; padding: 0; margin: 0; list-style: none; }
.gb-execution-agents > li { min-width: 0; padding: 8px 10px; border: 0.5px solid var(--bt-line); border-radius: 8px; background: var(--bt-main); }
.gb-execution-agent-heading { display: flex; align-items: baseline; justify-content: space-between; flex-wrap: wrap; gap: 4px 10px; }
.gb-execution-agent-heading strong,
.gb-execution-agent-id { min-width: 0; overflow-wrap: anywhere; }
.gb-execution-agent-id { display: block; color: var(--bt-ink-2); font-size: 11px; }
.gb-execution-agent-message { max-height: 18rem; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; margin: 0; }
.gb-execution-agents .gb-execution-agent-message { margin-top: 6px; }
.gb-execution-code { max-height: 14rem; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; box-sizing: border-box; margin: 0; padding: 8px 10px; border: 0.5px solid var(--bt-line); border-radius: 8px; background: var(--bt-main); font: 12px/1.5 ui-monospace, monospace; }
.gb-execution-code [data-diff=add] { color: var(--bt-green, #177246); }
.gb-execution-code [data-diff=remove] { color: var(--bt-danger); }
.gb-execution-note, .gb-execution-error { margin: 3px 0; overflow-wrap: anywhere; }
.gb-execution-process { display: grid; gap: 10px; min-width: 0; color: var(--bt-ink); font-size: 13px; line-height: 1.5; }
.gb-execution-process > .gb-execution-list > .gb-execution-text { overflow-wrap: anywhere; }
.gb-process-group { display: grid; gap: 6px; min-width: 0; }
@media (prefers-reduced-motion: reduce) {
  .gb-tool-group.gb-execution-button,
  .gb-execution-work-tool,
  .gb-execution-work-tool > button,
  :is(.gb-execution-tool > summary, .gb-execution-legacy),
  .gb-execution-tool > summary::after { transition: none; }
}
body[data-bt-effects=off] :is(.gb-tool-group.gb-execution-button, .gb-execution-work-tool, .gb-execution-work-tool > button, .gb-execution-tool > summary, .gb-execution-legacy, .gb-execution-tool > summary::after) {
  transition: none !important;
}
`

function useExecution(client, botId, sessionId, { turn, toolId, scope, expanded = true, running = false, live = false } = {}) {
  const [snapshot, setSnapshot] = useState({})
  const [refresh, setRefresh] = useState(0)
  const [loading, setLoading] = useState(false)
  const wasRunning = useRef(false)
  useEffect(() => {
    const settling = wasRunning.current && !running
    wasRunning.current = running
    if (!expanded && !running && !settling) {
      setLoading(false)
      return
    }
    let disposed = false, timer, seen, quiet = 0
    setLoading(true)
    const request = { action: 'execution.history', botId, sessionId,
      ...(turn != null ? { turn } : {}), ...(toolId != null ? { toolId } : {}), ...(scope ? { scope } : {}) }
    const load = async () => {
      try {
        const data = await client.dispatch(request)
        if (disposed) return
        // The same answer again draws nothing new.
        const key = JSON.stringify(data)
        if (key !== seen) {
          seen = key
          quiet = 0
          setSnapshot({ data })
        } else quiet += 1
        const inProgress = toolId == null
          ? data.running || data.turns?.some(item => item.running)
          : data.events?.some(item => item.status === 'running' || item.status === 'pending' ||
            item.agent?.agents?.some(agent => activeAgentStatuses.has(agent.status)))
        if (running || live && inProgress) timer = setTimeout(load, toolPollDelay(quiet))
      } catch {
        if (disposed) return
        seen = undefined
        setSnapshot({ error: true })
        if (running) timer = setTimeout(load, 1400)
      } finally {
        if (!disposed) setLoading(false)
      }
    }
    void load()
    return () => { disposed = true; clearTimeout(timer) }
  }, [client, botId, sessionId, turn, toolId, scope, expanded, running, live, refresh])
  return { ...snapshot, loading, reload: () => setRefresh(count => count + 1) }
}

// A turn can render tools in several assistant and host-tool cells; they share one store.
export function useExecutionTools(client, botId, sessionId, turn, enabled, withTurnState = false) {
  const key = JSON.stringify([botId, sessionId, turn])
  const store = useMemo(() => (enabled ? executionTools(client, botId, sessionId, turn) : emptyToolStore), [client, key, enabled])
  return useSyncExternalStore(store.subscribe, withTurnState ? store.readWithTurnState : store.read)
}

function press(text, onClick, props) {
  return h('button', { type: 'button', className: 'gb-execution-button', onClick, ...props }, text)
}

function literal(value) {
  if (typeof value === 'string') return value
  if (Array.isArray(value) && value.length && value.every(block => block?.type === 'text' && typeof block.text === 'string'))
    return value.map(block => block.text).join('\n')
  return JSON.stringify(value, null, 2)
}

function Code({ value, empty, diff }) {
  if (value == null || value === '') return h('p', { className: 'gb-execution-note' }, value === '' ? '空' : empty)
  const text = literal(value)
  if (!diff || typeof value !== 'string') return h('pre', { className: 'gb-execution-code', tabIndex: 0 }, text)
  const lines = text.split('\n')
  return h('pre', { className: 'gb-execution-code', tabIndex: 0 }, lines.map((line, index) => {
    const kind = line.startsWith('+') && !line.startsWith('+++') ? 'add'
      : line.startsWith('-') && !line.startsWith('---') ? 'remove' : undefined
    return h('span', { key: index, 'data-diff': kind }, line, index < lines.length - 1 ? '\n' : null)
  }))
}

function patchOf(file) {
  if (typeof file?.diff === 'string') return file.diff
  if (typeof file?.patch === 'string') return file.patch
  const hunks = Array.isArray(file?.hunks) ? file.hunks : [file]
  if (!hunks.length || !hunks.every(hunk => Array.isArray(hunk?.lines) && Number.isInteger(hunk.oldStart) &&
    Number.isInteger(hunk.oldLines) && Number.isInteger(hunk.newStart) && Number.isInteger(hunk.newLines))) return
  return hunks.map(hunk => [
    `@@ -${hunk.oldStart},${hunk.oldLines} +${hunk.newStart},${hunk.newLines} @@`, ...hunk.lines,
  ].join('\n')).join('\n')
}

function FileChanges({ changes }) {
  const files = Array.isArray(changes) ? changes : [changes]
  if (!files.length) return h('p', { className: 'gb-execution-note' }, '无文件变更')
  return h('div', { className: 'gb-execution-list' }, files.map((file, index) => {
    const path = typeof file === 'object' && file ? file.path ?? file.filePath ?? file.file_path : undefined
    const kind = file?.type ?? file?.kind?.type ?? (typeof file?.kind === 'string' ? file.kind : undefined)
    const patch = patchOf(file)
    const beforeAfter = file?.oldText != null || file?.newText != null
    return h('div', { key: index },
      path && h('p', { className: 'gb-execution-meta' }, [kind, path].filter(Boolean).join(' · ')),
      patch != null ? h(Code, { value: patch, diff: true }) : beforeAfter
        ? h('div', { className: 'gb-execution-list' },
          file.oldText != null && h(TraceField, { label: '修改前' }, h(Code, { value: file.oldText })),
          file.newText != null && h(TraceField, { label: '修改后' }, h(Code, { value: file.newText })))
        : h(Code, { value: file }))
  }))
}

function locationText(location) {
  return typeof location === 'string' ? location : typeof location?.path === 'string'
    ? location.path + (location.line != null ? ':' + location.line : '') : ''
}

// `target` is the host's name for a call it summarized without its input: the last
// resort, below any name the call carries itself.
function targetOf(tool) {
  const input = tool.input
  return (Array.isArray(tool.locations) && locationText(tool.locations[0])) || tool.text ||
    input?.file_path || input?.path || input?.query?.id || tool.target
}

function TraceField({ label, truncated, children }) {
  return h('div', null, h('h4', null, label), children, truncated &&
    h('p', { className: 'gb-execution-note' }, '记录超过保留上限，已截断。'))
}

function ToolOutput({ value, truncated }) {
  if (typeof value?.stdout !== 'string' && typeof value?.stderr !== 'string')
    return h(TraceField, { label: '输出', truncated }, h(Code, { value, empty: '未记录工具输出' }))
  const { stdout, stderr, ...rest } = value
  return h(TraceField, { label: '输出', truncated }, h('div', { className: 'gb-execution-list' },
    h(TraceField, { label: '标准输出' }, h(Code, { value: stdout, empty: '未记录标准输出' })),
    h(TraceField, { label: '标准错误' }, h(Code, { value: stderr, empty: '未记录标准错误' })),
    Object.keys(rest).length > 0 && h(Code, { value: rest })))
}

function AgentDetails({ agent, truncated, loaded }) {
  const { model, reasoningEffort, prompt } = agent ?? {}
  const agents = agent?.agents ?? []
  return h('div', { className: 'gb-execution-agent' },
    prompt && h(TraceField, { label: t('Agent prompt') },
      h('p', { className: 'gb-execution-agent-message' }, prompt)),
    model && h(TraceField, { label: t('Model') }, h('bdi', null, model)),
    reasoningEffort && h(TraceField, { label: t('Reasoning effort') }, reasoningEffort),
    agents.length > 0 && h(TraceField, { label: t('Agents') },
      h('ul', { className: 'gb-execution-agents' }, agents.map(({ threadId, path, status, message }) =>
        h('li', { key: threadId },
          h('div', { className: 'gb-execution-agent-heading' },
            h('strong', null, h('bdi', null, path || threadId)),
            status && h('span', { className: 'gb-execution-state', 'data-agent-status': status },
              Object.hasOwn(agentStatuses, status) ? t(agentStatuses[status]) : status)),
          path && h('bdi', { className: 'gb-execution-agent-id' }, threadId),
          message && h('p', { className: 'gb-execution-agent-message' }, message))))),
    loaded && !prompt && !model && !reasoningEffort && agents.length === 0 && !truncated &&
      h('p', { className: 'gb-execution-note' }, t('No agent details recorded')),
    truncated && h('p', { className: 'gb-execution-note' }, t('Agent details were truncated')))
}

function ToolRow({ event, target, running, visible, initiallyOpen = false }) {
  const [expanded, setExpanded] = useState(initiallyOpen)
  const { client, botId, sessionId, turn, scope, openWorkItem } = target
  const live = running && (event.agent != null || event.status === 'running' || event.status === 'pending')
  const fetchable = typeof event.id === 'string' && event.id !== ''
  const readDetail = visible && fetchable && expanded
  const info = useExecution(client, botId, sessionId, { turn, toolId: event.id, scope, expanded: readDetail,
    running: readDetail && live, live: readDetail && event.agent != null })
  const detail = { ...event, ...info.data?.events?.[0] }
  const status = event.status ?? detail.status
  const targetText = targetOf(detail)
  const activityKind = toolKind(detail.name, targetText, detail.activityKind)
  const agent = detail.agent
  const isAgent = activityKind === 'agent'
  const finalStatusMissing = !running && (status === 'running' || status === 'pending')
  const reportedAgentStatus = Object.hasOwn(agentStatuses, status) ? agentStatuses[status] : 'Status not reported'
  const statusLabel = isAgent
    ? t(finalStatusMissing ? 'Final status unavailable' : reportedAgentStatus)
    : finalStatusMissing ? '终态未记录' : labels[status] ?? '状态未报告'
  const agentAction = agent && Object.hasOwn(agentActions, agent.action) ? t(agentActions[agent.action]) : null
  const recipients = agent?.agents ?? []
  const agentTarget = recipients.length > 1 ? t('{count} agents', { count: recipients.length })
    : recipients[0]?.path || recipients[0]?.threadId
  const agentDetails = isAgent && (agent || (detail.input == null && detail.output == null))
  const skill = detail.input?.skill ?? detail.input?.name ?? skillNameFromPath(targetText)
  const toolTarget = isAgent ? agentTarget ?? detail.target
    : activityKind === 'skill' ? skill ?? targetText : targetText
  const locations = Array.isArray(detail.locations) ? detail.locations.map(locationText).filter(Boolean) : []
  const truncated = key => detail.truncatedFields?.includes(key)
  const durationLabel = Number.isFinite(detail.durationMs)
    ? (detail.durationMs < 1000 ? detail.durationMs + ' 毫秒' : (detail.durationMs / 1000).toFixed(1) + ' 秒')
    : null
  const hasExit = typeof detail.exitCode === 'number'
  const output = detail.output ?? detail.outputDelta
  const changes = detail.changes != null || /^(?:Edit|MultiEdit|Write|WriteFile|ApplyPatch|apply_patch|FileChange)$/iu.test(detail.name ?? '')
  const heading = [
    h('span', { key: 'action', className: 'gb-execution-action' }, h(ProcessIcon, { kind: activityKind }), agentAction ?? processLabel(activityKind)),
    h('span', { key: 'name', className: 'gb-execution-name' }, detail.name || event.id || '工具'),
    typeof toolTarget === 'string' && h('span', { key: 'target', className: 'gb-execution-meta gb-execution-target', title: toolTarget }, h('bdi', null, toolTarget)),
    h('span', { key: 'trail', className: 'gb-execution-trail' },
      h('span', { key: 'status', className: 'gb-execution-state' }, statusLabel),
      hasExit && h('span', { key: 'exit', className: 'gb-execution-meta gb-execution-exit', 'data-nonzero': detail.exitCode !== 0 ? '' : undefined }, '退出码 ' + detail.exitCode),
      durationLabel && h('span', { key: 'duration', className: 'gb-execution-meta gb-execution-duration' }, durationLabel)),
  ]
  const attributes = { className: 'gb-execution-tool', 'data-status': status, 'data-gb-tool-kind': activityKind ?? 'tool' }
  const row = !fetchable ? h('div', { ...attributes, className: 'gb-execution-tool gb-execution-legacy' }, heading) : h('details', {
    ...attributes, open: expanded,
    'data-gb-execution-tool': event.id ?? '',
    'data-child': detail.parentId != null ? '' : undefined,
    onToggle: e => setExpanded(e.currentTarget.open),
  },
  h('summary', { title: detail.name }, heading),
  expanded && h('div', { className: 'gb-execution-body' },
    info.loading && !info.data && h('p', { role: 'status', className: 'gb-execution-note' }, '正在读取工具详情…'),
    info.error && h('p', { role: 'alert', className: 'gb-execution-error' }, '无法读取工具详情。', press('重试', info.reload)),
    detail.cwd && h(TraceField, { label: '工作目录', truncated: truncated('cwd') }, h(Code, { value: detail.cwd })),
    detail.locations != null && h(TraceField, { label: '位置', truncated: truncated('locations') },
      h(Code, { value: Array.isArray(detail.locations) ? locations.join('\n') : detail.locations })),
    agentDetails
      ? h(AgentDetails, { agent, truncated: agent?.truncated || truncated('agent'), loaded: Boolean(info.data) })
      : h(TraceField, { label: '输入', truncated: truncated('input') }, h(Code, { value: detail.input, empty: '未记录工具输入' })),
    (!agentDetails || output != null) && h(ToolOutput, { value: output, truncated: truncated('output') }),
    detail.error != null && h(TraceField, { label: '错误', truncated: truncated('error') }, h(Code, { value: detail.error })),
    changes && h(TraceField, { label: '文件变更', truncated: truncated('changes') }, detail.changes == null
      ? h('p', { className: 'gb-execution-note' }, '未记录文件差异')
      : h(FileChanges, { changes: detail.changes }))))
  const workItemId = event.workItemId
  return workItemId && openWorkItem ? h('div', { className: 'gb-execution-work-tool' }, row,
    press(workItemId, () => openWorkItem(workItemId), { 'aria-label': t('Open work item {id}', { id: workItemId }) })) : row
}

function Rows({ events, target, running, transcript = false, visible = true, initialToolId }) {
  return h('div', { className: 'gb-execution-list', hidden: !visible }, events.map((event, index) => {
    const key = event.type + ':' + (event.id ?? event.seq ?? index)
    if (event.type === 'tool') return h(ToolRow, { key, event, target, running, visible,
      initiallyOpen: initialToolId !== undefined && event.id === initialToolId })
    if (!transcript || !event.text) return null
    if (event.type === 'text') return h('div', { key, className: 'gb-execution-text' },
      h(MarkdownText, { text: event.text, labels: markdownLabels, variant: 'compact' }),
      event.truncatedFields?.includes('text') && h('p', { className: 'gb-execution-note' }, '记录超过保留上限，已截断。'))
    if (event.type === 'input') return h('details', { key, className: 'gb-execution-tool' },
      h('summary', null, '任务输入'), h('div', { className: 'gb-execution-body' }, h(Code, { value: event.text })))
    if (event.type === 'error') return h('p', { key, className: 'gb-execution-error', role: 'alert' }, event.text)
    return null
  }))
}

export { Rows as ExecutionRows }

export function InlineExecution({ running, events, ...target }) {
  return processSegments(events).map(segment => segment.type === 'tools'
    ? h(InlineToolRun, { key: segment.key, target, running, events: segment.events })
    : h(Rows, { key: segment.key, target, running, events: [segment.event] }))
}

function InlineToolRun({ target, running, events }) {
  const { botId, sessionId, turn } = target
  const root = useRef(null)
  const disclosure = useRef(null)
  const [group, setGroup] = useState(null)
  useLayoutEffect(() => {
    const binding = observeToolGroups(root.current, JSON.stringify([botId, sessionId, turn]), setGroup)
    disclosure.current = binding
    return () => binding?.dispose()
  }, [botId, sessionId, turn])

  const inProgress = running ? events.filter(event => event.status === 'running' || event.status === 'pending').length : 0
  const visible = !group || group.open === true
  return h('div', { ref: root, className: 'gb-execution-inline', hidden: group?.concealed,
    'data-gb-tool-count': events.length, 'data-gb-tool-running': inProgress },
  group?.count && h('button', { type: 'button', className: 'gb-execution-button gb-tool-group', 'aria-expanded': group.open,
    'data-gb-tool-group': '', onClick: event => {
      event.currentTarget.focus({ preventScroll: true })
      disclosure.current?.toggle()
    } },
  h(group.open ? ChevronDownIcon : ChevronRightIcon),
  h('span', null, t('{count} tool calls', { count: group.count })),
  group.running > 0 && h('span', { className: 'gb-execution-meta' }, t('{count} running', { count: group.running }))),
  h(Rows, { events, target, running, visible }))
}

// One run of tool calls in a process: folded to its count, except the newest run of a
// turn still running, which stays open so its newest call shows.
function ToolRun({ events, target, running, newest }) {
  const [open, setOpen] = useState(null)
  const shown = open ?? (newest && running)
  const live = running ? runningCalls(events) : 0
  return h('div', { className: 'gb-process-group' },
    h('button', { type: 'button', className: 'gb-execution-button gb-tool-group', 'aria-expanded': shown, onClick: () => setOpen(!shown) },
      h(shown ? ChevronDownIcon : ChevronRightIcon),
      h('span', null, t('{count} tool calls', { count: events.length })),
      live > 0 && h('span', { className: 'gb-execution-meta' }, t('{count} running', { count: live }))),
    shown && h(Rows, { events, target, running }))
}

// A whole turn's process outside the transcript (a group member's work panel): what the
// Bot wrote and the tool calls it ran, in order, read again while the turn runs. Each
// call opens to its input and output, as in the Bot's own chat.
export function ExecutionProcess({ client, botId, sessionId, turn, running, openWorkItem }) {
  const info = useExecution(client, botId, sessionId, { turn, running, live: true })
  const data = info.data
  if (!data) {
    return info.error
      ? h('p', { role: 'alert', className: 'gb-execution-error' }, '无法读取工作过程。', press('重试', info.reload))
      : h('p', { role: 'status', className: 'gb-execution-note' }, '正在读取工作过程…')
  }
  const live = running && data.running !== false
  const segments = processSegments(data.events)
  if (segments.length === 0) return h('p', { className: 'gb-execution-note' }, live ? '还没有调用工具。' : '这一轮没有记录到工作过程。')
  const target = { client, botId, sessionId, turn, openWorkItem }
  const newest = segments.findLastIndex(segment => segment.type === 'tools')
  return h('div', { className: 'gb-execution-process', 'data-running': live || undefined },
    segments.map((segment, index) => segment.type === 'tools'
      ? h(ToolRun, { key: segment.key, events: segment.events, target, running: live, newest: index === newest })
      : h(Rows, { key: segment.key, events: [segment.event], target, running: live, transcript: true })))
}

export function DelegatedToolsDialog({ client, botId, sessionId, turn, useWork, close }) {
  const running = useWork(work => work.delegated?.[sessionId]?.turn === turn)
  const scope = 'delegated'
  const info = useExecution(client, botId, sessionId, { turn, scope, running, live: true })
  const { data } = info
  const events = data?.events ?? []
  const active = data?.running ?? running
  const newest = (active ? events.findLast(item => item.id && ['pending', 'running'].includes(item.status)) : undefined)
    ?? events.findLast(item => item.id && toolKind(item.name, item.target, item.activityKind) === 'command')
    ?? events.findLast(item => item.id)
  const [initialToolId, setInitialToolId] = useState()
  useEffect(() => {
    if (newest?.id) setInitialToolId(previous => previous ?? newest.id)
  }, [newest?.id])
  return h(GodbotModal, { title: t('Tool details'), close, closeLabel: t('Close'), wide: true },
    h('div', { className: 'gb-execution-process', 'data-gb-delegated-details': '', 'data-running': active || undefined },
      h('p', { className: 'gb-execution-note', role: 'status' }, active ? t('Running') : data ? t('This turn has ended') : t('Loading…')),
      info.error ? h('p', { role: 'alert', className: 'gb-execution-error' }, t('Could not load tool details'), press(t('Retry'), info.reload))
        : data && events.length === 0 ? h('p', { className: 'gb-execution-note' }, t('No tool calls recorded')) : null,
      h(Rows, { events: events.toReversed(), target: { client, botId, sessionId, turn, scope }, running: active,
        initialToolId: initialToolId ?? newest?.id })))
}
