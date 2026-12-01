#!/usr/bin/env node
// Compares Godbot's frozen public contract (contracts/*.json) with what the JS host
// source serves now, or rewrites the contract from the source with --write.
//
//   node scripts/contracts/check.mjs                 # check; exit 1 on drift
//   node scripts/contracts/check.mjs --app ../godbot-app
//   node scripts/contracts/check.mjs --write --app <dir> --app-ref <commit>
//
// Without --app the App's caller marks are taken as recorded and not verified.
import { execFileSync } from 'node:child_process'
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { parseArgs } from 'node:util'
import { AREAS, extract } from './extract.mjs'

export const BASELINE = { version: '0.2.71', commit: '29dc3dd' }
const APP_CALLERS = new Set(['app', 'app-shared'])

// Removes the App's caller marks, for a check that cannot see the App.
function withoutApp(area, value) {
  const strip = entry => ({ ...entry, callers: entry.callers.filter(caller => !APP_CALLERS.has(caller)) })
  if (area === 'team-channel') return { ...value, endpoints: value.endpoints.map(strip) }
  if (area === 'mobile-api') return { ...value, capabilities: value.capabilities.map(strip) }
  return value
}

const isKeyedList = value => Array.isArray(value) && value.length > 0
  && value.every(item => item && typeof item === 'object' && !Array.isArray(item) && typeof item.name === 'string')

// Readable differences between two JSON values, keyed lists by `name`.
export function diff(expected, actual, path = '') {
  if (JSON.stringify(expected) === JSON.stringify(actual)) return []
  if (isKeyedList(expected) && isKeyedList(actual)) {
    const before = new Map(expected.map(item => [item.name, item]))
    const after = new Map(actual.map(item => [item.name, item]))
    const out = []
    for (const [name, item] of before) {
      if (!after.has(name)) out.push(`- ${path}[${name}] removed`)
      else out.push(...diff(item, after.get(name), `${path}[${name}]`))
    }
    for (const name of after.keys()) if (!before.has(name)) out.push(`+ ${path}[${name}] added: ${JSON.stringify(after.get(name))}`)
    return out
  }
  if (Array.isArray(expected) && Array.isArray(actual) && expected.every(item => typeof item !== 'object') && actual.every(item => typeof item !== 'object')) {
    const out = []
    for (const item of expected) if (!actual.includes(item)) out.push(`- ${path} lost ${JSON.stringify(item)}`)
    for (const item of actual) if (!expected.includes(item)) out.push(`+ ${path} gained ${JSON.stringify(item)}`)
    if (out.length === 0) out.push(`~ ${path} order changed`)
    return out
  }
  if (expected && actual && typeof expected === 'object' && typeof actual === 'object' && !Array.isArray(expected) && !Array.isArray(actual)) {
    const keys = [...new Set([...Object.keys(expected), ...Object.keys(actual)])]
    return keys.flatMap(key => diff(expected[key], actual[key], path ? `${path}.${key}` : key))
  }
  return [`~ ${path}: ${JSON.stringify(expected)} → ${JSON.stringify(actual)}`]
}

export function readContract(dir) {
  return Object.fromEntries(AREAS.map((area) => {
    const file = join(dir, `${area}.json`)
    if (!existsSync(file)) return [area, undefined]
    const { $meta, ...value } = JSON.parse(readFileSync(file, 'utf8'))
    return [area, value]
  }))
}

// Every difference between the recorded contract and the source, by area.
export function check({ root, contracts = join(root, 'contracts'), app }) {
  const actual = extract(root, { app })
  const expected = readContract(contracts)
  const drift = {}
  for (const area of AREAS) {
    if (expected[area] === undefined) { drift[area] = [`missing contracts/${area}.json`]; continue }
    const lines = app ? diff(expected[area], actual[area]) : diff(withoutApp(area, expected[area]), withoutApp(area, actual[area]))
    if (lines.length) drift[area] = lines
  }
  return drift
}

function appRef(app, given) {
  if (given) return given
  try { return execFileSync('git', ['-C', app, 'rev-parse', '--short', 'HEAD'], { encoding: 'utf8' }).trim() } catch { return null }
}

export function write({ root, contracts = join(root, 'contracts'), app, ref }) {
  const actual = extract(root, { app })
  mkdirSync(contracts, { recursive: true })
  const previous = readContract(contracts)
  for (const area of AREAS) {
    let value = actual[area]
    // Without the App, keep the App marks already recorded.
    if (!app && previous[area]) value = mergeAppCallers(area, previous[area], value)
    const meta = {
      baseline: `v${BASELINE.version} (${BASELINE.commit})`,
      generatedBy: 'node scripts/contracts/check.mjs --write',
      ...(app ? { appCallersFrom: `renjiegod/godbot-app@${appRef(app, ref) ?? 'unknown'}` } : {}),
    }
    writeFileSync(join(contracts, `${area}.json`), JSON.stringify({ $meta: meta, ...value }, null, 2) + '\n')
  }
  return actual
}

function mergeAppCallers(area, previous, value) {
  const recorded = new Map((area === 'team-channel' ? previous.endpoints : area === 'mobile-api' ? previous.capabilities : []).map(entry => [entry.name, entry.callers]))
  const merge = entry => ({ ...entry, callers: [...entry.callers, ...(recorded.get(entry.name) ?? []).filter(caller => APP_CALLERS.has(caller))] })
  if (area === 'team-channel') return { ...value, endpoints: value.endpoints.map(merge) }
  if (area === 'mobile-api') return { ...value, capabilities: value.capabilities.map(merge) }
  return value
}

async function main() {
  const { values } = parseArgs({
    options: {
      write: { type: 'boolean' },
      root: { type: 'string' },
      contracts: { type: 'string' },
      app: { type: 'string' },
      'app-ref': { type: 'string' },
    },
  })
  const root = resolve(values.root ?? new URL('../..', import.meta.url).pathname)
  const contracts = values.contracts ? resolve(values.contracts) : join(root, 'contracts')
  const app = values.app ? resolve(values.app) : undefined
  if (values.write) {
    write({ root, contracts, app, ref: values['app-ref'] })
    console.log(`contracts written to ${contracts}`)
    return
  }
  const drift = check({ root, contracts, app })
  if (!app) console.log('note: App caller marks not verified (pass --app <godbot-app checkout>)')
  const areas = Object.keys(drift)
  if (areas.length === 0) {
    console.log(`contracts match the source (${AREAS.length} areas, baseline v${BASELINE.version})`)
    return
  }
  for (const area of areas) {
    console.log(`\n${area}: ${drift[area].length} difference(s)`)
    for (const line of drift[area].slice(0, 60)) console.log(`  ${line}`)
    if (drift[area].length > 60) console.log(`  … ${drift[area].length - 60} more`)
  }
  console.log('\nThe public contract drifted. If the change is intended, record it in the parity ledger and run:')
  console.log('  node scripts/contracts/check.mjs --write --app <godbot-app checkout>')
  process.exitCode = 1
}

if (import.meta.url === `file://${process.argv[1]}`) {
  main().catch((error) => {
    console.error(`contract check failed to run: ${error.message}`)
    process.exitCode = 2
  })
}
