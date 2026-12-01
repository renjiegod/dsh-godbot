// Match the JS portion of a commit, so its ledger entry can be added in the same commit.
import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { parseArgs } from 'node:util'

const legacyPaths = [
  'src', 'bin', 'client.js', 'assets', 'computer-host', 'cordis.patch.yml',
  'package.json', 'package-lock.json', 'scripts', 'test',
  ':(exclude)scripts/go-rewrite', ':(exclude)test/fixtures/go-migration',
]

function git(args, cwd, encoding = 'utf8') {
  return execFileSync('git', args, { cwd, encoding, maxBuffer: 32 * 1024 * 1024 })
}

function main() {
  const { values, positionals } = parseArgs({ options: { list: { type: 'boolean' } }, allowPositionals: true })
  if (positionals.length > 1) throw new Error('Usage: check-parity.mjs [--list] [revision]')
  const root = git(['rev-parse', '--show-toplevel']).trim()
  const revision = positionals[0] ?? 'HEAD'
  const head = git(['rev-parse', '--verify', '--end-of-options', revision + '^{commit}'], root).trim()
  const { baseline, changes } = JSON.parse(readFileSync(resolve(root, 'docs/go-rewrite/parity.json'), 'utf8'))
  const frozen = git(['rev-parse', '--verify', 'refs/tags/v0.2.71^{commit}'], root).trim()
  if (baseline.version !== '0.2.71' || frozen !== baseline.commit) throw new Error('Frozen tag and ledger baseline disagree')
  git(['merge-base', '--is-ancestor', frozen, head], root)

  const entries = new Map()
  for (const row of changes) {
    if (!/^[a-f0-9]{64}$/.test(row.delta) || entries.has(row.delta)) throw new Error('Invalid or duplicate delta: ' + row.delta)
    for (const field of ['contract', 'behavior', 'dataFormat', 'goTask']) {
      if (typeof row[field] !== 'string' || !row[field].trim()) throw new Error('Missing ' + field + ' for ' + row.delta)
    }
    entries.set(row.delta, row)
  }

  const commits = git(['rev-list', '--reverse', '--topo-order', frozen + '..' + head], root).trim()
  let reviewed = 0
  const missing = []
  for (const commit of commits ? commits.split('\n') : []) {
    // A normal merge inherits reviewed changes. A combined diff includes paths
    // where the merge result differs from each parent, e.g. a conflict resolution.
    const raw = git(['diff-tree', '--root', '-c', '-r', '--raw', '--no-commit-id', '--no-renames',
      '--no-abbrev', '-z', commit, '--', ...legacyPaths], root, null)
    if (!raw.length) continue
    const delta = createHash('sha256').update(raw).digest('hex')
    const registered = entries.has(delta)
    if (values.list) console.log(JSON.stringify({ commit, delta, registered }))
    if (registered) reviewed++
    else missing.push({ commit, delta })
  }
  if (missing.length && !values.list) {
    for (const { commit, delta } of missing) console.error('Missing JS parity entry:', commit, delta)
    process.exitCode = 1
  }
  if (!values.list) console.log('JS parity since v%s: %d reviewed, %d missing', baseline.version, reviewed, missing.length)
}

try {
  main()
} catch (err) {
  console.error(err.message)
  process.exitCode = 1
}
