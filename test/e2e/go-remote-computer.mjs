import { spawn } from 'node:child_process'
import { readFile } from 'node:fs/promises'
import { dirname } from 'node:path'
import { setTimeout } from 'node:timers/promises'
import { localRequest } from '../../computer-host/local.js'
import { sha256 } from './artifacts.mjs'
import { EnvironmentError, redact, until } from './host.mjs'

export { localRequest }

// Launch the same executable the browser installed, under a second, isolated
// home. The JS local client only speaks the frozen Unix management protocol.
export async function startGoComputerTarget({ candidate, home, relay, name, note }) {
  const digest = sha256(await readFile(candidate.path))
  if (digest !== candidate.sha256) throw new Error('Computer target differs from the Go host candidate')
  const root = dirname(home)
  const target = spawn(candidate.path, ['computer', 'serve', '--home', home, '--relay', relay, '--name', name, '--headless'], {
    cwd: root,
    env: { HOME: home, TMPDIR: root, PATH: '/usr/bin:/bin:/usr/sbin:/sbin', SHELL: '/bin/bash', LANG: 'C.UTF-8' },
    stdio: ['ignore', 'pipe', 'pipe'],
  })
  let output = ''
  const collect = chunk => { output = (output + chunk).slice(-9000) }
  target.stdout.setEncoding('utf8').on('data', collect)
  target.stderr.setEncoding('utf8').on('data', collect)
  let launchError
  const done = new Promise(resolve => {
    target.once('close', resolve)
    target.once('error', error => { launchError = error; resolve() })
  })
  async function close() {
    if (target.exitCode === null && target.signalCode === null) {
      target.kill('SIGTERM')
      await Promise.race([done, setTimeout(5000, undefined, { ref: false })])
      if (target.exitCode === null && target.signalCode === null) target.kill('SIGKILL')
    }
    await done
  }
  try {
    await until(async () => {
      if (launchError || target.exitCode !== null || target.signalCode !== null) {
        throw new Error(redact(output.trim() || launchError?.message || 'Computer target exited'))
      }
      return (await localRequest(home, 'status')).status === 'online'
    }, 'Go computer target reached the isolated relay', 15_000)
  } catch (error) {
    await close()
    if (launchError) throw new EnvironmentError('Could not launch the Go computer target: ' + error.message)
    throw error
  }
  note('go-computer-target-started', { binary: digest, buildId: candidate.buildId, headless: true })
  return { close, link: { status: 'online' } }
}
