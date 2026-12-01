import { AsyncLocalStorage } from 'node:async_hooks'
import { randomUUID } from 'node:crypto'
import { link, readFile, rm, writeFile } from 'node:fs/promises'
import { homedir } from 'node:os'
import { join } from 'node:path'
import { promisify } from 'node:util'
import { gzip, gunzip } from 'node:zlib'
import { localArchiveProblems } from './golden-update.mjs'

const compress = promisify(gzip)
const decompress = promisify(gunzip)
const schema = 1
export const pollIteration = new AsyncLocalStorage()
const secretField = /^(?:api[-_]?key|authorization|cookie|set-cookie|password|passphrase|secret|access[-_]?token|refresh[-_]?token|token|pairingCode|pairCode|privateKey|identityKey|hostKey|pushKey|signature|activationToken)$/iu
const timeField = /^(?:at|time|timestamp|now|clock|mtime|nextRun|retryAt|ts|[a-z]+At|[a-z]+Until|[a-z]+Ms)$/u
const identity = /\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b/giu
const temporary = /((?:\/|%2F)(?:case-[A-Z0-9-]+|host|bot|phone|e2e|build|review|local|account|fixture|mobile|checkout|run|update|computer|single-install)-)[A-Za-z0-9]{6}(?=[/\\%\s"'<>]|$)/gu
const iso = /\b20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)?\b/gu
const sort = object => Object.entries(object).sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)

