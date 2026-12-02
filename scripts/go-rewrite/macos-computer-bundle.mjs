#!/usr/bin/env node
import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { constants } from 'node:fs'
import { lstat, mkdir, mkdtemp, open, readFile, readdir, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { isDeepStrictEqual, parseArgs } from 'node:util'
import { verifyHostManifest } from './host-artifact.mjs'

const repository = fileURLToPath(new URL('../../', import.meta.url))
const pinPath = join(repository, 'docs/go-rewrite/macos-graphical-signer.sha256')
const template = join(repository, 'computer-host/native/macos/GoComputerHost.Info.plist')
const appName = 'Godbot Computer Host.app'
const bundleIdentifier = 'io.github.renjiegod.godbot.computerhost'
const platformCPU = new Map([['darwin-arm64', 0x0100000c], ['darwin-amd64', 0x01000007]])
const binaryLimit = 128 * 1024 * 1024
const sha256 = data => createHash('sha256').update(data).digest('hex')

const flags = constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK
async function readRegular(path, max) {
  const file = await open(path, flags)
  try {
    const stat = await file.stat()
    if (!stat.isFile() || stat.size < 1 || stat.size > max) throw new Error('Invalid bundle file: ' + path)
    const data = Buffer.alloc(stat.size)
    for (let offset = 0; offset < data.length;) {
      const { bytesRead } = await file.read(data, offset, data.length - offset, offset)
      if (!bytesRead) throw new Error('Bundle file changed while reading: ' + path)
      offset += bytesRead
    }
    const after = await file.stat()
    if (after.size !== stat.size || after.mtimeMs !== stat.mtimeMs) throw new Error('Bundle file changed while reading: ' + path)
    return data
  } finally {
    await file.close()
  }
}

async function onlyEntries(directory, names) {
  const stat = await lstat(directory)
  if (!stat.isDirectory() || !isDeepStrictEqual((await readdir(directory)).sort(), names.sort())) {
    throw new Error('Unexpected entry in the macOS Computer Host bundle: ' + directory)
  }
}

function runStatic(command, args) {
  return execFileSync(command, args, { encoding: 'utf8', timeout: 30_000, maxBuffer: 128 * 1024,
    stdio: ['ignore', 'pipe', 'pipe'] })
}

function appleTool(tool, args) {
  return runStatic('/usr/bin/' + tool, args)
}

async function graphicalPin() {
  const pin = (await readRegular(pinPath, 128)).toString().trim()
  if (!/^[0-9a-f]{64}$/u.test(pin)) throw new Error('Invalid pinned macOS graphical certificate digest')
  return pin
}

async function checkNativeBuild(path, platform, pinned) {
  const data = await readRegular(path, binaryLimit)
  const cpu = platformCPU.get(platform)
  if (!cpu || data.length < 24 || data.readUInt32LE(0) !== 0xfeedfacf || data.readUInt32LE(4) !== cpu) {
    throw new Error('Expected a thin macOS Godbot executable for ' + platform)
  }
  const info = JSON.parse(runStatic('go', ['version', '-m', '-json', path]))
  const settings = new Map((info.Settings ?? []).map(({ Key, Value }) => [Key, Value]))
  const tags = (settings.get('-tags') ?? '').split(/[ ,]+/u)
  if (info.Path !== 'github.com/renjiegod/godbot/cmd/godbot' || settings.get('GOOS') !== 'darwin' ||
      settings.get('GOARCH') !== platform.split('-')[1] || settings.get('CGO_ENABLED') !== '1' ||
      !tags.includes('godbot_mac_capture_native') || tags.includes('godbot_mac_frame_fixture') ||
      !data.includes(Buffer.from(pinned))) {
    throw new Error('The executable needs the macOS graphical build tag, cgo and the pinned graphical certificate')
  }
  return data
}

function readPlist(path) {
  return JSON.parse(appleTool('plutil', ['-convert', 'json', '-o', '-', '--', path]))
}

function checkInfoPlist(path) {
  const info = readPlist(path)
  if (info.CFBundleIdentifier !== bundleIdentifier || info.CFBundleExecutable !== 'godbot' ||
      info.CFBundlePackageType !== 'APPL' || info.LSMinimumSystemVersion !== '14.2') {
    throw new Error('Unexpected macOS graphical bundle identity or executable')
  }
}

/** Stage the two identities from a single native Go build. Signing is separate. */
export async function stageComputerBundle({ binary, output, platform }) {
  const pinned = await graphicalPin()
  const data = await checkNativeBuild(binary, platform, pinned)
  await readRegular(template, 65536)
  checkInfoPlist(template)
  await mkdir(output, { mode: 0o700 })
  try {
    const app = join(output, appName)
    const contents = join(app, 'Contents')
    const binaries = join(contents, 'MacOS')
    await mkdir(binaries, { recursive: true, mode: 0o755 })
    await writeFile(join(output, 'godbot'), data, { flag: 'wx', mode: 0o755 })
    await writeFile(join(binaries, 'godbot'), data, { flag: 'wx', mode: 0o755 })
    await writeFile(join(contents, 'Info.plist'), await readRegular(template, 65536), { flag: 'wx', mode: 0o644 })
    const record = { platform, bundleIdentifier, executable: 'godbot', sourceBinarySha256: sha256(data),
      appleSigned: false, graphicalLeafSha256: pinned }
    await writeFile(join(output, 'staging.json'), JSON.stringify(record, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
    return record
  } catch (error) {
    await rm(output, { recursive: true, force: true })
    throw error
  }
}

/** Inspect the public certificate and signed bundle bytes, never a signing key. */
export async function verifyAppleCode(path, identifier, expectedLeaf) {
  const scratch = await mkdtemp(join(tmpdir(), 'godbot-code-cert-'))
  try {
    try {
      appleTool('codesign', ['--verify', '--strict', '--all-architectures', '-R=identifier "' + identifier + '"', '--', path])
      appleTool('codesign', ['--display', '--extract-certificates=' + join(scratch, 'leaf'), '--', path])
    } catch {
      throw new Error('Could not verify Apple code signature for ' + identifier)
    }
    let fingerprint
    try {
      fingerprint = sha256(await readRegular(join(scratch, 'leaf0'), 128 * 1024))
    } catch {
      throw new Error('Apple code signature has no leaf certificate for ' + identifier)
    }
    if (fingerprint !== expectedLeaf) throw new Error('Apple signing certificate does not match ' + identifier)
    return fingerprint
  } finally {
    await rm(scratch, { recursive: true, force: true })
  }
}

/** Compare byte-for-byte after Apple removes each signature from a disposable copy. */
export async function sameUnsignedMacBinary(first, second) {
  const scratch = await mkdtemp(join(tmpdir(), 'godbot-compare-code-'))
  try {
    const normal = []
    for (const [index, data] of [first, second].entries()) {
      const temporary = join(scratch, String(index))
      await writeFile(temporary, data, { flag: 'wx', mode: 0o700 })
      try {
        appleTool('codesign', ['--remove-signature', '--', temporary])
      } catch {
        throw new Error('Could not normalize the verified macOS executable')
      }
      normal.push(await readRegular(temporary, binaryLimit))
    }
    if (!normal[0].equals(normal[1])) throw new Error('Graphical and archived executables are different builds')
    return sha256(normal[0])
  } finally {
    await rm(scratch, { recursive: true, force: true })
  }
}

/** Bind a signed graphical bundle to the separately signed host release archive. */
export async function verifyComputerBundle({ bundle, candidate, publisherKey, platform }) {
  const pinned = await graphicalPin()
  const contents = join(bundle, 'Contents')
  const binaries = join(contents, 'MacOS')
  const signature = join(contents, '_CodeSignature')
  const metadata = join(contents, 'Info.plist')
  const executable = join(binaries, 'godbot')
  await onlyEntries(bundle, ['Contents'])
  await onlyEntries(contents, ['Info.plist', 'MacOS', '_CodeSignature'])
  await onlyEntries(binaries, ['godbot'])
  await onlyEntries(signature, ['CodeResources'])
  const plist = await readRegular(metadata, 65536)
  const resources = await readRegular(join(signature, 'CodeResources'), 1024 * 1024)
  const appBinary = await readRegular(executable, binaryLimit)
  const scratch = await mkdtemp(join(tmpdir(), 'godbot-verified-mac-host-'))
  try {
    // Verify and hash the same snapshot even if the supplied path is replaced.
    const snapshot = join(scratch, appName)
    const appContents = join(snapshot, 'Contents')
    const appBinaries = join(appContents, 'MacOS')
    const appSignature = join(appContents, '_CodeSignature')
    const appExecutable = join(appBinaries, 'godbot')
    const appMetadata = join(appContents, 'Info.plist')
    await mkdir(appBinaries, { recursive: true, mode: 0o700 })
    await mkdir(appSignature, { mode: 0o700 })
    await writeFile(appMetadata, plist, { flag: 'wx', mode: 0o600 })
    await writeFile(appExecutable, appBinary, { flag: 'wx', mode: 0o700 })
    await writeFile(join(appSignature, 'CodeResources'), resources, { flag: 'wx', mode: 0o600 })
    checkInfoPlist(appMetadata)
    await checkNativeBuild(appExecutable, platform, pinned)
    await verifyAppleCode(snapshot, bundleIdentifier, pinned)
    // Verify the four release archives and both frozen standalone macOS pins.
    const { artifact } = await verifyHostManifest(candidate, publisherKey, {
      destination: scratch, platform, requireMacSignature: true,
    })
    const hostBinary = await checkNativeBuild(artifact.path, platform, pinned)
    if (sha256(hostBinary) !== artifact.sha256) throw new Error('Archived host bytes changed before comparison')
    const normalizedBinarySha256 = await sameUnsignedMacBinary(hostBinary, appBinary)
    return { schema: 'godbot.macos-computer-bundle.v1', platform, bundleIdentifier,
      version: artifact.version, buildId: artifact.buildId, clientSha256: artifact.clientSha256,
      hostManifestSha256: artifact.manifestSha256, hostArchiveSha256: artifact.archiveSha256,
      hostExecutableSha256: artifact.sha256, normalizedBinarySha256, graphicalLeafSha256: pinned,
      bundle: {
        'Contents/Info.plist': sha256(plist),
        'Contents/MacOS/godbot': sha256(appBinary),
        'Contents/_CodeSignature/CodeResources': sha256(resources),
      },
    }
  } finally {
    await rm(scratch, { recursive: true, force: true })
  }
}

async function main() {
  const [action, ...args] = process.argv.slice(2)
  const { values } = parseArgs({ args, options: {
    binary: { type: 'string' }, output: { type: 'string' }, platform: { type: 'string' },
    bundle: { type: 'string' }, candidate: { type: 'string' }, 'go-publisher-key': { type: 'string' },
  } })
  if (process.platform !== 'darwin') throw new Error('macOS graphical bundle preparation requires the Apple verification tools')
  if (platformCPU.has(values.platform)) {
    if (action === 'stage' && values.binary && values.output && !values.bundle && !values.candidate && !values['go-publisher-key']) {
      const result = await stageComputerBundle({ binary: resolve(values.binary), output: resolve(values.output), platform: values.platform })
      console.log(JSON.stringify(result, null, 2))
      return
    }
    if (action === 'verify' && values.bundle && values.candidate && values['go-publisher-key'] && !values.binary) {
      const result = await verifyComputerBundle({ bundle: resolve(values.bundle), candidate: resolve(values.candidate),
        publisherKey: await readFile(values['go-publisher-key'], 'utf8'), platform: values.platform })
      const json = JSON.stringify(result, null, 2) + '\n'
      if (values.output) await writeFile(values.output, json, { flag: 'wx', mode: 0o600 })
      process.stdout.write(json)
      return
    }
  }
  throw new Error('Usage: macos-computer-bundle.mjs stage --binary FILE --output NEW_DIR --platform darwin-arm64|darwin-amd64\n' +
    '       macos-computer-bundle.mjs verify --bundle APP --candidate candidate.json --go-publisher-key PUB --platform darwin-arm64|darwin-amd64 [--output FILE]')
}

if (import.meta.main) main().catch(error => { console.error(error.message); process.exitCode = 1 })
