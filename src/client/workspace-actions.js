import { createElement as h } from 'react'
import { Icon } from './chat-ui.js'
import { RemoteComputersButton } from './remote-computers.js'
import { WorkspaceInbox } from './workspace-inbox.js'
import { t } from './team-ui/i18n.js'
import actionsStyle from './workspace-actions.css'

export function WorkspaceActions({ wide, client, computerButton, onAutomation, onBack, onWorkBoard, onWork }) {
  const automation = t('Automation')
  const workBoard = t('Work board')
  return h('nav', {
    className: 'gb-workspace-actions',
    'aria-label': 'Godbot 工作区',
    'data-rail': !wide || undefined,
    'data-computer-controls': computerButton ? '' : undefined,
  },
    h('style', null, actionsStyle),
    computerButton?.({ client, wide }),
    h('button', {
      type: 'button',
      className: 'gb-workspace-action gb-automation-shortcut',
      title: automation,
      'aria-label': automation,
      'aria-haspopup': 'dialog',
      onClick: onAutomation,
    }, h(Icon, { name: 'clock', size: 17 })),
    !computerButton && h(RemoteComputersButton, { client }),
    h(WorkspaceInbox, { client, onWork }),
    onWorkBoard ? h('button', {
      type: 'button',
      className: 'gb-workspace-action',
      title: workBoard,
      'aria-label': workBoard,
      onClick: onWorkBoard,
    }, h(Icon, { name: 'board', size: 17 })) : null,
    h('button', {
      type: 'button', className: 'gb-workspace-action', title: '返回 dsh', 'aria-label': '返回 dsh', onClick: onBack,
    }, h(Icon, { name: 'back', size: 17 })))
}
