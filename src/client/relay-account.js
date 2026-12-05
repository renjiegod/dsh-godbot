import { Fragment, createElement as h, useEffect, useRef, useState } from 'react'
import { GitHubMark } from './team-ui/connector-marks.js'
import { hostText, t } from './team-ui/i18n.js'
import { reserveWindow } from './team-ui/open-window.js'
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

function githubAuthorizationURL(value) {
  try {
    const url = new URL(value)
    if (url.origin === 'https://github.com' && url.pathname === '/login/oauth/authorize' &&
        !url.username && !url.password && !url.hash) return url.href
  } catch {}
  return ''
}

function closeGithubFlow(flow, cancel) {
  if (!flow) return
  flow.controller.abort()
  clearTimeout(flow.timer)
  try { flow.window.close() } catch {}
  if (cancel && flow.token) void request('github-cancel', { flowToken: flow.token }).catch(() => {})
}

function Devices({ account, busy, onRename, onRevoke }) {
  const [confirm, setConfirm] = useState(null)
  const [edit, setEdit] = useState(null)
  const devices = account.devices ?? []
  return h('details', { className: 'gb-account-devices' },
    h('summary', null, t('Manage devices')),
    !devices.length && h('p', { className: 'gb-account-hint' }, t('No account devices are available.')),
    h('ul', null, devices.map(device => {
      const current = account.deviceId === device.id
      const name = device.name || device.id
      const selected = confirm === device.id
      const editing = edit?.id === device.id
      const draft = editing ? edit.name.trim() : ''
      const canSave = !busy && draft && draft !== device.name
      return h('li', { key: device.id },
        h('div', { className: 'gb-account-device-row' },
          h('div', null, h('strong', null, name),
            h('div', { className: 'gb-account-hint' },
              [current && t('This device'), t(device.online ? 'Online' : 'Offline')].filter(Boolean).join(' · '))),
          !editing && !selected && h('div', { className: 'gb-account-actions' },
            button(t('Rename'), () => {
              setConfirm(null)
              setEdit({ id: device.id, name: device.name || '' })
            }, { disabled: busy, 'aria-label': t('Rename device {name}', { name }) }),
            !current && button(t('Remove device'), () => {
              setEdit(null)
              setConfirm(device.id)
            }, { disabled: busy, 'aria-label': t('Remove device {name}', { name }) }))),
        editing && h('form', {
          className: 'gb-account-device-edit', onSubmit: async event => {
            event.preventDefault()
            if (canSave && await onRename(device.id, draft)) setEdit(null)
          },
        },
        h('label', null, t('Device name'), h('input', {
          type: 'text', value: edit.name, autoFocus: true, disabled: busy, required: true,
          onChange: event => setEdit({ id: device.id, name: event.target.value }),
        })),
        h('div', { className: 'gb-account-actions' },
          button(t('Cancel'), () => setEdit(null), { disabled: busy }),
          h('button', { type: 'submit', className: 'gb-account-primary', disabled: !canSave }, t('Save')))),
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
  const [providers, setProviders] = useState(null)
  const [authorizationURL, setAuthorizationURL] = useState('')
  const operation = useRef(null)
  const githubFlow = useRef(null)
  const read = useRef(null)
  const signedIn = !!account?.username
  const server = editingServer ?? (account?.server || initialServer)
  const serverAddress = server.trim()
  const accountReady = !!account
  const githubAvailable = providers?.server === serverAddress && providers.github

  useEffect(() => () => {
    operation.current?.abort()
    closeGithubFlow(githubFlow.current, true)
  }, [])

  useEffect(() => {
    if (!accountReady || signedIn || !serverAddress) return
    const controller = new AbortController()
    const timer = setTimeout(async () => {
      try {
        const result = await request('providers', { server: serverAddress }, controller.signal)
        if (!controller.signal.aborted) setProviders({ server: serverAddress, github: result?.github === true })
      } catch {
        if (!controller.signal.aborted) setProviders({ server: serverAddress, github: false })
      }
    }, 300)
    return () => { controller.abort(); clearTimeout(timer) }
  }, [accountReady, signedIn, serverAddress])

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
    if (operation.current || githubFlow.current) return false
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

  function finishGithub(flow, result, failure) {
    if (!flow || githubFlow.current !== flow || flow.controller.signal.aborted) return
    githubFlow.current = null
    closeGithubFlow(flow, !result)
    setAuthorizationURL('')
    setBusy('')
    if (failure) setError(failure.message)
    if (result) {
      setAccount(result)
      setLoadError('')
      onChanged?.()
    }
  }

  async function pollGithub(flow) {
    if (flow.controller.signal.aborted) return
    if (Date.now() >= flow.deadline) {
      finishGithub(flow, null, new Error(t('GitHub sign-in expired. Try again.')))
      return
    }
    try {
      const result = await request('github-complete', { flowToken: flow.token }, flow.controller.signal)
      if (flow.controller.signal.aborted) return
      if (result?.pending === true) {
        flow.timer = setTimeout(() => void pollGithub(flow), flow.interval)
        return
      }
      if (result?.provider !== 'github' || !result.username) throw new Error(t('Could not finish signing in with GitHub.'))
      finishGithub(flow, result)
    } catch (failure) {
      finishGithub(flow, null, failure)
    }
  }

  async function startGithub() {
    if (!githubAvailable || operation.current || githubFlow.current) return
    const flow = { controller: new AbortController(), window: reserveWindow() }
    githubFlow.current = flow
    read.current?.abort()
    setBusy('github')
    setError('')
    try {
      const result = await request('github-start', { server: serverAddress }, flow.controller.signal)
      if (flow.controller.signal.aborted) return
      flow.token = result?.flowToken
      const url = githubAuthorizationURL(result?.authorizationURL)
      if (!flow.token || !url || !Number.isFinite(result.expiresInMs) || result.expiresInMs <= 0) {
        throw new Error(t('Could not start signing in with GitHub.'))
      }
      flow.deadline = Date.now() + result.expiresInMs
      flow.interval = Math.max(500, result.pollAfterMs || 1000)
      setAuthorizationURL(url)
      // If the browser blocked the popup, the panel keeps this same URL as a link.
      try { flow.window.go(url) } catch {}
      flow.timer = setTimeout(() => void pollGithub(flow), flow.interval)
    } catch (failure) {
      finishGithub(flow, null, failure)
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
      h('div', { className: 'gb-account-signed-in' }, h('strong', null,
        account.provider === 'github' ? h(Fragment, null, h(GitHubMark), '@' + account.username) : account.username),
        h('span', { className: 'gb-account-hint' }, account.server)),
      h(Devices, {
        key: account.deviceId, account, busy: !!busy,
        onRename: (deviceId, name) => mutate('rename', { deviceId, name }),
        onRevoke: deviceId => mutate('revoke', { deviceId }),
      }))
      : account ? h(Fragment, null,
        h('p', { className: 'gb-account-hint' }, t('Sign in on your other devices to access their workbenches and available remote sessions.')),
        h('form', { className: 'gb-account-form', onSubmit: submit },
          h('label', { className: 'gb-account-relay' }, t('Relay server'), h('input', {
            type: 'url', value: server, placeholder: 'wss://relay.example.org/v1/link', required: true, spellCheck: false,
            disabled: !!busy, onChange: event => setEditingServer(event.target.value),
          })),
          (githubAvailable || busy === 'github') && h('div', { className: 'gb-account-github' },
            busy === 'github' ? h(Fragment, null,
              h('p', { role: 'status', className: 'gb-account-hint' }, t('Finish signing in in your browser.')),
              h('div', { className: 'gb-account-actions' },
                authorizationURL && h('a', {
                  href: authorizationURL, target: '_blank', rel: 'noopener noreferrer',
                }, t('Open GitHub sign-in')),
                button(t('Cancel'), () => finishGithub(githubFlow.current, null)))) :
              button(h(Fragment, null, h(GitHubMark), t('Sign in with GitHub')), () => void startGithub(), {
                className: 'gb-account-github-button', disabled: !!busy,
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
