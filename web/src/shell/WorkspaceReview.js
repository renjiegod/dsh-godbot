import { createElement as h, useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { t } from '../../../src/client/team-ui/i18n.js'
import { callTeam } from '../transport/http-client.js'

const dialogStyle = {
  width: 'min(720px, calc(100% - 32px))', maxHeight: 'calc(100% - 32px)',
  color: 'var(--bt-ink, CanvasText)', background: 'var(--bt-card, Canvas)',
  border: '1px solid var(--bt-line-2, GrayText)', borderRadius: '12px', padding: '20px',
}
const fileListStyle = { display: 'grid', gap: '6px', maxHeight: '28vh', overflowY: 'auto', marginBlock: '16px' }
const diffStyle = { whiteSpace: 'pre', overflow: 'auto', padding: '12px', border: '1px solid var(--bt-line-2, GrayText)', borderRadius: '6px' }

export function WorkspaceReview({ state }) {
  const coords = useSyncExternalStore(state.subscribe, state.getSnapshot, state.getSnapshot)
  const root = useRef(null)
  const [summary, setSummary] = useState(null)
  const [index, setIndex] = useState(0)
  const [result, setResult] = useState(null)
  const [unavailable, setUnavailable] = useState(false)

  useEffect(() => {
    if (coords === null) {
      if (root.current?.open) root.current.close()
      return
    }
    if (!root.current.open) root.current.showModal()
    let active = true
    setSummary(null)
    setIndex(0)
    setResult(null)
    setUnavailable(false)
    callTeam('changes-summary', { sessionId: coords.sessionId, seq: coords.seq }).then(value => {
      if (!active) return
      if (!Array.isArray(value?.files) || value.files.length === 0) setUnavailable(true)
      else setSummary({ coords, value })
    }, () => { if (active) setUnavailable(true) })
    return () => { active = false }
  }, [coords])

  useEffect(() => {
    if (!summary || summary.coords !== coords) return
    let active = true
    callTeam('changes-diff', { sessionId: coords.sessionId, seq: coords.seq, index }).then(value => {
      if (active) setResult({ coords, index, value })
    }, () => { if (active) setResult({ coords, index, error: true }) })
    return () => { active = false }
  }, [coords, index, summary])

  const files = summary?.coords === coords ? summary.value.files : []
  const diff = result?.coords === coords && result.index === index ? result : null
  const comparison = diff?.value
  const lines = comparison?.kind === 'text' && Array.isArray(comparison.hunks) ? comparison.hunks.flatMap(hunk => [
    `@@ -${hunk.oldStart},${hunk.oldLines} +${hunk.newStart},${hunk.newLines} @@`, ...hunk.lines,
  ]) : null
  return h('dialog', {
    ref: root, 'aria-labelledby': 'gb-workspace-review-title', style: dialogStyle,
    onClose: () => state.set(null),
  }, h('div', { style: { display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: '12px' } },
    h('strong', { id: 'gb-workspace-review-title' }, t('Review these changes')),
    h('button', { type: 'button', onClick: () => state.set(null) }, t('Close'))),
  unavailable ? h('p', { role: 'status' }, t('These changes are no longer available'))
    : files.length === 0 ? h('p', { role: 'status' }, t('Loading…'))
      : h('div', { style: fileListStyle }, files.map((file, i) => h('button', {
        key: i, type: 'button', 'aria-pressed': i === index, onClick: () => setIndex(i),
        style: { textAlign: 'start', overflowWrap: 'anywhere' },
      }, `${file.display ?? file.path}  +${file.added} −${file.deleted}`))),
  files.length === 0 ? null
    : diff?.error ? h('p', { role: 'status' }, t('These changes are no longer available'))
      : !comparison ? h('p', { role: 'status' }, t('Loading…'))
        : comparison.kind === 'binary' ? h('p', { role: 'status' }, t('Binary file'))
          : comparison.kind === 'oversized' ? h('p', { role: 'status' }, t('This file is too large to preview'))
            : lines === null || lines.length === 0 ? h('p', { role: 'status' }, t('No text differences to display'))
          : h('pre', { style: diffStyle, tabIndex: 0 }, lines.join('\n')))
}
