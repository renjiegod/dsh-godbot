import { Fragment, createElement as h, useEffect, useRef, useState } from 'react'
import { hostText, t } from './team-ui/i18n.js'
import style from './relay-account.css'

export function hasRelayAccountUI() {
  return globalThis.window?.__GODBOT_HOST_IDENTITY__?.mode === 'standalone'
}

async function request(action, fields, signal) {
  const response = await fetch('/api/godbot/rpc/account', {
    method: 'POST',
    credentials: 'same-origin',
    cache: 'no-store',
    headers: { 'content-type': 'application/json' },
    signal,
    body: JSON.stringify({ action, ...fields }),
  })
  const reply = await response.json().catch(() => null)
  if (!response.ok || !reply?.ok) throw new Error(reply?.error?.message
    ? hostText(reply.error.message)
    : t('Could not reach the Godbot account service.'))
  return reply.value
}

const button = (label, onClick, props) => h('button', { type: 'button', onClick, ...props }, label)

function Devices({ account, busy, onRevoke }) {
  const [confirm, setConfirm] = useState(null)
  const devices = account.devices ?? []
  return h('details', { className: 'gb-account-devices' },
    h('summary', null, t('Manage devices')),
    !devices.length && h('p', { className: 'gb-account-hint' }, t('No account devices are available.')),
    h('ul', null, devices.map(device => {
      const current = account.deviceId === device.id
      const name = device.name || device.id
      const selected = confirm === device.id
      return h('li', { key: device.id },
        h('div', { className: 'gb-account-device-row' },
          h('div', null, h('strong', null, name),
            h('div', { className: 'gb-account-hint' },
              [current && t('This device'), t(device.online ? 'Online' : 'Offline')].filter(Boolean).join(' · '))),
          !current && !selected && button(t('Remove device'), () => setConfirm(device.id), {
            disabled: busy, 'aria-label': t('Remove device {name}', { name }),
          })),
        selected && h('div', { className: 'gb-account-confirm' },
          h('p', null, t('Remove {name} from your account? Its account sessions will end.', { name })),
          h('div', { className: 'gb-account-actions' },
            button(t('Cancel'), () => setConfirm(null), { disabled: busy }),
            button(t('Remove device'), async () => {
              if (await onRevoke(device.id)) setConfirm(null)
            }, { disabled: busy }))))
    })))
}

export function RelayAccountPanel({ initialServer = '', onChanged }) {
  const [account, setAccount] = useState(null)
  const [editingServer, setEditingServer] = useState(null)
  const [username, setUsername] = useState('')
  const [registering, setRegistering] = useState(false)
  const [busy, setBusy] = useState('')
  const [error, setError] = useState('')
  const [loadError, setLoadError] = useState('')
  const [revision, setRevision] = useState(0)
  const operation = useRef(null)
  const read = useRef(null)
  const signedIn = !!account?.username
  const server = editingServer ?? (account?.server || initialServer)

  useEffect(() => () => operation.current?.abort(), [])
  useEffect(() => {
    if (busy) return
    const controller = new AbortController()
    read.current = controller
    let timer
    const load = async () => {
      try {
        const result = await request('status', null, controller.signal)
        if (!controller.signal.aborted) {
          setAccount(result)
          setLoadError('')
        }
      } catch (failure) {
        if (!controller.signal.aborted) setLoadError(failure.message)
      }
      if (!controller.signal.aborted && signedIn) timer = setTimeout(load, 10000)
    }
    void load()
    return () => { controller.abort(); clearTimeout(timer) }
  }, [signedIn, busy, revision])

  async function mutate(action, fields) {
    if (operation.current) return false
    const controller = new AbortController()
    operation.current = controller
    read.current?.abort()
    setBusy(action)
    setError('')
    try {
      const result = await request(action, fields, controller.signal)
      if (controller.signal.aborted) return false
      setAccount(result)
      setLoadError('')
      onChanged?.()
      return true
    } catch (failure) {
      if (!controller.signal.aborted) setError(failure.message)
      return false
    } finally {
      operation.current = null
      if (!controller.signal.aborted) setBusy('')
    }
  }

  const submit = event => {
    event.preventDefault()
    if (operation.current) return
    const passwordInput = event.currentTarget.elements.namedItem('password')
    const password = passwordInput.value
    if (!server.trim() || !username.trim() || !password) return
    passwordInput.value = ''
    void mutate(registering ? 'register' : 'login', { server: server.trim(), username: username.trim(), password })
  }

  return h('section', { className: 'gb-account', 'aria-label': t('Relay account'), 'aria-busy': !!busy },
    h('style', null, style),
    h('div', { className: 'gb-account-heading' },
      h('h3', null, t('Relay account')),
      signedIn && button(t('Sign out'), () => void mutate('logout'), { disabled: !!busy })),
    signedIn ? h(Fragment, null,
      h('div', { className: 'gb-account-signed-in' }, h('strong', null, account.username),
        h('span', { className: 'gb-account-hint' }, account.server)),
      h(Devices, { key: account.deviceId, account, busy: !!busy, onRevoke: deviceId => mutate('revoke', { deviceId }) }))
      : account ? h(Fragment, null,
        h('p', { className: 'gb-account-hint' }, t('Sign in on your other devices to access their workbenches and available remote sessions.')),
        h('form', { className: 'gb-account-form', onSubmit: submit },
          h('label', { className: 'gb-account-relay' }, t('Relay server'), h('input', {
            type: 'url', value: server, placeholder: 'wss://relay.example.org/v1/link', required: true, spellCheck: false,
            disabled: !!busy, onChange: event => setEditingServer(event.target.value),
          })),
          h('label', null, t('Username'), h('input', {
            type: 'text', value: username, autoComplete: 'username', required: true, spellCheck: false, autoCapitalize: 'none',
            disabled: !!busy, onChange: event => setUsername(event.target.value),
          })),
          h('label', null, t('Password'), h('input', {
            key: registering ? 'new' : 'current', type: 'password', name: 'password', required: true,
            autoComplete: registering ? 'new-password' : 'current-password', disabled: !!busy,
          })),
          h('div', { className: 'gb-account-actions' },
            h('button', { type: 'submit', className: 'gb-account-primary', disabled: !!busy },
              t(registering ? 'Create account' : 'Sign in')),
            button(t(registering ? 'Use an existing account' : 'Create an account'), () => {
              setRegistering(value => !value)
              setError('')
            }, { disabled: !!busy }))))
        : !loadError && h('p', { role: 'status' }, t('Connecting…')),
    (error || loadError || account?.error) && h('p', { role: 'alert', className: 'gb-account-error' },
      error || loadError || hostText(account.error)),
    !account && loadError && button(t('Retry'), () => setRevision(value => value + 1)))
}
