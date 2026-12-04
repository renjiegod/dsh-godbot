import { createElement as h, useEffect, useRef, useState } from 'react'
import { writeClipboard } from '../primitives.js'
import { GodbotModal } from '../../../src/client/modal.js'
import { language } from '../../../src/client/team-ui/i18n.js'
import { workBoardHash } from '../../../src/team/workspace-routes.js'

const label = (en, zh) => language().startsWith('zh') ? zh : en
const field = (name, control) => h('label', { className: 'cluster-field' }, h('span', null, name), control)
const option = (id, name, extra) => h('option', { key: id, value: id, ...extra }, name)
const button = (text, onClick, extra) => h('button', { type: 'button', className: 'wb-btn', onClick, ...extra }, text)
const input = (value, setValue, extra) => h('input', { value, onChange: event => setValue(event.target.value), ...extra })
const submit = (text, disabled) => h('button', { type: 'submit', className: 'wb-primary', disabled }, text)
const contactTime = time => new Date(time).toLocaleString(language(), { dateStyle: 'short', timeStyle: 'short' })
const anyWorker = () => label('Any eligible worker', '任一符合条件的节点')
const active = job => ['queued', 'claimed', 'running'].includes(job.state)
const workerName = (worker, peers) => worker.name && peers.some(peer => peer.id !== worker.id && peer.name === worker.name)
  ? `${worker.name} · ${worker.id.slice(-8)}` : worker.name || worker.id
// Worker claims and checks refresh this timestamp at most once every ten seconds.
const recentContact = (worker, now) => worker.lastSeenAt > now - 30_000

async function manage(action, payload = {}, signal) {
  const response = await fetch('api/godbot/clusterManage', {
    method: 'POST', credentials: 'same-origin', headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ request: { action, ...payload } }), signal,
  })
  if (!response.ok) throw new Error('HTTP ' + response.status)
  const reply = await response.json()
  if (!reply.ok) throw new Error(reply.error?.message || label('Cluster request failed', '集群请求失败'))
  return reply.value
}

async function downloadArtifact(id, name) {
  const file = await manage('artifact', { id, name })
  const bytes = Uint8Array.from(atob(file.data), ch => ch.charCodeAt(0))
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))
  const sha = Array.from(digest, byte => byte.toString(16).padStart(2, '0')).join('')
  if (bytes.length !== file.size || sha !== file.sha256) throw new Error(label('Artifact verification failed.', '工件校验失败。'))
  const url = URL.createObjectURL(new Blob([bytes], { type: 'application/octet-stream' }))
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = name.split('/').pop()
  anchor.click()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}

const stateLabels = {
  queued: ['Queued', '已入队'], claimed: ['Claimed', '已领取'], running: ['Running', '运行中'],
  completed: ['Completed', '已完成'], failed: ['Failed', '失败'], cancelled: ['Cancelled', '已取消'],
  superseded: ['Superseded', '已被取代'],
}

