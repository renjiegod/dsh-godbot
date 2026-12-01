// Runs the real `godbot` CLI (bin/godbot.mjs) against a local fake automation API
// and prints, as JSON, the exit status each documented outcome produces. The
// contract records these statuses, so a changed exit code is drift even when the
// help text still promises the old one.
//
//   node scripts/contracts/cli-probe.mjs <path to bin/godbot.mjs>
import { spawn } from 'node:child_process'
import { mkdtempSync, rmSync } from 'node:fs'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

const cli = process.argv[2]
if (!cli) {
  console.error('usage: cli-probe.mjs <bin/godbot.mjs>')
  process.exit(2)
}

const RUN_ID = '00000000-0000-4000-8000-000000000000'
// Outcome → what the fake API answers for GET /runs/<id>.
const answers = {
  done: { status: 200, body: { runId: RUN_ID, state: 'done' } },
  failed: { status: 200, body: { runId: RUN_ID, state: 'failed' } },
  stopped: { status: 200, body: { runId: RUN_ID, state: 'stopped' } },
  needs_input: { status: 200, body: { runId: RUN_ID, state: 'needs_input' } },
  unknown: { status: 200, body: { runId: RUN_ID, state: 'unknown' } },
  // Still running when `--timeout 0` is up: the CLI reports a wait timeout.
  timeout: { status: 200, body: { runId: RUN_ID, state: 'running' } },
  // A refusal that is not transient: a request error.
  requestError: { status: 403, body: { error: 'Grant does not allow inspect' } },
}

let current
const server = createServer((req, res) => {
  const answer = answers[current]
  res.writeHead(answer.status, { 'content-type': 'application/json' })
  res.end(JSON.stringify(answer.body))
})
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
const base = `http://127.0.0.1:${server.address().port}/`
const home = mkdtempSync(join(tmpdir(), 'godbot-cli-probe-'))

// Only what the CLI needs: no inherited GODBOT_* settings or credentials.
const run = (args, extra = {}) => new Promise((resolve) => {
  const child = spawn(process.execPath, [cli, ...args], {
    env: { PATH: process.env.PATH ?? '', HOME: home, ...extra },
    stdio: ['ignore', 'ignore', 'ignore'],
  })
  const timer = setTimeout(() => child.kill('SIGKILL'), 15_000)
  child.on('exit', (code, signal) => { clearTimeout(timer); resolve(signal ? `signal:${signal}` : code) })
})

const statuses = {}
try {
  statuses.help = await run(['--help'])
  for (const outcome of Object.keys(answers)) {
    current = outcome
    statuses[outcome] = await run(['wait', RUN_ID, '--timeout', '0'], { GODBOT_URL: base, GODBOT_TOKEN: 'probe' })
  }
  // Usage errors are request errors too.
  statuses.unknownCommand = await run(['bogus'])
  statuses.missingToken = await run(['inspect', RUN_ID], { GODBOT_URL: base })
} finally {
  server.close()
  rmSync(home, { recursive: true, force: true })
}
process.stdout.write(JSON.stringify(statuses) + '\n')
