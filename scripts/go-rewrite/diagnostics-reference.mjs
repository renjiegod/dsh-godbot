// Runs the diagnostics scenario through the frozen JS 0.2.71 diagnostics module and
// writes what it answers, for the Go port to match:
//   HOME=<scenario home> node scripts/go-rewrite/diagnostics-reference.mjs <frozen checkout> <scenario.json> <out.json>
// The checkout must hold the frozen src/host and its node_modules.
import { mkdtemp, mkdir, readFile, rm, writeFile } from 'node:fs/promises'
import { homedir, tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { pathToFileURL } from 'node:url'

const [checkout, scenarioPath, outPath] = process.argv.slice(2).map(p => resolve(p))
const scenario = JSON.parse(await readFile(scenarioPath, 'utf8'))
if (homedir() !== scenario.home) throw new Error(`run with HOME=${scenario.home}`)
const core = p => import(pathToFileURL(join(checkout, 'src/host/team-runtime/core', p)))
const diagnostics = await core('diagnostics.js')
const { redactor } = await core('secrets.js')

let now = 0
Date.now = () => now
const realError = console.error
console.error = () => {} // warn() also prints to stderr

const home = await mkdtemp(join(tmpdir(), 'godbot-diagnostics-'))
const logPath = join(home, 'logs', 'diagnostics.jsonl')
await mkdir(join(home, 'logs'), { recursive: true })
await writeFile(logPath, scenario.earlier.join('\n') + '\n')

let stop = async () => {}
const open = () => {
  let cleanup
  const rt = {
    ctx: { effect: (fn) => { cleanup = fn() }, logger: { warn() {} } },
    home, config: { diagnosticsFile: true }, redactSecrets: redactor(scenario.secrets),
    state: { bots: {}, rooms: {}, mainBotIds: [] }, readOnly: () => undefined,
  }
  diagnostics.install(rt)
  stop = async () => { await cleanup?.() }
  return rt
}
let rt = open()
const results = []
for (const step of scenario.steps) {
  if (step.at !== undefined) now = step.at
  switch (step.op) {
    case 'note': rt.noteFailure({ text: step.text, ...step.fields }); break
    case 'warn': rt.warn(step.text); break
    case 'report': {
      const report = await rt.diagnostics.report(step.body)
      results.push({ op: 'report', entries: report.entries, total: report.total, markdown: report.markdown, issuesUrl: report.issuesUrl,
        fixedFactsMarkdown: diagnostics.reportMarkdown({ facts: scenario.facts, client: {}, entries: await rt.diagnostics.entries() }) })
      break
    }
    case 'log': results.push({ op: 'log', text: await rt.diagnostics.logText() }); break
    case 'clear': await rt.diagnostics.clear(); results.push({ op: 'clear', value: true }); break
    case 'file': {
      await stop(); // flush queued writes; the reopen below starts a new instance anyway
      const text = await readFile(logPath, 'utf8').catch(() => '')
      results.push({ op: 'file', lines: text.split('\n').filter(Boolean).map((line) => { try { return JSON.parse(line) } catch { return { unparsed: line } } }) })
      rt = open()
      break
    }
    case 'reopen': await stop(); rt = open(); break
    default: throw new Error('unknown op ' + step.op)
  }
}
await stop()
await rm(home, { recursive: true, force: true })
console.error = realError
await writeFile(outPath, JSON.stringify({ source: 'frozen JS 0.2.71 core/diagnostics.js', results }, null, 1) + '\n')
console.log(JSON.stringify({ steps: scenario.steps.length, results: results.length }))
