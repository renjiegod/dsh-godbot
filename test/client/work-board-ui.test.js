import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { registerHooks } from 'node:module'
import { after, before, test } from 'node:test'

let resolveAssignee
let statusLabel
let lists
let search
let planning
let hooks

before(async () => {
  hooks = registerHooks({
    resolve(specifier, context, nextResolve) {
      if (specifier === 'react') return { url: 'mock:react', shortCircuit: true }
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
      }
      return nextLoad(url, context)
    },
  })
  const mod = await import('../../src/client/work-board-ui.js')
  resolveAssignee = mod.resolveAssignee
  statusLabel = mod.statusLabel
  lists = await import('../../src/client/work-board-lists.js')
  search = await import('../../src/client/work-board-search.js')
  planning = await import('../../src/team/work-board-planning.js')
})

after(() => {
  hooks?.deregister()
})

test('resolveAssignee matches bots, rooms, people and unassigned targets from roster and view', () => {
  const roster = {
    byId: { 'bot-1': { id: 'bot-1', name: 'Lead Bot', avatar: { shape: 'orb' } } },
    roomsById: { 'room-1': { id: 'room-1', name: 'Release Room', members: ['bot-1'] } },
  }
  const view = {
    bots: [{ id: 'bot-2', name: 'View Bot' }],
    rooms: [{ id: 'room-2', name: 'View Room' }],
    catalog: {
      assignees: [
        { id: 'room/room-1', name: 'Release Room', kind: 'room' },
        { id: 'person/user', name: 'Workspace owner', kind: 'person' },
      ],
    },
  }
  const fromRoster = resolveAssignee({ assignee: 'bot/bot-1' }, view, roster)
  assert.equal(fromRoster.kind, 'bot')
  assert.equal(fromRoster.bot.avatar.shape, 'orb')
  assert.equal(fromRoster.name, 'Lead Bot')

  const fromOwner = resolveAssignee({ owner: 'bot-2' }, view, roster)
  assert.equal(fromOwner.kind, 'bot')
  assert.equal(fromOwner.name, 'View Bot')

  const room = resolveAssignee({ assignee: 'room/room-1' }, view, roster)
  assert.equal(room.kind, 'room')
  assert.equal(room.room.id, 'room-1')

  const person = resolveAssignee({ assignee: 'person/user' }, view, roster)
  assert.equal(person.kind, 'person')
  assert.equal(person.name, 'Workspace owner')

  const none = resolveAssignee({}, view, roster)
  assert.equal(none.kind, 'none')
})

test('statusLabel prefers custom catalog status name and falls back to mark/phase names', () => {
  const catalog = { statuses: [{ id: 'qa', name: 'In QA' }] }
  assert.equal(statusLabel({ statusId: 'qa', mark: 'working', phase: 'doing' }, catalog), 'In QA')
  assert.equal(statusLabel({ mark: 'reported', phase: 'review' }, catalog), 'Awaiting review')
  assert.equal(statusLabel({ phase: 'done' }, catalog), 'Done')
})

test('work-board.css and the board modules preserve theme variables and E2E selector contracts', () => {
  const css = readFileSync(new URL('../../src/client/work-board.css', import.meta.url), 'utf8')
  const cards = readFileSync(new URL('../../src/client/work-board-lists.js', import.meta.url), 'utf8')
  const detail = readFileSync(new URL('../../src/client/work-board-drawer.js', import.meta.url), 'utf8')

  // Surface consistency asserted by WORK-BOARD-DISCUSSION.mjs
  assert.match(css, /\.wb-criteria-body,\s*\.wb-thread\s*\{\s*background:\s*var\(--bt-bubble\);\s*border-radius:\s*6px;/m)
  // The issue-board layout uses --bt-* variables
  for (const selector of ['.wb-tabs', '.wb-toolbar', '.wb-seg', '.wb-popover', '.wb-filterbar', '.wb-token', '.wb-lane-head',
    '.wb-label', '.wb-attrs', '.wb-detail-layout', '.wb-note', '.wb-section-card', '.wb-status-pill', '.wb-priority']) {
    assert.ok(css.includes(selector), `Missing ${selector} in work-board.css`)
  }
  assert.doesNotMatch(css, /--bt-ink:/)
  assert.doesNotMatch(css, /color-scheme:\s*dark/)
  assert.doesNotMatch(css, /\.wb-shade/, 'the drawer no longer covers the board')

  // E2E selector contracts (WORK-BOARD.mjs, WORK-BOARD-SCALE.mjs & work-board-phone-scale.mjs)
  assert.match(cards, /'data-work-id': c\.id/)
  assert.match(cards, /className: 'wb-card-title' \}, c\.title/)
  assert.match(detail, /className: 'wb-criteria-body'/)
})

