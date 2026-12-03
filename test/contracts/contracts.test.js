// The frozen public contract (contracts/*.json) matches the JS host source, and
// the drift check fails, naming the change, when any public interface moves.
import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { cpSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync, mkdirSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { after, describe, test } from 'node:test'
import { check, diff } from '../../scripts/contracts/check.mjs'
import { extract, names } from '../../scripts/contracts/extract.mjs'

const root = fileURLToPath(new URL('../..', import.meta.url))
const script = join(root, 'scripts/contracts/check.mjs')
const temps = []
after(() => { for (const dir of temps) rmSync(dir, { recursive: true, force: true }) })

// A copy of the sources the extractor reads; the client and test trees are linked,
// since no case edits them.
function sandbox(prefix = 'godbot-contracts-') {
  const dir = mkdtempSync(join(tmpdir(), prefix))
  temps.push(dir)
  cpSync(join(root, 'src/host'), join(dir, 'src/host'), { recursive: true })
  cpSync(join(root, 'src/link'), join(dir, 'src/link'), { recursive: true })
  cpSync(join(root, 'bin'), join(dir, 'bin'), { recursive: true })
  cpSync(join(root, 'contracts'), join(dir, 'contracts'), { recursive: true })
  cpSync(join(root, 'package.json'), join(dir, 'package.json'))
  symlinkSync(join(root, 'src/client'), join(dir, 'src/client'))
  symlinkSync(join(root, 'src/team'), join(dir, 'src/team'))
  symlinkSync(join(root, 'src/shared'), join(dir, 'src/shared'))
  mkdirSync(join(dir, 'test'))
  symlinkSync(join(root, 'test/e2e'), join(dir, 'test/e2e'))
  return dir
}

function edit(dir, file, from, to) {
  const path = join(dir, file)
  const text = readFileSync(path, 'utf8')
  assert.ok(text.includes(from), `${file} no longer contains ${JSON.stringify(from)}`)
  writeFileSync(path, text.replace(from, to))
}

const driftOf = dir => check({ root: dir })
const lines = drift => Object.values(drift).flat().join('\n')

describe('contract counts from the 0.2.71 baseline', () => {
  const contract = extract(root)
  test('team channel: 212 baseline endpoints and browser-only migration controls', () => {
    const endpoints = contract['team-channel'].endpoints
    const migration = endpoints.filter(entry => entry.name.startsWith('migration-'))
    assert.equal(endpoints.length - migration.length, 212)
    assert.deepEqual(migration.map(entry => entry.name), ['migration-preview-start', 'migration-preview-status', 'migration-preview-stop', 'migration-readings'])
    for (const entry of migration) assert.deepEqual(entry.transports, ['web'])
    assert.equal(endpoints.filter(entry => entry.readOnly).length, 61)
    assert.equal(endpoints.filter(entry => entry.name.startsWith('computer-')).length, 16)
    assert.deepEqual(endpoints.filter(entry => !entry.transports.includes('phone-link')).map(entry => entry.name).sort(),
      ['migration-preview-start', 'migration-preview-status', 'migration-preview-stop', 'migration-readings', 'phone-pair', 'phone-pair-cancel', 'phone-remove', 'phone-set', 'update-restart', 'update-restart-cancel'])
  })
  test('typert: 13 godbot methods and godbotTeam call/feed', () => {
    const [godbot, team] = contract.rpc.namespaces
    assert.equal(godbot.methods.length, 13)
    assert.deepEqual(team.methods, ['godbotTeam/call', 'godbotTeam/feed'])
  })
  test('mobile API: version 1, 41 listed capabilities plus rpc where a gateway serves it', () => {
    const mobile = contract['mobile-api']
    assert.equal(mobile.apiVersion, 1)
    assert.equal(mobile.capabilities.length, 41)
    assert.deepEqual(mobile.conditionalCapabilities, ['rpc'])
    assert.equal(mobile.pluginName, 'dsh-godbot')
  })
  test('CLI: exit codes 0–5 and five MCP tools', () => {
    const cli = contract['cli-mcp']
    assert.deepEqual([...new Set(Object.values(cli.exitCodes))].sort(), [0, 1, 2, 3, 4, 5])
    assert.deepEqual(cli.mcp.tools.map(tool => tool.name), ['run', 'run_workflow', 'wait', 'inspect', 'export'])
  })
})

describe('drift check', () => {
  test('the recorded contract matches the source', () => {
    assert.deepEqual(check({ root }), {})
  })

  test('a new endpoint is drift', () => {
    const dir = sandbox()
    edit(dir, 'src/host/team-runtime/core/channel.js', "        case 'repo-stars':", "        case 'brand-new':\n        case 'repo-stars':")
    assert.match(lines(driftOf(dir)), /\+ endpoints\[brand-new\] added/)
  })

  test('a renamed endpoint is drift both ways', () => {
    const dir = sandbox()
    edit(dir, 'src/host/team-runtime/core/governance.js', "'governance.export'", "'governance.dump'")
    edit(dir, 'src/host/team-runtime/core/channel.js', "        case 'room-todo':", "        case 'room-todos':")
    const text = lines(driftOf(dir))
    assert.match(text, /- endpoints\[room-todo\] removed/)
    assert.match(text, /\+ endpoints\[room-todos\] added/)
    assert.match(text, /- dispatch\.actions\[governance\.export\] removed/)
    assert.match(text, /\+ dispatch\.actions\[governance\.dump\] added/)
  })

  test('a read-only list naming a missing endpoint stops the check', () => {
    const dir = sandbox()
    edit(dir, 'src/host/team-runtime/core/channel.js', "        case 'repo-stars':", "        case 'repo-starz':")
    assert.throws(() => driftOf(dir), /READS names endpoints that do not exist: repo-stars/)
  })

  test('an endpoint leaving the read-only list is drift', () => {
    const dir = sandbox()
    edit(dir, 'src/host/team-runtime/core/channel.js', "'earlier', 'chat', ", "'earlier', ")
    assert.match(lines(driftOf(dir)), /endpoints\[chat\]\.readOnly: true → false/)
  })

  test('a dropped capability, notice kind or feed event is drift', () => {
    const dir = sandbox()
    edit(dir, 'src/host/team-runtime/core/mobile.js', "  'work-board-lifecycle-v1',\n", '')
    edit(dir, 'src/host/team-runtime/core/mobile.js', "'view', 'approval']", "'view']")
    edit(dir, 'src/host/work-board.js', "publishFeed?.('work-board', {})", "publishFeed?.('board-changed', {})")
    const drift = driftOf(dir)
    assert.match(drift['mobile-api'].join('\n'), /capabilities\[work-board-lifecycle-v1\] removed/)
    assert.match(drift['mobile-api'].join('\n'), /noticeKinds lost "approval"/)
    assert.match(drift['feed-events'].join('\n'), /events\[work-board\] removed/)
    assert.match(drift['feed-events'].join('\n'), /events\[board-changed\] added/)
  })

  test('a changed CLI exit code or MCP tool is drift', () => {
    const dir = sandbox()
    edit(dir, 'bin/godbot.mjs', 'needs_input: 3', 'needs_input: 6')
    edit(dir, 'bin/godbot.mjs', "required: ['runId'],\n  },\n  inspect", "required: ['runId', 'timeout'],\n  },\n  inspect")
    const text = driftOf(dir)['cli-mcp'].join('\n')
    assert.match(text, /exitCodes\.needs_input: 3 → 6/)
    assert.match(text, /mcp\.tools\[wait\]\.required gained "timeout"/)
  })

  test('a changed webhook signature is drift', () => {
    const dir = sandbox()
    edit(dir, 'src/host/automation-api.js', ".update(id).update('\\n').update(raw)", '.update(raw)')
    assert.match(driftOf(dir)['automation-http'].join('\n'), /runs\.fingerprint/)
  })

  test('a new typert method or a moved update source is drift', () => {
    const dir = sandbox()
    edit(dir, 'src/host/dsh-remote.js', '    async terminalClose(request) {', '    async terminalKill(request) {\n      return request\n    }\n    async terminalClose(request) {')
    edit(dir, 'src/host/dsh-remote.js', "'terminalClose', 'dispatch']", "'terminalClose', 'terminalKill', 'dispatch']")
    edit(dir, 'src/host/team-runtime/core/update-release.js', "'https://api.github.com'", "'https://mirror.example'")
    const drift = driftOf(dir)
    assert.match(drift.rpc.join('\n'), /namespaces\[godbot\]\.methods gained "terminalKill"/)
    assert.match(drift['update-source'].join('\n'), /githubApi/)
  })

  test('the command exits 1 on drift and 2 when the source cannot be read', () => {
    const dir = sandbox()
    assert.equal(spawnSync(process.execPath, [script, '--root', dir]).status, 0)
    edit(dir, 'src/host/team-runtime/core/channel.js', "        case 'repo-stars':", "        case 'brand-new':\n        case 'repo-stars':")
    const drifted = spawnSync(process.execPath, [script, '--root', dir], { encoding: 'utf8' })
    assert.equal(drifted.status, 1)
    assert.match(drifted.stdout, /team-channel: 1 difference/)
    rmSync(join(dir, 'src/host/team-runtime/core/feed.js'))
    const broken = spawnSync(process.execPath, [script, '--root', dir], { encoding: 'utf8' })
    assert.equal(broken.status, 2)
    assert.match(broken.stderr, /contract source missing: src\/host\/team-runtime\/core\/feed\.js/)
  })
})

describe('drift check: wire names, exit codes, dispatch routes, typert registry', () => {
  test('a renamed link RPC method is drift in the link and mobile contracts', () => {
    const dir = sandbox()
    edit(dir, 'src/link/push.ts', "PUSH_KEY_METHOD = 'push.key'", "PUSH_KEY_METHOD = 'push.token'")
    const drift = driftOf(dir)
    assert.match(drift.link.join('\n'), /constants\.PUSH_KEY_METHOD: "push\.key" → "push\.token"/)
    assert.match(drift['mobile-api'].join('\n'), /linkRpcMethods lost "push\.key"/)
    assert.match(drift['mobile-api'].join('\n'), /linkRpcMethods gained "push\.token"/)
  })

  test('a link limit, frame type or encoding change is drift', () => {
    const dir = sandbox()
    edit(dir, 'src/link/frames.ts', 'SECURE_FRAGMENT_CHUNK_BYTES = 48 * 1024', 'SECURE_FRAGMENT_CHUNK_BYTES = 32 * 1024')
    edit(dir, 'src/link/frames.ts', "  'push.result',", "  'push.result',\n  'push.revoke',")
    const text = driftOf(dir).link.join('\n')
    assert.match(text, /constants\.SECURE_FRAGMENT_CHUNK_BYTES: 49152 → 32768/)
    assert.match(text, /constants\.controlFrameTypes gained "push\.revoke"/)
    assert.match(text, /fingerprints\.src\/link\/frames\.ts/)
  })

  test('the request-error exit status is read from the running CLI', () => {
    const dir = sandbox()
    edit(dir, 'bin/godbot.mjs', '  process.exitCode = 2', '  process.exitCode = 5')
    const text = driftOf(dir)['cli-mcp'].join('\n')
    assert.match(text, /exitCodes\.requestError: 2 → 5/)
    assert.match(text, /exitCodes\.unknownCommand: 2 → 5/)
    assert.match(text, /exitAssignments lost 2/)
  })

  test('a wait outcome mapped to another status is drift', () => {
    const dir = sandbox()
    edit(dir, 'bin/godbot.mjs', 'timeout: 4,', 'timeout: 0,')
    assert.match(driftOf(dir)['cli-mcp'].join('\n'), /exitCodes\.timeout: 4 → 0/)
  })

  test('new workflow and task actions are drift, removed ones too', () => {
    const dir = sandbox()
    edit(dir, 'src/host/service.js', "action === 'workflow.save' || action === 'workflow.run'", "action === 'workflow.save' || action === 'workflow.run' || action === 'workflow.delete'")
    edit(dir, 'src/host/bot-task-workspace.js', "      case 'workflow.run':", "      case 'workflow.delete': return null\n      case 'task.archive': return null\n      case 'workflow.run':")
    edit(dir, 'src/host/bot-task-workspace.js', "      case 'task.fail': return team.fail(req)\n", '')
    const text = driftOf(dir).rpc.join('\n')
    assert.match(text, /\+ dispatch\.actions\[workflow\.delete\] added/)
    assert.match(text, /\+ dispatch\.actions\[task\.archive\] added/)
    assert.match(text, /- dispatch\.actions\[task\.fail\] removed/)
    assert.match(text, /dispatch\.exactRoutes gained "workflow\.delete"/)
  })

  test('strings that are not branched on, or not routed, are not actions', () => {
    const dir = sandbox()
    edit(dir, 'src/host/bot-task-workspace.js', "      case 'workflow.run':", "      case 'workflow.run':\n        void { label: 'task.unrelated', next: { action: 'task.payload' } }")
    // Branched on, but no dispatcher route reaches it.
    edit(dir, 'src/host/team-runtime/core/governance.js', "if (req.action === 'governance.view')", "if (req.action === 'unrouted.thing') return null\n    if (req.action === 'governance.view')")
    assert.deepEqual(driftOf(dir), {})
  })

  test('only registered typert methods are the contract', () => {
    const dir = sandbox()
    edit(dir, 'src/host/team-runtime/core/remote.js', '    feed(signal) {', '    extra() {\n      return null\n    }\n\n    feed(signal) {')
    let text = driftOf(dir).rpc.join('\n')
    assert.match(text, /namespaces\[godbotTeam\]\.unregistered gained "extra"/)
    assert.doesNotMatch(text, /methods gained/)
    edit(dir, 'src/host/team-runtime/core/remote.js', "    ...decorate(TeamRemote, 'feed',", "    ...decorate(TeamRemote, 'extra', Remote),\n    ...decorate(TeamRemote, 'feed',")
    text = driftOf(dir).rpc.join('\n')
    assert.match(text, /namespaces\[godbotTeam\]\.methods gained "godbotTeam\/extra"/)
    edit(dir, 'src/host/team-runtime/core/remote.js', '    extra() {\n      return null\n    }\n', '')
    assert.throws(() => driftOf(dir), /TeamRemote registers methods it does not define: extra/)
  })

  test('the command works from a path with spaces and refuses a missing root', () => {
    const dir = sandbox('godbot contracts ü ')
    cpSync(join(root, 'scripts/contracts'), join(dir, 'scripts/contracts'), { recursive: true })
    symlinkSync(join(root, 'node_modules'), join(dir, 'node_modules'))
    const copied = join(dir, 'scripts/contracts/check.mjs')
    const clean = spawnSync(process.execPath, [copied], { encoding: 'utf8' })
    assert.equal(clean.status, 0, clean.stderr)
    assert.match(clean.stdout, /contracts match the source/)
    edit(dir, 'src/host/team-runtime/core/channel.js', "        case 'repo-stars':", "        case 'brand-new':\n        case 'repo-stars':")
    const drifted = spawnSync(process.execPath, [copied], { encoding: 'utf8' })
    assert.equal(drifted.status, 1)
    assert.match(drifted.stdout, /endpoints\[brand-new\] added/)
    const missing = spawnSync(process.execPath, [copied, '--root', join(dir, 'no such checkout')], { encoding: 'utf8' })
    assert.equal(missing.status, 2)
    assert.match(missing.stderr, /not a Godbot checkout/)
    const noValue = spawnSync(process.execPath, [copied, '--root'], { encoding: 'utf8' })
    assert.equal(noValue.status, 2)
  })
})

describe('caller scan', () => {
  test('counts a name passed to a call, not one merely quoted', () => {
    assert.equal(names("await call('state', {})", 'state'), true)
    assert.equal(names("void callBot<{ ref?: string }>(client, 'avatar', { botId })", 'avatar'), true)
    assert.equal(names("await call(op === 'create' ? 'automation-create' : 'automation-change', body)", 'automation-change'), true)
    assert.equal(names("const endpoint = existing === undefined ? 'memory-add' : 'memory-edit'", 'memory-edit'), true)
    assert.equal(names("useBoardRead({ call, endpoint: 'board-runs', id })", 'board-runs'), true)
    assert.equal(names("actions.openSettings('schedules')", 'schedules'), false)
    assert.equal(names("if (block?.type === 'image')", 'image'), false)
    assert.equal(names("const KINDS = new Set(['checkbox', 'image'])", 'image'), false)
  })

  test('diff names keyed list entries', () => {
    assert.deepEqual(diff([{ name: 'a', x: 1 }], [{ name: 'a', x: 2 }, { name: 'b' }], 'list'),
      ['~ list[a].x: 1 → 2', '+ list[b] added: {"name":"b"}'])
  })
})
