import { randomUUID } from 'node:crypto'
import { rm, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { replaceFile } from './files.js'

const FILE = 'migration-readings.json'
const MAX_BYTES = 256 * 1024 * 1024
const MAX_PAGES = 100_000
const phases = ['todo', 'doing', 'attention', 'review', 'done', 'history']
const stopped = (code, text) => Object.assign(new Error(text), { code })
const stale = () => stopped('bot/migration-source-changed', 'The workspace changed during export. Wait for work to finish and export again.')

function workspaceState(state) {
  const { revision, workspaceId, mainBotIds, bots, rooms, sections, models, defaultModel, profileDefaultModel, memory } = state
  return { revision, workspaceId, mainBotIds, bots, rooms, sections, models, defaultModel, profileDefaultModel, memory }
}

function idle(state) {
  return [state.partsRunning, state.nativeTerminals, state.work?.turns, state.work?.rooms, state.work?.background]
    .every(entries => Object.keys(entries ?? {}).length === 0)
}

async function paginate(read, endpoint, payload, phase) {
  const pages = []
  const seen = new Set()
  let cursor
  do {
    const page = await read(endpoint, { ...payload, ...(cursor == null ? {} : phase ? { after: { [phase]: cursor } } : { cursor }) })
    const result = phase ? page.columns?.[0] : page
    if (!Array.isArray(result?.items)) throw stopped('bot/migration-invalid-reading', 'A migration read returned an invalid page.')
    pages.push(result.items)
    cursor = phase ? result.next : result.cursor
    if (cursor == null) break
    const key = JSON.stringify(cursor)
    if (seen.has(key) || pages.length === MAX_PAGES) throw stopped('bot/migration-invalid-reading', 'A migration read did not advance to another page.')
    seen.add(key)
  } while (true)
  // Chat endpoints return the newest page first, with rows ordered oldest first.
  if (!phase) pages.reverse()
  return pages.flat()
}

// Read only through the same host endpoints clients use. An export is private
// and local to the selected profile. A failed export leaves the previous file intact.
export async function exportMigrationReadings(home, call, signal) {
  const read = async (endpoint, payload = {}) => {
    signal?.throwIfAborted()
    const reply = await call(endpoint, payload)
    if (!reply.ok) throw stopped('bot/migration-read-failed', `Migration could not read ${endpoint}.`)
    return reply.value
  }
  const start = await read('state')
  if (!idle(start)) throw stopped('bot/migration-busy', 'Wait for turns, background work, and native terminals to finish before exporting.')
  const board = await read('board-view')
  const capturedAt = Date.now()
  const checks = [{ endpoint: 'state', payload: {}, value: workspaceState(start) }]
  const capture = async (endpoint, payload = {}) => {
    checks.push({ endpoint, payload, value: await read(endpoint, payload) })
  }
  const capturePages = async (endpoint, payload, phase) => {
    const value = await paginate(read, endpoint, payload, phase)
    checks.push({ endpoint, payload, value })
    return value
  }
  for (const bot of start.bots) {
    const parts = new Set([bot.sessionId, ...(bot.parts ?? []), ...(bot.conversations ?? []).flatMap(chat => chat.parts),
      ...(bot.openParts ?? []).flatMap(chat => [chat.sessionId, ...(chat.parts ?? [])])])
    for (const partId of parts) await capturePages('chat', { botId: bot.id, partId })
    if (start.memory !== false) await capture('memory-view', { botId: bot.id })
    await capture('usage-summary', { botId: bot.id, timeZone: 'UTC' })
  }
  for (const room of start.rooms) {
    await capturePages('room-chat', { roomId: room.id })
    if (start.memory !== false) await capture('memory-view', { roomId: room.id })
  }
  if (start.memory !== false) {
    for (const section of start.sections) await capture('memory-view', { sectionId: section.id })
  }
  const cards = new Set()
  for (const phase of phases) {
    for (const item of await capturePages('board-view', { phase, limit: 100 }, phase)) {
      if (typeof item.id !== 'string' || cards.has(item.id)) throw stale()
      cards.add(item.id)
      await capture('board-item', { id: item.id })
    }
  }
  await capture('schedules')
  const end = await read('state')
  const boardEnd = await read('board-view')
  if (!idle(end) || start.revision !== end.revision || board.revision !== boardEnd.revision) throw stale()

  const data = JSON.stringify({ schema: 1, capturedAt, checks }) + '\n'
  if (Buffer.byteLength(data) > MAX_BYTES) throw stopped('bot/migration-export-too-large', 'The migration export exceeds its size limit.')
  const path = join(home, FILE)
  const temp = join(home, `.${FILE}.${randomUUID()}.tmp`)
  try {
    await writeFile(temp, data, { mode: 0o600, flag: 'wx', signal })
    signal?.throwIfAborted()
    await replaceFile(temp, path)
  } finally {
    await rm(temp, { force: true })
  }
  return { checks: checks.length, capturedAt }
}
