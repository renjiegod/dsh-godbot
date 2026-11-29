import { createElement as h, useEffect, useState } from 'react'
import { call } from './team-ui/api.js'
import { anchoredItems } from '../host/team-runtime/shared/work-board.js'
import { hostText, t } from './team-ui/i18n.js'

// A link into an old part must not follow the owner's currently selected chat.
export function BoardAnchor({ anchor, actions, back }) {
  const [value, setValue] = useState(null),
    [error, setError] = useState('')
  useEffect(() => {
    let mounted = true
    setValue(null)
    setError('')
    const match = String(anchor.messageId ?? '').match(/^(?:[a-z]+:)?(\d+)$/i)
    const common = { partId: anchor.sessionId, anchorSeq: match ? Number(match[1]) : undefined, steps: false }
    const request = anchor.roomId
      ? call('room-chat', { ...common, roomId: anchor.roomId })
      : call('chat', { ...common, botId: anchor.botId })
    request.then(
      (v) => {
        if (mounted) setValue(v)
      },
      (e) => {
        if (mounted) setError(e.message)
      },
    )
    return () => {
      mounted = false
    }
  }, [anchor])
  const lines = (value?.items ?? []).filter((i) => typeof i.text === 'string' && i.text.trim())
  const pertinent = anchoredItems(lines, anchor.messageId, anchor.turnId)
  return h(
    'section',
    null,
    h('h2', null, t('Source record')),
    h('p', null, anchor.sessionId || anchor.roomId),
    error ? h('p', { className: 'gb-alert', role: 'alert' }, hostText(error)) : !value ? h('p', null, t('Loading…')) : null,
    value && !pertinent.length
      ? h(
          'p',
          { role: 'status' },
          t(
            anchor.messageId == null && anchor.turnId == null
              ? 'This record identifies the conversation only.'
              : 'The linked message is unavailable.',
          ),
        )
      : null,
    ...pertinent.map((i, n) => h('pre', { key: n }, i.text)),
    h(
      'footer',
      null,
      h('button', { onClick: back }, t('Back')),
      h('button', { onClick: () => actions.openWorkSession(anchor) }, t('Open conversation')),
    ),
  )
}