export function createNormalizer() {
  const symbols = new Map()
  const counters = new Map()
  const roots = new Map()
  const ranks = new Map()
  const alias = (kind, raw) => {
    if (!symbols.has(raw)) {
      const next = (counters.get(kind) ?? 0) + 1
      counters.set(kind, next)
      symbols.set(raw, '<' + kind + ':' + next + '>')
    }
    return symbols.get(raw)
  }
  const text = value => {
    let result = value
      .replace(/(?:godbot|dsbot):\/\/(?:pair|computer)[^"' \s\\]*/giu, uri => uri.split('?')[0] + '?<secret>')
      .replace(/(?:[?&]|%3F|%26)(?:token|code|secret|key|sig|signature|jwt)(?:=|%3D)(?:(?:%(?!26)[a-f0-9]{2})|[^&#% \s"'<>])+/giu, match => match.replace(/(=|%3D).*/u, '$1<secret>'))
      .replace(/(\bBearer\s+)[A-Za-z0-9+/=_.-]+/giu, '$1<secret>')
      .replace(/\b(?:gh[pousr]_[A-Za-z0-9]+|local-fixture-key|fake-access-token|e2e-fcm-registration-token)\b/gu, '<secret>')
      .replace(/(?<=\d)[\u200e\u200f]/gu, '')
    for (const [path, label] of roots) {
      result = result.replaceAll(path, label).replaceAll(encodeURIComponent(path), label)
    }
    result = result
      .replace(temporary, (path, prefix) => prefix + alias('tmp', path))
      .replace(identity, id => alias('id', id))
      .replace(/\b(127\.0\.0\.1|localhost|\[::1\])(:|%3A)([0-9]{2,5})\b/gu, (_, name, colon, port) => name + colon + alias('port', port))
      .replace(iso, '<time>')
      .replace(/(?<![a-f0-9])\d{13}(?![a-f0-9])/giu, '<time>')
    // Some test messages plant an image inline. Retain its type and byte count without duplicating it.
    return result.replace(/(?<=base64,)[A-Za-z0-9+/=]{80,}/gu, data => '<base64:' + data.length + '>')
  }
  const rank = (key, value, host) => {
    const group = host + ':' + key
    if (!ranks.has(group)) ranks.set(group, new Map())
    const values = ranks.get(group)
    if (!values.has(value)) values.set(value, { value, group })
    return values.get(value)
  }
  const visit = (value, key, host, parent = {}) => {
    if (value === null || value === undefined) return value
    if (key === 'content' && parent.role === 'system') {
      return Array.isArray(value) ? value.map(block => ({ type: block.type })) : '<system-prompt>'
    }
    if (secretField.test(key) && (typeof value !== 'object' || Array.isArray(value))) return '<secret>'
    if (key === 'payload' && ['secret-set', 'secret-update', 'provider-key'].includes(parent.endpoint) && typeof value === 'object') {
      value = { ...value }
      for (const field of ['value', 'key', 'apiKey']) {
        if (value[field] !== undefined) value[field] = '<secret>'
      }
    }
    if (key === 'payload' && parent.endpoint === 'local-agent-login-input' && typeof value.text === 'string') {
      value = { ...value, text: '<secret>' }
    }
    if (key === 'payload' && parent.endpoint === 'local-agent-login-term-write' && typeof value.data === 'string') {
      value = { ...value, data: { bytes: Buffer.byteLength(value.data), submit: /[\r\n]/u.test(value.data) } }
    }
    if (key === 'code' && typeof parent.loginId === 'string' && parent.method && typeof value === 'string') return '<secret>'
    if (key === 'key' && (parent.method === 'push.key' || parent.method === 'push-key' || typeof value === 'string' && value.length >= 43)) return '<secret>'
    if (key === 'message' && (typeof parent.code === 'string' || parent.type === 'api_error')) return undefined
    if (key === 'boot' || key === 'liveKey') return '<boot>'
    if (key === 'revision' || key === 'seq') return typeof value === 'number' ? rank(key, value, host) : visit(value, '', host)
    if (key === 'port' && typeof value === 'number' && value >= 10_000) return alias('port', String(value))
    if (typeof value === 'number' && (timeField.test(key) && (value > 10_000_000_000 || key.endsWith('Ms')))) return '<time>'
    if (typeof value === 'string') {
      if (/^d-[A-Za-z0-9_-]{22}$/u.test(value)) return alias('device', value)
      if (/^(?:deviceId|hostDeviceId|targetDeviceId|fingerprint)$/u.test(key) && /^[a-f0-9-]{24,}$/iu.test(value)) return alias('device', value)
      if (/^(?:data|image|base64)$/u.test(key) && /^[A-Za-z0-9+/=]{80,}$/u.test(value)) return '<base64:' + value.length + '>'
      return text(value)
    }
    if (typeof value !== 'object') return value
    if (Array.isArray(value)) return value.map(item => visit(item, key, host, parent))
    return Object.fromEntries(sort(value).flatMap(([field, item]) => {
      const normalized = visit(item, field, host, value)
      return normalized === undefined ? [] : [[text(field), normalized]]
    }))
  }

  return {
    path(path, label) {
      if (!path) return
      roots.set(path, label)
      if (path.startsWith('/var/folders/') || path.startsWith('/tmp/')) roots.set('/private' + path, label)
      if (path.startsWith('/private/')) roots.set(path.slice(8), label)
    },
    entries(entries) {
      // More specific paths come before the enclosing scratch and account directories.
      const paths = [...roots].sort(([a], [b]) => b.length - a.length)
      roots.clear()
      for (const [path, label] of paths) roots.set(path, label)
      const normalized = entries.map(entry => {
        const result = visit(entry, '', entry.host)
        if (entry.request?.body?.endpoint === 'local-agent-login-term-read') {
          const login = result.response?.body?.value
          if (typeof login?.data === 'string') login.data = '<login-terminal-output>'
        }
        return result
      })
      const pointers = new Map()
      for (const values of ranks.values()) {
        Array.from(values.values()).sort((a, b) => a.value - b.value).forEach((value, index) => pointers.set(value, index + 1))
      }
      return JSON.parse(JSON.stringify(normalized, (_, value) => pointers.get(value) ?? value))
    },
  }
}

// DSH can put its system prompt in a dedicated leading user block after a
// compaction. Keep the actual user and tool blocks of that same message.
export function modelMessages(messages) {
  return messages?.filter(message => message.role !== 'system').map(message => {
    if (!Array.isArray(message.content)) return message
    return { ...message, content: message.content.filter(block => block.type !== 'text' ||
      !block.text?.startsWith('You are an AI agent powered by DeepSeek Harness.')) }
  })
}

export function modelInput(call) {
  const body = call.body
  return {
    sessionId: call.sessionId,
    model: body.model,
    messages: modelMessages(body.messages),
    tools: body.tools?.map(tool => ({ name: tool.name })),
  }
}

export function createTrace(scenario, scratch) {
  const entries = []
  const pending = new Set()
  const polls = new WeakMap()
  const errors = []
  const normalizer = createNormalizer()
  normalizer.path(scratch, '<scratch>')
  normalizer.path(homedir(), '<home>')
  let count = 0
  return {
    host() {
      const host = ++count
      const begin = (source, request, details) => {
        const row = { host, source, request, ...details }
        entries.push(row)
        const poll = pollIteration.getStore()
        if (poll) polls.set(row, poll)
        return response => { row.response = response }
      }
      return {
        path: path => normalizer.path(path, '<host-' + host + '>'),
        begin,
        event(source, event, data) { entries.push({ host, source, event, data }) },
        model(call) { entries.push({ host, source: 'model', request: modelInput(call) }) },
        wait(promise) {
          pending.add(promise)
          promise.catch(error => errors.push(error.name)).finally(() => pending.delete(promise))
        },
        async exchange(source, request, perform) {
          const finish = begin(source, request)
          try {
            const response = await perform()
            finish(response)
            return response
          } catch (error) {
            finish({ transportError: error.code ?? error.name })
            throw error
          }
        },
      }
    },
    async finish() {
      await Promise.allSettled([...pending])
      return { schema, scenario, entries: normalizer.entries(entries.map(row => {
        const poll = polls.get(row)
        return poll ? { ...row, poll: poll.matched ? 'matched' : 'pending' } : row
      })), errors }
    },
  }
}

export async function writeGolden(dir, id, tape) {
  const data = await compress(JSON.stringify(tape) + '\n', { level: 9 })
  const path = join(dir, id + '.json.gz')
  const staging = path + '.' + randomUUID() + '.tmp'
  try {
    await writeFile(staging, data, { mode: 0o600, flag: 'wx' })
    await link(staging, path)
  } finally {
    await rm(staging, { force: true })
  }
}

export async function readGolden(dir, id) {
  const tape = JSON.parse((await decompress(await readFile(join(dir, id + '.json.gz')))).toString())
  if (tape.schema !== schema || tape.scenario !== id || !Array.isArray(tape.entries) || !Array.isArray(tape.errors)) {
    throw new Error('Invalid golden trace for ' + id)
  }
  assertTrace(tape)
  return tape
}

export function assertTrace(tape, { fresh = false } = {}) {
  if (fresh && localArchiveProblems(tape.entries, true).length) {
    throw new Error('Generated archive digest or version does not match the recorded install')
  }
  if (tape.entries.some(row => !Number.isInteger(row.host) || row.host < 1)) throw new Error('Invalid Host number in ' + tape.scenario)
  const cursors = new Map()
  for (const row of tape.entries) {
    if (row.source !== 'sse') continue
    if (row.request) cursors.set(row.host, new Map())
    const field = row.event === 'revision' ? 'revision' : row.event === 'notice' ? 'seq' : null
    const value = field && row.data?.[field]
    if (!Number.isInteger(value)) continue
    const cursor = cursors.get(row.host)
    if (cursor?.has(field) && value < cursor.get(field)) throw new Error('Host feed ' + field + ' moved backwards in ' + tape.scenario)
    cursor?.set(field, value)
  }
  if (tape.errors.length) throw new Error('Golden capture failed: ' + tape.errors.join(', '))
  for (const source of ['http', 'sse']) {
    if (!tape.entries.some(row => row.source === source && (row.response || row.event === 'hello'))) {
      throw new Error('Golden capture did not observe ' + source + ' in ' + tape.scenario)
    }
  }
}