test('drops follow the moves the host allows for the work item', () => {
  const { dropTargets, dropCommand } = lists
  const draft = { id: 'GB-1', source: 'draft', phase: 'todo', mark: 'draft' }
  assert.deepEqual([...dropTargets(draft)].sort(), ['attention', 'doing', 'done', 'review'])
  assert.equal(dropTargets({ ...draft, mark: 'archived' }).size, 0)
  assert.deepEqual([...dropTargets({ id: 'GB-2', source: 'task', phase: 'review' })].sort(), ['done', 'todo'])
  assert.deepEqual([...dropTargets({ id: 'GB-3', source: 'run', phase: 'review' })], [])
  assert.deepEqual([...dropTargets({ id: 'GB-4', source: 'chat', phase: 'todo', lifecycleState: 'planned' })], ['doing'])
  assert.deepEqual([...dropTargets({ id: 'GB-5', source: 'chat', phase: 'done', lifecycleState: 'done' })], ['todo'])

  const item = (source, phase, actions) => ({ id: 'GB-9', source, phase, actions })
  assert.deepEqual(dropCommand(item('draft', 'todo', ['edit', 'dispatch', 'archive', 'complete']), 'doing'), { form: 'dispatch' })
  assert.deepEqual(dropCommand(item('draft', 'todo', ['edit', 'dispatch', 'archive', 'complete']), 'done'), { form: 'complete' })
  assert.deepEqual(dropCommand(item('draft', 'todo', ['edit', 'archive']), 'attention'), { status: 'attention' })
  assert.deepEqual(dropCommand(item('draft', 'doing', ['edit', 'archive']), 'todo'), { status: '' })
  assert.deepEqual(dropCommand(item('task', 'review', ['approve', 'reject', 'transfer']), 'done'), { form: 'approve' })
  assert.deepEqual(dropCommand(item('task', 'review', ['approve', 'reject', 'transfer']), 'todo'), { form: 'reject' })
  assert.deepEqual(dropCommand(item('chat', 'done', ['reopen']), 'todo'), { form: 'reopen' })
  assert.deepEqual(dropCommand(item('task', 'attention', ['retry', 'transfer']), 'doing'), { form: 'retry' })
  assert.equal(dropCommand(item('run', 'review', ['approve', 'reject']), 'done'), null, 'team runs are reviewed child by child')
  assert.equal(dropCommand(item('task', 'doing', ['transfer']), 'done'), null)
})

test('the filter bar shows one token per active filter and offers the remaining keys', () => {
  const { filterKeys, filterTokens } = search
  const keys = filterKeys({
    view: { bots: [{ id: 'b1', name: 'Codex' }], rooms: [{ id: 'r1', name: 'Release' }] },
    catalog: {
      assignees: [{ id: 'bot/b1', name: 'Codex', kind: 'bot' }],
      statuses: [{ id: 'qa', name: 'QA', phase: 'review' }],
      labels: [{ name: 'bug', count: 3 }],
      properties: [{ id: 'sev', name: 'Severity', kind: 'select', options: ['Major', 'Minor'] }],
    },
    sections: [{ id: 's1', name: 'Web' }],
  })
  const tokens = filterTokens({ owner: 'b1', room: 'r1', label: 'bug', statusId: 'qa', property: 'sev', propertyValue: 'Major', search: 'x' }, keys)
  assert.deepEqual(tokens.map(token => [token.spec.key, token.text]), [
    ['owner', 'Codex'], ['room', 'Release'], ['statusId', 'QA'], ['label', 'bug'], ['property/sev', 'Major'],
  ])
  assert.equal(keys.find(key => key.key === 'owner').menu, false, 'the executing Bot filter only arrives from links')
  assert.deepEqual(keys.find(key => key.key === 'label').values, [['bug', 'bug', 3]])
  assert.ok(keys.find(key => key.key === 'dueBefore').date)
})

test('labels split scope::value and keep one hue per scope', () => {
  const { labelParts, labelHue } = planning
  assert.deepEqual(labelParts('priority::high'), { scope: 'priority', value: 'high' })
  assert.deepEqual(labelParts('::odd'), { scope: '', value: '::odd' })
  assert.deepEqual(labelParts('plain'), { scope: '', value: 'plain' })
  assert.equal(labelHue('priority::high'), labelHue('priority::low'))
  assert.equal(labelHue('bug'), labelHue('bug'))
  assert.ok(labelHue('bug') >= 0 && labelHue('bug') < 360)
})

test('history entries merge host events and edits in time order', () => {
  const entries = planning.historyEntries({
    events: [{ kind: 'start', at: 2000 }, { kind: 'report', at: '1970-01-01T00:00:04.000Z' }],
    planning: { audit: [{ id: 'a', at: 3000, changes: [{ field: 'priority', before: 0, after: 1 }] }] },
  })
  assert.deepEqual(entries.map(entry => entry.event?.kind ?? entry.audit.id), ['start', 'a', 'report'])
  assert.equal(planning.historyEntries({ events: [], planning: null }).length, 0)
})

test('a Bot activity comment hides the lifecycle event it mirrors', () => {
  const mirrored = planning.mirroredHistory([
    { activity: 'started', body: '', createdAt: 10_000 },
    { activity: 'progress', body: 'Both receipts are now available and checked twice.', createdAt: 20_000 },
    { activity: 'reported', body: 'Evidence: 12 passed', createdAt: 30_000, deleted: true },
    { body: 'A person wrote this', createdAt: 40_000 },
  ])
  assert.equal(mirrored({ at: 10_400, event: { kind: 'start' } }), true)
  assert.equal(mirrored({ at: 90_000, event: { kind: 'start' } }), false, 'a later start is another attempt')
  assert.equal(mirrored({ at: 20_000, event: { kind: 'progress', text: 'Both receipts are now available' } }), true, 'a shortened copy')
  assert.equal(mirrored({ at: 30_000, event: { kind: 'report', text: 'Evidence: 12 passed' } }), false, 'deleted comments do not hide history')
  assert.equal(mirrored({ at: 40_000, event: { kind: 'note', text: 'A person wrote this' } }), false, 'only Bot activity mirrors events')
  assert.equal(mirrored({ at: 1, audit: { id: 'a' } }), false)
})
