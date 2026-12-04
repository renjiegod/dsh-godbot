#!/usr/bin/env node
// Captures the JS answers of the read-only team endpoints the release suite does not
// reach, on the frozen 0.2.71 package, or compares a fresh capture with the recorded one.
//
//   node scripts/go-rewrite/read-only-reference.mjs --artifact dsh-godbot-0.2.71.tgz --record contracts/read-only
//   node scripts/go-rewrite/read-only-reference.mjs --artifact dsh-godbot-0.2.71.tgz --compare contracts/read-only --report-dir <dir>
//
// Exit 0: recorded, or the capture matches. 1: differences (written to the report
// directory). 2: the run could not complete.
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { parseArgs } from 'node:util'
import { realpathSync } from 'node:fs'
import { inspectArchive } from '../../test/e2e/artifacts.mjs'
import { installedVersions, openBrowser } from '../../test/e2e/host.mjs'
import { compareReference, normalizeCapture, readOnlyCoverage } from '../../test/go-rewrite/read-only/reference.mjs'
import { captureReadOnly } from '../../test/go-rewrite/read-only/scenario.mjs'

const REFERENCE = 'reference-v0.2.71.json'
const COVERAGE = 'coverage-v0.2.71.json'
const root = fileURLToPath(new URL('../..', import.meta.url))

export async function run(argv = process.argv.slice(2)) {
  const { values } = parseArgs({ args: argv, options: {
    artifact: { type: 'string' }, record: { type: 'string' }, compare: { type: 'string' },
    'report-dir': { type: 'string' }, 'keep-scratch': { type: 'boolean' }, export: { type: 'string' },
  } })
  if (!values.artifact || Boolean(values.record) === Boolean(values.compare)) {
    throw new Error('Usage: --artifact <dsh-godbot tgz> (--record <dir> | --compare <dir>) [--report-dir <dir>] [--export <dir>]')
  }
  const candidate = await inspectArchive(values.artifact)
  const target = resolve(values.record ?? values.compare)
  let expected
  if (values.compare) {
    expected = JSON.parse(await readFile(join(target, REFERENCE), 'utf8'))
    if (expected.baseline.archiveSha256 !== candidate.sha256) {
      throw new Error(`The reference was recorded from archive ${expected.baseline.archiveSha256}; ${candidate.sha256} given`)
    }
  }
  const reportDir = values['report-dir'] ? resolve(values['report-dir']) : undefined
  if (reportDir) await mkdir(reportDir, { recursive: true })
  const scratch = await mkdtemp(join(tmpdir(), 'godbot-read-only-'))
  const { browser } = await openBrowser()
  const started = Date.now()
  try {
    const exportDir = values.export ? resolve(values.export) : undefined
    const capture = await captureReadOnly({ candidate, browser, scratch, log: line => console.log(line), exportDir })
    if (exportDir) console.log(`exported the first host's data to ${exportDir}`)
    const reference = normalizeCapture(capture, { candidate, dsh: installedVersions().dsh, browser: browser.version() })
    if (reportDir) await writeFile(join(reportDir, 'capture.json'), JSON.stringify(reference, null, 2) + '\n')
    console.log(`${reference.samples.length} samples in ${Math.round((Date.now() - started) / 1000)} s`)
    if (values.record) {
      await mkdir(target, { recursive: true })
      await writeFile(join(target, REFERENCE), JSON.stringify(reference, null, 2) + '\n')
      const coverage = readOnlyCoverage({
        teamChannel: JSON.parse(await readFile(join(root, 'contracts/team-channel.json'), 'utf8')),
        goldenDir: join(root, 'contracts/golden/release-v0.2.71'),
        reference,
      })
      await writeFile(join(target, COVERAGE), JSON.stringify(coverage, null, 2) + '\n')
      console.log(`recorded ${join(target, REFERENCE)}; ${coverage.inRelease} read-only endpoints in the release golden, ${coverage.inReference} in the reference, ${coverage.missing.length} in neither`)
      return 0
    }
    const differences = compareReference(expected, reference)
    if (reportDir) await writeFile(join(reportDir, 'differences.json'), JSON.stringify(differences, null, 2) + '\n')
    if (differences.length === 0) {
      console.log(`matches ${join(target, REFERENCE)}: ${reference.samples.length} samples`)
      return 0
    }
    console.log(`${differences.length} difference(s) from ${join(target, REFERENCE)}:`)
    for (const difference of differences.slice(0, 40)) console.log('  ' + JSON.stringify(difference))
    return 1
  } finally {
    await browser.close().catch(() => {})
    if (values['keep-scratch']) console.log(`scratch kept at ${scratch}`)
    else await rm(scratch, { recursive: true, force: true })
  }
}

const invoked = process.argv[1] ? pathToFileURL(realpathSync(process.argv[1])).href : undefined
if (import.meta.url === invoked) {
  run().then(code => { process.exitCode = code }, (error) => {
    console.error(`read-only reference failed: ${error.stack ?? error.message}`)
    process.exitCode = 2
  })
}
