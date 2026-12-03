import { createElement as h, useCallback, useEffect, useRef, useState } from 'react'
import { GodbotModal } from './modal.js'
import { call as localTeam } from './team-ui/api.js'
import { writeClipboard } from './team-ui/dsh-primitives.js'
import { t } from './team-ui/i18n.js'
import style from './remote-workbenches.css'

const button = (label, action, props) => h('button', { type: 'button', onClick: action, ...props }, label)
const choice = (id, name) => h('option', { key: id, value: id }, name || id)
const problem = error => error?.message || String(error)

async function request(body, signal) {
  const res = await fetch('/api/godbot/rpc/workbench', {
    method: 'POST', credentials: 'same-origin', cache: 'no-store', signal,
    headers: { 'content-type': 'application/json' }, body: JSON.stringify(body),
  })
  const reply = await res.json()
  if (!res.ok || !reply.ok) throw new Error(reply.error?.message || 'HTTP ' + res.status)
  return reply.value
}

// A view owns its request and timer. Replacing the peer or conversation unmounts
// that view, so an old peer's late reply cannot appear under a new peer's name.
function useRemoteRead(read, revision, interval = 0) {
  const [result, setResult] = useState({ value: null, error: '' })
  useEffect(() => {
    const controller = new AbortController()
    let timer
    async function load() {
      try {
        const value = await read(controller.signal)
        if (!controller.signal.aborted) setResult({ value, error: '' })
      } catch (error) {
        if (!controller.signal.aborted) setResult(prev => ({ ...prev, error: problem(error) }))
      }
      if (!controller.signal.aborted && interval) timer = setTimeout(load, interval)
    }
    void load()
    return () => { controller.abort(); clearTimeout(timer) }
  }, [read, revision, interval])
  return result
}

function Status({ result }) {
  if (result.error) return h('p', { role: 'alert', className: 'gb-error' }, result.error)
  if (result.value == null) return h('p', { role: 'status' }, t('Connecting…'))
  return null
}

function WriteForm({ label, submit, disabled, single = false }) {
  const [text, setText] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const attempt = useRef(null)
  const writing = useRef(false)
  const onSubmit = async e => {
    e.preventDefault()
    if (writing.current || !text.trim() || disabled) return
    const value = text.trim()
    if (attempt.current?.value !== value) attempt.current = { value, id: crypto.randomUUID() }
    writing.current = true
    setBusy(true)
    setError('')
    try {
      await submit(value, attempt.current.id)
      attempt.current = null
      setText('')
    } catch (error) { setError(problem(error)) }
    finally { writing.current = false; setBusy(false) }
  }
  return h('form', { className: 'gb-wb-form', onSubmit },
    h('label', null, label, h(single ? 'input' : 'textarea', {
      value: text, disabled: busy || disabled, onChange: e => setText(e.target.value),
    })),
    h('button', { type: 'submit', disabled: busy || disabled || !text.trim() }, label),
    error && h('p', { role: 'alert', className: 'gb-error' }, error))
}

function Chat({ remote, entity, room, part, writable, revision }) {
  const [refresh, setRefresh] = useState(0)
  const [cursor, setCursor] = useState(null)
  const read = useCallback(signal => remote(room ? 'room-chat' : 'chat',
    room ? { roomId: entity.id, cursor } : { botId: entity.id, partId: part, cursor }, signal), [remote, room, entity.id, part, cursor])
  const result = useRemoteRead(read, revision + refresh, 4000)
  const items = (result.value?.items || []).filter(item => typeof item.text === 'string' && item.text)
  const canSend = room || part === entity.sessionId || entity.conversations?.some(c => c.head === part && c.background)
  return h('section', null,
    h(Status, { result }),
    result.value && (items.length ? h('ol', { className: 'gb-wb-messages' }, items.map((item, index) =>
      h('li', { key: item.timelineId || index }, h('strong', null, item.kind === 'user' ? t('You') : (item.name || entity.name)),
        h('p', null, item.text)))) : h('p', null, t('No messages yet.'))),
    h('div', { className: 'gb-wb-nav' },
      result.value?.cursor && button(t('Older messages'), () => setCursor(result.value.cursor)),
      cursor && button(t('Latest messages'), () => setCursor(null))),
    !cursor && canSend && h(WriteForm, { label: t('Send message'), disabled: !writable || !result.value || !!result.error, submit: async (text, requestId) => {
      await remote('send', { sessionId: room ? entity.sessionId || entity.id : part, text, requestId })
      setRefresh(n => n + 1)
    } }))
}

