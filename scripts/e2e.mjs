import { execFileSync } from 'node:child_process'
import { generateKeyPairSync } from 'node:crypto'
import { existsSync } from 'node:fs'
import { mkdir, mkdtemp, readFile, realpath, rm } from 'node:fs/promises'
import { release as osRelease, tmpdir } from 'node:os'
import { join, relative, resolve } from 'node:path'
import { parseArgs } from 'node:util'
import { verifyHostManifest } from './go-rewrite/host-artifact.mjs'
import { buildArchive, inspectArchive, repository, saveEvidence, sha256 } from '../test/e2e/artifacts.mjs'
import { createHost, EnvironmentError, installedVersions, openBrowser, redact } from '../test/e2e/host.mjs'
import { all, androidCases, connectorCases, live, release, longestFirst, needsRelay, routineFiles, sideBySide, suites } from '../test/e2e/suites.mjs'
import { buildGoHost, goHostDriver } from '../test/e2e/go-host.mjs'
import { migrateFixtureHost } from '../test/e2e/go-migration-host.mjs'
import { goCases as g2Cases, goSuite, goP41Cases, goP42Cases } from '../test/e2e/go-g2.mjs'
import { g3Cases, g3Suite } from '../test/e2e/go-g3.mjs'
import { p45Cases } from '../test/e2e/go-p45.mjs'
import { p44Cases, p44Suite } from '../test/e2e/go-p4-4.mjs'
import { goP43Cases, goP43Suite } from '../test/e2e/go-p43.mjs'
import { webCases, webSuite } from '../test/e2e/go-web.mjs'
import { p46Cases, p46Suite } from '../test/e2e/go-p46.mjs'

import { compareGolden, compareModelRequests } from '../test/e2e/compare-golden.mjs'
import { assertTrace, createTrace, readGolden, writeGolden } from '../test/e2e/golden.mjs'
import { completedCases } from '../test/e2e/release-checkpoint.mjs'
import { bundledComputerBlocker, bundledComputerHostOptions, prepareBundledComputerFixture } from '../test/e2e/bundled-computer-host.mjs'

const goSuites = { g2: goSuite, g3: g3Suite, 'p4-1': Object.keys(goP41Cases), 'p4-2': Object.keys(goP42Cases), 'p4-3': goP43Suite, 'p4-4': p44Suite, 'p4-5': Object.keys(p45Cases), 'p4-6': p46Suite, web: webSuite }
const usage = 'node scripts/e2e.mjs [--host js|go] [--case E0|--suite release|all|live-connectors|live-routines|g2|g3|p4-1|p4-2|p4-3|p4-4|p4-5|p4-6|web] [--artifact <tgz>] [--previous <tgz>] [--report-dir <output>] [--resume-from <interrupted release report>]\n' +
  '  [--strict [--allow-skip <case> ... --waiver-reason <text>]] [--retries <0-3>] [--jobs <1-8>] [--record-golden <dir> | --replay-golden <dir> | --capture-trace]\n\n' +
  '--strict      a skipped case fails the run unless --allow-skip names it (a release verdict needs --strict)\n' +
  '--retries n   run a failed case again on the same archive, up to n more times; every attempt stays in the report\n' +
  '--jobs n      run up to n cases side by side, each in its own Host (release and all suites only; the release\n' +
  '              suite runs 4 unless --jobs or GODBOT_E2E_JOBS says otherwise, every other run one at a time)\n' +
  '--record-golden dir  save normalized traces from fresh release cases to dir\n' +
  '--replay-golden dir  rerun fresh release cases and compare observations against dir\n' +
  '--capture-trace      save normalized per-case observations in the new report directory\n' +
  '--host go     run the cases on the Go host (godbot serve --writable, test/e2e/go-host.mjs) built from this\n' +
  '              checkout: the G2 suite (test/e2e/go-g2.mjs) runs each frozen case whole or its G2 part, and\n' +
  '              --replay-golden compares the model requests against the JS traces; --suite g3 runs the G3\n' +
  '              cases (test/e2e/go-g3.mjs), Bots on the fake local agent CLIs, from their frozen files; --suite\n' +
  '              p4-4 runs the scheduling and automation cases (test/e2e/go-p4-4.mjs) from their frozen files; --suite\n' +
  '              p4-6 runs the usage, sharing and diagnostics cases (test/e2e/go-p46.mjs); --suite\n' +
  '              web runs the Web shell and chat surface cases (test/e2e/go-web.mjs)\n' +
  '--artifact candidate.json --go-publisher-key FILE   on --host go, attest and run the signed host archive for this platform\n' +
  '--go-macos-companion DIR   run the bundled Computer Host case with the matching formal macOS companion release on an isolated Mac login\n' +
  '--go-frozen   with --host go, run the unchanged frozen files of the G2 parts, to show where each stops'

