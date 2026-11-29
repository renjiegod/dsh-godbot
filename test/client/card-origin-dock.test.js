import assert from 'node:assert/strict'
import { registerHooks } from 'node:module'
import { after, before, test } from 'node:test'

// The key dock above the composer: a card another conversation of the Bot asked for says
// which one, and opens it; the conversation that asked shows it plain. The connector dock
// draws the same CardOrigin line above its cards (connectors.js ConnectorDock); its module
// needs DSH's own UI packages, which these tests do not load.
let hooks
let SecretDock
let CardOrigin

before(async () => {
  hooks = registerHooks({
    resolve(specifier, context, nextResolve) {
      if (specifier === 'react') return { url: 'mock:react', shortCircuit: true }
      if (specifier === 'react-dom') return { url: 'mock:react-dom', shortCircuit: true }
      return nextResolve(specifier, context)
    },
    load(url, context, nextLoad) {
      if (url === 'mock:react-dom') {
        return { format: 'module', shortCircuit: true, source: 'export const createPortal = (node) => node; export const flushSync = (fn) => fn?.(); export default { createPortal, flushSync };' }
      }
      if (url !== 'mock:react') return nextLoad(url, context)
      return {
        format: 'module',
        shortCircuit: true,
        source: `
          export const createElement = (type, props, ...children) => ({ type, props: props ?? {}, children });
          export const Fragment = 'Fragment';
          export const useCallback = (fn) => fn;
          export const useEffect = () => {};
          export const useLayoutEffect = () => {};
          export const useRef = (v) => ({ current: v });
          export const useState = (v) => [typeof v === 'function' ? v() : v, () => {}];
          export const useMemo = (fn) => fn();
          export const useSyncExternalStore = (_s, get) => get();
          export const useId = () => 'id';
          export const useReducer = (_r, v) => [v, () => {}];
          export const useContext = () => undefined;
          export const createContext = (v) => ({ Provider: 'Provider', _v: v });
          export const memo = (c) => c;
          export const forwardRef = (c) => c;
          export const Component = class {};
          export default { createElement };
        `,
      }
    },
  })
  ;({ SecretDock, CardOrigin } = await import('../../src/client/team-ui/secret-card.js'))
})

after(() => hooks?.deregister())

// cur is on screen; bg1 went on in bg2 beside it; old was closed.
const bot = {
  id: 'bot', name: 'Claude', sessionId: 'cur', parts: ['old'], partOrder: ['old', 'cur', 'bg1', 'bg2'],
  openParts: [{ sessionId: 'bg2', parts: ['bg1'] }],
  conversations: [
    { id: 'cur', head: 'cur', parts: ['cur'], current: true },
    { id: 'bg1', head: 'bg2', parts: ['bg1', 'bg2'], background: true },
    { id: 'old', head: 'old', parts: ['old'] },
  ],
}
// The same Bot once the user opened bg2: that conversation is current, cur goes on beside it.
const swapped = {
  ...bot, sessionId: 'bg2', openParts: [{ sessionId: 'cur', parts: [] }],
  conversations: [
    { id: 'cur', head: 'cur', parts: ['cur'], background: true },
    { id: 'bg1', head: 'bg2', parts: ['bg1', 'bg2'], current: true },
    { id: 'old', head: 'old', parts: ['old'] },
  ],
}
const rosterOf = shown => ({
  ready: true, bots: [shown], byId: { bot: shown, cur: shown, bg2: shown }, secrets: [], newSessions: {},
  partTitles: { bg1: 'GB-95 local release', cur: 'GB-92 release downloads' },
  secretRequests: { bot: [
    { id: 's-bg', sessionId: 'bg1', name: 'ANDROID_KEYSTORE', purpose: 'sign', kind: 'fill', status: 'pending' },
    { id: 's-here', sessionId: 'cur', name: 'HERE_KEY', purpose: 'here', kind: 'fill', status: 'pending' },
    { id: 's-old', sessionId: 'old', name: 'OLD_KEY', purpose: 'old', kind: 'fill', status: 'pending' },
  ] },
})

const children = node => (node?.children ?? []).flat(Infinity).filter(child => child !== null && child !== undefined && child !== false)
const text = node => (typeof node === 'string' || typeof node === 'number' ? String(node) : children(node).map(text).join(''))
const find = (node, match) => {
  if (node === null || typeof node !== 'object') return undefined
  if (match(node)) return node
  for (const child of children(node)) {
    const found = find(child, match)
    if (found !== undefined) return found
  }
  return undefined
}

// Each docked card with the line above it, rendered as the dock draws it.
function docked(Dock, sessionId, shown = bot) {
  const opened = []
  const roster = rosterOf(shown)
  const actions = { openPart: (botId, head) => { opened.push([botId, head]) }, reportError() {} }
  const tree = Dock({ sessionId, useRoster: pick => pick(roster), useCards: pick => pick({}), useHeldCards: pick => pick({}), actions })
  const cards = children(tree).map(wrap => {
    const [origin, card] = children(wrap)
    assert.equal(origin.type, CardOrigin)
    return { request: card.props.request.id, line: origin.type(origin.props) }
  })
  return { cards, opened }
}

test('a key card another conversation asked for names it and opens it there', () => {
  const { cards, opened } = docked(SecretDock, 'cur')
  const byId = Object.fromEntries(cards.map(card => [card.request, card.line]))
  assert.deepEqual(Object.keys(byId).sort(), ['s-bg', 's-here', 's-old'])
  assert.equal(byId['s-here'], null, 'asked in the conversation on screen')
  assert.match(text(byId['s-bg']), /Asked in “GB-95 local release”/)
  assert.match(text(byId['s-old']), /closed conversation/)
  assert.equal(find(byId['s-old'], node => node.props?.className === 'bt-card-origin-open'), undefined, 'a closed conversation has no way there')
  find(byId['s-bg'], node => node.props?.className === 'bt-card-origin-open').props.onClick()
  assert.deepEqual(opened, [['bot', 'bg2']], 'opens the asking conversation at the part it goes on in')
})

test('the conversation that asked shows its own card with no line', () => {
  const { cards, opened } = docked(SecretDock, 'bg2', swapped)
  const byId = Object.fromEntries(cards.map(card => [card.request, card.line]))
  assert.equal(byId['s-bg'], null)
  assert.match(text(byId['s-here']), /Asked in “GB-92 release downloads”/, 'cur goes on beside it now')
  find(byId['s-here'], node => node.props?.className === 'bt-card-origin-open').props.onClick()
  assert.deepEqual(opened, [['bot', 'cur']])
})