function Conversations({ remote, state, writable, revision }) {
  const [selected, setSelected] = useState('')
  const [session, setSession] = useState('')
  const roster = [
    ...(state.bots || []).map(bot => ({ key: 'bot/' + bot.id, entity: bot })),
    ...(state.rooms || []).map(group => ({ key: 'room/' + group.id, entity: group, room: true })),
  ]
  const current = roster.find(item => item.key === selected) ||
    roster.find(item => item.entity.id === state.mainBotId) || roster[0]
  if (!current) return h('p', null, t('No Bots or group chats on this computer.'))
  const { entity, room } = current
  const conversations = entity.conversations || []
  const part = conversations.some(c => c.head === session) ? session : entity.sessionId
  return h('section', null,
    h('label', null, t('Bot or group chat'), h('select', { value: current.key, onChange: e => {
      setSelected(e.target.value); setSession('')
    } }, roster.map(item => choice(item.key, item.entity.name)))),
    !room && conversations.length > 0 && h('label', null, t('Conversation'), h('select', {
      value: part, onChange: e => setSession(e.target.value),
    }, conversations.map(c => choice(c.head, state.partTitles?.[c.head] || (c.current ? t('Current conversation') : c.head))))),
    h(Chat, { key: current.key + '/' + part, remote, entity, room, part, writable, revision }))
}

function Discussion({ remote, id, writable, revision }) {
  const [refresh, setRefresh] = useState(0)
  const read = useCallback(signal => remote('board-discussion', { id }, signal), [remote, id])
  const result = useRemoteRead(read, revision + refresh, 6000)
  return h('section', null, h('h4', null, id), h(Status, { result }),
    result.value?.entries?.map(entry => h('p', { key: entry.id }, entry.body)),
    h(WriteForm, { label: t('Post comment'), disabled: !writable || !result.value || !!result.error,
      submit: async (body, requestId) => {
        await remote('board-comment', { op: 'post', id, body, requestId }); setRefresh(n => n + 1)
      } }))
}

const phaseTitles = { todo: 'To do', doing: 'In progress', attention: 'Needs attention', review: 'In review', done: 'Done', history: 'History' }

function Board({ remote, writable, revision }) {
  const [refresh, setRefresh] = useState(0)
  const [item, setItem] = useState('')
  const [phase, setPhase] = useState('')
  const [after, setAfter] = useState(null)
  const read = useCallback(signal => remote('board-view', { limit: 30, phase, after }, signal), [remote, phase, after])
  const result = useRemoteRead(read, revision + refresh, 6000)
  const columns = result.value?.columns || []
  return h('section', null, h(Status, { result }),
    result.value && h(WriteForm, { label: t('Create work item'), single: true, disabled: !writable || !!result.error,
      submit: async (title, requestId) => {
        await remote('board-action', { op: 'create', title, requestId })
        setRefresh(n => n + 1)
      } }),
    h('label', null, t('Status'), h('select', { value: phase, onChange: e => {
      setPhase(e.target.value); setAfter(null); setItem('')
    } }, choice('', t('All')), ...['todo','doing','attention','review','done','history'].map(value => choice(value, t(phaseTitles[value]))))),
    after && button(t('First page'), () => setAfter(null)),
    columns.map(col => col.items?.length > 0 && h('section', { key: col.phase }, h('h4', null, t(phaseTitles[col.phase] || col.phase)),
      h('ul', { className: 'gb-wb-cards' }, col.items.map(card => h('li', { key: card.id },
        button(card.id + ' · ' + card.title, () => setItem(card.id), { 'aria-pressed': item === card.id })))),
      col.next && button(t('Next page'), () => { setPhase(col.phase); setAfter({ [col.phase]: col.next }); setItem('') }))),
    result.value && columns.every(col => !col.items?.length) && h('p', null, t('No work items yet.')),
    item && h(Discussion, { key: item, remote, id: item, writable, revision }))
}

function Target({ peer, back }) {
  const [tab, setTab] = useState('team')
  const [refresh, setRefresh] = useState(0)
  const remote = useCallback((endpoint, payload, signal) => request({ action: 'call', id: peer.id, endpoint, payload }, signal), [peer.id])
  const read = useCallback(signal => remote('state', {}, signal), [remote])
  const result = useRemoteRead(read, refresh, 10000)
  const writable = !!result.value && !result.error && !result.value.readOnly
  return h('section', { className: 'gb-wb-target' },
    h('div', { className: 'gb-wb-nav' }, button(t('Switch workbench'), back),
      h('strong', null, t('Remote workbench') + ' · ' + (peer.name || peer.id)), h('code', null, peer.fingerprint)),
    h('nav', { className: 'gb-wb-nav' }, button(t('Conversations'), () => setTab('team'), { 'aria-pressed': tab === 'team' }),
      button(t('Work board'), () => setTab('board'), { 'aria-pressed': tab === 'board' }),
      button(t('Refresh'), () => setRefresh(n => n + 1))),
    h(Status, { result }),
    result.value?.readOnly && h('p', { role: 'status' }, String(result.value.readOnly)),
    result.value && (tab === 'team' ? h(Conversations, { remote, state: result.value, writable, revision: refresh }) :
      h(Board, { remote, writable, revision: refresh })))
}