const { values } = parseArgs({ options: {
  case: { type: 'string' }, suite: { type: 'string' }, artifact: { type: 'string' }, 'go-publisher-key': { type: 'string' }, 'go-macos-companion': { type: 'string' },
  previous: { type: 'string' }, 'resume-from': { type: 'string' }, 'report-dir': { type: 'string' }, help: { type: 'boolean', short: 'h' },
  strict: { type: 'boolean' }, retries: { type: 'string' }, 'allow-skip': { type: 'string', multiple: true }, 'waiver-reason': { type: 'string' },
  jobs: { type: 'string' }, 'record-golden': { type: 'string' }, 'replay-golden': { type: 'string' }, 'capture-trace': { type: 'boolean' }, host: { type: 'string' }, 'go-frozen': { type: 'boolean' },
} })
// The G2 suite runs its cases' G2 parts; any other run, or a single case, runs a
// registered case's frozen file. The strict Go release suite uses the complete
// release roster, including entries whose Go equivalent is still pending.
const goUpdateCase = { UPDATE: { file: 'go/UPDATE.mjs', frozen: 'cases/UPDATE.mjs', scope: 'go-update' } }
const goMigrationCases = Object.fromEntries(['E12', 'UPGRADE-PREVIOUS'].map(id => {
  const file = 'cases/' + id + '.mjs'
  return [id, { file, frozen: file, scope: 'go-migration' }]
}))
const bundledComputerId = 'BUNDLED-COMPUTER-HOST'
const bundledComputerCaseFile = 'cases/' + bundledComputerId + '.mjs'
const goComputerCase = {
  [bundledComputerId]: { file: bundledComputerCaseFile, frozen: bundledComputerCaseFile, scope: 'full' },
  'REMOTE-COMPUTERS': { file: 'cases/REMOTE-COMPUTERS.mjs', frozen: 'cases/REMOTE-COMPUTERS.mjs', scope: 'full' },
  'CONTAINER-DESKTOP-STOP': { file: 'go/CONTAINER-DESKTOP-STOP.mjs', scope: 'go-container-desktop' },
}
const phoneCases = Object.fromEntries(['PHONE', 'PHONE-PAGES'].map(id => {
  const file = 'cases/' + id + '.mjs'
  return [id, { file, frozen: file, scope: 'full' }]
}))
const goAndroid = values.host === 'go' && values.suite === 'android'
const androidGoCases = Object.fromEntries(androidCases.map(id => {
  const file = 'cases/' + id + '.mjs'
  return [id, { file, frozen: file, scope: 'full' }]
}))
const goCases = values.suite === 'g2' ? g2Cases : { ...g2Cases, ...goP41Cases, ...goP42Cases, ...g3Cases, ...goP43Cases, ...p45Cases, ...p44Cases, ...p46Cases, ...webCases, ...phoneCases, ...androidGoCases, ...goMigrationCases, ...goUpdateCase, ...goComputerCase }
const goRelease = values.host === 'go' && values.suite === 'release'
if (goRelease) {
  for (const id of release) {
    const entry = goCases[id]
    const file = entry?.scope === 'go-update' ? entry.file : entry?.frozen ?? 'cases/' + id + '.mjs'
    const reason = !entry && 'The frozen scenario has no Go host registration'
    goCases[id] = { ...entry, file, frozen: entry?.frozen ?? file, scope: 'full', ...(reason ? { reason } : {}) }
  }
}
if (values.help) {
  console.log(usage)
} else {
  if (values.case && values.suite) throw new Error('Select a case or a suite')
  const goHost = (values.host ?? 'js') === 'go'
  if (!['js', 'go'].includes(values.host ?? 'js')) throw new Error('--host is js or go')
  const goArtifact = goHost && values.artifact
  if (Boolean(goArtifact) !== Boolean(values['go-publisher-key'])) {
    throw new Error('--host go --artifact candidate.json needs --go-publisher-key FILE')
  }
  if (goHost) {
    if (values['resume-from'] || values['record-golden']) {
      throw new Error('--resume-from and --record-golden apply only to JS host suites')
    }
    if ((values.case && !Object.hasOwn(goCases, values.case)) || (values.suite && !goRelease && !goAndroid && !Object.hasOwn(goSuites, values.suite))) {
      throw new Error('--host go runs the Go host cases (' + Object.keys(goSuites).join(', ') + '): ' + Object.keys(goCases).join(', '))
    }
  } else if (Object.hasOwn(goSuites, values.suite ?? '') || values['go-frozen']) throw new Error('--suite ' + Object.keys(goSuites).join(', ') + ' and --go-frozen run on --host go')
  // E12 upgrades from the 0.1.0 build committed at this revision (the two-roster
  // cutover); clones without that commit, such as the public history, skip it.
  // UPGRADE-PREVIOUS upgrades from --previous: the release tool passes the newest
  // published archive.
  const upgradeBaseline = '71e8cac'
  const hasRevision = revision => {
    try {
      execFileSync('git', ['cat-file', '-e', revision + '^{commit}'], { cwd: repository, stdio: 'ignore' })
      return true
    } catch {
      return false
    }
  }
  if (!goHost && ((values.case && ![...all, ...live, ...androidCases].includes(values.case)) || (values.suite && !Object.hasOwn(suites, values.suite)))) throw new Error('Unknown case or suite')
  const cases = values.case ? [values.case] : goAndroid ? androidCases : goHost && !goRelease ? goSuites[values.suite ?? 'g2'] : suites[values.suite ?? 'release']
  const goBundledComputer = goHost && cases.includes(bundledComputerId)
  const companionDirectory = values['go-macos-companion']
  if (companionDirectory !== undefined && (!goBundledComputer || !goArtifact || !companionDirectory.trim())) {
    throw new Error('--go-macos-companion needs a Go host candidate archive and a run that includes BUNDLED-COMPUTER-HOST')
  }
  const companionBlocker = goBundledComputer && bundledComputerBlocker({ platform: process.platform, arch: process.arch,
    uid: process.getuid?.(), releaseDirectory: companionDirectory, hostManifest: goArtifact })
  const retries = values.retries === undefined ? 0 : Number(values.retries)
  if (!Number.isInteger(retries) || retries < 0 || retries > 3) throw new Error('--retries takes a whole number from 0 to 3')
  const suite = values.case ? null : values.suite ?? (goHost ? 'g2' : 'release')
  // Side by side only where every case is its own Host; GODBOT_E2E_JOBS changes the
  // release suite's default (1 runs it one case at a time again).
  const parallel = suite !== null && (sideBySide.has(suite) || Object.hasOwn(goSuites, suite))
  const jobsText = values.jobs ?? (suite === 'release' ? process.env.GODBOT_E2E_JOBS || undefined : undefined)
  const jobs = jobsText === undefined ? (suite === 'release' ? 4 : 1) : Number(jobsText)
  if (!Number.isInteger(jobs) || jobs < 1 || jobs > 8) throw new Error('--jobs takes a whole number from 1 to 8')
  if (jobs > 1 && !parallel) throw new Error('--jobs: only the release and all suites run cases side by side; live cases share real accounts and devices')
  const allowSkip = [...new Set(values['allow-skip'] ?? [])]
  const waiverReason = values['waiver-reason']?.trim() ?? ''
  if (allowSkip.length && !values.strict) throw new Error('--allow-skip only applies with --strict')
  if (allowSkip.length && !waiverReason) throw new Error('--allow-skip needs --waiver-reason saying why the case may be skipped')
  for (const id of allowSkip) if (!cases.includes(id)) throw new Error('--allow-skip names a case this run does not include: ' + id)
  const reportDir = values['report-dir'] ? resolve(values['report-dir']) : await mkdtemp(join(tmpdir(), 'godbot-e2e-report-'))
  const recordGoldenDir = values['record-golden'] && resolve(values['record-golden'])
  const replayGoldenDir = values['replay-golden'] && resolve(values['replay-golden'])
  const traceOnly = values['capture-trace'] === true
  if ([recordGoldenDir, replayGoldenDir, traceOnly].filter(Boolean).length > 1) throw new Error('Select one trace mode')
  const tracing = Boolean(recordGoldenDir || replayGoldenDir || traceOnly)
  if (tracing) {
    if (cases.some(id => !release.includes(id) && !(goHost && goCases[id])) || values['resume-from']) {
      throw new Error('Golden capture needs fresh release cases')
    }
    if (existsSync(join(reportDir, 'report.json'))) throw new Error('Use a new report directory to preserve the earlier evidence')
  }
  if (recordGoldenDir) {
    await mkdir(recordGoldenDir, { recursive: true, mode: 0o700 })
    for (const id of cases) {
      if (existsSync(join(recordGoldenDir, id + '.json.gz'))) throw new Error('Golden trace already exists for ' + id)
    }
  }
  await mkdir(reportDir, { recursive: true, mode: 0o700 })
  const strictRelease = suite === 'release' && values.strict === true
  const sourceReport = values['resume-from'] && resolve(values['resume-from'])
  if (sourceReport && (!strictRelease || !values.artifact || !values.previous || !values['report-dir'])) {
    throw new Error('--resume-from needs a strict release suite, an archive, a previous archive and a new report directory')
  }
  if (sourceReport && existsSync(join(reportDir, 'report.json'))) throw new Error('Use a new report directory to preserve the earlier evidence')
  const expected = replayGoldenDir ? new Map(await Promise.all(cases.filter(id => !goHost || (!goCases[id].reason && !(id === bundledComputerId && companionBlocker)))
    .map(async id => [id, await readGolden(replayGoldenDir, id)]))) : null
  const temp = await mkdtemp(join(tmpdir(), 'godbot-e2e-'))
  // LaunchAgent labels and long socket paths are hashed from the canonical directory in Go.
  const scratch = goBundledComputer && !companionBlocker ? await realpath(temp) : temp
  const report = { startedAt: new Date().toISOString(), revision: execFileSync('git', ['rev-parse', 'HEAD'], { cwd: repository, encoding: 'utf8' }).trim(),
    platform: process.platform + '-' + process.arch, versions: installedVersions(), host: goHost ? 'go' : 'js', cases: cases.map(id => ({ id, status: 'not-run', evidence: [],
      ...(goHost ? { scope: values['go-frozen'] ? 'frozen-probe' : goCases[id].scope, frozen: goCases[id].frozen, ...(goCases[id].rest?.length ? { rest: goCases[id].rest } : {}) } : {}) })),
    suite, ...(tracing ? { golden: { mode: expected ? 'replay' : traceOnly ? 'capture' : 'record' } } : {}), ...(strictRelease ? { checkpointVersion: 1, osRelease: osRelease() } : {}), strict: values.strict === true, retries, jobs, waived: allowSkip.map(id => ({ id, reason: waiverReason })),
    level: goHost ? (cases.some(id => androidCases.includes(id)) ? 'packaged Android app / emulator / relay / Go host / fixture models'
      : 'Go host (godbot serve --writable) / browser / fixture models')
      : values.case === 'SANDBOX-SETUP' ? 'packaged DSH Web / browser / disposable Lima guest and provider CLI'
      : androidCases.includes(values.case) ? 'packaged Android app / emulator / relay / packaged DSH Web / fixture agents'
      : cases.some(id => live.includes(id)) ? 'packaged DSH Web / browser / authenticated native CLI / local test application' : 'packaged DSH Web / browser / fixture models' }
  if (process.env.GODBOT_RELAY_BIN) {
    let version = null
    try { version = execFileSync(process.env.GODBOT_RELAY_BIN, ['version'], { encoding: 'utf8', timeout: 10_000 }).trim() } catch { /* reported as unknown */ }
    report.relay = { version }
    if (strictRelease && existsSync(process.env.GODBOT_RELAY_BIN)) report.relay.sha256 = sha256(await readFile(process.env.GODBOT_RELAY_BIN))
  }
  // Cases side by side all report here: one write at a time, each of the report as it
  // stands then, so the file on disk never goes back to an older state.
  let saving = Promise.resolve()
  const save = () => (saving = saving.catch(() => {}).then(() => saveEvidence(reportDir, 'report.json', report)))
  await save()
  let browser
  let interrupted = false
  const interrupt = () => {
    interrupted = true
    process.off('SIGINT', interrupt)
    process.off('SIGTERM', interrupt)
  }
  if (strictRelease) {
    process.on('SIGINT', interrupt)
    process.on('SIGTERM', interrupt)
  }
  try {
    const updatePublisher = goHost && cases.includes('UPDATE') ? generateKeyPairSync('ed25519') : undefined
    const publisherKey = updatePublisher?.publicKey.export({ type: 'spki', format: 'der' }).subarray(-32).toString('base64')
    const buildIdentity = artifact => ({ sha256: artifact.sha256, buildId: artifact.buildId, version: artifact.version,
      clientSha256: artifact.clientSha256, ...(artifact.archiveSha256 ? { archiveSha256: artifact.archiveSha256, manifestSha256: artifact.manifestSha256 } : {}) })
    let candidate, updateFixture, companion, companionFailure
    if (goArtifact) {
      const platform = process.platform + '-' + (process.arch === 'x64' ? 'amd64' : process.arch)
      const trustedPublisher = await readFile(values['go-publisher-key'], 'utf8')
      const destination = await mkdtemp(join(scratch, 'verified-host-'))
      const verified = await verifyHostManifest(resolve(goArtifact), trustedPublisher, { destination, platform })
      if (verified.manifest.commit !== report.revision) throw new Error('Go host candidate commit differs from this test checkout')
      candidate = verified.artifact
      if (goBundledComputer && !companionBlocker) {
        try {
          companion = await prepareBundledComputerFixture({ scratch, releaseDirectory: resolve(companionDirectory),
            hostManifest: resolve(goArtifact), publisherKey: trustedPublisher, artifact: candidate })
          report.goMacosCompanion = companion.proof
        } catch (error) {
          companionFailure = redact(error.message)
        }
      }
      if (updatePublisher) {
        updateFixture = await buildGoHost(scratch, { publisherKey })
        report.goUpdateFixture = { ...buildIdentity(updateFixture), sourceCommit: report.revision, purpose: 'temporary-publisher-update' }
      }
    } else {
      candidate = goHost ? await buildGoHost(scratch, { publisherKey }) : values.artifact ? await inspectArchive(values.artifact) : await buildArchive(scratch)
    }
    if (goHost) report.goBuild = buildIdentity(candidate)
    else report.archive = { sha256: candidate.sha256, buildId: candidate.buildId, version: candidate.version }
    const previous = values.previous ? await inspectArchive(values.previous) : undefined
    const legacy = cases.includes('E12') && hasRevision(upgradeBaseline) ? await buildArchive(scratch, upgradeBaseline) : undefined
    if (previous) report.previous = { sha256: previous.sha256, buildId: previous.buildId, version: previous.version }
    if (legacy) report.legacyBaseline = { revision: upgradeBaseline, sha256: legacy.sha256, buildId: legacy.buildId, version: legacy.version }
    if (!goBundledComputer || companion || cases.length > 1) {
      const launch = await openBrowser()
      browser = launch.browser
      report.browser = { engine: browser.browserType().name(), version: browser.version(), source: launch.source }
      console.log('Browser: ' + report.browser.engine + ' ' + report.browser.version + ' (' + launch.source + ')')
    }

    const reused = new Set()
    if (sourceReport) {
      const prior = JSON.parse(await readFile(sourceReport, 'utf8'))
      const kept = completedCases(report, prior, candidate.clientSha256)
      if (kept.length) {
        report.continuedAt = report.startedAt
        report.startedAt = prior.startedAt
        report.resumedFrom = { report: relative(reportDir, sourceReport), cases: kept.map(row => row.id) }
        for (const row of kept) {
          report.cases[report.cases.findIndex(item => item.id === row.id)] = row
          reused.add(row.id)
        }
      }
      console.log('Continuing with ' + reused.size + ' previously passed release cases and ' + (cases.length - reused.size) + ' to run')
    }
    await save()

    // One run of a scenario. Each attempt gets its own evidence folder: the first
    // keeps the case's name, a retry adds .attempt-<n>, so a failure is never
    // overwritten by the rerun that followed it.
    const attempt = async (row, file, number) => {
      const { id } = row
      const dir = join(reportDir, number === 1 ? id : id + '.attempt-' + number)
      await mkdir(dir, { recursive: true })
      const evidence = []
      const record = { attempt: number, status: 'not-run', startedAt: new Date().toISOString() }
      row.attempts.push(record)
      row.evidence = evidence
      const note = (event, detail) => evidence.push({ event, time: new Date().toISOString(), ...detail })
      const hosts = []
      const trace = tracing ? createTrace(id, scratch) : undefined
      try {
        console.log('Running ' + id + (number > 1 ? ' (attempt ' + number + ')' : ''))
        const check = (await import(file)).default
        if (typeof check !== 'function') throw new Error('Missing case implementation')
        // The case's own files (fixture registries, audit logs, relay credentials) go in
        // a folder of this attempt: a retry starts clean instead of finding the files
        // of the attempt before, and cases side by side never share one. Hosts stay in
        // the suite scratch, where installs are cloned between siblings.
        const own = await mkdtemp(join(scratch, 'case-' + id + '-'))
        const migrating = goHost && Object.hasOwn(goMigrationCases, id)
        const scenarioCandidate = id === 'UPDATE' && updateFixture ? updateFixture : candidate
        if (goArtifact) record.goBuild = { ...buildIdentity(scenarioCandidate),
          source: scenarioCandidate === candidate ? 'signed-archive' : 'temporary-publisher-update' }
        const makeFixtureHost = async (options, driver) => {
          const host = await createHost({ scratch, browser, reportDir: dir, note, trace: trace?.host() }, options, driver)
          hosts.push(host)
          return host
        }
        const makeHost = (options = {}) => {
          if (goBundledComputer && id === bundledComputerId) options = bundledComputerHostOptions(options, own, companion.directory)
          if (goHost && id === 'E11') options = { ...options, shareListen: true }
          return makeFixtureHost(options, goHost && !migrating ? goHostDriver : undefined)
        }
        const switchHost = migrating ? async source =>
          migrateFixtureHost(source, await makeFixtureHost({}, goHostDriver), scenarioCandidate, note) : undefined
        const previousArtifact = id === 'E12' ? legacy : (goHost && !migrating ? undefined : previous)
        await check({ makeHost, switchHost, candidate: scenarioCandidate, previous: previousArtifact, reportDir: dir, scratch: own, note, scenario: id, updatePublisher, publisherKey })
        if (!evidence.some(item => item.event === 'started' && item.buildId === scenarioCandidate.buildId &&
          item.clientSha256 === scenarioCandidate.clientSha256 && (!scenarioCandidate.archiveSha256 || item.binarySha256 === scenarioCandidate.sha256))) {
          throw new Error('Scenario did not load the candidate Host and browser client')
        }
        record.status = 'passed'
      } catch (error) {
        record.status = interrupted ? 'interrupted' : error instanceof EnvironmentError ? 'environment-failure' : 'failed'
        record.reason = redact(error.stack ?? error)
        console.error(id + ': ' + record.reason)
        for (const [index, host] of hosts.entries()) await host.capture('failure-' + index).catch(() => {})
      } finally {
        for (const host of hosts.reverse()) {
          try { await host.close() } catch (error) { record.status = interrupted ? 'interrupted' : 'environment-failure'; record.cleanupError = redact(error.message) }
        }
        if (trace) {
          try {
            const tape = await trace.finish()
            await writeGolden(dir, 'trace', tape)
            record.golden = { observations: tape.entries.length, file: relative(reportDir, join(dir, 'trace.json.gz')) }
            if (record.status === 'passed') {
              assertTrace(tape, { fresh: true })
              if (recordGoldenDir) await writeGolden(recordGoldenDir, id, tape)
              if (expected) {
                // The Go host answers the same team channel over its own routes: the
                // model requests are what G2 compares (docs/go-rewrite/g2-e2e-map.md §2).
                const modelMode = goHost ? goCases[id].model ?? (goCases[id].scope === 'full' ? 'full' : 'prefix') : undefined
                if (modelMode === 'none') record.golden.compared = 'none: ' + goCases[id].modelReason
                const differences = modelMode === 'none' ? [] : goHost ? compareModelRequests(expected.get(id), tape, { mode: modelMode })
                  : compareGolden(expected.get(id), tape)
                if (goHost) record.golden.model = modelMode
                record.golden.matched = modelMode === 'none' ? null : differences.length === 0
                if (differences.length) {
                  await saveEvidence(dir, 'golden-diff.json', differences)
                  throw new Error('Mismatch in ' + differences.map(diff => diff.section).join(', '))
                }
              }
            }
          } catch (error) {
            if (record.status === 'passed') record.status = 'failed'
            record.goldenError = redact(error.message)
            console.error(id + ' golden: ' + record.goldenError)
          }
        }
        record.endedAt = new Date().toISOString()
        row.status = record.status
        delete row.reason
        delete row.cleanupError
        if (record.reason) row.reason = record.reason
        if (record.cleanupError) row.cleanupError = record.cleanupError
        if (record.goldenError && !row.reason) row.reason = record.goldenError
        // Passed only after an earlier attempt failed: the report says so.
        if (row.attempts.length > 1) row.flaky = row.status === 'passed'
        console.log(id + ' ' + row.status + (number > 1 ? ' (attempt ' + number + ')' : ''))
        await save()
      }
    }

    // A case with all its attempts: they run one after another on the same worker.
    const runCase = async row => {
      const { id } = row
      const scenarioFile = goHost ? (values['go-frozen'] ? goCases[id].frozen : goCases[id].file) : connectorCases.includes(id) ? 'live-connectors.mjs' : (routineFiles[id] ?? 'cases/' + id + '.mjs')
      const file = new URL('../test/e2e/' + scenarioFile, import.meta.url)
      // PHONE needs a godbot-server relay binary (renjiegod/godbot-server, go build ./cmd/godbot-relay).
      const skip = goBundledComputer && id === bundledComputerId && companionBlocker ? { status: 'not-run', reason: companionBlocker }
        : goBundledComputer && id === bundledComputerId && companionFailure !== undefined ? { status: 'environment-failure', reason: 'Could not verify the macOS companion: ' + companionFailure }
        : goHost && goCases[id].reason ? { status: 'not-run', reason: goCases[id].reason }
        : !existsSync(file) ? { status: 'not-run', reason: 'Scenario has no implementation' }
        : id === 'E12' && !legacy ? { status: 'skipped', reason: 'The 0.1.0 upgrade baseline ' + upgradeBaseline + ' is not in this checkout' }
        : id === 'UPGRADE-PREVIOUS' && !previous ? { status: 'skipped', reason: 'Pass --previous <tgz>, the newest published archive, to run UPGRADE-PREVIOUS' }
        : id === 'WORK-BOARD-COMPARE' && !previous ? { status: 'skipped', reason: 'Pass --previous <tgz> containing the pre-board build to compare the same profile' }
        : id === 'BUNDLED-COMPUTER-HOST' && (process.platform !== 'darwin' || process.arch !== 'arm64') ? { status: 'skipped', reason: 'The bundled host E2E requires an Apple silicon Mac' }
        : needsRelay(id) && !process.env.GODBOT_RELAY_BIN ? { status: 'skipped', reason: 'Set GODBOT_RELAY_BIN to a godbot-relay binary to run ' + id }
        : null
      if (skip) {
        row.status = skip.status
        row.reason = skip.reason
        console.log(skip.reason)
        console.log(id + ' ' + row.status)
        await save()
        return
      }
      row.attempts = []
      for (let number = 1; ; number++) {
        await attempt(row, file, number)
        if (interrupted || row.status === 'passed' || number > retries) break
        console.log('Running ' + id + ' again on the same archive (' + (number + 1) + ' of ' + (retries + 1) + ')')
      }
    }

    // Up to `jobs` cases at a time, the longest first; each worker takes the next case
    // when its own is done. After an interruption or a broken run no worker starts
    // another case, and the run ends once the cases already running have.
    const pending = report.cases.filter(row => !reused.has(row.id))
    const queue = [...longestFirst.map(id => pending.find(row => row.id === id)).filter(Boolean), ...pending.filter(row => !longestFirst.includes(row.id))]
    let broken
    const worker = async () => {
      while (!interrupted && !broken && queue.length) {
        try { await runCase(queue.shift()) } catch (error) { broken ??= error }
      }
    }
    if (jobs > 1) console.log('Running up to ' + jobs + ' cases side by side')
    await Promise.all(Array.from({ length: Math.max(1, Math.min(jobs, queue.length)) }, worker))
    if (broken) throw broken
  } catch (error) {
    report.environmentFailure = redact(error.stack ?? error)
    for (const row of report.cases) if (row.status === 'not-run' && !row.reason) row.reason = 'Setup failed before this scenario could run'
    console.error(report.environmentFailure)
  } finally {
    await browser?.close()
    await rm(scratch, { recursive: true, force: true })
    report.endedAt = new Date().toISOString()
    // Without --strict a skipped case does not fail the run, but such a run is no
    // release verdict: scripts/release-candidate.mjs only accepts strict reports.
    const waived = new Set(report.waived.map(item => item.id))
    const blocking = report.cases.filter(row => row.status !== 'passed' && !(row.status === 'skipped' && (!report.strict || waived.has(row.id))))
    report.result = interrupted ? 'interrupted' : report.environmentFailure || blocking.length || report.cases.length !== cases.length ? 'failed' : 'passed'
    await save()
    const count = status => report.cases.filter(row => row.status === status).length
    console.log('Godbot E2E: ' + report.result + ' (' + count('passed') + ' passed, ' + count('failed') + ' failed, ' +
      count('environment-failure') + ' environment failures, ' + count('skipped') + ' skipped, ' + count('not-run') + ' not run)' + (report.strict ? ', strict' : ''))
    const flaky = report.cases.filter(row => row.flaky).map(row => row.id)
    if (flaky.length) console.log('Passed only on a later attempt: ' + flaky.join(', '))
    if (blocking.length) console.log('Not passed: ' + blocking.map(row => row.id + ' ' + row.status).join(', '))
    if (!report.strict && count('skipped')) console.log('Skipped cases do not fail a run without --strict; this report is not a release verdict')
    console.log('Godbot E2E report: ' + join(reportDir, 'report.json'))
    if (strictRelease) {
      process.off('SIGINT', interrupt)
      process.off('SIGTERM', interrupt)
    }
    if (report.result !== 'passed') process.exitCode = interrupted ? 130 : 1
  }
}
