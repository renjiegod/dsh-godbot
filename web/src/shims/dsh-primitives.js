import { createElement as h, Fragment, forwardRef, useMemo, useState } from 'react'
import { Lexer } from 'marked'

export async function writeClipboard(text) {
  const value = String(text ?? '')
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(value)
      return true
    } catch { /* Fall back to selection copy below. */ }
  }
  if (typeof document === 'undefined') return false
  const area = document.createElement('textarea')
  area.value = value
  area.setAttribute('readonly', '')
  area.style.position = 'fixed'
  area.style.top = '-9999px'
  area.style.opacity = '0'
  document.body.appendChild(area)
  area.select()
  let copied = false
  try { copied = document.execCommand('copy') } catch { copied = false }
  area.remove()
  return copied
}

const SAFE_URL = /^(?:https?:|mailto:|tel:|\/|\.\/|#)/iu
function safeHref(raw) {
  if (typeof raw !== 'string') return undefined
  const trimmed = raw.trim()
  return SAFE_URL.test(trimmed) ? trimmed : undefined
}

function CodeBlock({ lang, text, labels }) {
  const [copied, setCopied] = useState(false)
  const copyLabel = labels?.code?.copyLabel ?? 'Copy'
  const copiedLabel = labels?.code?.copiedLabel ?? 'Copied'
  const onCopy = () => {
    void writeClipboard(text).then((ok) => {
      if (!ok) return
      setCopied(true)
      setTimeout(() => setCopied(false), 1200)
    })
  }
  return h('div', { className: 'gb-md-codewrap' },
    h('div', { className: 'gb-md-codebar' },
      h('span', { className: 'gb-md-codelang' }, lang || 'text'),
      h('button', { type: 'button', className: 'gb-md-copy', onClick: onCopy }, copied ? copiedLabel : copyLabel)),
    h('pre', { className: 'gb-md-pre' }, h('code', null, text)))
}

function renderInline(tokens, keyPrefix, fileMentions) {
  if (!Array.isArray(tokens)) return null
  return tokens.map((tok, i) => {
    const key = `${keyPrefix}-${i}`
    switch (tok.type) {
      case 'text':
        if (Array.isArray(tok.tokens)) return h(Fragment, { key }, renderInline(tok.tokens, key, fileMentions))
        return tok.text
      case 'escape':
        return tok.text
      case 'strong':
        return h('strong', { key }, renderInline(tok.tokens, key, fileMentions))
      case 'em':
        return h('em', { key }, renderInline(tok.tokens, key, fileMentions))
      case 'del':
        return h('del', { key }, renderInline(tok.tokens, key, fileMentions))
      case 'codespan':
        return h('code', { key, className: 'gb-md-inlinecode' }, tok.text)
      case 'br':
        return h('br', { key })
      case 'link': {
        const href = safeHref(tok.href)
        const content = renderInline(tok.tokens, key, fileMentions)
        if (!href) return h(Fragment, { key }, content)
        const internal = href.startsWith('https://godbot.invalid/')
        return h('a', {
          key,
          href,
          title: tok.title || undefined,
          ...(internal ? {} : { target: '_blank', rel: 'noopener noreferrer' }),
        }, content)
      }
      case 'image': {
        const src = safeHref(tok.href)
        if (!src) return tok.text || null
        return h('img', { key, src, alt: tok.text ?? '', title: tok.title || undefined, loading: 'lazy' })
      }
      default:
        return tok.raw ?? tok.text ?? null
    }
  })
}

function renderBlocks(tokens, labels, variant, fileMentions, keyPrefix = 'b') {
  if (!Array.isArray(tokens)) return null
  return tokens.map((tok, i) => {
    const key = `${keyPrefix}-${i}`
    switch (tok.type) {
      case 'space':
        return null
      case 'heading': {
        const Tag = `h${Math.min(6, Math.max(1, tok.depth || 1))}`
        return h(Tag, { key }, renderInline(tok.tokens, key, fileMentions))
      }
      case 'paragraph':
        return h('p', { key }, renderInline(tok.tokens, key, fileMentions))
      case 'text':
        return Array.isArray(tok.tokens)
          ? h('p', { key }, renderInline(tok.tokens, key, fileMentions))
          : h('p', { key }, tok.text)
      case 'code':
        return h(CodeBlock, { key, lang: tok.lang, text: tok.text, labels })
      case 'blockquote':
        return h('blockquote', { key }, renderBlocks(tok.tokens, labels, variant, fileMentions, key))
      case 'list': {
        const Tag = tok.ordered ? 'ol' : 'ul'
        return h(Tag, { key, start: tok.ordered && tok.start !== 1 ? tok.start : undefined },
          tok.items.map((item, j) => {
            const itemKey = `${key}-${j}`
            const body = renderBlocks(item.tokens, labels, variant, fileMentions, itemKey)
            return h('li', { key: itemKey, className: item.task ? 'gb-md-task' : undefined },
              item.task ? h('input', { type: 'checkbox', checked: Boolean(item.checked), readOnly: true, disabled: true }) : null,
              body)
          }))
      }
      case 'table':
        return h('div', { key, className: 'gb-md-table-wrap' },
          h('table', null,
            h('thead', null, h('tr', null, tok.header.map((cell, c) =>
              h('th', { key: c, align: tok.align?.[c] || undefined }, renderInline(cell.tokens, `${key}-h-${c}`, fileMentions))))),
            h('tbody', null, tok.rows.map((row, r) =>
              h('tr', { key: r }, row.map((cell, c) =>
                h('td', { key: c, align: tok.align?.[c] || undefined }, renderInline(cell.tokens, `${key}-r-${r}-${c}`, fileMentions))))))))
      case 'hr':
        return h('hr', { key })
      case 'html':
        return h('pre', { key, className: 'gb-md-raw' }, tok.raw)
      default:
        return tok.raw ? h('p', { key }, tok.raw) : null
    }
  })
}

export function MarkdownText({ text, streaming = false, labels, variant = 'default', fileMentions }) {
  const tokens = useMemo(() => {
    try {
      return Lexer.lex(String(text ?? ''), { gfm: true, breaks: true })
    } catch {
      return [{ type: 'paragraph', raw: String(text ?? ''), tokens: [{ type: 'text', text: String(text ?? '') }] }]
    }
  }, [text])
  return h('div', {
    className: 'gb-markdown _markdown',
    'data-variant': variant,
    'data-streaming': streaming ? '' : undefined,
  }, renderBlocks(tokens, labels, variant, fileMentions))
}

export const Button = forwardRef(function Button({ className = '', variant = 'default', size = 'md', type = 'button', children, ...rest }, ref) {
  return h('button', {
    ref,
    type,
    className: `gb-ui-btn gb-ui-btn-${variant} gb-ui-btn-${size} ${className}`.trim(),
    ...rest,
  }, children)
})

export function Tooltip({ label, disabled = false, shortcutKeys, side = 'top', children }) {
  if (disabled || !label) return children
  const shortcut = Array.isArray(shortcutKeys) && shortcutKeys.length > 0 ? ` (${shortcutKeys.join('+')})` : ''
  return h('span', { className: 'gb-ui-tooltip', 'data-side': side, title: `${label}${shortcut}` }, children)
}

export function ConnectionIndicator({
  state,
  disconnectedLabel = 'Connection lost',
  connectingLabel = 'Reconnecting',
  recoveredLabel = 'Connected',
  reconnectActionLabel = 'Reconnect now',
  onReconnect,
}) {
  if (!state) return null
  const label = state === 'disconnected' ? disconnectedLabel : state === 'connecting' ? connectingLabel : recoveredLabel
  return h('span', { className: 'gb-conn-ind', 'data-state': state, role: 'status', title: label },
    state === 'connecting' ? h(IconLoadingOutlineRegular, { size: 14, className: 'bt-spin' }) : h('span', { className: 'gb-conn-dot', 'aria-hidden': true }),
    h('span', { className: 'gb-conn-text' }, label),
    state === 'disconnected' && typeof onReconnect === 'function'
      ? h('button', { type: 'button', className: 'gb-conn-retry', 'aria-label': reconnectActionLabel, onClick: onReconnect }, '↻')
      : null)
}

function SvgIcon({ size = 16, className, viewBox = '0 0 20 20', children, ...rest }) {
  return h('svg', {
    width: size, height: size, viewBox, fill: 'none', stroke: 'currentColor',
    strokeWidth: 1.6, strokeLinecap: 'round', strokeLinejoin: 'round',
    className, 'aria-hidden': true, ...rest,
  }, children)
}

export const IconDownloadOutlineRegular = (props) => h(SvgIcon, props,
  h('path', { d: 'M10 3.5v9M6.5 9.5L10 13l3.5-3.5M4 15.5h12' }))

export const IconLoadingOutlineRegular = (props) => h(SvgIcon, props,
  h('path', { d: 'M10 3a7 7 0 1 1-4.95 2.05' }))

export const IconSettingsOutlineMedium = (props) => h(SvgIcon, props,
  h('circle', { cx: 10, cy: 10, r: 2.5 }),
  h('path', { d: 'M10 3.2v1.4M10 15.4v1.4M3.2 10h1.4M15.4 10h1.4M5.2 5.2l1 1M13.8 13.8l1 1M14.8 5.2l-1 1M6.2 13.8l-1 1' }))

export const IconUserOutlineMedium = (props) => h(SvgIcon, props,
  h('circle', { cx: 10, cy: 6.8, r: 3 }),
  h('path', { d: 'M4.5 16.5a5.5 5.5 0 0 1 11 0' }))

export const IconArchiveOutlineMedium = (props) => h(SvgIcon, props,
  h('rect', { x: 3.2, y: 4, width: 13.6, height: 3.2, rx: 0.8 }),
  h('path', { d: 'M4.5 7.2v8.3a1 1 0 0 0 1 1h9a1 1 0 0 0 1-1V7.2M8.2 10.8h3.6' }))

export const IconPersonalizationOutlineMedium = (props) => h(SvgIcon, props,
  h('path', { d: 'M4 6h12M4 10h12M4 14h12' }),
  h('circle', { cx: 7, cy: 6, r: 1.5, fill: 'currentColor' }),
  h('circle', { cx: 13, cy: 10, r: 1.5, fill: 'currentColor' }),
  h('circle', { cx: 8.5, cy: 14, r: 1.5, fill: 'currentColor' }))

export const IconAgentPresetOutlineMedium = (props) => h(SvgIcon, props,
  h('rect', { x: 4, y: 4, width: 12, height: 12, rx: 3 }),
  h('circle', { cx: 7.8, cy: 9.5, r: 0.9, fill: 'currentColor' }),
  h('circle', { cx: 12.2, cy: 9.5, r: 0.9, fill: 'currentColor' }),
  h('path', { d: 'M7.5 12.6c.7.6 1.5.9 2.5.9s1.8-.3 2.5-.9' }))

export function fileExtension(name) {
  if (typeof name !== 'string') return ''
  const base = name.split('/').pop() ?? ''
  const dot = base.lastIndexOf('.')
  return dot > 0 && dot < base.length - 1 ? base.slice(dot + 1) : ''
}

export function fileSizeText(bytes) {
  if (!Number.isFinite(bytes) || bytes < 0) return ''
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

export function FileTypeIcon({ path, className = '' }) {
  const ext = fileExtension(path).toUpperCase().slice(0, 4) || 'FILE'
  return h('span', { className: `gb-ui-filetype ${className}`.trim(), 'aria-hidden': true }, ext)
}

export function JsonBlock({ label = 'JSON', payload }) {
  const [open, setOpen] = useState(false)
  const text = useMemo(() => {
    try { return JSON.stringify(payload, null, 2) } catch { return String(payload ?? '') }
  }, [payload])
  return h('details', { className: 'gb-ui-jsonblock', open, onToggle: e => setOpen(e.currentTarget.open) },
    h('summary', null, label),
    open ? h('pre', null, text) : null)
}

export function projectUserText(text, referenceLabels = [], skillNames = [], _skillKind = 'skill', references) {
  if (typeof text !== 'string' || text === '') return ''
  const skills = new Set((Array.isArray(skillNames) ? skillNames : []).filter(Boolean))
  const refs = new Set((Array.isArray(referenceLabels) ? referenceLabels : []).filter(Boolean))
  if (skills.size === 0 && refs.size === 0) return text
  const parts = text.split(/(\s+)/)
  return parts.map((part, index) => {
    if (part.startsWith('/') && skills.has(part.slice(1))) {
      return h('span', {
        key: index,
        className: 'gb-ref-chip',
        'data-ref-chip': 'skill',
        onClick: references?.openSkill ? () => references.openSkill(part.slice(1)) : undefined,
      }, part)
    }
    if (part.startsWith('@') && refs.has(part.slice(1))) {
      return h('span', {
        key: index,
        className: 'gb-ref-chip',
        'data-ref-chip': 'file',
        title: part,
        onClick: references?.openFile ? () => references.openFile(part.slice(1)) : undefined,
      }, part)
    }
    return part
  })
}
