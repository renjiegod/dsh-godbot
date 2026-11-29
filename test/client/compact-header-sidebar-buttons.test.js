import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { registerHooks } from 'node:module'
import { after, before, test } from 'node:test'

let WorkspaceActions
let HeaderPill
let hooks

function collectElements(node, out = []) {
  if (!node || typeof node !== 'object') return out
  if (Array.isArray(node)) {
    for (const child of node) collectElements(child, out)
    return out
  }
  if (typeof node.type === 'function') return collectElements(node.type(node.props ?? {}), out)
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
    if (typeof node.type === 'function') return collectText(node.type(node.props ?? {}))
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
      if (specifier === '@deepseek-ai/dsh-client-ui-primitives') return { url: 'mock:dsh-primitives', shortCircuit: true }
      if (specifier.endsWith('.css')) return { url: 'mock:css:' + specifier, shortCircuit: true }
      return nextResolve(specifier, context)
    },
    load(url, context, nextLoad) {
      if (url === 'mock:react') {
        return {
          format: 'module',
          shortCircuit: true,
          source: `
            export const createElement = (type, props, ...children) => ({ type, props, children });
            export const Fragment = 'Fragment';
            export const useCallback = (fn) => fn;
            export const useEffect = () => {};
            export const useLayoutEffect = () => {};
            export const useRef = (v) => ({ current: v });
            export const useState = (v) => [v, () => {}];
            export const useMemo = (fn) => fn();
            export const useId = () => 'id-1';
            export const useSyncExternalStore = (_s, get) => get();
            export const createContext = (v) => ({ Provider: 'Provider', _v: v });
            export const useContext = (ctx) => ctx?._v;
          `,
        }
      }
      if (url === 'mock:react-dom') {
        return {
          format: 'module',
          shortCircuit: true,
          source: 'export const createPortal = (node) => node;',
        }
      }
      if (url === 'mock:xterm') {
        return { format: 'module', shortCircuit: true, source: 'export class Terminal {}' }
      }
      if (url === 'mock:xterm-fit') {
        return { format: 'module', shortCircuit: true, source: 'export class FitAddon {}' }
      }
      if (url === 'mock:dsh-primitives') {
        return { format: 'module', shortCircuit: true, source: 'export const MarkdownText = () => null; export const writeClipboard = async () => {};' }
      }
      if (url.startsWith('mock:css:')) {
        return { format: 'module', shortCircuit: true, source: 'export default ""' }
      }
      return nextLoad(url, context)
    },
  })
  ;({ WorkspaceActions } = await import('../../src/client/workspace-actions.js'))
  ;({ HeaderPill } = await import('../../src/client/team-ui/header.js'))
})

after(() => {
  hooks?.deregister()
})

test('WorkspaceActions places the work board icon button inside the workspace bar without text', () => {
  let opened = 0
  const tree = WorkspaceActions({
    wide: true,
    client: {},
    onAutomation: () => {},
    onBack: () => {},
    onWorkBoard: () => { opened++ },
    onWork: () => {},
  })
  const elements = collectElements(tree)
  const boardButton = elements.find(
    (el) => el.type === 'button' && /^(Work board|工作看板)$/.test(el.props?.['aria-label'] ?? ''),
  )
  assert.ok(boardButton, 'Work board button should be inside WorkspaceActions')
  assert.equal(boardButton.props.className, 'gb-workspace-action')
  assert.equal(collectText(boardButton), '')
  boardButton.props.onClick()
  assert.equal(opened, 1)

  const sidebarSource = readFileSync(new URL('../../src/client/team-ui/sidebar.js', import.meta.url), 'utf8')
  assert.doesNotMatch(sidebarSource, /openWorkBoard\s*\(/)
})

test('HeaderPill renders the top-right usage button as icon-only without a label', () => {
  const bot = { id: 'bot-1', name: 'Worker', engine: 'claude', model: 'local-claude-code/opus' }
  const roster = {
    ready: true,
    readOnly: false,
    byId: { 'session-1': bot, 'bot-1': bot },
    roomsById: {},
    models: [],
    servedModels: [],
  }
  const tree = HeaderPill({
    sessionId: 'session-1',
    useRoster: (fn) => fn(roster),
    useSessions: (fn) => fn({ byId: {}, projectionsBySession: {} }),
    useSessionStatus: (fn) => fn(new Map()),
    useSession: (fn) => (typeof fn === 'function' ? fn(undefined) : undefined),
    useActivity: (fn) => fn({}),
    useMemoryNews: (fn) => fn({}),
    useTurnClock: (fn) => fn({}),
    useUi: (fn) => fn({ visits: {} }),
    useLive: (fn) => fn({}),
    useWork: (fn) => fn({ rooms: {}, turns: {} }),
    useStore: (fn) => fn({ view: 'chat' }),
    useConversationViews: () => false,
    selectView: () => {},
    actions: {
      beginVisit: () => {},
      endVisit: () => {},
      godbot: {
        useNativeTerminalActive: () => false,
        computerButton: () => null,
        browserButton: () => null,
        nativeButton: () => null,
      },
    },
    useComputer: () => undefined,
  })
  const elements = collectElements(tree)
  const usageButton = elements.find(
    (el) => el.type === 'button' && String(el.props?.className ?? '').includes('gb-usage-button'),
  )
  assert.ok(usageButton, 'BotUsageButton should be rendered')
  assert.equal(collectText(usageButton), '')
  assert.equal(
    elements.some((el) => String(el.props?.className ?? '').includes('gb-usage-label')),
    false,
  )

  const surfaceSource = readFileSync(new URL('../../src/client/team-surface.js', import.meta.url), 'utf8')
  assert.doesNotMatch(surfaceSource, /\.gb-usage-label/)
})
