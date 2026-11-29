import { createElement as h, useEffect, useId, useMemo, useRef, useState } from 'react'
import { t } from './team-ui/i18n.js'
import { SearchIcon } from './team-ui/icons.js'
import { sourceNames } from '../host/team-runtime/shared/work-board.js'
import { manualStatuses, priorities } from '../team/work-board-planning.js'
import { LabelPill, MiniIcon } from './work-board-ui.js'

const isDate = value => /^\d{4}-\d{2}-\d{2}$/.test(value)

/**
 * The filter keys of the issue-board search bar. Each maps one board-view filter. `owner`
 * (the executing Bot) arrives from Bot details and saved views; it shows as a token but the
 * menu offers the broader `assignee`.
 */
export function filterKeys({ view, catalog, sections }) {
  const assignees = [
    ['unassigned', t('Unassigned')],
    ...(catalog?.assignees ?? []).map(a => [a.id, a.kind === 'room' ? t('Group') + ' · ' + a.name : t(a.name)]),
  ]
  const statuses = [
    ...Object.entries(manualStatuses).map(([id, status]) => [id, t(status.name)]),
    ...(catalog?.statuses ?? []).filter(status => !status.archived).map(status => [status.id, status.name]),
  ]
  return [
    { key: 'assignee', name: 'Owner', values: assignees },
    { key: 'owner', name: 'Bot', menu: false, values: [['unassigned', t('Unassigned')], ...(view?.bots ?? []).map(b => [b.id, b.name])] },
    { key: 'room', name: 'Group chat', values: (view?.rooms ?? []).map(r => [r.id, r.name]) },
    { key: 'section', name: 'Section', values: (sections ?? []).map(s => [s.id, s.name]) },
    { key: 'statusId', name: 'Task status', values: statuses },
    { key: 'priority', name: 'Priority', values: Object.entries(priorities).map(([id, name]) => [id, t(name)]) },
    { key: 'label', name: 'Label', free: true, values: (catalog?.labels ?? []).map(l => [l.name, l.name, l.count]) },
    { key: 'source', name: 'Source', values: Object.entries(sourceNames).map(([id, name]) => [id, t(name)]) },
    { key: 'dueBefore', name: 'Due on or before', date: true },
    { key: 'startBefore', name: 'Start on or before', date: true },
    ...(catalog?.properties ?? []).filter(p => !p.archived).map(p => ({
      key: 'property/' + p.id, name: p.name, raw: true, free: !['select', 'checkbox'].includes(p.kind),
      values: p.kind === 'select' ? p.options.map(o => [o, o])
        : p.kind === 'checkbox' ? [['true', t('Yes')], ['false', t('No')]] : [],
    })),
  ]
}

export function filterTokens(filter, keys) {
  const tokens = []
  for (const spec of keys) {
    if (spec.key.startsWith('property/')) {
      if (filter.property === spec.key.slice(9) && filter.propertyValue) {
        tokens.push({ spec, value: filter.propertyValue, text: spec.values.find(([id]) => id === filter.propertyValue)?.[1] ?? filter.propertyValue })
      }
      continue
    }
    const value = filter[spec.key]
    if (!value) continue
    const text = spec.values?.find(([id]) => id === value)?.[1] ?? value
    tokens.push({ spec, value, text })
  }
  return tokens
}

/**
 * One search box with filter tokens, like an issue board: focus it to choose a filter, pick a
 * value, and keep typing to search titles, descriptions and comments.
 */
