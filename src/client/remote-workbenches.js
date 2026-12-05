import { Fragment, createElement as h, useCallback, useEffect, useRef, useState } from 'react'
import { GodbotModal } from './modal.js'
import { Icon } from './chat-ui.js'
import { m } from './machine-copy.js'
import { call as localTeam } from './team-ui/api.js'
import { writeClipboard } from '#godbot-client-primitives'
import { t } from './team-ui/i18n.js'
import { hasRelayAccountUI, RelayAccountPanel } from './relay-account.js'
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
  if (!current) return h('p', null, t('No Bots or group chats in this workbench.'))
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

function Target({ peer, peers, tab, setTab, manage, local, opening, open, error }) {
  const [refresh, setRefresh] = useState(0)
  const heading = useRef(null)
  const remote = useCallback((endpoint, payload, signal) => request({ action: 'call', id: peer.id, endpoint, payload }, signal), [peer.id])
  const read = useCallback(signal => remote('state', {}, signal), [remote])
  const result = useRemoteRead(read, refresh, 10000)
  const writable = !!result.value && !result.error && !result.value.readOnly && !opening
  const name = peer.name || peer.id
  useEffect(() => { heading.current?.focus() }, [])
  return h('section', { className: 'gb-wb-target' },
    h('header', { className: 'gb-wb-active' },
      h('div', { className: 'gb-wb-identity' },
        h('span', { className: 'gb-wb-device-icon' }, h(Icon, { name: 'monitor', size: 20 })),
        h('div', null, h('span', { className: 'gb-wb-muted' }, t('Remote workbench')),
          h('h3', { ref: heading, tabIndex: -1 }, name), h('code', null, peer.fingerprint))),
      h('p', { role: 'status', className: 'gb-wb-connection', 'data-state': result.error ? 'error' : result.value ? 'connected' : 'pending' },
        t(result.error ? 'Connection unavailable' : result.value ? 'Connected' : 'Connecting…'))),
    h('div', { className: 'gb-wb-switch' },
      peers.length > 1 && h('label', null, t('Switch workbench'), h('select', {
        value: peer.id, disabled: !!opening, onChange: e => open(e.target.value),
      }, peers.map(item => {
        const duplicateName = item.name && peers.some(other => other.id !== item.id && item.name === other.name)
        return choice(item.id, duplicateName ? `${item.name} · ${(item.fingerprint || item.id).slice(-6)}` : item.name)
      }))),
      h('div', { className: 'gb-wb-nav' },
        button(t('Manage access'), manage),
        button(h(Fragment, null, h(Icon, { name: 'back', size: 16 }), m('This device')), local))),
    opening && h('p', { role: 'status' }, t('Connecting to {name}…', { name: opening.name || opening.id })),
    error && h('p', { role: 'alert', className: 'gb-wb-notice' }, error),
    result.error && h('p', { role: 'alert', className: 'gb-wb-notice' }, result.error),
    result.value?.readOnly && h('p', { role: 'status' }, String(result.value.readOnly)),
    h('div', { className: 'gb-wb-target-body' },
      h('nav', { className: 'gb-wb-nav gb-wb-tabs', 'aria-label': t('Remote workbench') },
        button(t('Conversations'), () => setTab('team'), { 'aria-pressed': tab === 'team' }),
        button(t('Work board'), () => setTab('board'), { 'aria-pressed': tab === 'board' }),
        button(t('Refresh'), () => setRefresh(n => n + 1), { className: 'gb-wb-refresh' })),
      result.value && (tab === 'team' ? h(Conversations, { remote, state: result.value, writable, revision: refresh }) :
        h(Board, { remote, writable, revision: refresh }))))
}