function Invitation({ busy, perform, hasMembers }) {
  const [open, setOpen] = useState(false)
  const [relay, setRelay] = useState('')
  const [offer, setOffer] = useState(null)
  const [revealed, setRevealed] = useState(false)
  const [copied, setCopied] = useState(false)

  useEffect(() => {
    if (!offer) return
    const clear = () => { setOffer(null); setRevealed(false); setCopied(false) }
    const timer = setTimeout(clear, Math.max(0, offer.expiresAt - Date.now()))
    const hide = () => { if (document.hidden) clear() }
    document.addEventListener('visibilitychange', hide)
    return () => { clearTimeout(timer); document.removeEventListener('visibilitychange', hide) }
  }, [offer])

  return h('section', { className: 'cluster-section' },
    h('div', { className: 'cluster-line' }, h('h3', null, label('Cluster workers', '集群节点')),
      button(open ? label('Close invitation', '关闭邀请') : label('Add worker', '添加工作节点'), () => {
        setOpen(!open); setOffer(null); setRevealed(false); setCopied(false)
      }, { 'aria-expanded': open, disabled: busy })),
    open && h('div', { className: 'cluster-box' },
      h('form', { className: 'cluster-section', onSubmit: event => {
        event.preventDefault()
        void perform(async () => {
          const next = await manage('invite', { relay: relay.trim() })
          if (!document.hidden) { setRevealed(false); setCopied(false); setOffer(next) }
        })
      } },
      field(label('Relay address', '中继地址'), input(relay, setRelay, {
        placeholder: hasMembers ? label('Use current cluster relay', '使用当前集群中继') : 'wss://…/v1/link',
        required: !hasMembers, spellCheck: false, autoComplete: 'off',
      })),
      submit(label('Create invitation', '生成邀请'), busy)),
      offer && h('div', { className: 'cluster-section' },
        h('p', null, label('On the worker, run ', '在工作节点运行 '), h('code', null, 'godbot cluster join'),
          label(' and paste the invitation. When the worker appears here, grant access and run ', ' 并粘贴邀请。节点出现在此处后，授予权限并在该节点运行 '),
          h('code', null, 'godbot cluster run'), label(' on that computer.', '。')),
        field(label('Invitation', '邀请'), h('input', { type: revealed ? 'text' : 'password', autoComplete: 'off', readOnly: true,
          value: offer.uri, onFocus: event => event.target.select() })),
        h('div', { className: 'cluster-actions' },
          button(copied ? label('Copied', '已复制') : label('Copy invitation', '复制邀请'), () => void perform(async () => {
            if (!await writeClipboard(offer.uri)) {
              setRevealed(true)
              throw new Error(label('Select and copy the invitation field.', '请选中并复制邀请内容。'))
            }
            setCopied(true)
          }), { disabled: busy }),
          button(revealed ? label('Hide invitation', '隐藏邀请') : label('Show invitation', '显示邀请'), () => setRevealed(!revealed),
            { 'aria-pressed': revealed }),
          h('span', { className: 'cluster-hint' }, label('Expires ', '到期时间 '), contactTime(offer.expiresAt))))))
}

function GrantForm({ member, worker, busy, perform, close, granted }) {
  const [capabilities, setCapabilities] = useState(() => worker?.capabilities?.join(', ') || 'system.info')
  const [confirmRevoke, setConfirmRevoke] = useState(false)
  return h('form', { className: 'cluster-box', onSubmit: event => {
    event.preventDefault()
    void perform(async () => {
      const grant = await manage('enroll', { workerId: member.id, name: member.name,
        capabilities: [...new Set(capabilities.split(',').map(capability => capability.trim()).filter(Boolean))] })
      granted(grant)
      close()
    })
  } },
  field(label('Allowed local actions', '允许的本机操作'), input(capabilities, setCapabilities, {
    required: true, spellCheck: false, autoComplete: 'off', 'aria-describedby': 'cluster-capabilities-hint',
  })),
  h('p', { id: 'cluster-capabilities-hint', className: 'cluster-hint' }, label('Separate action names with commas.', '操作名称之间用逗号分隔。')),
  worker?.advertisedCapabilities?.length > 0 && h('p', { className: 'cluster-hint' },
    label('Reported by worker: ', '节点已报告：'), worker.advertisedCapabilities.join(', ')),
  confirmRevoke && h('p', { className: 'cluster-hint' },
    label('This removes the pairing and cancels jobs assigned to this worker.', '这将移除配对，并取消分配给此节点的运行中和排队任务。')),
  h('div', { className: 'cluster-actions' }, submit(label('Save grant', '保存授权'), busy),
    confirmRevoke ? button(label('Confirm revocation', '确认撤销'), () => void perform(async () => {
      await manage('revoke', { workerId: member.id })
      close()
    }), { disabled: busy, className: 'wb-btn cluster-danger' })
      : button(label('Revoke worker', '撤销节点授权'), () => setConfirmRevoke(true), { disabled: busy }),
    button(label('Cancel', '取消'), confirmRevoke ? () => setConfirmRevoke(false) : close, { disabled: busy })))
}

