import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'

const check = fileURLToPath(new URL('./check-parity.mjs', import.meta.url))

test('ledger checks the changed JS across branches, merges and conflict resolution', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'godbot-parity-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  function run(command, args) {
    return spawnSync(command, args, { cwd: dir, encoding: 'utf8' })
  }
  function git(...args) {
    const result = run('git', args)
    assert.equal(result.status, 0, result.stderr)
    return result.stdout.trim()
  }
  function write(name, data) {
    writeFileSync(join(dir, name), data)
  }
  function commit(subject) {
    git('add', '.')
    git('commit', '-qm', subject)
  }
  function audit(...args) {
    return run(process.execPath, [check, ...args])
  }
  function deltas() {
    const output = audit('--list')
    assert.equal(output.status, 0, output.stderr)
    return output.stdout.trim().split('\n').filter(Boolean).map((line) => JSON.parse(line))
  }

  git('init', '-q', '-b', 'main')
  git('config', 'user.name', 'Parity Test')
  git('config', 'user.email', 'test@example.invalid')
  git('config', 'commit.gpgsign', 'false')
  mkdirSync(join(dir, 'docs/go-rewrite'), { recursive: true })
  mkdirSync(join(dir, 'src'))
  write('src/chat.js', 'export const limit = 1\n')
  commit('baseline')
  git('tag', 'v0.2.71')
  const ledger = { baseline: { version: '0.2.71', commit: git('rev-parse', 'HEAD') }, changes: [] }
  const save = () => write('docs/go-rewrite/parity.json', JSON.stringify(ledger))
  save()
  commit('freeze')
  assert.equal(audit().status, 0)

  git('switch', '-qc', 'feature')
  write('src/chat.js', 'export const limit = 2\n')
  commit('feature')
  const feature = deltas()[0]
  assert.equal(audit().status, 1)
  assert.match(audit().stderr, new RegExp(feature.commit))
  function register(delta) {
    ledger.changes.push({ delta, contract: 'unchanged', behavior: 'chat limit', dataFormat: 'unchanged', goTask: 'P2' })
    save()
  }
  register(feature.delta)
  git('add', '.')
  git('commit', '--amend', '--no-edit', '-q')
  assert.equal(deltas()[0].delta, feature.delta)
  assert.equal(audit().status, 0)

  git('switch', '-q', 'main')
  write('src/chat.js', 'export const limit = 3\n')
  commit('parallel change')
  register(deltas()[0].delta)
  git('add', '.')
  git('commit', '--amend', '--no-edit', '-q')
  assert.equal(run('git', ['merge', '--no-ff', 'feature']).status, 1)
  assert.equal(git('rev-parse', 'MERGE_HEAD'), git('rev-parse', 'feature'))
  write('src/chat.js', 'export const limit = 4\n')
  save()
  commit('resolve')
  const missing = deltas().filter((row) => !row.registered)
  assert.equal(missing.length, 1)
  assert.equal(missing[0].commit, git('rev-parse', 'HEAD'))
  assert.equal(audit().status, 1)
  register(missing[0].delta)
  assert.equal(audit().status, 0)

  ledger.changes[0].goTask = ''
  save()
  assert.equal(audit().status, 1)
})
