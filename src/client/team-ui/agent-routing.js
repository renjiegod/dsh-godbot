import { createElement as h, Fragment, useState } from 'react'
import { createPortal } from 'react-dom'
import { GodbotModal } from '../modal.js'
import { FailoverHistory, RouteList } from './bot-failover.js'
import { conversationOfPart } from './bot-sessions.js'
import { t } from './i18n.js'
import { Caret } from './model-menu.js'

const MAX_PROFILES = 12
const SOURCE_LABELS = {
  chat: 'Chat',
  inbox: 'Bot messages',
  group: 'Group chats',
  goal: 'Goals',
  automation: 'Automation',
  work: 'Work board',
}
const MIGRATION_MESSAGES = {
  'unqualified-candidates': 'Some previous routes need an eligible ACP Agent.',
  'backup-bots': 'Previous backup Bots require explicit delegation.',
  'trigger-policy': 'Previous failover triggers and deadlines need review.',
  'quota-backup': 'The usage policy’s backup route needs review.',
}
const STATUS_LABELS = {
  ready: 'Agent ready',
  running: 'Running',
  completed: 'Completed',
  'needs-recovery': 'Needs recovery',
  blocked: 'Route blocked',
  selected: 'Agent selected',
  unavailable: 'Agent unavailable',
}

const emptyRouting = () => ({ mode: 'fixed', revision: 0, profiles: [], rules: [], defaultCandidates: [] })
const modelName = model => [model.providerName ?? model.provider, model.name ?? model.id].filter(Boolean).join(' · ')
const move = (rows, index, step) => {
  const next = [...rows]
  const [entry] = next.splice(index, 1)
  next.splice(index + step, 0, entry)
  return next
}

function OrderButtons({ index, count, moveItem, remove, name }) {
  return h('div', { className: 'gb-routing-order' },
    h('button', { type: 'button', className: 'bt-soft bt-soft-sm', disabled: index === 0,
      'aria-label': t('Move up'), onClick: () => moveItem(-1) }, '↑'),
    h('button', { type: 'button', className: 'bt-soft bt-soft-sm', disabled: index === count - 1,
      'aria-label': t('Move down'), onClick: () => moveItem(1) }, '↓'),
    h('button', { type: 'button', className: 'bt-soft bt-soft-sm', 'aria-label': t('Remove {name}', { name }), onClick: remove }, '×'))
}

function RoutingProfiles({ profiles, models, onChange, remove, disabled }) {
  const change = (index, patch) => onChange(profiles.map((profile, position) => position === index ? { ...profile, ...patch } : profile))
  const add = (ref) => {
    const model = models.find(entry => entry.ref === ref)
    if (!model) return
    onChange([...profiles, { id: crypto.randomUUID(), name: modelName(model).slice(0, 80), model: ref }])
  }
  return h('fieldset', { className: 'gb-failover-routes', disabled },
    h('legend', null, t('Agent profiles')),
    profiles.map((profile, index) => {
      const current = models.find(model => model.ref === profile.model)
      return h('div', { key: profile.id, className: 'gb-routing-entry' },
        h('div', { className: 'gb-routing-fields' },
          h('label', null, t('Profile name'),
            h('input', { className: 'bt-input', value: profile.name, maxLength: 80, onChange: event => change(index, { name: event.target.value }) })),
          h('label', null, t('ACP model'),
            h('select', { className: 'bt-input', value: profile.model, onChange: event => change(index, { model: event.target.value, effort: undefined }) },
              !current ? h('option', { value: profile.model }, profile.model) : null,
              models.map(model => h('option', { value: model.ref, key: model.ref }, modelName(model))))),
          h('label', null, t('Thinking level'),
            h('input', { className: 'bt-input', value: profile.effort ?? '', maxLength: 80, placeholder: t('Default'),
              onChange: event => change(index, { effort: event.target.value }) }))),
        h(OrderButtons, { index, count: profiles.length, name: profile.name || t('Agent profile'),
          moveItem: step => onChange(move(profiles, index, step)), remove: () => remove(profile.id) }))
    }),
    profiles.length < MAX_PROFILES ? h('select', { className: 'bt-input', value: '', disabled: models.length === 0, 'aria-label': t('Add Agent profile'),
      onChange: event => add(event.target.value) },
      h('option', { value: '' }, t('Add Agent profile')),
      models.map(model => h('option', { value: model.ref, key: model.ref }, modelName(model)))) : null,
    models.length === 0 ? h('span', { className: 'bt-set-hint' }, t('No ACP models are available on this host.')) : null)
}