function Workers({ inventory, workersById, busy, perform, granted }) {
  const [editing, setEditing] = useState('')
  return h('div', { className: 'cluster-section' },
    h(Invitation, { busy, perform, hasMembers: inventory.members.length > 0 }),
    !inventory.members.length && h('p', { className: 'cluster-empty' },
      label('No workers paired yet. Add a worker to run board tasks on another computer.', '尚未配对节点。添加节点后，即可在另一台电脑运行看板任务。')),
    ...inventory.members.map(member => {
      const worker = workersById.get(member.id)
      const enabled = worker?.enabled
      const connected = recentContact(worker || {}, inventory.now)
      const status = !enabled ? label('Needs access', '待授权') : connected ? label('Recently active', '近期活跃')
        : worker.lastSeenAt ? label('No recent contact', '近期未联系') : label('Waiting for worker', '等待节点连接')
      const open = editing === member.id
      return h('article', { className: 'cluster-box', key: member.id },
        h('div', { className: 'cluster-line' },
          h('div', { className: 'cluster-worker-name' }, h('strong', null, workerName(member, inventory.members)),
            h('span', { className: 'cluster-status', 'data-tone': connected && enabled ? 'positive' : enabled ? undefined : 'attention' }, status)),
          button(enabled ? label('Manage access', '管理权限') : label('Grant access', '授予权限'), () => setEditing(open ? '' : member.id),
            { 'aria-expanded': open, disabled: busy })),
        enabled && h('div', { className: 'cluster-worker-details' },
          ...worker.capabilities.map(action => h('code', { key: action }, action)),
          worker.lastSeenAt > 0 && h('span', { className: 'cluster-hint' }, label('Last contact ', '最近联系 '), contactTime(worker.lastSeenAt))),
        open && h(GrantForm, { key: member.id, member, worker, busy, perform, granted, close: () => setEditing('') }))
    }))
}

