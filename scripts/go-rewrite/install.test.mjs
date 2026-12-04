import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { delimiter, join } from 'node:path'
import test from 'node:test'

const installer = readFileSync(new URL('install.sh', import.meta.url), 'utf8')

const bootstrap = `#!/bin/sh
set -eu
printf 'bootstrap\\n' >> "$TEST_CALLS"
cp "$TEST_HOST" "$GODBOT_BIN_DIR/godbot"
echo 'Verified and installed Godbot 1.2.3'
`

const host = `#!/bin/sh
set -eu
case "$*" in
  --version) echo 'godbot 1.2.3' ;;
  'open --help') exit 0 ;;
  'start --background --help') [ "\${TEST_OLD_RELEASE:-}" != 1 ] ;;
  status) echo "Godbot service state is \${TEST_STATE:-running}." ;;
  start|'start --background') printf '%s\\n' "$*" >> "$TEST_CALLS" ;;
  'open --wait --no-open')
    printf 'wait\\n' >> "$TEST_CALLS"
    [ "\${TEST_FAILED_START:-}" != 1 ] || exit 1
    echo 'http://127.0.0.1:3090/'
    ;;
  *) exit 2 ;;
esac
`

function fixture(t, os = 'Linux') {
  const root = mkdtempSync(join(tmpdir(), 'godbot-install-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const home = join(root, 'test home')
  const shims = join(root, 'shims')
  const calls = join(root, 'calls')
  const shippedBootstrap = join(root, 'bootstrap')
  const hostFixture = join(root, 'host')
  const bin = join(home, '.local', 'bin')
  const pending = join(bin, '.godbot-install-pending')
  mkdirSync(home)
  mkdirSync(shims)
  writeFileSync(calls, '')
  writeFileSync(shippedBootstrap, bootstrap, { mode: 0o700 })
  writeFileSync(hostFixture, host, { mode: 0o700 })
  writeFileSync(join(shims, 'curl'), `#!/bin/sh
set -eu
while [ "$1" != -o ]; do shift; done
cp "$TEST_BOOTSTRAP" "$2"
`, { mode: 0o700 })
  writeFileSync(join(shims, 'uname'), `#!/bin/sh
case "$1" in
  -s) echo "$TEST_OS" ;;
  -m) echo arm64 ;;
  *) exit 2 ;;
esac
`, { mode: 0o700 })
  writeFileSync(join(shims, 'launchctl'), `#!/bin/sh
[ "\${TEST_NO_MANAGER:-}" != 1 ] || exit 1
case "$2" in
  */io.github.renjiegod.godbot) [ "\${TEST_ALREADY_LOADED:-}" = 1 ] || exit 113 ;;
esac
`, { mode: 0o700 })
  writeFileSync(join(shims, 'systemctl'), `#!/bin/sh
printf 'systemctl\\n' >> "$TEST_CALLS"
exit 127
`, { mode: 0o700 })

  const digest = createHash('sha256').update(bootstrap).digest('hex')
  const script = installer.replace(/bootstrap_sha=\S+ ;;/g, `bootstrap_sha=${digest} ;;`)
  const env = {
    HOME: home,
    PATH: [shims, '/usr/bin', '/bin'].join(delimiter),
    SHELL: '/bin/sh',
    TEST_BOOTSTRAP: shippedBootstrap,
    TEST_HOST: hostFixture,
    TEST_CALLS: calls,
    TEST_OS: os,
  }
  return {
    home,
    bin,
    pending,
    shippedBootstrap,
    invocations: () => readFileSync(calls, 'utf8'),
    run: (extra = {}, transform = (source) => source) => spawnSync('/bin/sh', [], {
      input: transform(script),
      env: { ...env, ...extra },
      encoding: 'utf8',
      timeout: 10_000,
    }),
  }
}

test('a pipe that closes before the final brace never runs the installer', (t) => {
  const { run, home, bin, invocations } = fixture(t)
  const result = run({}, (source) => source.replace(/^(\s*main "\$@"\n)[\s\S]*$/m, '$1'))
  assert.equal(result.status, 2, result.stdout || result.stderr)
  assert.match(result.stderr, /syntax error|unexpected end of file/i)
  assert.equal(invocations(), '')
  assert.equal(existsSync(join(bin, 'godbot')), false)
  assert.equal(existsSync(join(home, '.local', 'state', 'godbot')), false)
})

test('a Linux SSH install starts and verifies readiness without calling systemctl', (t) => {
  const { run, home, bin, pending, invocations } = fixture(t)
  const first = run({ SSH_CONNECTION: 'fixture' })
  assert.equal(first.status, 0, first.stderr)
  assert.match(first.stdout, /Godbot is ready at http:\/\/127\.0\.0\.1:3090\//)
  assert.match(first.stdout, /ssh -N -L 127\.0\.0\.1:3090:127\.0\.0\.1:3090 user@host/)
  assert.equal(existsSync(pending), false)
  const installed = readFileSync(join(bin, 'godbot'))

  const again = run({ TEST_STATE: 'stopped', GODBOT_VERSION: '1.2.4' })
  assert.equal(again.status, 0, again.stderr)
  assert.match(again.stdout, /already installed/)
  assert.match(again.stdout, /Godbot service state is stopped/)
  assert.match(again.stdout, /godbot upgrade/)
  assert.deepEqual(readFileSync(join(bin, 'godbot')), installed)
  assert.equal(invocations(), 'bootstrap\nstart --background\nwait\n')
  assert.equal(readFileSync(join(home, '.profile'), 'utf8').match(/Godbot CLI path/g).length, 1)
})

test('an interrupted first start resumes without downloading or installing again', (t) => {
  const { run, pending, invocations } = fixture(t)
  const first = run({ TEST_FAILED_START: '1' })
  assert.equal(first.status, 1, first.stderr)
  assert.match(first.stderr, /did not become ready/)
  assert.doesNotMatch(first.stdout, /Godbot is ready at/)
  assert.equal(existsSync(pending), true)

  const retry = run()
  assert.equal(retry.status, 0, retry.stderr)
  assert.match(retry.stdout, /Godbot is ready at/)
  assert.equal(existsSync(pending), false)
  assert.equal(invocations(), 'bootstrap\nstart --background\nwait\nstart --background\nwait\n')
})

test('macOS uses the desktop service and first-start readiness', (t) => {
  const { run, pending, invocations } = fixture(t, 'Darwin')
  const first = run()
  assert.equal(first.status, 0, first.stderr)
  assert.match(first.stdout, /Godbot is ready at/)
  assert.equal(existsSync(pending), false)
  assert.equal(invocations(), 'bootstrap\nstart\nwait\n')
})

test('a macOS desktop session failure leaves the CLI-only installation path available', (t) => {
  const { run, bin, pending, invocations } = fixture(t, 'Darwin')
  const first = run({ TEST_NO_MANAGER: '1' })
  assert.equal(first.status, 1)
  assert.match(first.stderr, /GODBOT_NO_SERVICE=1/)
  assert.equal(existsSync(join(bin, 'godbot')), false)

  const cliOnly = run({ TEST_NO_MANAGER: '1', GODBOT_NO_SERVICE: '1' })
  assert.equal(cliOnly.status, 0, cliOnly.stderr)
  assert.match(cliOnly.stdout, /CLI is ready/)
  assert.equal(existsSync(pending), false)
  assert.equal(invocations(), 'bootstrap\n')
})

test('a release without Linux background startup can still be installed CLI-only', (t) => {
  const { run, pending, invocations } = fixture(t)
  const pinned = { TEST_OLD_RELEASE: '1', GODBOT_VERSION: 'v1.2.3' }
  const first = run(pinned)
  assert.equal(first.status, 1)
  assert.match(first.stderr, /does not support Linux background startup/)
  assert.match(first.stderr, /GODBOT_NO_SERVICE=1/)
  assert.equal(existsSync(pending), true)

  const cliOnly = run({ ...pinned, GODBOT_NO_SERVICE: '1' })
  assert.equal(cliOnly.status, 0, cliOnly.stderr)
  assert.match(cliOnly.stdout, /CLI is ready/)
  assert.equal(existsSync(pending), false)
  assert.equal(invocations(), 'bootstrap\n')
})

test('a mismatched bootstrap digest fails before execution or installation', (t) => {
  const { run, bin, shippedBootstrap, invocations } = fixture(t)
  writeFileSync(shippedBootstrap, '#!/bin/sh\nexit 0\n')
  const result = run({ GODBOT_NO_SERVICE: '1' })
  assert.equal(result.status, 1)
  assert.match(result.stderr, /does not match its pinned SHA-256/)
  assert.equal(existsSync(join(bin, 'godbot')), false)
  assert.equal(invocations(), '')
})

test('a loaded macOS service is preserved when its default plist is absent', (t) => {
  const { run, bin, invocations } = fixture(t, 'Darwin')
  const result = run({ TEST_ALREADY_LOADED: '1' })
  assert.equal(result.status, 1)
  assert.match(result.stderr, /already (loaded|configured)/)
  assert.equal(existsSync(join(bin, 'godbot')), false)
  assert.equal(invocations(), '')
})

test('a Linux install preserves an existing systemd unit without calling systemctl', (t) => {
  const { run, home, bin, invocations } = fixture(t)
  const dir = join(home, '.config', 'systemd', 'user')
  const unit = join(dir, 'io.github.renjiegod.godbot.service')
  mkdirSync(dir, { recursive: true })
  writeFileSync(unit, 'existing service\n')
  const result = run()
  assert.equal(result.status, 1)
  assert.match(result.stderr, /a Godbot service already exists/)
  assert.equal(readFileSync(unit, 'utf8'), 'existing service\n')
  assert.equal(existsSync(join(bin, 'godbot')), false)
  assert.equal(invocations(), '')
})