function Pairing({ open }) {
  const [refresh, setRefresh] = useState(0)
  const [offer, setOffer] = useState('')
  const [review, setReview] = useState(null)
  const [invitation, setInvitation] = useState(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [copied, setCopied] = useState(false)
  const list = useCallback(signal => request({ action: 'list' }, signal), [])
  const peers = useRemoteRead(list, refresh)
  const phone = useCallback(async signal => (await localTeam('state', { avatars: 'ref' }, signal)).phone, [])
  const inbound = useRemoteRead(phone, refresh)
  const [confirm, setConfirm] = useState(null)
  const run = async action => {
    setError(''); setBusy(true)
    try { await action() } catch (error) { setError(problem(error)) } finally { setBusy(false) }
  }
  useEffect(() => {
    if (!invitation) return
    const timer = setTimeout(() => setInvitation(null), Math.max(0, invitation.expiresAt - Date.now()))
    return () => clearTimeout(timer)
  }, [invitation])
  return h('section', null,
    h('h3', null, t('Paired workbenches')), h(Status, { result: peers }),
    peers.value?.length === 0 && h('p', null, t('No paired workbenches yet.')),
    h('ul', { className: 'gb-wb-cards' }, peers.value?.map(peer => h('li', { key: peer.id },
      button(peer.name || peer.id, () => run(async () => open(await request({ action: 'open', id: peer.id }))), { disabled: busy }),
      h('code', null, peer.fingerprint), button(t('Forget'), () => setConfirm({ peer, incoming: false }), { disabled: busy })))),
    h('h3', null, t('Pair another workbench')),
    h('label', null, t('Invitation from the other computer'), h('input', { type: 'password', autoComplete: 'off', spellCheck: false, value: offer,
      disabled: busy, onChange: e => { setOffer(e.target.value); setReview(null) } })),
    review ? h('div', { className: 'gb-wb-nav' }, h('span', null, (review.name || review.id) + ' · ' + review.fingerprint),
      button(t('Confirm pairing'), () => run(async () => {
        const peer = await request({ action: 'pair', offer }); setOffer(''); setReview(null); open(peer)
      }), { disabled: busy })) :
      button(t('Check invitation'), () => run(async () => setReview(await request({ action: 'inspect', offer }))), { disabled: busy || !offer.trim() }),
    h('h3', null, t('Access to this workbench')), h(Status, { result: inbound }),
    h('p', null, t('Invited computers can read conversations, send messages, and create or comment on work items.')),
    inbound.value && (inbound.value.on ? button(t('Create workbench invitation'), () => run(async () => {
      const result = await localTeam('phone-pair', { scope: 'workbench' })
      setCopied(false); setInvitation(result.pairing)
    }), { disabled: busy }) : button(t('Enable team link'), () => run(async () => {
      await localTeam('phone-set', { on: true }); setRefresh(n => n + 1)
    }), { disabled: busy })),
    invitation && h('div', { className: 'gb-wb-nav' }, h('label', null, t('One-time invitation'), h('input', {
      type: 'password', value: invitation.uri, readOnly: true, autoComplete: 'off', onFocus: e => e.target.select(),
    })), h('code', null, invitation.fingerprint),
    button(copied ? t('Copied') : t('Copy'), () => run(async () => { if (!await writeClipboard(invitation.uri)) throw new Error(t('Could not copy the invitation. Select and copy the field instead.')); setCopied(true) }), { disabled: busy })),
    h('ul', { className: 'gb-wb-cards' }, inbound.value?.phones?.filter(peer => peer.scope === 'workbench').map(peer =>
      h('li', { key: peer.id }, h('span', null, peer.name || peer.id),
        button(t('Revoke access'), () => setConfirm({ peer, incoming: true }), { disabled: busy })))),
    confirm && h('div', { className: 'gb-wb-nav' }, h('span', null, confirm.peer.name || confirm.peer.id),
      button(t('Cancel'), () => setConfirm(null)), button(t('Confirm'), () => run(async () => {
        if (confirm.incoming) await localTeam('phone-remove', { id: confirm.peer.id })
        else await request({ action: 'forget', id: confirm.peer.id })
        setConfirm(null); setRefresh(n => n + 1)
      }), { disabled: busy })),
    error && h('p', { role: 'alert', className: 'gb-error' }, error))
}

export function RemoteWorkbenches({ close }) {
  const [peer, setPeer] = useState(null)
  return h(GodbotModal, { title: t('Remote workbenches'), close, wide: true }, h('style', null, style),
    h('div', { className: 'gb-workbenches' }, peer ? h(Target, { key: peer.id, peer, back: () => setPeer(null) }) : h(Pairing, { open: setPeer })))
}