function Dispatch({ inventory, allowedWorkers, busy, perform, cardId, requirementsRevision, showWorkers, queued }) {
  const [mode, setMode] = useState(cardId ? 'existing' : 'new')
  const [workerId, setWorkerId] = useState('')
  const [actionName, setActionName] = useState('')
  const [card, setCard] = useState(cardId || '')
  const [parent, setParent] = useState('')
  const [title, setTitle] = useState('')
  const [criteria, setCriteria] = useState('')
  const submission = useRef(null)

  if (!allowedWorkers.length) return h('div', { className: 'cluster-section' },
    h('p', { className: 'cluster-empty' }, label('Grant a worker access before dispatching a task.', '请先授予节点权限，再派发任务。')),
    button(label('Manage workers', '管理工作节点'), showWorkers))

  const actions = [...new Set(allowedWorkers.flatMap(worker => worker.capabilities))].sort()
  const capability = actionName || actions[0]
  const eligible = allowedWorkers.filter(worker => worker.capabilities.includes(capability))
  const selectable = eligible.some(worker => worker.id === workerId)
  const canQueue = actions.includes(capability) && (!workerId || selectable)
  const ready = eligible.filter(worker => recentContact(worker, inventory.now) && worker.advertisedCapabilities?.includes(capability))
  const readyIds = new Set(ready.map(worker => worker.id))
  const connected = workerId ? readyIds.has(workerId) : ready.length > 0

  async function queue() {
    const id = card.trim()
    const args = { workerId, capability,
      ...(mode === 'existing' ? { cardId: id, ...(id === cardId && { requirementsRevision }) }
        : { title: title.trim(), criteria: criteria.trim(), ...(parent.trim() && { parentId: parent.trim() }) }),
    }
    const fingerprint = JSON.stringify(args)
    if (submission.current?.fingerprint !== fingerprint) submission.current = { fingerprint, requestId: crypto.randomUUID() }
    const job = await manage('queue', { ...args, requestId: submission.current.requestId })
    submission.current = null
    setTitle(''); setCriteria(''); setParent('')
    queued(job)
  }
  const workerOption = worker => option(worker.id, workerName(worker, allowedWorkers) + (readyIds.has(worker.id) ? '' : label(' · May wait', ' · 可能需要等待')))
  return h('form', { className: 'cluster-section', onSubmit: event => {
    event.preventDefault()
    if (canQueue) void perform(queue)
  } },
  h('div', { className: 'cluster-line' }, h('h3', null, label('Dispatch a task', '派发任务')),
    h('div', { className: 'cluster-actions', role: 'group', 'aria-label': label('Card source', '卡片来源') },
      button(label('New card', '新建卡片'), () => setMode('new'), { 'aria-pressed': mode === 'new', disabled: busy }),
      button(label('Existing card', '已有卡片'), () => setMode('existing'), { 'aria-pressed': mode === 'existing', disabled: busy }))),
  mode === 'existing' ? field(label('Existing card ID', '已有卡号'), input(card, setCard, { placeholder: 'GB-…', required: true, pattern: 'GB-[0-9]+' }))
    : h('div', { className: 'cluster-section' },
      field(label('New card title', '新卡标题'), input(title, setTitle, { required: true, maxLength: 160 })),
      field(label('Acceptance criteria', '验收标准'), h('textarea', { value: criteria, onChange: event => setCriteria(event.target.value),
        required: true, maxLength: 8000, rows: 2 })),
      field(label('Parent card ID (optional)', '父卡号（可选）'), input(parent, setParent, { placeholder: 'GB-…', pattern: 'GB-[0-9]+' }))),
  h('div', { className: 'cluster-columns' },
    field(label('Local action', '本机操作'), h('select', { value: capability || '', required: true, onChange: event => {
      const next = event.target.value
      setActionName(next)
      if (!allowedWorkers.some(worker => worker.id === workerId && worker.capabilities.includes(next))) setWorkerId('')
    } }, capability && !actions.includes(capability) && option(capability, capability + label(' · Unavailable', ' · 不可用'), { disabled: true }),
    ...actions.map(action => option(action, action)))),
    field(label('Worker', '工作节点'), h('select', { value: workerId, onChange: event => setWorkerId(event.target.value) },
      option('', anyWorker()), workerId && !selectable && option(workerId, label('Selected worker no longer eligible', '所选节点已不符合条件'), { disabled: true }),
      ...ready.map(workerOption), ...eligible.filter(worker => !readyIds.has(worker.id)).map(workerOption)))),
  canQueue && !connected && h('p', { className: 'cluster-hint' },
    label('The task will wait for an eligible worker to connect with this action.', '任务将等待支持此操作且已授权的节点连接。')),
  submit(label('Queue task', '任务入队'), busy || !canQueue))
}

function Jobs({ jobs, workersById, busy, perform, close }) {
  return h('section', { className: 'cluster-section' }, h('h3', null, label('Cluster jobs', '集群任务')),
    !jobs.length && h('p', { className: 'cluster-empty' }, label('No cluster jobs yet.', '尚无集群任务。')),
    ...jobs.map(job => {
      const worker = workersById.get(job.workerId)
      const tone = job.state === 'completed' ? 'positive' : job.state === 'failed' ? 'negative' : active(job) ? 'attention' : undefined
      return h('article', { key: job.id, className: 'cluster-box cluster-job' },
        h('div', { className: 'cluster-line' },
          h('a', { href: workBoardHash + '/' + job.cardId, onClick: close }, job.cardId + ' · ', h('span', null, job.title || job.capability)),
          h('span', { className: 'cluster-status', 'data-tone': tone }, stateLabels[job.state] ? label(...stateLabels[job.state]) : job.state)),
        h('p', { className: 'cluster-hint' }, [worker?.name || job.workerId || anyWorker(), job.capability,
          job.updatedAt ? contactTime(job.updatedAt) : ''].filter(Boolean).join(' · ')),
        job.summary && h('pre', null, job.summary),
        (active(job) || job.artifacts?.length > 0) && h('div', { className: 'cluster-actions' },
          ...(job.artifacts || []).map(file => h('button', { type: 'button', key: file.name, className: 'wb-btn', disabled: busy,
            onClick: () => void perform(() => downloadArtifact(job.id, file.name)) }, label('Download ', '下载 ') + file.name)),
          active(job) && button(label('Cancel task', '取消任务'), () => void perform(() => manage('cancel', { id: job.id })), { disabled: busy })))
    }))
}

