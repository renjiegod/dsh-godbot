// The frozen public contract (contracts/*.json) matches the JS host source, and
// the drift check fails, naming the change, when any public interface moves.
import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { cpSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync, mkdirSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { after, describe, test } from 'node:test'
import { check, diff } from '../../scripts/contracts/check.mjs'
import { extract, names } from '../../scripts/contracts/extract.mjs'

const root = new URL('../..', import.meta.url).pathname
const script = join(root, 'scripts/contracts/check.mjs')
const temps = []
after(() => { for (const dir of temps) rmSync(dir, { recursive: true, force: true }) })

// A copy of the sources the extractor reads; the client and test trees are linked,
// since no case edits them.
function sandbox() {
  const dir = mkdtempSync(join(tmpdir(), 'godbot-contracts-'))
  temps.push(dir)
  cpSync(join(root, 'src/host'), join(dir, 'src/host'), { recursive: true })
  cpSync(join(root, 'bin'), join(dir, 'bin'), { recursive: true })
  cpSync(join(root, 'contracts'), join(dir, 'contracts'), { recursive: true })
  cpSync(join(root, 'package.json'), join(dir, 'package.json'))
  symlinkSync(join(root, 'src/client'), join(dir, 'src/client'))
  symlinkSync(join(root, 'src/team'), join(dir, 'src/team'))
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

describe('contract counts at the 0.2.71 baseline', () => {
  const contract = extract(root)
  test('team channel: 212 endpoints, 61 answer on a read-only host', () => {
    const endpoints = contract['team-channel'].endpoints
    assert.equal(endpoints.length, 212)
    assert.equal(endpoints.filter(entry => entry.readOnly).length, 61)
    assert.equal(endpoints.filter(entry => entry.name.startsWith('computer-')).length, 16)
    assert.deepEqual(endpoints.filter(entry => !entry.transports.includes('phone-link')).map(entry => entry.name).sort(),
      ['phone-pair', 'phone-pair-cancel', 'phone-remove', 'phone-set', 'update-restart', 'update-restart-cancel'])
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
