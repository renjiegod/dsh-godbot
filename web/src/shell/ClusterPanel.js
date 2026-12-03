import { createElement as h, useEffect, useRef, useState } from 'react'
import { writeClipboard } from '../../../src/client/team-ui/dsh-primitives.js'
import { GodbotModal } from '../../../src/client/modal.js'
import { language } from '../../../src/client/team-ui/i18n.js'

const label = (en, zh) => language().startsWith('zh') ? zh : en
const field = (name, control) => h('label', { className: 'cluster-field' }, name, control)
const option = (id, name) => h('option', { key: id, value: id }, name)
const button = (text, onClick, disabled) => h('button', { type: 'button', className: 'wb-btn', onClick, disabled }, text)
const input = (value, setValue, extra) => h('input', { value, onChange: e => setValue(e.target.value), ...extra })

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

function ClusterPanel({ close, cardId, requirementsRevision }) {
  const [inventory, setInventory] = useState({ members: [], workers: [], jobs: [] })
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [revision, setRevision] = useState(0)
  const [relay, setRelay] = useState('')
  const [offer, setOffer] = useState(null)
  const [copied, setCopied] = useState(false)
  const [memberId, setMemberId] = useState('')
  const [capabilities, setCapabilities] = useState('system.info')
  const [workerId, setWorkerId] = useState('')
  const [actionName, setActionName] = useState('')
  const [card, setCard] = useState(cardId || '')
  const [parent, setParent] = useState('')
  const [title, setTitle] = useState('')
  const [criteria, setCriteria] = useState('')
  const submission = useRef(null)
  const running = useRef(false)

  useEffect(() => {
    const controller = new AbortController()
    let timer
    async function refresh() {
      try {
        const [board, members] = await Promise.all([
          manage('list', {}, controller.signal), manage('members', {}, controller.signal),
        ])
        if (!controller.signal.aborted) setInventory({ members, workers: board.workers, jobs: board.jobs })
      } catch (err) {
        if (!controller.signal.aborted) setError(err.message)
      } finally {
        if (!controller.signal.aborted) timer = setTimeout(refresh, 3000)
      }
    }
    void refresh()
    return () => { controller.abort(); clearTimeout(timer) }
  }, [revision])

  useEffect(() => {
    if (!offer) return
    const timer = setTimeout(() => setOffer(null), Math.max(0, offer.expiresAt - Date.now()))
    const hide = () => { if (document.hidden) setOffer(null) }
    document.addEventListener('visibilitychange', hide)
    setCopied(false)
    return () => { clearTimeout(timer); document.removeEventListener('visibilitychange', hide) }
  }, [offer])

  async function perform(fn) {
    if (running.current) return
    running.current = true
    setBusy(true)
    setError('')
    try { await fn(); setRevision(v => v + 1) }
    catch (err) { setError(err.message) }
    finally { running.current = false; setBusy(false) }
  }

  const member = inventory.members.find(m => m.id === memberId) || inventory.members[0]
  const saved = inventory.workers.find(w => w.id === member?.id)
  const savedCaps = saved?.capabilities.join(', ') || 'system.info'
  useEffect(() => { setCapabilities(savedCaps) }, [member?.id, savedCaps])
  const workers = inventory.workers.filter(w => w.enabled)
  const worker = workers.find(w => w.id === workerId)
  const actions = worker?.capabilities || [...new Set(workers.flatMap(w => w.capabilities))].sort()
  const capability = actions.includes(actionName) ? actionName : actions[0]
  const anyWorker = label('Any eligible worker', '任一符合条件的节点')
  function workerStatus(job) {
    const source = inventory.workers.find(w => w.id === job.workerId)
    const parts = [source?.name || job.workerId || anyWorker,
      stateLabels[job.state] ? label(...stateLabels[job.state]) : job.state]
    if (['running', 'claimed'].includes(job.state) && source?.lastSeenAt) {
      parts.push(label('Last contact ', '最近联系 ') + new Date(source.lastSeenAt).toLocaleTimeString(language()))
    }
    return parts.join(' · ')
  }

  async function queue() {
    const args = { workerId: worker?.id || '', capability,
      ...(card.trim() ? { cardId: card.trim(), ...(card.trim() === cardId && { requirementsRevision }) }
        : { title: title.trim(), criteria: criteria.trim(), ...(parent.trim() && { parentId: parent.trim() }) }),
    }
    const fingerprint = JSON.stringify(args)
    if (submission.current?.fingerprint !== fingerprint) submission.current = { fingerprint, requestId: crypto.randomUUID() }
    await manage('queue', { ...args, requestId: submission.current.requestId })
    submission.current = null
    setTitle(''); setCriteria(''); setCard('')
  }
  const form = (submit, children) => h('form', { className: 'cluster-section', onSubmit: event => {
    event.preventDefault()
    void perform(submit)
  } }, ...children)
  const submit = text => h('button', { className: 'wb-primary', disabled: busy }, text)
  return h(GodbotModal, { title: label('Computer cluster', '电脑集群'), close, closeLabel: label('Close', '关闭') },
    error && h('p', { className: 'gb-alert', role: 'alert' }, error),
    form(async () => setOffer(await manage('invite', { relay: relay.trim() })), [
      h('h3', null, label('Connect a worker', '连接工作节点')),
      field(label('Relay address', '中继地址'), input(relay, setRelay, { placeholder: 'wss://…/v1/link', required: true })),
      submit(label('Create invitation', '生成邀请')),
      offer && h('label', { className: 'cluster-field' }, label('On the worker, run godbot cluster join and paste this invitation.', '在工作节点运行 godbot cluster join，然后粘贴此邀请。'),
        h('input', { type: 'password', autoComplete: 'off', readOnly: true, value: offer.uri, onFocus: e => e.target.select() })),
      offer && button(copied ? label('Copied', '已复制') : label('Copy invitation', '复制邀请'), () => void perform(async () => {
        if (!await writeClipboard(offer.uri)) throw new Error(label('Select and copy the invitation field.', '请选中并复制邀请内容。'))
        setCopied(true)
      }), busy),
    ]),
    inventory.members.length > 0 && form(() => manage('enroll', { workerId: member.id, name: member.name,
      capabilities: [...new Set(capabilities.split(',').map(s => s.trim()).filter(Boolean))] }), [
      h('h3', null, label('Worker access', '节点授权')),
      field(label('Paired computer', '已配对电脑'), h('select', { value: member.id, onChange: e => setMemberId(e.target.value) },
        ...inventory.members.map(m => option(m.id, m.name + ' · ' + m.id.slice(-8))))),
      saved?.advertisedCapabilities?.length > 0 && h('p', null, label('Reported by worker: ', '节点已报告：') + saved.advertisedCapabilities.join(', ')),
      field(label('Allowed local actions (comma-separated)', '允许的本机操作（用逗号分隔）'), input(capabilities, setCapabilities, { required: true })),
      h('div', { className: 'gb-modal-actions' }, submit(label('Save grant', '保存授权')),
        button(label('Revoke worker', '撤销节点授权'), () => void perform(() => manage('revoke', { workerId: member.id })), busy)),
    ]),
    workers.length > 0 && form(queue, [
      h('h3', null, label('Queue board work', '派发看板任务')),
      field(label('Worker', '工作节点'), h('select', { value: worker?.id || '', onChange: e => setWorkerId(e.target.value) },
        option('', anyWorker), ...workers.map(w => option(w.id, w.name || w.id)))),
      field(label('Local action', '本机操作'), h('select', { value: capability || '', required: true, onChange: e => setActionName(e.target.value) },
        ...actions.map(c => option(c, c)))),
      field(label('Existing card (optional)', '已有卡号（可选）'), input(card, setCard, { placeholder: 'GB-…', pattern: 'GB-[0-9]+' })),
      !card && field(label('Parent card (optional)', '父卡号（可选）'), input(parent, setParent, { placeholder: 'GB-…', pattern: 'GB-[0-9]+' })),
      !card && field(label('New card title', '新卡标题'), input(title, setTitle, { required: true, maxLength: 160 })),
      !card && field(label('Acceptance criteria', '验收标准'), input(criteria, setCriteria, { required: true, maxLength: 8000 })),
      submit(label('Queue task', '任务入队')),
    ]),
    h('section', { className: 'cluster-section' }, h('h3', null, label('Cluster jobs', '集群任务')),
      inventory.jobs.length === 0 && h('p', null, label('No cluster jobs yet.', '尚无集群任务。')),
      ...inventory.jobs.map(job => h('article', { key: job.id, className: 'cluster-job' },
        h('strong', null, job.cardId + ' · ' + job.capability),
        h('span', null, workerStatus(job)),
        job.summary && h('pre', null, job.summary),
        ...(job.artifacts || []).map(file => h('button', { type: 'button', key: file.name, className: 'wb-btn', disabled: busy,
          onClick: () => void perform(() => downloadArtifact(job.id, file.name)) }, label('Download ', '下载 ') + file.name)),
        ['queued', 'claimed', 'running'].includes(job.state) && button(label('Cancel task', '取消任务'), () => void perform(() => manage('cancel', { id: job.id })), busy)))))
}

export function ClusterButton(props) {
  const [open, setOpen] = useState(false)
  return h('div', null, button(label('Computer cluster', '电脑集群'), () => setOpen(true)),
    open && h(ClusterPanel, { ...props, close: () => setOpen(false) }))
}
