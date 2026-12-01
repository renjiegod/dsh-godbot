import { isDeepStrictEqual } from 'node:util'
import { generatedInstallSpec, installReceipt, localArchiveProblems, updateSourceReads } from './golden-update.mjs'
import { businessValue, teamRequest } from './golden-values.mjs'

const symbols = /<(id|device|tmp|port):\d+>|\b[a-f0-9]{8}\b|(?<=[-_])[a-f0-9]{8}\b|\b[a-f0-9]{32}\b|\b[a-f0-9]{4}(?= · <date>\])|(?<=toolu_)[a-f0-9]{32}(?=_)|(?<=\bagent-)[a-z0-9]{8}(?![a-z0-9])|(?<=\bb)[a-f0-9]{8}\b|\bd-[A-Za-z0-9_-]{22}\b/gu
const transient = /^(?:boot|liveKey|modelsKey|revision|changeRevision|sinceRevision|seq|cursor|after|rpcId|clientId)$/u
const time = /^(?:at|time|timestamp|now|clock|mtime|nextRun|retryAt|[a-z]+At|[a-z]+Until|[a-z]+Ms)$/u

// Alias names depend on which client observed an identifier first. Remap inside an
// exchange or session so identity relationships survive without tying them to that order.
function comparable(value) {
  const seen = new Map()
  const replace = text => text
    .replace(/(?<= · )\d\d-\d\d(?: \d\d:\d\d)?(?=\])/gu, '<date>')
    .replace(/(?<=\[#)\d+(?= · <date>\])/gu, '<seq>')
    .replace(/(?<![a-f0-9])\d{13}(?![a-f0-9])/giu, '<time>')
    .replace(symbols, (symbol, kind) => {
      if (!seen.has(symbol)) seen.set(symbol, '<' + (kind ?? (symbol.startsWith('d-') ? 'device' : 'id')) + ':' + (seen.size + 1) + '>')
      return seen.get(symbol)
    })
  const visit = value => {
    if (typeof value === 'string') return replace(value)
    if (!value || typeof value !== 'object') return value
    if (Array.isArray(value)) return value.map(visit)
    return Object.fromEntries(Object.entries(value).flatMap(([name, item]) => {
      if (transient.test(name) || time.test(name) && item === '<time>') return []
      return [[replace(name), visit(item)]]
    }))
  }
  return visit(value)
}

const order = rows => [...rows].sort((left, right) => JSON.stringify(left).localeCompare(JSON.stringify(right), 'en'))
const distinct = rows => [...new Map(rows.map(row => [JSON.stringify(row), row])).values()]
const fieldType = value => value === null ? 'null' : Array.isArray(value) ? 'array' : typeof value
const shape = value => {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return fieldType(value)
  return Object.fromEntries(Object.keys(value).filter(key => !transient.test(key) && !time.test(key))
    .map(key => [key, fieldType(value[key])]))
}

function operation(row) {
  const request = row.request
  if (row.source === 'cli') return request.args[0]
  if (row.source === 'mcp') return request.name
  const args = teamRequest(request)
  const action = args?.request?.action ?? args?.payload?.op ?? args?.payload?.action
  return [request.path?.split('?')[0], args?.endpoint ?? request.method, action].filter(Boolean).join(' ')
}

function resultOf(row) {
  const response = row.response
  if (!response) return { outcome: { missing: true } }
  const outcome = {}
  if (response.status !== undefined) outcome.status = response.status
  if (response.transportError) outcome.transportError = response.transportError
  if (row.source === 'cli') {
    outcome.exit = response.code
    return { outcome, value: response.data }
  }
  if (row.source === 'mcp') {
    if (response.error) outcome.error = response.error?.code ?? true
    return { outcome, value: response.error ? undefined : response }
  }
  let body = response.body ?? (row.source === 'phone' && !response.transportError ? response : undefined)
  while (body && typeof body === 'object') {
    if (body.result && typeof body.result === 'object') {
      body = body.result
    } else if (typeof body.ok === 'boolean') {
      outcome.ok = body.ok
      if (!body.ok) {
        outcome.error = body.error?.code ?? body.error?.type ?? true
        return { outcome }
      }
      body = body.value
    } else break
  }
  return { outcome, value: body }
}

// Browser reads and terminal long polls run on an independent timer. Keep the
// scenario's own reads and compare the browser commands it actually issued.
function browserCommand(row) {
  const request = row.request
  const value = request.body
  const args = value?.payload?.args ?? value
  const endpoint = args?.endpoint ?? args?.request?.action ?? value?.method ?? request.path.split('/').at(-1)
  if (!endpoint) return false
  if (['terminalRead', 'terminalStatus', 'terminalResize', 'snapshot', 'slashCommands',
    'machine', 'machineHost', 'update-check', 'local-agent-refresh', 'repo-stars', 'diagnostics', 'state'].includes(endpoint)) {
    return ['enable', 'disable', 'pair', 'cancel-pair', 'connect', 'disconnect'].includes(args?.request?.action)
  }
  if (args?.endpoint === 'phone-set') return args.payload && Object.hasOwn(args.payload, 'on')
  return /(?:^|[./-])(?:create|delete|add|remove|set|save|order|rename|update|install|cancel|send|stop|open|close|answer|approve|dismiss|pair|revoke|register|reply|adopt|archive|action|comment|start|restart|write)(?:$|[.-])/iu.test(endpoint) ||
    /^(?:godbot\/)?(?:terminalOpen|terminalClose|terminalWrite)$/u.test(endpoint)
}

function wire(row, { outcome, value }) {
  const op = operation(row)
  const { method, path, body, args, name, pairing } = row.request
  let payload = body
  let phoneArgs = args
  if (row.source === 'browser' && body?.endpoint === 'create-bot' && body.payload) {
    const { avatar, color, ...settings } = body.payload
    // The create form chooses its initial color and shape at random.
    payload = { ...body, payload: { ...settings, avatar: fieldType(avatar), color: fieldType(color) } }
  }
  if ((payload ?? args)?.payload && ['secret-set', 'secret-update', 'provider-key'].includes((payload ?? args).endpoint)) {
    const frame = payload ?? args
    const { value, ...fields } = frame.payload
    const masked = { ...frame, payload: { ...fields, ...(value === undefined ? {} : { value: '<secret>' }) } }
    if (payload) payload = masked
    else phoneArgs = masked
  }
  if (row.source === 'phone' && method === 'push.key') return comparable({
    host: row.host, source: row.source, op, request: { method, args: { key: '<secret>' } }, outcome,
  })
  const install = generatedInstallSpec(row.request)
  if (install) {
    payload = { ...body, payload: { ...body.payload, args: { ...install.args, spec: install.normalized } } }
  }
  const request = { method, path, body: payload, args: phoneArgs, name, pairing }
  // Snapshots can include transient rows between the two clients' read times.
  // Compare their wire types here. The scenario asserts the values it waited for.
  let result
  if (op.endsWith('diagnostics-log') && typeof value === 'string') {
    result = 'string'
  } else if (row.request.path === '/api/godbot/terminalWrite' && (value === true || value?.written === true)) {
    result = true
  } else if (install && value && typeof value === 'object') {
    result = installReceipt(value)
  } else if (value !== undefined) {
    result = fieldType(value) === 'object' || Array.isArray(value) ? shape(value) : value
    // The update view attaches download progress while another request moves it
    // through preparation. The scenario checks each settled phase.
    if (/(?:^| )update-(?:check|settings|install)$/u.test(op) && typeof result === 'object' && result !== null) {
      delete result.progress
    }
  }
  return comparable({ host: row.host, source: row.source, op, request, outcome, result })
}

// Before the roster is first available, openFullTeam pairs a runtime probe
// with a state read. The latter establishes the business values for that pair.
function readinessSnapshots(entries) {
  const settled = new Set()
  const preceding = new Map()
  const probes = new Set()
  for (const row of entries) {
    if (row.source !== 'http' || !row.request || row.poll !== undefined || settled.has(row.host)) continue
    const previous = preceding.get(row.host)
    preceding.delete(row.host)
    const { outcome, value } = resultOf(row)
    if (outcome.ok !== true) continue
    if (row.request.path === '/api/godbot/snapshot' && value?.workspaceRuntime?.mode === 'embedded') {
      preceding.set(row.host, row)
    } else if (teamRequest(row.request)?.endpoint === 'state' && value?.mainBotId &&
        value.bots?.some(bot => bot.id === value.mainBotId)) {
      settled.add(row.host)
      if (previous) probes.add(previous)
    }
  }
  return probes
}

function transactions(entries, chatTargets) {
  const issued = []
  const terminalWrites = new Map()
  const loginWrites = new Map()
  const idempotentReads = []
  const polled = []
  const negative = []
  const business = new Map()
  const probes = readinessSnapshots(entries)
  for (const row of entries) {
    if (!row.request || !['http', 'browser', 'phone', 'cli', 'mcp'].includes(row.source)) continue
    if (row.poll === 'pending') continue
    if (row.source === 'browser' && (!browserCommand(row) || row.response?.bodyUnavailable ||
      row.response?.transportError === 'net::ERR_ABORTED' || !row.response)) continue
    const result = resultOf(row)
    const view = wire(row, result)
    if (row.poll === undefined && ['http', 'phone'].includes(row.source) && view.outcome.ok === true && !probes.has(row)) {
      const request = teamRequest(row.request)
      const endpoint = request?.endpoint ?? (row.request.path === '/api/godbot/snapshot' ? 'snapshot' : null)
      const value = businessValue(endpoint, result.value)
      if (value !== undefined) {
        const key = row.host + ':' + row.source + ':' + endpoint
        if (!business.has(key)) business.set(key, [])
        const reads = business.get(key)
        const read = comparable({ host: row.host, source: row.source, endpoint,
          ...(request?.payload === undefined ? {} : { request: request.payload }), value })
        const repeatable = endpoint === 'snapshot' || endpoint === 'state'
        if (!repeatable || !isDeepStrictEqual(read, reads.at(-1))) reads.push(read)
        if (endpoint === 'chat' && value.items?.length && typeof value.sessionId === 'string') {
          const target = row.host + ':' + value.sessionId
          // Locate the same materialized conversation by its explicit read, since
          // transport aliases for that conversation differ across recordings.
          if (!chatTargets.has(target)) chatTargets.set(target, { client: row.source, read: reads.length })
        }
      }
    }
    if (row.poll === 'matched' || row.request.path === '/api/godbot/snapshot' && view.outcome.ok === true) {
      polled.push({ host: view.host, source: view.source, op: view.op, outcome: view.outcome })
    } else if (row.source === 'browser' && row.request.path === '/api/godbot/terminalWrite' &&
      view.outcome.ok === true && view.result === true) {
      const { terminalId, data } = row.request.body.payload.args.request
      const key = row.host + ':' + terminalId
      const terminal = terminalWrites.get(key) ?? { host: row.host, source: row.source, op: view.op, input: '' }
      terminal.input += data
      terminalWrites.set(key, terminal)
    } else if (view.op.endsWith(' local-agent-login-term-write') && view.outcome.ok && view.result === true) {
      const { loginId, data } = row.request.body.payload
      const key = row.host + ':' + loginId
      const login = loginWrites.get(key) ?? { host: row.host, source: row.source, op: view.op, bytes: 0, submit: false }
      login.bytes += data.bytes
      login.submit ||= data.submit
      loginWrites.set(key, login)
    } else if (view.outcome.ok === true && / (?:bot-open-part|state)$/u.test(view.op)) idempotentReads.push(view)
    else issued.push(view)
    if (view.outcome.ok === false || view.outcome.error || view.outcome.exit > 0 ||
      view.outcome.status >= 400 || view.outcome.transportError) negative.push(view)
  }
  // Keypress batching varies with the browser's scheduling. The scenario checks what arrived in the PTY.
  for (const terminal of terminalWrites.values()) {
    issued.push(comparable({ ...terminal, input: terminal.input.split(/\r+/u).filter(Boolean) }))
  }
  return { issued: order([...issued, ...distinct(idempotentReads), ...loginWrites.values()]), polled: order(distinct(polled)), negative: order(negative), business: [...business.keys()].sort().map(key => business.get(key)) }
}

function sessionSequences(rows, coalesce = false) {
  const groups = new Map()
  for (const { key, value } of rows) {
    if (!groups.has(key)) groups.set(key, [])
    groups.get(key).push(value)
  }
  const sequences = [...groups.values()].map(comparable)
  return order(coalesce ? distinct(sequences) : sequences)
}

function auxiliary(messages, tools) {
  if (tools?.length || messages?.length !== 1) return false
  const content = messages[0].content
  const text = typeof content === 'string' ? content : content?.map(block => block.text ?? '').join('\n')
  return /(?:^Generate the session title from this JSON array|^Your conversation is long|^MEMORY\.md has \d+ of \d+ characters|^The work, oldest first)/mu.test(text ?? '')
}

const texts = content => typeof content === 'string' ? [content] :
  (content ?? []).filter(block => block.type === 'text').map(block => block.text ?? '')

const setup = /^\[Bot team setup\]|^\[Message from You · DeepSeek Harness restarted before it could reach you\] The user just created you/u
const scheduleChange = /^\[SCHEDULE CHANGE\]\s+A scheduled task involving this session was changed/u
const driverReminder = /^(?:<system-reminder>\n(?:The following information describes your current session|A skill is a reusable set of task-specific instructions)|Time sampled while preparing turn|You are an AI agent powered by DeepSeek Harness\.)/u

function keepModelText(text, scenario) {
  const emptyHandoff = typeof text === 'string' && text.startsWith('[Handoff · new conversation]\n') &&
    text.includes('\n(none: this conversation starts fresh)\n')
  return !emptyHandoff && !setup.test(text) && !scheduleChange.test(text) && !driverReminder.test(text) &&
    !(scenario === 'BOT-CONVERSATION-REFERENCE' && /^\[Reply from Implementation Bot\]\s+Fixture acknowledged\.$/u.test(text)) &&
    !(scenario === 'WORK-BOARD-LIFECYCLE' && /^\[Reply from Lifecycle Verifier\]\s+(?:Thank you\.|The verified distance is 52\.5 centimeters\.)/u.test(text))
}

function messageContent(message, scenario) {
  if (!Array.isArray(message.content)) return keepModelText(message.content, scenario) ? message.content : ''
  return message.content.filter(block => block.type !== 'text' || keepModelText(block.text, scenario))
    .map(({ cache_control, ...block }) => block)
}

function semanticMessages(messages = [], scenario) {
  const result = []
  let skippedAdvisory = false
  for (const message of messages) {
    if (message.role === 'system') continue
    if (message.role === 'assistant' && skippedAdvisory) {
      skippedAdvisory = false
      continue
    }
    const content = message.role === 'user' ? messageContent(message, scenario) : message.content
    skippedAdvisory = message.role === 'user' && !content?.length
    if (!skippedAdvisory) result.push({ ...message, content })
  }
  return result
}

function crashSessions(entries, scenario) {
  if (scenario !== 'E5') return null
  return new Set(entries.filter(row => row.source === 'model' && texts(row.request.messages.at(-1)?.content)
    .some(text => /\bE5-<id:\d+>/u.test(text))).map(row => row.host + ':' + row.request.sessionId))
}

function modelRequests(entries, scenario, crash) {
  const calls = []
  for (const row of entries) {
    if (row.source !== 'model') continue
    const { model, sessionId, messages, tools } = row.request
    const key = row.host + ':' + sessionId
    if ((crash && !crash.has(key)) || auxiliary(messages, tools)) continue
    const last = messages?.findLast(message => message.role !== 'system')
    if (last?.role === 'user' && !messageContent(last, scenario)?.length) continue
    calls.push({ key, value: { host: row.host, model, messages: semanticMessages(messages, scenario), tools: order(tools ?? []) } })
  }
  return sessionSequences(calls)
}

const timingDependentReplies = new Map([
  ['WORK-BOARD-LIFECYCLE', /^(?:The request was sent to the verifier\.)$/u],
  ['WORKSPACE-CAPABILITIES', /^(?:REMOTE-ANSWER-4|REVIEW-RECORDED)$/u],
  ['CONVERSATION-SCHEDULES', /^Fixture response\.$/u],
  ['BOT-CONVERSATION-REFERENCE', /^Fixture acknowledged\.$/u],
  ['BOT-DELIVERY-INBOX', /^Fixture acknowledged\.$/u],
  ['E8', /^archive-<id:\d+>$/u],
  ['UPDATE', /^Resumed (?:the selected work without repeating its tool|work from the background task)\.$/u],
])

const invalidation = new Set(['live', 'revision', 'chat-timeline', 'work-board', 'room', 'work-board-discussion'])
function deliveries(entries, scenario, crash, chatTargets) {
  const streams = new Map()
  const ordered = []
  const updates = []
  const timelines = []
  const timingDependent = timingDependentReplies.get(scenario)
  const seen = (text = '') => timingDependent?.test(text) || scheduleChange.test(text)
  const messageText = text => scenario === 'E1' && typeof text === 'string' ?
    text.replace(/(Queued · message [^\n]+?\. For [^\n.]+?) in (?:a new conversation|its conversation for this work)\./u, '$1.') : text
  for (const { host, source, event, data } of entries) {
    if (!event) continue
    const session = data?.sessionId ?? data?.botId ?? ''
    if (crash && session && !crash.has(host + ':' + session)) continue
    const lane = scenario === 'WORKSPACE-CAPABILITIES' ? data?.botId ?? session : session
    const laneKind = scenario === 'WORKSPACE-CAPABILITIES' ? data?.item?.kind ?? '' : ''
    const key = host + ':' + source + ':' + lane + ':' + event + ':' + laneKind
    if (event === 'stream') {
      const attempt = key + ':' + data.attemptId
      if (data.phase === 'start') streams.set(attempt, '')
      else if (data.phase === 'end') {
        if (streams.has(attempt)) {
          const text = streams.get(attempt)
          if (!seen(text)) ordered.push({ key, value: { host, source, event, text: messageText(text) } })
          streams.delete(attempt)
        }
      } else if (streams.has(attempt)) streams.set(attempt, streams.get(attempt) + (data.text ?? ''))
    } else if (invalidation.has(event)) {
      if (event === 'chat-timeline' && typeof data?.sessionId === 'string' && data.sessionId) {
        timelines.push({ host, source, event })
        const target = chatTargets.get(host + ':' + data.sessionId)
        if (target) timelines.push({ host, source, event, ...target })
      }
      if (event === 'live' || event === 'chat-timeline') continue
      // One event can represent several changes in a coalescing window.
      updates.push({ host, source, event })
    } else if (event === 'hello') {
      updates.push({ host, source, event, api: data?.api })
    } else if (event === 'message' && data?.item) {
      const { kind, text, role, tool } = data.item
      if (kind === 'event' && !text && !tool || seen(text)) continue
      ordered.push({ key, value: { host, source, event, kind, text: messageText(text), role, tool } })
    } else {
      const { kind, text, title, body } = data ?? {}
      if (!seen(text)) ordered.push({ key, value: { host, source, event, kind, text: messageText(text), title, body } })
    }
  }
  return { ordered: sessionSequences(ordered, scenario === 'E13'), updates: order(distinct(updates)), timelines: order(distinct(timelines)) }
}

export function projectGolden(tape) {
  const { entries, scenario } = tape
  const crash = crashSessions(entries, scenario)
  const chatTargets = new Map()
  return { ...transactions(entries, chatTargets), ...deliveries(entries, scenario, crash, chatTargets),
    updateSource: order(distinct(updateSourceReads(entries))), localArchives: localArchiveProblems(entries),
    model: modelRequests(entries, scenario, crash) }
}

export function compareGolden(expected, actual) {
  const want = projectGolden(expected)
  const got = projectGolden(actual)
  const diffs = []
  for (const key of Object.keys(want)) {
    const a = want[key], b = got[key]
    if (key === 'timelines') {
      // The feed can merge changes into one per debounce window. Extra deliveries
      // are legal when a fresh run leaves the feed open longer.
      const missing = a.filter(required => !b.some(row => isDeepStrictEqual(row, required)))
      if (missing.length) diffs.push({ section: key, expectedCount: a.length, actualCount: b.length,
        index: a.indexOf(missing[0]), expected: missing[0] })
      continue
    }
    if (isDeepStrictEqual(a, b)) continue
    const index = a.findIndex((value, i) => !isDeepStrictEqual(value, b[i]))
    const first = index < 0 ? a.length : index
    diffs.push({ section: key, expectedCount: a.length, actualCount: b.length, index: first,
      expected: a[first], actual: b[first] })
  }
  return diffs
}

// Consecutive messages of one role read as one turn on the Messages wire: dsh's
// DeepSeek adapter joined them before sending, the Go host's encoder sends them
// apart. Join them on both sides before comparing.
function joinRoles(messages) {
  const joined = []
  for (const message of messages) {
    const content = typeof message.content === 'string' ? [{ type: 'text', text: message.content }] : message.content ?? []
    const last = joined.at(-1)
    if (last?.role === message.role) last.content = [...last.content, ...content]
    else joined.push({ ...message, content: [...content] })
  }
  return joined
}

const blockKey = block => JSON.stringify(block).replace(/<(id|port|tmp|device):\d+>/gu, '<$1>')

/**
 * The model requests of a run on another host against a recorded trace
 * (docs/go-rewrite/g2-e2e-map.md §2): per session, the model, the semantic
 * message sequence and the offered tool names, with consecutive same-role
 * messages joined. `mode` says how much a run of part of a case must match:
 * "full", every recorded session; "prefix", every session the run drove matches
 * the start of one recorded session, request by request; "blocks", every
 * request's model and tool names match a recorded request's and each of its
 * user, tool call and tool result blocks was sent in the recording (a session
 * whose recorded history starts with work of a later step).
 */
export function compareModelRequests(expected, actual, { mode = 'full' } = {}) {
  const sequences = tape => modelRequests(tape.entries, tape.scenario, crashSessions(tape.entries, tape.scenario))
    .map(sequence => sequence.map(call => ({ ...call, messages: joinRoles(call.messages) })))
  const want = sequences(expected)
  const got = sequences(actual)
  if (mode === 'full') {
    if (isDeepStrictEqual(want, got)) return []
    const index = want.findIndex((value, i) => !isDeepStrictEqual(value, got[i]))
    const first = index < 0 ? want.length : index
    return [{ section: 'model', expectedCount: want.length, actualCount: got.length, index: first, expected: want[first], actual: got[first] }]
  }
  if (got.length === 0) return [{ section: 'model', expectedCount: want.length, actualCount: 0, index: 0, expected: want[0], actual: undefined }]
  const diffs = []
  if (mode === 'blocks') {
    const recorded = want.flat()
    const blocks = new Set(recorded.flatMap(call => call.messages.flatMap(message => message.content.map(blockKey))))
    const shapes = new Set(recorded.map(call => JSON.stringify([call.model, call.tools])))
    for (const [index, sequence] of got.entries()) {
      for (const [request, call] of sequence.entries()) {
        if (!shapes.has(JSON.stringify([call.model, call.tools]))) {
          diffs.push({ section: 'model', index, request, expected: [...shapes][0], actual: JSON.stringify([call.model, call.tools]) })
          continue
        }
        const missing = call.messages.flatMap(message => message.content).find(block => !blocks.has(blockKey(block)))
        if (missing) diffs.push({ section: 'model', index, request, expected: 'a recorded block', actual: missing })
      }
    }
    return diffs
  }
  for (const [index, sequence] of got.entries()) {
    const match = want.some(recorded => recorded.length >= sequence.length && sequence.every((call, i) => isDeepStrictEqual(call, recorded[i])))
    if (match) continue
    // The recorded session that shares the longest start with this one shows where they part.
    const near = want.map(recorded => ({ recorded, same: sequence.findIndex((call, i) => !isDeepStrictEqual(call, recorded[i])) }))
      .sort((a, b) => (b.same < 0 ? Infinity : b.same) - (a.same < 0 ? Infinity : a.same))[0]
    diffs.push({ section: 'model', expectedCount: want.length, actualCount: got.length, index,
      request: near?.same, expected: near?.recorded?.[near.same], actual: sequence[near?.same ?? 0] })
  }
  return diffs
}
