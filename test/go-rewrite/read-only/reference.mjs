// The read-only reference file: normalizing a capture, comparing two of them, and
// the coverage of the 61 endpoints a read-only Host answers.
import { readdirSync, readFileSync } from 'node:fs'
import { homedir } from 'node:os'
import { join } from 'node:path'
import { gunzipSync } from 'node:zlib'
import { createNormalizer } from '../../e2e/golden.mjs'

export const SCHEMA = 1

// Values that differ between two correct runs, by sample: replaced with a marker that
// keeps their type. Everything else in a sample must match exactly after the shared
// golden normalization (generated IDs, ports, paths, clocks, secrets, revisions).
export const VOLATILE = {
  // Measured from the fixture model's stream timing.
  'thinking.measured': { 'response.body.value.ms': value => (Number.isInteger(value) && value > 0 ? '<duration-ms>' : value) },
  // How long each member took to answer.
  'group-rows-many.ranges': { 'response.body.value.*.rows.*.duration': value => (Number.isInteger(value) && value >= 0 ? '<duration-ms>' : value) },
  // `<device>:<inode>:<size>:<mtimeMs>` of the presented file: only its size is stable.
  'file-download.presented-chunk': { 'response.body.value.version': value => (typeof value === 'string' && /^\d+:\d+:\d+:/u.test(value) ? `<device>:<inode>:${value.split(':')[2]}:<mtime>` : value) },
}

// Applies `mark` at `path`; a `*` segment stands for every index or key there.
function markAt(node, keys, mark) {
  if (node === null || typeof node !== 'object' || keys.length === 0) return
  const [key, ...rest] = keys
  const children = key === '*' ? Object.keys(node) : Object.hasOwn(node, key) ? [key] : []
  for (const child of children) {
    if (rest.length === 0) node[child] = mark(node[child])
    else markAt(node[child], rest, mark)
  }
}

/** A capture (scenario.mjs) as the reference file stores it. */
export function normalizeCapture(capture, { candidate, dsh, browser }) {
  const normalizer = createNormalizer()
  normalizer.path(capture.paths.scratch, '<scratch>')
  capture.paths.roots.forEach((root, index) => normalizer.path(root, '<host-' + (index + 1) + '>'))
  normalizer.path(homedir(), '<home>')
  // Entries carry their host, which the normalizer uses to rank revisions per host.
  const rows = [
    ...capture.samples,
    { host: 0, receipts: capture.receipts },
  ]
  const normalized = normalizer.entries(rows)
  const receipts = normalized.pop().receipts
  const samples = normalized.map((sample) => {
    for (const [path, mark] of Object.entries(VOLATILE[sample.id] ?? {})) markAt(sample, path.split('.'), mark)
    return sample
  })
  return {
    schema: SCHEMA,
    baseline: { version: candidate.version, buildId: candidate.buildId, archiveSha256: candidate.sha256, dsh, browser },
    route: 'POST /api/godbot/team',
    hosts: capture.hosts,
    samples,
    receipts,
  }
}

const typeOf = value => (value === null ? 'null' : Array.isArray(value) ? 'array' : typeof value)

function deepDiff(expected, actual, path, out) {
  if (JSON.stringify(expected) === JSON.stringify(actual)) return
  if (typeOf(expected) !== typeOf(actual)) {
    out.push({ path, expected: typeOf(expected), actual: typeOf(actual), change: 'type' })
    return
  }
  if (Array.isArray(expected)) {
    if (expected.length !== actual.length) out.push({ path, change: 'length', expected: expected.length, actual: actual.length })
    for (let i = 0; i < Math.min(expected.length, actual.length); i++) deepDiff(expected[i], actual[i], `${path}[${i}]`, out)
    return
  }
  if (typeOf(expected) === 'object') {
    for (const key of new Set([...Object.keys(expected), ...Object.keys(actual)])) {
      if (!Object.hasOwn(actual, key)) out.push({ path: `${path}.${key}`, change: 'missing' })
      else if (!Object.hasOwn(expected, key)) out.push({ path: `${path}.${key}`, change: 'added', actual: actual[key] })
      else deepDiff(expected[key], actual[key], `${path}.${key}`, out)
    }
    return
  }
  out.push({ path, change: 'value', expected, actual })
}

/**
 * Every difference between a reference and a new normalized capture: samples missing
 * or new, and within a sample its endpoint, request, HTTP status and body; then the
 * outbound receipts. The archive must be the same one.
 */
export function compareReference(expected, actual) {
  const differences = []
  for (const field of ['version', 'buildId', 'archiveSha256']) {
    if (expected.baseline?.[field] !== actual.baseline?.[field]) differences.push({ section: 'baseline', path: field, change: 'value', expected: expected.baseline?.[field], actual: actual.baseline?.[field] })
  }
  const byId = list => new Map(list.map(sample => [sample.id, sample]))
  const before = byId(expected.samples)
  const after = byId(actual.samples)
  for (const [id, sample] of before) {
    if (!after.has(id)) { differences.push({ section: 'samples', id, change: 'missing' }); continue }
    const out = []
    for (const field of ['endpoint', 'kind', 'host', 'request', 'response']) deepDiff(sample[field], after.get(id)[field], field, out)
    for (const difference of out) differences.push({ section: 'samples', id, ...difference })
  }
  for (const id of after.keys()) if (!before.has(id)) differences.push({ section: 'samples', id, change: 'added' })
  const out = []
  deepDiff(expected.receipts, actual.receipts, 'receipts', out)
  for (const difference of out) differences.push({ section: 'receipts', ...difference })
  return differences
}

/** Which release golden cases call each endpoint, from contracts/golden/<dir>. */
export function releaseCalls(goldenDir) {
  const calls = new Map()
  for (const file of readdirSync(goldenDir).filter(name => name.endsWith('.json.gz')).sort()) {
    const tape = JSON.parse(gunzipSync(readFileSync(join(goldenDir, file))).toString())
    for (const row of tape.entries) {
      // The Web route ({ endpoint }), the typert call ({ payload: { args: { endpoint } } })
      // and the phone link's `bot` RPC ({ method: 'bot', args: { endpoint } }).
      const body = row.request?.body
      const endpoint = body?.endpoint ?? body?.payload?.args?.endpoint ?? (row.request?.method === 'bot' ? row.request?.args?.endpoint : undefined)
      if (typeof endpoint !== 'string' || row.response === undefined) continue
      if (!calls.has(endpoint)) calls.set(endpoint, new Set())
      calls.get(endpoint).add(tape.scenario)
    }
  }
  return calls
}

/**
 * The 61 read-only endpoints and where G1 finds a JS answer for each: release golden
 * cases and reference samples. `missing` lists any endpoint with neither.
 */
export function readOnlyCoverage({ teamChannel, goldenDir, reference }) {
  const readOnly = teamChannel.endpoints.filter(entry => entry.readOnly).map(entry => entry.name).sort()
  const release = releaseCalls(goldenDir)
  const endpoints = readOnly.map((name) => {
    const samples = reference.samples.filter(sample => sample.endpoint === name)
    return {
      name,
      release: [...(release.get(name) ?? [])].sort(),
      reference: samples.map(sample => sample.id),
      kinds: [...new Set(samples.map(sample => sample.kind))].sort(),
    }
  })
  return {
    readOnlyCount: readOnly.length,
    inRelease: endpoints.filter(entry => entry.release.length > 0).length,
    inReference: endpoints.filter(entry => entry.reference.length > 0).length,
    missing: endpoints.filter(entry => entry.release.length === 0 && entry.reference.length === 0).map(entry => entry.name),
    endpoints,
  }
}
