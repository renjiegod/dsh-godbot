import { spawnSync } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'

function quoteSecurityArgument(argument) {
  if (/[\r\n\0]/.test(argument)) throw new Error('Keychain preparation requires single-line arguments.')
  return `"${argument.replaceAll('\\', '\\\\').replaceAll('"', '\\"')}"`
}

function runSecurity(command, args) {
  // Pass passwords over a pipe. The subprocess arguments and build log contain no credentials.
  const input = `${command} ${args.map(quoteSecurityArgument).join(' ')}\n`
  if (Buffer.byteLength(input) >= 4096) throw new Error(`The arguments for security ${command} are too long.`)
  const result = spawnSync('/usr/bin/security', ['-q', '-i'], { input, timeout: 30_000 })
  if (result.status !== 0) {
    const reason = result.error?.code ?? result.signal ?? result.status
    throw new Error(`Could not prepare the temporary signing keychain (${command}, ${reason}).`)
  }
}

try {
  const [p12File, passwordFile, keychain] = process.argv.slice(2)
  const password = readFileSync(passwordFile, 'utf8').replace(/\r?\n$/, '')
  if (!password) throw new Error('The PKCS#12 password file is empty.')
  const keychainPassword = randomBytes(32).toString('hex')

  runSecurity('create-keychain', ['-p', keychainPassword, keychain])
  runSecurity('set-keychain-settings', [keychain])
  runSecurity('import', [resolve(p12File), '-k', keychain, '-f', 'pkcs12', '-x', '-T', '/usr/bin/codesign', '-P', password])
  runSecurity('set-key-partition-list', ['-S', 'apple:', '-s', '-t', 'private', '-k', keychainPassword, keychain])
} catch (error) {
  console.error(error.message)
  process.exitCode = 1
}
