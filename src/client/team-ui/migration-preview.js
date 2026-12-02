import { createElement as h, useEffect, useState } from 'react'
import { t } from './i18n.js'

const buttonClass = 'bt-soft bt-soft-sm'

export function MigrationPreviewRow({ actions, Row, run }) {
  const [preview, setPreview] = useState(null)
  const [exporting, setExporting] = useState(false)
  const [exported, setExported] = useState(false)
  const [opened, setOpened] = useState('')
  useEffect(() => {
    const abort = new AbortController()
    let timer
    const refresh = async () => {
      try {
        const status = await actions.migrationPreviewStatus(abort.signal)
        if (abort.signal.aborted) return
        setPreview(status)
        if (status.available) timer = setTimeout(refresh, 1500)
      } catch { /* The About page stays usable when the host is restarting. */ }
    }
    void refresh()
    return () => { abort.abort(); clearTimeout(timer) }
  }, [actions])
  if (!preview) return null

  const exportNow = async () => {
    setExporting(true)
    setExported(false)
    try { setExported(await run(actions.exportMigrationReadings())) } finally { setExporting(false) }
  }
  const change = request => run(request.then(setPreview))
  const stop = h('button', { type: 'button', className: buttonClass, onClick: () => change(actions.stopMigrationPreview()) }, t('Close preview'))
  let controls, hint
  if (!preview.available) {
    hint = exported ? t('Migration readings saved in this profile.') : t('Save migration readings before preparing a standalone preview.')
    controls = h('button', { type: 'button', className: buttonClass, disabled: exporting, onClick: exportNow },
      exporting ? t('Exporting migration readings…') : t('Export migration readings'))
  } else if (preview.phase === 'ready') {
    hint = t('Read-only preview verified ({checks} checks, {warnings} warnings).', { checks: preview.checks, warnings: preview.warnings })
    controls = h('div', null, h('a', { className: buttonClass, href: opened === preview.url ? new URL(preview.url).origin : preview.url,
      target: '_blank', rel: 'noopener noreferrer', onClick: event => {
        if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
        event.preventDefault()
        // Start navigation with the original one-time link before React changes href.
        window.open(event.currentTarget.href, '_blank', 'noopener,noreferrer')
        setOpened(preview.url)
      } }, t('Open read-only preview')), stop)
  } else if (preview.phase === 'closing') {
    hint = t('Closing the standalone preview…')
  } else if (preview.phase === 'preparing') {
    hint = t('Copying and verifying this profile…')
    controls = stop
  } else {
    hint = preview.phase !== 'failed' ? t('Verify a copy of this profile in the standalone host.')
      : preview.reason === 'busy' ? t('Wait for work to finish, then prepare the preview again.')
        : preview.reason === 'verification' ? t('The copy did not pass migration verification.') : t('The standalone preview could not be prepared.')
    controls = h('button', { type: 'button', className: buttonClass, onClick: () => change(actions.startMigrationPreview()) }, t('Prepare read-only preview'))
  }
  return h(Row, { label: t('Standalone migration'), hint: h('span', { role: 'status' }, hint) }, controls)
}
