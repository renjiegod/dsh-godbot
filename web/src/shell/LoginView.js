import { createElement as h, useState } from 'react'
import { webIconUrl } from '../shims/web-icon.js'
import { redeemLoginToken } from '../transport/http-client.js'

export function LoginView({ onAuthenticated, initialError = '', readOnly = true }) {
  const [input, setInput] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState(initialError)

  const submit = async (event) => {
    event.preventDefault()
    if (busy) return
    setBusy(true)
    setError('')
    try {
      await redeemLoginToken(input)
      onAuthenticated()
    } catch (err) {
      setError(err?.message || '登录失败，请检查一次性登录链接或令牌。')
    } finally {
      setBusy(false)
    }
  }

  return h('div', { className: 'gb-theme gb-login-screen', 'data-godbot-login': '' },
    h('main', { className: 'gb-login-card', role: 'main' },
      h('header', { className: 'gb-login-head' },
        h('img', { className: 'gb-login-mark', src: webIconUrl, width: 44, height: 44, alt: '' }),
        h('div', { className: 'gb-login-titles' },
          h('h1', null, 'Godbot'),
          h('p', { className: 'gb-login-sub' }, readOnly ? '独立 Go 宿主 · 只读工作台' : '独立 Go 宿主工作台'))),
      h('p', { className: 'gb-login-desc' },
        '请粘贴 ', h('code', null, 'godbot serve'), ' 在终端打印的一次性登录链接或令牌，以兑换当前浏览器的 HttpOnly 登录会话。'),
      h('form', { className: 'gb-login-form', onSubmit: submit },
        h('label', { className: 'gb-login-label' },
          '一次性登录链接或令牌',
          h('input', {
            type: 'password',
            className: 'gb-login-input',
            value: input,
            onChange: e => setInput(e.target.value),
            placeholder: 'http://127.0.0.1:.../ ?token=... 或 token 值',
            autoComplete: 'off',
            autoFocus: true,
            disabled: busy,
            'aria-label': '一次性登录链接或令牌',
          })),
        error ? h('div', { className: 'gb-login-error', role: 'alert' }, error) : null,
        h('button', {
          type: 'submit',
          className: 'gb-login-submit',
          disabled: busy || !input.trim(),
        }, busy ? '正在验证…' : '进入工作台'))))
}