export function FilterBar({ filter, setFilter, view, catalog, sections }) {
  const keys = useMemo(() => filterKeys({ view, catalog, sections }), [view, catalog, sections])
  const tokens = filterTokens(filter, keys)
  const [open, setOpen] = useState(false)
  const [pending, setPending] = useState(null)
  const [query, setQuery] = useState('')
  const [index, setIndex] = useState(0)
  const input = useRef(null)
  const root = useRef(null)
  const menuId = useId()
  useEffect(() => {
    if (!open) return
    const away = event => { if (!root.current?.contains(event.target)) { setOpen(false); setPending(null); setQuery('') } }
    document.addEventListener('mousedown', away)
    return () => document.removeEventListener('mousedown', away)
  }, [open])
  const apply = (spec, value) => {
    if (spec.key.startsWith('property/')) setFilter(old => ({ ...old, property: spec.key.slice(9), propertyValue: value }))
    else setFilter(old => ({ ...old, [spec.key]: value }))
    setPending(null)
    setQuery('')
    setIndex(0)
    setOpen(false)
    requestAnimationFrame(() => input.current?.focus())
  }
  const remove = spec => {
    if (spec.key.startsWith('property/')) setFilter(old => ({ ...old, property: '', propertyValue: '' }))
    else setFilter(old => ({ ...old, [spec.key]: '' }))
    requestAnimationFrame(() => input.current?.focus())
  }
  const needle = (pending ? query : '').trim().toLowerCase()
  const options = !open ? [] : pending
    ? (pending.values ?? []).filter(([, label]) => !needle || String(label).toLowerCase().includes(needle)).slice(0, 60)
    : !filter.search ? keys.filter(spec => spec.menu !== false && !tokens.some(token => token.spec.key === spec.key)) : []
  const freeOption = pending?.free && query.trim() && !options.some(([, label]) => label === query.trim())
  const active = Math.min(index, Math.max(0, options.length - 1))
  const choose = choice => {
    if (!pending) {
      setPending(choice)
      setQuery('')
      setIndex(0)
      setOpen(true)
      requestAnimationFrame(() => input.current?.focus())
    } else apply(pending, choice[0])
  }
  const onKeyDown = event => {
    if (event.nativeEvent?.isComposing) return
    if (event.key === 'Escape') {
      if (open || pending) {
        event.stopPropagation()
        setOpen(false)
        setPending(null)
        setQuery('')
      }
    } else if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      if (!options.length) return
      event.preventDefault()
      setOpen(true)
      setIndex((active + (event.key === 'ArrowDown' ? 1 : options.length - 1)) % options.length)
    } else if (event.key === 'Enter') {
      if (pending?.date) return
      if (open && options[active]) { event.preventDefault(); choose(options[active]) }
      else if (pending?.free && query.trim()) { event.preventDefault(); apply(pending, query.trim()) }
    } else if (event.key === 'Backspace' && !event.currentTarget.value) {
      if (pending) setPending(null)
      else if (tokens.length) remove(tokens.at(-1).spec)
    }
  }
  const empty = !tokens.length && !filter.search
  return h('div', { className: 'wb-filterbar', ref: root, 'data-open': open || undefined },
    h('span', { className: 'wb-filter-icon', 'aria-hidden': true }, h(SearchIcon)),
    ...tokens.map(({ spec, text }) => h('span', { key: spec.key, className: 'wb-token', 'data-key': spec.key },
      h('span', { className: 'wb-token-key' }, spec.raw ? spec.name : t(spec.name)),
      h('span', { className: 'wb-token-op', 'aria-hidden': true }, '='),
      spec.key === 'label' ? h(LabelPill, { label: text }) : h('span', { className: 'wb-token-value' }, text),
      h('button', { type: 'button', className: 'wb-token-remove', 'aria-label': t('Remove filter {name}', { name: spec.raw ? spec.name : t(spec.name) }), onClick: () => remove(spec) }, '×'))),
    pending ? h('span', { className: 'wb-token', 'data-pending': true },
      h('span', { className: 'wb-token-key' }, pending.raw ? pending.name : t(pending.name)),
      h('span', { className: 'wb-token-op', 'aria-hidden': true }, '=')) : null,
    h('input', {
      ref: input,
      className: 'wb-filter-input',
      type: 'search',
      role: 'combobox',
      'aria-expanded': options.length > 0 || Boolean(pending?.date) || Boolean(freeOption),
      'aria-controls': menuId,
      'aria-autocomplete': 'list',
      'aria-label': t('Search work and comments'),
      placeholder: pending ? t(pending.date ? 'Pick a date' : 'Choose a value') : empty ? t('Search or filter results…') : '',
      value: pending ? query : filter.search,
      onFocus: () => setOpen(true),
      onClick: () => setOpen(true),
      onChange: event => {
        setIndex(0)
        if (pending) { setQuery(event.target.value); setOpen(true) }
        else { setFilter(old => ({ ...old, search: event.target.value })); setOpen(!event.target.value) }
      },
      onKeyDown,
    }),
    !empty ? h('button', {
      type: 'button', className: 'wb-filter-clear', 'aria-label': t('Clear filters'), title: t('Clear filters'),
      onClick: () => {
        setFilter(old => ({ ...old, search: '', owner: '', assignee: '', room: '', section: '', source: '', statusId: '',
          priority: '', label: '', startBefore: '', dueBefore: '', property: '', propertyValue: '' }))
        setPending(null)
        setQuery('')
      },
    }, '×') : null,
    open && (options.length || pending) ? h('div', { className: 'wb-filter-menu', id: menuId, role: 'listbox', 'aria-label': pending ? (pending.raw ? pending.name : t(pending.name)) : t('Filter by') },
      !pending ? h('div', { className: 'wb-filter-menu-head', 'aria-hidden': true }, h(MiniIcon, { kind: 'filter' }), t('Filter by')) : null,
      pending?.date ? h('div', { className: 'wb-filter-date' },
        h('input', { type: 'date', 'aria-label': t(pending.name), autoFocus: true, onChange: event => { if (isDate(event.target.value)) apply(pending, event.target.value) } })) : null,
      ...options.map((option, i) => {
        const [value, label, count] = pending ? option : [option.key, option.raw ? option.name : t(option.name)]
        return h('button', {
          key: value, type: 'button', role: 'option', className: 'wb-filter-option', 'aria-selected': i === active,
          onMouseDown: event => event.preventDefault(), onMouseEnter: () => setIndex(i), onClick: () => choose(option),
        }, pending?.key === 'label' ? h(LabelPill, { label: value }) : h('span', null, label),
        count ? h('small', null, count) : null)
      }),
      freeOption ? h('button', {
        type: 'button', role: 'option', className: 'wb-filter-option', 'aria-selected': !options.length,
        onMouseDown: event => event.preventDefault(), onClick: () => apply(pending, query.trim()),
      }, t('Use “{value}”', { value: query.trim() })) : null,
      pending && !pending.date && !options.length && !freeOption ? h('p', { className: 'wb-filter-none' }, t('No matching values')) : null,
    ) : null,
  )
}
