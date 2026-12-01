import { writeSessionV4 } from './helpers.mjs'

/**
 * All 47 DSH v4 session event types observed in baseline telemetry.
 * Keeping this list exported lets verify.mjs assert full schema coverage.
 */
export const ALL_SESSION_EVENT_TYPES = [
  'session',
  'permission/preset',
  'sandbox/mode',
  'approval/policy',
  'agent/inbox/spliced',
  'turn/start',
  'step/start',
  'system/message',
  'user/message',
  'request/header',
  'request/context',
  'session/title',
  'session/title-llm-request',
  'assistant/message',
  'tool/call',
  'tool/result',
  'step/end',
  'assistant/attempt',
  'turn/end',
  'job/registered',
  'job/settled',
  'workspace/changes',
  'session/end-seed',
  'model/selection',
  'approval/asked',
  'approval/decided',
  'working-directory/change',
  'image/offload',
  'session-log-deepseek/delivery-accepted',
  'developer/message',
  'todo/write',
  'compaction/start',
  'compaction/summary',
  'compaction/end',
  'subagent/descriptor',
  'tool/ptc-dispatch-start',
  'tool/ptc-dispatch',
  'llm/retry',
  'llm/retry-started',
  'command/run',
  'plan/mode',
  'command/done',
  'subagent/catalog',
  'goal/change',
  'compaction/prune',
  'deliverables/presented',
  'agent-preset/selected',
]

function makeSequencer(startTime) {
  let seq = 0
  let time = startTime
  return (type, data, extra = {}) => {
    const event = { type, seq: seq++, time, data, ...extra }
    time += 250
    return event
  }
}

export function buildBasicSession({ sessionId, cwd, createdAt, provider, model, userText, assistantText, attachmentRef, parentSession, inheritedSeed = false, extraEvents = [] }) {
  const header = {
    type: 'session',
    version: 4,
    id: sessionId,
    createdAt,
    cwd,
    isSeeded: inheritedSeed,
    delegationDepth: parentSession ? 1 : 0,
    agentPreset: 'default',
    ...(parentSession ? { parentSession, origin: { kind: 'subagent', parentSession } } : {}),
  }
  const ev = makeSequencer(createdAt + 10)
  const events = [
    ev('permission/preset', { preset: 'workspace-write' }),
    ev('sandbox/mode', { mode: 'workspace-write' }),
    ev('approval/policy', { policy: 'on-request' }),
    ev('model/selection', { provider, model, reasoningEffort: 'medium' }),
  ]
  if (inheritedSeed) {
    events.push(ev('session/end-seed', { inherited: true }))
  }
  events.push(
    ev('agent/inbox/spliced', {
      target: 'nextTurn',
      start: 0,
      inserted: [{
        id: `msg-${sessionId}-1`,
        role: 'user',
        content: [{ type: 'text', text: userText }],
        source: { kind: 'user', rpcId: `rpc-${sessionId}-1` },
      }],
    }),
    ev('turn/start', { turn: 1 }),
    ev('step/start', { turn: 1, step: 1 }),
    ev('system/message', {
      turn: 1,
      step: 1,
      message: { id: `sys-${sessionId}-1`, role: 'system', content: [{ type: 'text', text: 'Synthetic system prompt.' }], source: { kind: 'system' } },
    }, { surfaceOp: 'append' }),
    ev('user/message', {
      id: `msg-${sessionId}-1`,
      role: 'user',
      content: [
        { type: 'text', text: userText },
        ...(attachmentRef ? [{ type: attachmentRef.mediaType ? 'image' : 'file', ...attachmentRef }] : []),
      ],
      source: { kind: 'user', rpcId: `rpc-${sessionId}-1` },
    }, { surfaceOp: 'append' }),
    ev('request/context', { provider, model, contextWindow: 128000 }),
    ev('request/header', { header: { config: { provider, model, reasoningEffort: 'medium' }, tools: [] }, reason: 'turn' }),
    ev('assistant/message', {
      turn: 1,
      step: 1,
      message: {
        id: `asst-${sessionId}-1`,
        role: 'assistant',
        content: [{ type: 'text', text: assistantText }],
        source: { kind: 'model', provider, model, replayState: { signature: `synth-sig-${sessionId}` } },
      },
      usage: { inputTokens: 420, cacheReadTokens: 120, cacheWriteTokens: 40, outputTokens: 85 },
      stream: [{ type: 'chunk', time: createdAt + 1200, chunk: { type: 'usage', usage: { inputTokens: 420, cacheReadTokens: 120, cacheWriteTokens: 40, outputTokens: 85 } } }],
    }, { surfaceOp: 'append' }),
    ev('step/end', { turn: 1, step: 1 }),
    ev('turn/end', { turn: 1, reason: { kind: 'stop' } }),
    ev('session/title', { title: `Fixture ${sessionId}`, messageSeqs: [4, 7], source: { kind: 'auto' } }),
    ...extraEvents.map(fn => fn(ev)),
  )
  return { header, events }
}