function RoutingRules({ rules, profiles, onChange, disabled }) {
  const available = Object.keys(SOURCE_LABELS).filter(source => !rules.some(rule => rule.source === source))
  return h('fieldset', { className: 'gb-failover-routes', disabled },
    h('legend', null, t('Routing rules')),
    rules.map((rule, index) => h('div', { key: rule.source, className: 'gb-routing-entry' },
      h(RouteList, { label: t(SOURCE_LABELS[rule.source] ?? rule.source), values: rule.candidates, options: profiles,
        onChange: candidates => onChange(rules.map((entry, position) => position === index ? { ...entry, candidates } : entry)),
        disabled, limit: MAX_PROFILES }),
      h(OrderButtons, { index, count: rules.length, name: t(SOURCE_LABELS[rule.source] ?? rule.source),
        moveItem: step => onChange(move(rules, index, step)), remove: () => onChange(rules.filter(entry => entry.source !== rule.source)) }))),
    available.length > 0 ? h('select', { className: 'bt-input', value: '', 'aria-label': t('Add source rule'),
      onChange: event => { if (event.target.value) onChange([...rules, { source: event.target.value, candidates: [] }]) } },
      h('option', { value: '' }, t('Add source rule')),
      available.map(source => h('option', { key: source, value: source }, t(SOURCE_LABELS[source])))) : null)
}

function RoutingEditor({ bot, roster, actions, close }) {
  const [draft, setDraft] = useState(() => {
    const saved = bot.agentRouting ?? emptyRouting()
    return { ...(bot.agentRoutingDraft ?? saved), revision: saved.revision }
  })
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const models = (roster.models ?? []).filter(model => model.agentRoutingEligible === true && model.ref)
  const update = patch => setDraft(previous => ({ ...previous, ...patch }))
  const removeProfile = (id) => setDraft(previous => ({
    ...previous,
    profiles: previous.profiles.filter(profile => profile.id !== id),
    defaultCandidates: previous.defaultCandidates.filter(candidate => candidate !== id),
    rules: previous.rules.map(rule => ({ ...rule, candidates: rule.candidates.filter(candidate => candidate !== id) })),
  }))
  const allowAuto = !bot.accountProfileId && ![bot.route, bot.model, bot.appliedModel].some(ref => ref?.startsWith('local-sandbox-'))
  const valid = draft.profiles.every(profile => profile.name.trim() && profile.model) &&
    draft.rules.every(rule => rule.candidates.length > 0) &&
    (draft.mode === 'fixed' || (allowAuto && draft.defaultCandidates.length > 0))
  const save = async (event) => {
    event.preventDefault()
    if (!valid || busy) return
    setBusy(true)
    setError('')
    try {
      await actions.updateBot(bot.id, { agentRouting: {
        ...draft,
        profiles: draft.profiles.map(({ id, name, model, effort }) => ({ id, name: name.trim(), model, ...(effort?.trim() ? { effort: effort.trim() } : {}) })),
      } })
      close()
    } catch (cause) {
      setError(cause?.message ?? String(cause))
    } finally {
      setBusy(false)
    }
  }
  return h('form', { className: 'gb-failover-form gb-routing-form', 'data-godbot-agent-routing-form': '', onSubmit: save },
    h('label', null, t('Routing mode'),
      h('select', { className: 'bt-input', value: draft.mode, disabled: busy, onChange: event => update({ mode: event.target.value }) },
        h('option', { value: 'fixed' }, t('Fixed Agent')),
        h('option', { value: 'auto', disabled: !allowAuto }, t('Automatic routing')))),
    h('p', { className: 'bt-set-hint' }, t(allowAuto
      ? 'New conversations use the first matching rule or the default candidates. A conversation keeps its selected Agent.'
      : 'This Bot uses a dedicated Agent binding.')),
    h(RoutingProfiles, { profiles: draft.profiles, models, onChange: profiles => update({ profiles }), remove: removeProfile, disabled: busy }),
    h(RouteList, { label: t('Default candidates'), values: draft.defaultCandidates, options: draft.profiles,
      onChange: defaultCandidates => update({ defaultCandidates }), disabled: busy, limit: MAX_PROFILES }),
    h(RoutingRules, { rules: draft.rules, profiles: draft.profiles, onChange: rules => update({ rules }), disabled: busy }),
    error ? h('p', { className: 'gb-failover-error', role: 'alert' }, error) : null,
    h('div', { className: 'gb-failover-actions' },
      h('button', { className: 'bt-soft bt-soft-sm', type: 'button', disabled: busy, onClick: close }, t('Cancel')),
      h('button', { className: 'bt-soft bt-soft-sm', type: 'submit', disabled: busy || !valid }, t('Save'))))
}

export function BotRoutingSettings({ bot, roster, actions, Card, Row }) {
  const [editing, setEditing] = useState(false)
  const notes = (bot.agentRoutingMigration ?? []).map(code => MIGRATION_MESSAGES[code]).filter(Boolean)
  const mode = bot.agentRouting?.mode === 'auto' ? 'Automatic routing' : 'Fixed Agent'
  return h(Card, { title: t('Agent routing') },
    h(Row, { label: t(mode), hint: bot.agentRoutingDraft ? t('A migration draft is ready for review.') : undefined },
      !roster.readOnly && !editing ? h('button', { className: 'bt-soft bt-soft-sm', type: 'button',
        'aria-label': t('Configure routing'),
        onClick: event => { event.preventDefault(); setEditing(true) } }, t('Configure routing')) : null),
    notes.length > 0 ? h('ul', { className: 'gb-routing-notes bt-set-hint' }, notes.map(note => h('li', { key: note }, t(note)))) : null,
    editing && !roster.readOnly ? h(RoutingEditor, { key: bot.id, bot, roster, actions, close: () => setEditing(false) }) : null,
    h(FailoverHistory, { bot, roster, actions }))
}

