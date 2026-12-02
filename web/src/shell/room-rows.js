import { createElement as h, Fragment } from 'react'
import { ChatRows } from '../../../src/client/team-ui/cells.js'
import { t } from '../../../src/client/team-ui/i18n.js'
import { UserMessageCell } from '../../../src/client/team-ui/user-message.js'
import { clockLabel } from '../../../src/client/team-ui/text.js'

// A group chat's rows as the DSH shell draws its group Session: the user's messages
// in the user's own row (.bt-umsg, user-message.js), each member's message under its
// name with the tool count that opens its process beside the group (GroupMessage,
// .bt-group-work), and the round's event lines (a member at work, done, failed…).
// The rows come from the host's room-chat read.

const SEPARATOR_GAP_MS = 30 * 60 * 1000

// The room-chat round events the live group chat draws as event lines (RelayEvent).
const ROUND_EVENTS = new Set(['done', 'stopped', 'working', 'approval', 'failed', 'missed', 'lookup', 'resumed', 'cut',
  'helper-failed', 'admin-passed', 'paused', 'folder'])

/** What a room-chat item is drawn as: `user`, a ChatRows row, or nothing. */
export function roomRow(item) {
  if (item?.kind === 'user') return { user: item }
  if (item?.kind === 'bot' && typeof item.botId === 'string' && item.botId !== '') {
    return {
      row: {
        kind: 'post', botId: item.botId, name: item.name, text: item.text ?? '', time: item.time,
        ...(item.duration === undefined ? {} : { duration: item.duration }),
        ...(item.claims === undefined ? {} : { claims: item.claims }),
        ...(item.changes === undefined ? {} : { changes: item.changes }),
        ...(item.work === undefined ? {} : { work: item.work }),
        ...(item.whole === undefined ? {} : { file: item.whole.file, length: item.whole.length }),
      },
    }
  }
  if (item?.kind === 'event' && ROUND_EVENTS.has(item.event)) {
    const reply = { kind: item.event, time: item.time }
    for (const key of ['botId', 'name', 'color', 'text', 'code', 'status', 'work', 'changes', 'stopReason', 'helper', 'count', 'names', 'idle']) {
      if (item[key] !== undefined) reply[key] = item[key]
    }
    return { row: { kind: 'relay', reply, time: item.time } }
  }
  return { row: item }
}

export function RoomRows({ items, sessionId, roster, actions, useUi, useRoster }) {
  const readRoster = useRoster ?? (selector => selector(roster))
  const out = []
  let chunk = []
  let before
  const flush = () => {
    if (chunk.length === 0) return
    const rows = chunk
    chunk = []
    out.push(h(ChatRows, { key: `rows-${out.length}`, items: rows, sessionId, roster, actions, useUi }))
  }
  items.forEach((item, index) => {
    const shown = roomRow(item)
    const time = shown.user?.time ?? shown.row?.time
    if (Number.isFinite(time) && (before === undefined || time - before >= SEPARATOR_GAP_MS)) {
      flush()
      out.push(h('div', { key: `clock-${index}`, className: 'bt-time-sep', role: 'separator' }, clockLabel(time)))
    }
    if (Number.isFinite(time)) before = time
    if (shown.user !== undefined) {
      flush()
      const user = shown.user
      const content = [{ type: 'text', text: user.text ?? '' }]
      out.push(h(UserMessageCell, {
        key: `user-${user.id ?? index}`,
        node: { kind: 'user', data: { content, time: user.time, ...(user.via ? { source: { rpcId: `im:${user.via}` } } : {}) } },
        sessionId,
        useRoster: readRoster,
        actions,
      }))
      if (user.images > 0) {
        out.push(h('div', { key: `user-images-${user.id ?? index}`, className: 'bt-urow' },
          h('span', { className: 'bt-uimages' }, user.images === 1 ? t('1 image') : t('{count} images', { count: user.images }))))
      }
      return
    }
    if (shown.row !== undefined) chunk.push(shown.row)
  })
  flush()
  return h(Fragment, null, out)
}