/**
 * Build a rich v0.2.71 main session exercising every DSH v4 event type (compaction,
 * subagent catalog/descriptor, PTC dispatch, retry, approvals, image offload, goals, commands).
 */
export function buildFullCoverageSession({ sessionId, cwd, createdAt, provider, model, imageAttachment, fileAttachment, childSessionId, nextWorkspace }) {
  const header = {
    type: 'session',
    version: 4,
    id: sessionId,
    createdAt,
    cwd,
    isSeeded: false,
    delegationDepth: 0,
    agentPreset: 'default',
  }
  const ev = makeSequencer(createdAt + 10)
  const callId1 = `call-${sessionId}-1`
  const callId2 = `call-${sessionId}-2`
  const subCallId = `subcall-${sessionId}-1`
  const events = [
    ev('agent-preset/selected', { agentPreset: 'default' }),
    ev('permission/preset', { preset: 'workspace-write' }),
    ev('sandbox/mode', { mode: 'workspace-write' }),
    ev('approval/policy', { policy: 'on-request' }),
    ev('model/selection', { provider, model, reasoningEffort: 'high' }),
    ev('session/end-seed', {}),
    ev('agent/inbox/spliced', {
      target: 'nextTurn',
      start: 0,
      inserted: [{
        id: `msg-${sessionId}-u1`,
        role: 'user',
        content: [{ type: 'text', text: 'Inspect synthetic workspace and run checks.' }],
        source: { kind: 'user', rpcId: `rpc-${sessionId}-u1` },
      }],
    }),
    ev('turn/start', { turn: 1 }),
    ev('step/start', { turn: 1, step: 1 }),
    ev('system/message', {
      turn: 1,
      step: 1,
      message: { id: `sys-${sessionId}-1`, role: 'system', content: [{ type: 'text', text: 'System baseline instructions.' }], source: { kind: 'system' } },
    }, { surfaceOp: 'append' }),
    ev('developer/message', {
      turn: 1,
      step: 1,
      headerSeq: 9,
      message: { id: `dev-${sessionId}-1`, role: 'developer', content: [{ type: 'text', text: 'Developer constraint fixture.' }], source: { kind: 'developer' } },
    }, { surfaceOp: 'append' }),
    ev('user/message', {
      id: `msg-${sessionId}-u1`,
      role: 'user',
      content: [
        { type: 'text', text: 'Inspect synthetic workspace and run checks.' },
        { type: 'image', ...imageAttachment, offloaded: true },
        { type: 'file', ...fileAttachment },
      ],
      source: { kind: 'user', rpcId: `rpc-${sessionId}-u1` },
    }, { surfaceOp: 'append' }),
    ev('image/offload', { targets: [{ seq: 11, imageIndexes: [0] }] }),
    ev('request/context', { provider, model, contextWindow: 200000 }),
    ev('request/header', { header: { config: { provider, model, reasoningEffort: 'high' }, tools: ['shell', 'read_file'] }, reason: 'turn' }),
    ev('llm/retry', {
      retryId: `retry-${sessionId}-1`,
      turn: 1,
      step: 1,
      provider,
      mode: 'stream',
      policyKey: 'transient',
      retry: 1,
      maxRetries: 3,
      delayMs: 250,
      failure: { message: 'Synthetic transient reset', code: 'ECONNRESET' },
    }),
    ev('llm/retry-started', { retryId: `retry-${sessionId}-1`, turn: 1, step: 1, retry: 1 }),
    ev('assistant/attempt', {
      turn: 1,
      step: 1,
      stream: [
        { type: 'chunk', time: createdAt + 1500, chunk: { type: 'text-delta', text: 'Checking files...' } },
        { type: 'chunk', time: createdAt + 1600, chunk: { type: 'usage', usage: { inputTokens: 600, cacheReadTokens: 200, cacheWriteTokens: 50, outputTokens: 45 } } },
      ],
    }),
    ev('assistant/message', {
      turn: 1,
      step: 1,
      message: {
        id: `asst-${sessionId}-1`,
        role: 'assistant',
        content: [
          { type: 'reasoning', text: 'Calling shell tool for fixture check.' },
          { type: 'tool-call', id: callId1, name: 'shell', arguments: '{"command":"echo ok"}' },
        ],
        source: { kind: 'model', provider, model, replayState: { reasoningSignature: 'synth-replay-1' } },
      },
      usage: { inputTokens: 610, cacheReadTokens: 200, cacheWriteTokens: 50, outputTokens: 60 },
      stream: [{ type: 'chunk', time: createdAt + 1700, chunk: { type: 'usage', usage: { inputTokens: 610, cacheReadTokens: 200, cacheWriteTokens: 50, outputTokens: 60 } } }],
    }, { surfaceOp: 'append' }),
    ev('tool/call', { turn: 1, step: 1, callId: callId1, name: 'shell', arguments: JSON.stringify({ command: 'echo ok' }) }),
    ev('approval/asked', { id: `appr-${sessionId}-1`, toolName: 'shell', callId: callId1, reason: 'Synthetic workspace check' }),
    ev('approval/decided', { id: `appr-${sessionId}-1`, outcome: 'allow_once' }),
    ev('tool/ptc-dispatch-start', { rootCallId: callId1, parentCallId: callId1, subCallId, name: 'read_file', arguments: { name: 'README.md' } }),
    ev('tool/ptc-dispatch', { rootCallId: callId1, parentCallId: callId1, subCallId, name: 'read_file', arguments: { name: 'README.md' }, isError: false, content: [{ type: 'text', text: '# Fixture' }] }),
    ev('tool/result', {
      turn: 1,
      step: 1,
      message: { id: `tres-${sessionId}-1`, role: 'tool', toolCallId: callId1, content: [{ type: 'text', text: 'ok' }], isError: false, source: { kind: 'tool', callId: callId1 } },
      meta: { exitCode: 0 },
    }, { sourceEventSeqs: [19], surfaceOp: 'append' }),
    ev('step/end', { turn: 1, step: 1 }),
    ev('step/start', { turn: 1, step: 2 }),
    ev('todo/write', { todos: [{ content: 'Run fixture check', status: 'completed' }] }),
    ev('plan/mode', { active: true }),
    ev('command/run', { commandId: `cmd-${sessionId}-1`, name: 'status', args: '', source: { kind: 'user' } }),
    ev('command/done', { commandId: `cmd-${sessionId}-1`, kind: 'success', text: 'ok' }),
    ev('job/registered', { jobId: `job-${sessionId}-1`, owner: sessionId, kind: 'shell', label: 'echo ok', startedAt: createdAt + 2000, toolCall: { callId: callId1, rootCallId: callId1 } }),
    ev('job/settled', { jobId: `job-${sessionId}-1`, owner: sessionId, kind: 'shell', label: 'echo ok', startedAt: createdAt + 2000, finishedAt: createdAt + 2400, status: 'completed', cause: 'exit', producerReported: true, detail: '0', toolCall: { callId: callId1, rootCallId: callId1 } }),
    ev('subagent/catalog', { version: 1, childId: childSessionId, childCreatedAt: createdAt + 2500, mode: 'research', label: 'Subagent Check' }),
    ev('subagent/descriptor', { version: 1, mode: 'research', provider, label: 'Subagent Check', agentProvider: provider, agentModel: model, agentReasoningEffort: 'medium' }),
    ev('goal/change', { kind: 'bot', version: 1, operation: 'start', goal: { id: 'goal-0271-1', revision: 1, objective: 'Synthetic goal check', phase: 'active', maxGoalRounds: 4 }, roundsStarted: 1, createdAt: createdAt + 2600, updatedAt: createdAt + 2600 }),
    ev('workspace/changes', { turn: 1 }),
    ev('working-directory/change', { cwd: nextWorkspace }),
    ev('deliverables/presented', { turn: 1, callId: callId2, files: [{ path: 'README.md', description: 'Fixture deliverable' }] }),
    ev('assistant/message', {
      turn: 1,
      step: 2,
      message: {
        id: `asst-${sessionId}-2`,
        role: 'assistant',
        content: [{ type: 'text', text: 'Checks finished with exit code 0.' }],
        source: { kind: 'model', provider, model, replayState: { signature: 'synth-replay-2' } },
      },
      usage: { inputTokens: 820, cacheReadTokens: 400, cacheWriteTokens: 0, outputTokens: 110 },
      stream: [{ type: 'chunk', time: createdAt + 3100, chunk: { type: 'usage', usage: { inputTokens: 820, cacheReadTokens: 400, cacheWriteTokens: 0, outputTokens: 110 } } }],
    }, { surfaceOp: 'append' }),
    ev('step/end', { turn: 1, step: 2 }),
    ev('turn/end', { turn: 1, reason: { kind: 'stop' } }),
    ev('compaction/prune', { shadowedRange: { start: 8, end: 11 }, shadowedSeqs: [9, 10], shadowedTokenCount: 150 }),
    ev('compaction/start', { compactionId: `cmp-${sessionId}-1`, turn: 1 }),
    ev('compaction/summary', {
      compactionId: `cmp-${sessionId}-1`,
      summary: [{ type: 'text', text: 'Summary of turn 1 synthetic check.' }],
      rawOutput: [{ type: 'text', text: 'Summary of turn 1 synthetic check.' }],
      llmStreamCall: true,
      shadowedRange: { start: 8, end: 25 },
      shadowedSeqs: [9, 10, 11],
      shadowedTokenCount: 600,
      provider,
      model,
    }),
    ev('compaction/end', { compactionId: `cmp-${sessionId}-1`, turn: 1 }),
    ev('session/title-llm-request', {
      titleProvider: provider,
      messageSeqs: [11, 39],
      route: { provider, model },
      system: 'Summarize title.',
      messages: [{ id: `msg-${sessionId}-u1`, role: 'user', content: [{ type: 'text', text: 'Inspect synthetic workspace' }], source: { kind: 'user' } }],
      maxTokens: 32,
      reasoningEffort: 'off',
    }),
    ev('session/title', { title: 'Synthetic Full Coverage Check', messageSeqs: [11, 39], source: { kind: 'llm' } }),
    ev('session-log-deepseek/delivery-accepted', { sessionId, sessionFormatVersion: 4, throughSeq: 47 }),
  ]
  return { header, events }
}

export function writeBuiltSession(dshDir, session, opts) {
  const path = writeSessionV4(dshDir, session.header, session.events, opts)
  return { ...session, path }
}