function RouteDialog({ bot, route, sessionId, actions, close }) {
  const [profileId, setProfileId] = useState(route?.pinnedProfileId ?? '')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const profiles = bot.agentRouting?.profiles ?? []
  const selectedAvailable = !profileId || profiles.some(profile => profile.id === profileId)
  const apply = async (event) => {
    event.preventDefault()
    if (busy || !selectedAvailable) return
    setBusy(true)
    setError('')
    try {
      await actions.setAgentRoute(bot.id, sessionId, profileId)
      close()
    } catch (cause) {
      setError(cause?.message ?? String(cause))
    } finally {
      setBusy(false)
    }
  }
  return createPortal(h(GodbotModal, { title: t('Conversation Agent'), close, closeLabel: t('Close'), dismissOnBackdrop: !busy },
    h('form', { className: 'gb-failover-form gb-routing-form', onSubmit: apply },
      h('p', { className: 'bt-set-hint' }, t('The next turn starts a fresh Agent session. This Godbot conversation keeps its history.')),
      route?.reason ? h('p', { className: 'bt-set-hint' }, t(route.reason)) : null,
      route?.attempted?.length ? h('ol', { className: 'gb-routing-notes' }, route.attempted.map((attempt, index) => h('li', { key: attempt.profileId + ':' + index },
        [attempt.name ?? attempt.profileId, t(STATUS_LABELS[attempt.status] ?? attempt.status), attempt.reason ? t(attempt.reason) : ''].filter(Boolean).join(' · ')))) : null,
      h('label', null, t('Agent for the next turn'),
        h('select', { className: 'bt-input', value: profileId, disabled: busy, onChange: event => setProfileId(event.target.value) },
          h('option', { value: '' }, t('Follow routing rules')),
          !selectedAvailable ? h('option', { value: profileId }, route?.name ?? profileId) : null,
          profiles.map(profile => h('option', { value: profile.id, key: profile.id }, profile.name)))),
      error ? h('p', { className: 'gb-failover-error', role: 'alert' }, error) : null,
      h('div', { className: 'gb-failover-actions' },
        h('button', { className: 'bt-soft bt-soft-sm', type: 'button', disabled: busy, onClick: close }, t('Cancel')),
        h('button', { className: 'bt-soft bt-soft-sm', type: 'submit', disabled: busy || !selectedAvailable }, t('Start fresh Agent session'))))), document.body)
}

export function SessionAgentRoute({ bot, route, roster, actions, sessionId, running }) {
  const [open, setOpen] = useState(false)
  const conversation = conversationOfPart(bot, sessionId)
  const active = conversation?.head === sessionId && (conversation.current || conversation.background)
  const canChange = active && !running && !roster.readOnly && route?.status !== 'running' && bot.agentRouting?.mode === 'auto'
  const name = route?.name || route?.model || t('Automatic routing')
  const state = [t(STATUS_LABELS[route?.status] ?? 'Waiting for Agent selection'), route?.pinnedProfileId ? t('Agent pinned') : ''].filter(Boolean).join(' · ')
  const title = [name, route?.model !== name ? route?.model : '', state, route?.reason ? t(route.reason) : ''].filter(Boolean).join(' · ')
  return h(Fragment, null,
    h(canChange ? 'button' : 'span', { className: 'gb-bot-model gb-routing-pill', title, 'data-godbot-agent-route': route?.status ?? 'unbound',
      ...(canChange ? { type: 'button', 'aria-label': title, 'aria-haspopup': 'dialog', onClick: () => setOpen(true) } : {}) },
      h('span', { className: 'gb-bot-model-copy' }, h('span', { className: 'gb-bot-model-name' }, name),
        h('span', { className: 'gb-bot-model-effort' }, state)),
      canChange ? h(Caret) : null),
    open && canChange ? h(RouteDialog, { bot, route, sessionId, actions, close: () => setOpen(false) }) : null)
}

export const AGENT_ROUTING_CSS = [
  '.gb-routing-entry{display:grid;grid-template-columns:minmax(0,1fr) auto;gap:8px;align-items:start}',
  '.gb-routing-fields{display:grid;gap:4px;min-width:0}',
  '.gb-routing-fields label,.gb-routing-form>label{display:grid;gap:4px;min-width:0}',
  '.gb-routing-fields .bt-input,.gb-routing-form>label .bt-input{min-width:0;width:100%}',
  '.gb-routing-order{display:flex;gap:4px}',
  '.gb-routing-notes{margin:0;padding:6px 14px 6px 32px;overflow-wrap:anywhere}',
  '.gb-routing-pill[data-godbot-agent-route=needs-recovery] .gb-bot-model-effort,.gb-routing-pill[data-godbot-agent-route=blocked] .gb-bot-model-effort{font-weight:650}',
].join('')
