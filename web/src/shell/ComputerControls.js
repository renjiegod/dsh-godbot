import { createElement as h, Fragment, useState } from 'react'
import { Icon } from '../../../src/client/chat-ui.js'
import { RemoteComputerSessions } from '../../../src/client/remote-computers.js'
import { RemoteWorkbenches } from '../../../src/client/remote-workbenches.js'
import { m } from '../../../src/client/machine-copy.js'
import { ClusterPanel } from './ClusterPanel.js'

export function ComputerControlsButton({ client, wide }) {
  const [page, setPage] = useState('')
  const close = () => setPage('')
  const back = () => setPage('workbenches')
  const label = m('Remote Access')

  return h(Fragment, null,
    h('button', {
      type: 'button',
      className: 'gb-workspace-action gb-computer-controls-trigger',
      title: label,
      'aria-label': label,
      'aria-haspopup': 'dialog',
      onClick: back,
    }, h(Icon, { name: 'monitor', size: 17 }), wide && h('span', null, label)),
    page === 'workbenches' && h(RemoteWorkbenches, {
      close,
      launchDesktop: () => setPage('desktop'),
      launchCluster: () => setPage('cluster'),
    }),
    page === 'desktop' && h(RemoteComputerSessions, { client, close, back }),
    page === 'cluster' && h(ClusterPanel, { close, back }))
}