export function ClusterPanel({ close, back, cardId, requirementsRevision, initialView }) {
  const [inventory, setInventory] = useState(null)
  const [loadError, setLoadError] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [view, setView] = useState(initialView || (cardId ? 'dispatch' : 'workers'))
  const running = useRef(false)

  useEffect(() => {
    if (busy) return
    const controller = new AbortController()
    let timer
    async function refresh() {
      try {
        const [board, members] = await Promise.all([manage('list', {}, controller.signal), manage('members', {}, controller.signal)])
        if (controller.signal.aborted) return
        setInventory({ members, workers: board.workers, jobs: board.jobs, now: Date.now() })
        setLoadError('')
      } catch (err) {
        if (!controller.signal.aborted) {
          setLoadError(err.message)
          setInventory(current => current && { ...current, now: Date.now() })
        }
      } finally {
        if (!controller.signal.aborted) timer = setTimeout(refresh, 3000)
      }
    }
    void refresh()
    return () => { controller.abort(); clearTimeout(timer) }
  }, [busy])

  async function perform(fn) {
    if (running.current) return
    running.current = true
    setBusy(true)
    setError('')
    try { await fn() }
    catch (err) { setError(err.message) }
    finally { running.current = false; setBusy(false) }
  }
  function navigate(next) { setError(''); setView(next) }
  const workersById = new Map(inventory?.workers.map(worker => [worker.id, worker]))
  const allowedWorkers = inventory?.workers.filter(worker => worker.enabled) || []
  const tabs = { workers: label('Workers', '节点'), dispatch: label('Dispatch', '派发'), jobs: label('Jobs', '任务') }
  return h(GodbotModal, { title: label('Computer cluster', '电脑集群'), close, closeLabel: label('Close', '关闭') },
    h('div', { className: 'cluster-control' },
      back && button(label('Back to computers', '返回电脑'), back, { className: 'wb-btn cluster-back', disabled: busy }),
      h('nav', { className: 'cluster-tabs', 'aria-label': label('Cluster controls', '集群操作') },
        ...Object.entries(tabs).map(([id, name]) => button(name, () => navigate(id), { key: id, 'aria-pressed': view === id, disabled: busy }))),
      (error || loadError) && h('p', { className: 'cluster-error gb-modal-note', role: 'alert' }, error || loadError),
      !inventory && !loadError && h('p', { className: 'cluster-empty', role: 'status' }, label('Loading cluster…', '正在加载集群…')),
      inventory && view === 'workers' && h(Workers, { inventory, workersById, busy, perform, granted(grant) {
        setInventory(current => ({ ...current, workers: [...current.workers.filter(worker => worker.id !== grant.id), grant] }))
      } }),
      inventory && h('div', { hidden: view !== 'dispatch' }, h(Dispatch, { inventory, allowedWorkers, busy, perform, cardId, requirementsRevision,
        showWorkers: () => navigate('workers'), queued(job) { setInventory(current => ({ ...current, jobs: [job, ...current.jobs.filter(item => item.id !== job.id)] })); navigate('jobs') } })),
      inventory && view === 'jobs' && h(Jobs, { jobs: inventory.jobs, workersById, busy, perform, close })))
}

export function ClusterButton(props) {
  const [open, setOpen] = useState(false)
  const text = props.cardId ? label('Dispatch on computer', '派发到电脑') : label('Computer cluster', '电脑集群')
  return h('div', null, button(text, () => setOpen(true)),
    open && h(ClusterPanel, { ...props, close: () => setOpen(false) }))
}
