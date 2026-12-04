import assert from 'node:assert/strict'
import { registerHooks } from 'node:module'
import { after, before, test } from 'node:test'

let SettingsDialog
let DICTIONARY
let installLocale
let hooks

function renderNode(node) {
  return node.type.prototype?.render
    ? new node.type(node.props ?? {}).render()
    : node.type(node.props ?? {})
}

function collectElements(node, out = []) {
  if (!node || typeof node !== 'object') return out
  if (Array.isArray(node)) {
    for (const child of node) collectElements(child, out)
    return out
  }
  if (typeof node.type === 'function') return collectElements(renderNode(node), out)
  if ('type' in node) {
    out.push(node)
    collectElements(node.children, out)
  }
  return out
}

function collectText(node) {
  if (node == null || typeof node === 'boolean') return ''
  if (typeof node === 'string' || typeof node === 'number') return String(node)
  if (Array.isArray(node)) return node.map(collectText).join('')
  if (typeof node === 'object') {
    if (typeof node.type === 'function') return collectText(renderNode(node))
    return collectText(node.children)
  }
  return ''
}

before(async () => {
  hooks = registerHooks({
    resolve(specifier, context, nextResolve) {
      if (specifier === 'react') return { url: 'mock:react', shortCircuit: true }
      if (specifier === 'react-dom') return { url: 'mock:react-dom', shortCircuit: true }
      if (specifier === '@xterm/xterm') return { url: 'mock:xterm', shortCircuit: true }
      if (specifier === '@xterm/addon-fit') return { url: 'mock:xterm-fit', shortCircuit: true }
      if (specifier === '#godbot-client-primitives') return { url: 'mock:dsh-primitives', shortCircuit: true }
      if (specifier === '#godbot-client-platform') return { url: 'mock:dsh-platform', shortCircuit: true }
      if (specifier.endsWith('.css')) return { url: `mock:css:${specifier}`, shortCircuit: true }
      return nextResolve(specifier, context)
    },
    load(url, context, nextLoad) {
      if (url === 'mock:react') {
        return {
          format: 'module',
          shortCircuit: true,
          source: `
            export class Component { constructor(props) { this.props = props } }
            export const createElement = (type, props, ...children) => ({ type, props, children });
            export const Fragment = 'Fragment';
            export const startTransition = (fn) => fn();
            export const useCallback = (fn) => fn;
            export const useEffect = () => {};
            export const useLayoutEffect = () => {};
            export const useRef = (v) => ({ current: v });
            export const useState = (v) => [typeof v === 'function' ? v() : v, () => {}];
            export const useMemo = (fn) => fn();
            export const useId = () => 'id-1';
            export const useSyncExternalStore = (_s, get) => get();
            export const createContext = (v) => ({ Provider: 'Provider', _v: v });
            export const useContext = (ctx) => ctx?._v;
          `,
        }
      }
      if (url === 'mock:react-dom') {
        return { format: 'module', shortCircuit: true, source: 'export const createPortal = (node) => node;' }
      }
      if (url === 'mock:xterm') {
        return { format: 'module', shortCircuit: true, source: 'export class Terminal {}' }
      }
      if (url === 'mock:xterm-fit') {
        return { format: 'module', shortCircuit: true, source: 'export class FitAddon {}' }
      }
      if (url === 'mock:dsh-primitives') {
        return {
          format: 'module',
          shortCircuit: true,
          source: `
            const icon = () => null;
            export const MarkdownText = () => null;
            export const writeClipboard = async () => {};
            export const IconAgentPresetOutlineMedium = icon;
            export const IconArchiveOutlineMedium = icon;
            export const IconPersonalizationOutlineMedium = icon;
            export const IconSettingsOutlineMedium = icon;
            export const IconUserOutlineMedium = icon;
          `,
        }
      }
      if (url === 'mock:dsh-platform') {
        return {
          format: 'module',
          shortCircuit: true,
          source: 'export const hostVersion = "1.0.0"; export const webIconUrl = () => "";',
        }
      }
      if (url.startsWith('mock:css:')) {
        return { format: 'module', shortCircuit: true, source: 'export default ""' }
      }
      return nextLoad(url, context)
    },
  })
  ;({ SettingsDialog } = await import('../../src/client/team-ui/settings.js'))
  ;({ DICTIONARY, installLocale } = await import('../../src/client/team-ui/i18n.js'))
})

after(() => {
  hooks?.deregister()
})

function renderPhoneSettings(active) {
  const off = installLocale({
    register() {},
    getLocale: () => ({ active }),
    bind: () => key => (active === 'en' ? key : DICTIONARY[active]?.[key] ?? key),
  })
  try {
    return SettingsDialog({
      page: 'phone',
      roster: {
        ready: true,
        readOnly: false,
        byId: {},
        roomsById: {},
        phone: { server: '', on: false, status: 'off', phones: [], pairing: null, pushEnabled: true, pushAvailable: false },
      },
      actions: { openSettings() {}, closeSettings() {}, godbot: {} },
    })
  } finally {
    off()
  }
}

test('SettingsDialog renders the Phone settings item without a Beta badge in Chinese and English', () => {
  for (const [locale, expectedLabel, disallowed] of [
    ['zh', '手机', '测试版'],
    ['en', 'Phone', 'Beta'],
  ]) {
    const tree = renderPhoneSettings(locale)
    const buttons = collectElements(tree).filter(
      el => el.type === 'button' && String(el.props?.className ?? '').includes('bt-settings-item'),
    )
    const phoneButton = buttons.find(el => el.props?.['aria-current'] === 'page')
    assert.ok(phoneButton, `Phone nav button should render for locale ${locale}`)
    assert.equal(collectText(phoneButton), expectedLabel)
    assert.equal(
      collectElements(phoneButton).some(el => String(el.props?.className ?? '').includes('bt-tag')),
      false,
    )
    assert.equal(collectText(tree).includes(disallowed), false)
  }
})
