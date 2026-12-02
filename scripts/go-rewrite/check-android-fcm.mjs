#!/usr/bin/env node
// Inspect the packaged Firebase configuration without printing identifiers or setting up a device.
import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { createReadStream } from 'node:fs'
import { parseArgs } from 'node:util'

const requiredResources = ['google_app_id', 'gcm_defaultSenderId', 'project_id', 'google_api_key']
const receivers = [
  'com.google.firebase.provider.FirebaseInitProvider',
  'expo.modules.notifications.service.ExpoFirebaseMessagingService',
  'com.google.firebase.iid.FirebaseInstanceIdReceiver',
]

function defaultStringResources(dump) {
  const names = new Set()
  let name
  for (const line of dump.split('\n')) {
    if (/^\s*resource\s/.test(line)) name = /^\s*resource\s+\S+\s+string\/(\S+)/.exec(line)?.[1]
    const value = /^\s*\(\)\s+"(.*)"\s*$/.exec(line)?.[1]
    if (name && value?.trim()) names.add(name)
  }
  return names
}

async function main() {
  const { values } = parseArgs({ options: {
    apk: { type: 'string' },
    aapt2: { type: 'string', default: 'aapt2' },
    'expected-sha256': { type: 'string' },
  } })
  if (!values.apk) throw new Error('Usage: check-android-fcm.mjs --apk FILE [--aapt2 PATH] [--expected-sha256 SHA256]')
  const digest = createHash('sha256')
  for await (const chunk of createReadStream(values.apk)) digest.update(chunk)
  const sha256 = digest.digest('hex')
  if (values['expected-sha256'] && sha256 !== values['expected-sha256'].toLowerCase()) {
    throw new Error('APK SHA-256 does not match expected digest')
  }

  // Failures must not print aapt2 output, which may contain embedded project details.
  const dump = (args) => {
    try {
      return execFileSync(values.aapt2, ['dump', ...args], {
        encoding: 'utf8', maxBuffer: 32 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'],
      })
    } catch {
      throw new Error('aapt2 failed to read the APK ' + args[0])
    }
  }
  const manifest = dump(['xmltree', values.apk, '--file', 'AndroidManifest.xml'])
  const appNames = new Set([...manifest.matchAll(/^\s*A:\s+\S*android:name\(0x[\da-f]+\)="([^"]+)"/gm)].map(match => match[1]))
  const packageName = /^\s*A:\s+package="([^"]+)"/m.exec(manifest)?.[1]
  const versionCode = /^\s*A:\s+\S*android:versionCode\(0x[\da-f]+\)=(\S+)/m.exec(manifest)?.[1]
  const versionName = /^\s*A:\s+\S*android:versionName\(0x[\da-f]+\)="([^"]+)"/m.exec(manifest)?.[1]
  if (!packageName || !versionCode || !versionName) throw new Error('Could not read APK package and version from AndroidManifest.xml')
  const resources = defaultStringResources(dump(['resources', values.apk]))
  const missingResources = requiredResources.filter(name => !resources.has(name))
  const missingComponents = receivers.filter(name => !appNames.has(name))
  const passesStaticPreflight = missingResources.length === 0 && missingComponents.length === 0
  process.stdout.write(JSON.stringify({
    scope: 'Static packaged Firebase configuration and receiver declarations',
    sha256, packageName, versionCode, versionName, passesStaticPreflight, missingResources, missingComponents,
  }, null, 2) + '\n')
  return passesStaticPreflight ? 0 : 1
}

try {
  process.exitCode = await main()
} catch (error) {
  console.error(error.message)
  process.exitCode = 2
}