function Pairing({ peers, opening, open, connectionError, refreshPeers, paired, close, launchDesktop, launchCluster }) {
  const [refresh, setRefresh] = useState(0)
  const [offer, setOffer] = useState('')
  const [review, setReview] = useState(null)
  const [invitation, setInvitation] = useState(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [copied, setCopied] = useState(false)
  const phone = useCallback(async signal => (await localTeam('state', { avatars: 'ref' }, signal)).phone, [])
  const inbound = useRemoteRead(phone, refresh)
  const [confirm, setConfirm] = useState(null)
  const busyRef = useRef(false)
  const run = async action => {
    if (busyRef.current) return
    busyRef.current = true
    setError(''); setBusy(true)
    try { await action() } catch (error) { setError(problem(error)) }
    finally { busyRef.current = false; setBusy(false) }
  }
  useEffect(() => {
    if (!invitation) return
    const timer = setTimeout(() => setInvitation(null), Math.max(0, invitation.expiresAt - Date.now()))
    return () => clearTimeout(timer)
  }, [invitation])
  const disabled = busy || !!opening
  const confirmation = peer => confirm?.peer.id === peer.id && h('div', { className: 'gb-wb-confirm' },
    h('p', null, t(confirm.incoming ? 'Revoke access for {name}?' : 'Forget {name}?', { name: peer.name || peer.id })),
    h('div', { className: 'gb-wb-nav' }, button(t('Cancel'), () => setConfirm(null), { disabled }),
      button(t('Confirm'), () => run(async () => {
        if (confirm.incoming) {
          await localTeam('phone-remove', { id: peer.id })
          setRefresh(n => n + 1)
        } else {
          await request({ action: 'forget', id: peer.id })
          refreshPeers()
        }
        setConfirm(null)
      }), { className: 'gb-wb-destructive', disabled })))
  const submitOffer = e => {
    e.preventDefault()
    if (disabled || !offer.trim()) return
    void run(async () => {
      if (review) paired(await request({ action: 'pair', offer }))
      else setReview(await request({ action: 'inspect', offer }))
    })
  }
  const incoming = inbound.value?.phones?.filter(peer => peer.scope === 'workbench') || []

  return h(Fragment, null,
    (error || connectionError) && h('p', { role: 'alert', className: 'gb-wb-notice' }, error || connectionError),
    h('div', { className: 'gb-wb-home' },
      h('section', { className: 'gb-wb-saved' },
        h('div', { className: 'gb-wb-local' }, h('div', { className: 'gb-wb-identity' },
          h('span', { className: 'gb-wb-device-icon' }, h(Icon, { name: 'monitor', size: 20 })),
          h('strong', null, m('This device'))),
        button(t('Return to workbench'), close, { disabled })),
        hasRelayAccountUI() && h(RelayAccountPanel, { initialServer: inbound.value?.server, onChanged: refreshPeers }),
        h('h3', null, t(hasRelayAccountUI() ? 'Remote workbenches' : 'Paired workbenches')),
        h(Status, { result: peers }),
        peers.error && button(t('Refresh'), refreshPeers),
        peers.value?.length === 0 && h('p', { className: 'gb-wb-empty' }, t(hasRelayAccountUI() ? 'No remote workbenches yet.' : 'No paired workbenches yet.')),
        h('ul', { className: 'gb-wb-peer-list' }, peers.value?.map(peer => {
          const name = peer.name || peer.id
          return h('li', { key: peer.id },
            h('div', { className: 'gb-wb-peer-row' }, h('div', { className: 'gb-wb-identity' },
              h('span', { className: 'gb-wb-device-icon' }, h(Icon, { name: 'monitor', size: 20 })),
              h('div', null, h('strong', null, name), peer.account
                ? h('span', { className: 'gb-wb-muted' }, t(peer.online ? 'On your account · online' : 'On your account · offline'))
                : h('code', null, peer.fingerprint))),
            h('div', { className: 'gb-wb-nav' },
              button(t(opening?.id === peer.id ? 'Connecting…' : 'Open workbench'), () => open(peer.id), {
                className: 'gb-wb-peer-open gb-wb-primary', disabled: disabled || peer.account && !peer.online, 'aria-label': t('Open workbench: {name}', { name }),
              }),
              !peer.account && button(t('Forget'), () => setConfirm({ peer, incoming: false }), { className: 'gb-wb-subtle', disabled,
                'aria-label': t('Forget {name}', { name }),
              }))),
            !confirm?.incoming && confirmation(peer))
        }))),
      h('aside', { className: 'gb-wb-actions' },
        h('details', { className: 'gb-wb-disclosure' },
          h('summary', null, h(Icon, { name: 'add', size: 16 }), t('Pair another workbench')),
          h('form', { onSubmit: submitOffer },
            h('label', null, t('Workbench invitation'), h('input', { type: 'password', autoComplete: 'off', spellCheck: false,
              value: offer, disabled, onChange: e => { setOffer(e.target.value); setReview(null) } })),
            review && h('div', { className: 'gb-wb-review' },
              h('p', null, t('Compare this fingerprint in the remote workbench.')),
              h('strong', null, review.name || review.id), h('code', null, review.fingerprint)),
            h('button', { type: 'submit', className: 'gb-wb-primary', disabled: disabled || !offer.trim() },
              t(review ? 'Confirm pairing' : 'Check invitation')))),
        h('details', { className: 'gb-wb-disclosure' },
          h('summary', null, h(Icon, { name: 'sliders', size: 16 }), t('Access to this workbench')),
          h('div', { className: 'gb-wb-access' }, h(Status, { result: inbound }),
            h('p', { className: 'gb-wb-muted' }, t('Paired workbenches can read conversations, send messages, and create or comment on work items.')),
            inbound.value && (inbound.value.on ? button(t('Create workbench invitation'), () => run(async () => {
              const result = await localTeam('phone-pair', { scope: 'workbench' })
              setCopied(false); setInvitation(result.pairing)
            }), { disabled }) : button(t('Enable team link'), () => run(async () => {
              await localTeam('phone-set', { on: true }); setRefresh(n => n + 1)
            }), { disabled })),
            invitation && h('div', { className: 'gb-wb-review' },
              h('label', null, t('One-time invitation'), h('input', {
                type: 'password', value: invitation.uri, readOnly: true, autoComplete: 'off', onFocus: e => e.target.select(),
              })), h('code', null, invitation.fingerprint),
              button(copied ? t('Copied') : t('Copy'), () => run(async () => {
                if (!await writeClipboard(invitation.uri)) throw new Error(t('Could not copy the invitation. Select and copy the field instead.'))
                setCopied(true)
              }), { disabled })),
            incoming.length > 0 && h('ul', { className: 'gb-wb-incoming-list' }, incoming.map(peer => h('li', { key: peer.id },
              h('div', { className: 'gb-wb-peer-row' }, h('strong', null, peer.name || peer.id),
                button(t('Revoke access'), () => setConfirm({ peer, incoming: true }), { disabled })),
              confirm?.incoming && confirmation(peer)))))),
        (launchDesktop || launchCluster) && h('div', { className: 'gb-wb-tools' },
          launchDesktop && button(h(Fragment, null, h(Icon, { name: 'terminal', size: 16 }), m('Terminal & desktop')), launchDesktop, { disabled }),
          launchCluster && button(h(Fragment, null, h(Icon, { name: 'board', size: 16 }), m('Worker cluster')), launchCluster, { disabled })))))
}

export function RemoteWorkbenches({ close, launchDesktop, launchCluster }) {
  const [peer, setPeer] = useState(null)
  const [tab, setTab] = useState('team')
  const [refresh, setRefresh] = useState(0)
  const [opening, setOpening] = useState(null)
  const [error, setError] = useState('')
  const pending = useRef(null)
  const list = useCallback(signal => request({ action: 'list' }, signal), [])
  const peers = useRemoteRead(list, refresh, hasRelayAccountUI() ? 8000 : 0)
  useEffect(() => () => pending.current?.abort(), [])
  const refreshPeers = () => setRefresh(n => n + 1)
  const manage = () => {
    pending.current?.abort()
    pending.current = null
    setOpening(null)
    setError('')
    setPeer(null)
    refreshPeers()
  }
  const open = async id => {
    const selected = peers.value?.find(item => item.id === id)
    if (!selected || id === peer?.id || pending.current) return
    const controller = new AbortController()
    pending.current = controller
    setError('')
    setOpening(selected)
    try {
      const target = await request({ action: 'open', id }, controller.signal)
      if (!controller.signal.aborted) setPeer(target)
    } catch (error) {
      if (!controller.signal.aborted) setError(problem(error))
    } finally {
      if (pending.current === controller) {
        pending.current = null
        setOpening(null)
      }
    }
  }
  const paired = target => {
    setError('')
    setPeer(target)
    refreshPeers()
  }
  const choices = [...(peers.value || [])]
  if (peer && !choices.some(item => item.id === peer.id)) choices.push(peer)
  const selectedPeer = peer && choices.find(item => item.id === peer.id)
  return h(GodbotModal, { title: launchDesktop || launchCluster ? m('Remote Access') : t('Remote workbenches'), close, closeLabel: t('Close'), wide: true },
    h('style', null, style), h('div', { className: 'gb-workbenches' }, peer
      ? h(Target, { key: peer.id, peer: selectedPeer, peers: choices, tab, setTab, manage, local: close, opening, open, error })
      : h(Pairing, { peers, opening, open, connectionError: error, refreshPeers, paired, close, launchDesktop, launchCluster })))
}
