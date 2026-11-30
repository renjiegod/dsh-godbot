import { isDeepStrictEqual } from 'node:util'

// The passed cases of the same interrupted strict release suite can be kept, and
// only they: every reused case finished cleanup and loaded the actual candidate in
// a browser. Cases run side by side (scripts/e2e.mjs --jobs) finish in any order,
// so a passed case counts wherever it is in the suite. A case that never finished
// (stopped while it ran, or not started) runs again; a case that failed means the
// interrupted run is not continued at all.
export function completedCases(current, prior, clientSha256) {
  if (current.suite !== 'release' || !current.strict || prior?.checkpointVersion !== 1 || prior.environmentFailure) return []
  if ((prior.result || prior.endedAt) && prior.result !== 'interrupted') return []
  const fields = ['suite', 'strict', 'revision', 'archive', 'previous', 'legacyBaseline', 'relay', 'platform', 'osRelease', 'versions', 'browser', 'retries', 'waived']
  if (!current.archive?.sha256 || !current.previous?.sha256 || !current.relay?.sha256 || !current.browser?.version) return []
  if (fields.some(key => !isDeepStrictEqual(prior[key], current[key]))) return []
  if (!Array.isArray(prior.cases) || !isDeepStrictEqual(prior.cases.map(row => row.id), current.cases.map(row => row.id))) return []

  const unfinished = row => row.attempts?.length
    ? row.attempts.every(item => item.status === 'not-run' || item.status === 'interrupted')
    : row.status === 'not-run'
  const passed = []
  for (const row of prior.cases) {
    if (unfinished(row)) continue
    if (row.status !== 'passed') return []
    const attempts = row.attempts
    if (!Array.isArray(attempts) || attempts.length !== 1 || attempts[0].status !== 'passed' || !attempts[0].endedAt) return []
    if (!row.evidence?.some(event => event.event === 'started' && event.buildId === current.archive.buildId && event.clientSha256 === clientSha256)) return []
    passed.push(row)
  }
  return passed
}
