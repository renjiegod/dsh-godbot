#!/usr/bin/env node
import { execFileSync } from 'node:child_process'
import { createHash, createPublicKey, verify } from 'node:crypto'
import { constants } from 'node:fs'
import { lstat, mkdir, mkdtemp, open, readFile, readdir, realpath, rename, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { basename, dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { isDeepStrictEqual, parseArgs } from 'node:util'
import { encoderBuild, encoderSources } from '../../computer-host/bundled-encoder.js'
import { verifyHostManifest } from './host-artifact.mjs'

const repository = fileURLToPath(new URL('../../', import.meta.url))
const pinPath = join(repository, 'docs/go-rewrite/macos-graphical-signer.sha256')
const template = join(repository, 'computer-host/native/macos/GoComputerHost.Info.plist')
const encoderPins = join(repository, 'internal/computer/desktop-encoder-pins.json')
const appName = 'Godbot Computer Host.app'
const bundleIdentifier = 'io.github.renjiegod.godbot.computerhost'
const appInfo = 'Contents/Info.plist'
const appBinaryPath = 'Contents/MacOS/godbot'
const appCodeResources = 'Contents/_CodeSignature/CodeResources'
const installManifestName = 'computer-install.json'
const releaseCatalog = 'COMPUTER-SHA256SUMS'
const releaseSignature = releaseCatalog + '.sig'
const releaseArchiveLimit = 160 * 1024 * 1024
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
    throw new Error('Unexpected entry in the macOS Computer Host package: ' + directory)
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

function normalizeLinkeditPadding(data, signedLength) {
  const headerSize = 32
  if (data.length < headerSize || data.readUInt32LE(0) !== 0xfeedfacf) return false
  const cpu = data.readUInt32LE(4)
  const pageSize = cpu === platformCPU.get('darwin-arm64') ? 16_384n
    : cpu === platformCPU.get('darwin-amd64') ? 4_096n : null
  const commandsEnd = headerSize + data.readUInt32LE(20)
  if (!pageSize || commandsEnd > data.length || signedLength <= data.length) return false

  for (let offset = headerSize; offset + 8 <= commandsEnd;) {
    const command = data.readUInt32LE(offset)
    const size = data.readUInt32LE(offset + 4)
    if (size < 8 || offset + size > commandsEnd) return false
    if (command === 0x19 && size === 72 &&
        data.toString('latin1', offset + 8, offset + 24) === '__LINKEDIT\0\0\0\0\0\0') {
      const fileOffset = data.readBigUInt64LE(offset + 40)
      const fileSize = data.readBigUInt64LE(offset + 48)
      if (fileOffset < BigInt(commandsEnd) || fileOffset + fileSize !== BigInt(data.length)) return false
      const roundToPage = length => ((length + pageSize - 1n) / pageSize) * pageSize
      const unsignedSize = roundToPage(fileSize)
      const signedSize = roundToPage(BigInt(signedLength) - fileOffset)
      const vmSize = data.readBigUInt64LE(offset + 32)
      if (vmSize !== unsignedSize && vmSize !== signedSize) return false
      data.writeBigUInt64LE(unsignedSize, offset + 32)
      return true
    }
    offset += size
  }
  return false
}

/** Compare executable bytes after removing the signatures and any signature page padding. */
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
    // codesign can retain a larger __LINKEDIT virtual size when the signature crossed
    // a page boundary. Keep comparing every other byte, including the segment's file size.
    if (!normal[0].equals(normal[1]) &&
        (!normalizeLinkeditPadding(normal[0], first.length) ||
         !normalizeLinkeditPadding(normal[1], second.length) || !normal[0].equals(normal[1]))) {
      throw new Error('Graphical and archived executables are different builds')
    }
    return sha256(normal[0])
  } finally {
    await rm(scratch, { recursive: true, force: true })
  }
}

async function readVerifiedMacEncoder({ encoder, sources, platform }) {
  const pins = JSON.parse(await readRegular(encoderPins, 8192))
  if (platform !== pins.platform) throw new Error('No audited macOS encoder for ' + platform)
  if (!encoder || !sources) throw new Error('The encoder runtime and corresponding source directories are required')

  await onlyEntries(encoder, Object.keys(pins.files))
  const bodies = {}
  for (const [name, expected] of Object.entries(pins.files)) {
    const content = await readRegular(join(encoder, name), expected.bytes)
    if (content.length !== expected.bytes || sha256(content) !== expected.sha256) {
      throw new Error('Frozen macOS encoder checksum mismatch: ' + name)
    }
    bodies[name] = content
  }
  const binary = bodies.ffmpeg
  const manifest = JSON.parse(bodies['manifest.json'])
  const { bytes, sha256: executableSha256 } = pins.files.ffmpeg
  if (!isDeepStrictEqual(manifest, { build: encoderBuild, sha256: executableSha256, bytes }) ||
      pins.build !== encoderBuild || binary.readUInt32LE(0) !== 0xfeedfacf || binary.readUInt32LE(4) !== platformCPU.get(platform) ||
      !((await lstat(join(encoder, 'ffmpeg'))).mode & 0o100)) {
    throw new Error('Invalid executable or encoder manifest for ' + platform)
  }

  const correspondingSources = {}
  const sourceFiles = {}
  for (const { name, sha256: expected } of encoderSources) {
    const source = await readRegular(join(sources, name), 12 * 1024 * 1024)
    if (sha256(source) !== expected) throw new Error('Invalid encoder source archive: ' + name)
    correspondingSources[name] = { bytes: source.length, sha256: expected }
    sourceFiles[name] = source
  }
  const stage = await mkdtemp(join(tmpdir(), 'godbot-verify-ffmpeg-'))
  try {
    const copy = join(stage, 'ffmpeg')
    await writeFile(copy, binary, { flag: 'wx', mode: 0o700 })
    const identifier = '-R=identifier "' + pins.identifier + '"'
    appleTool('codesign', ['--verify', '--strict', '--all-architectures', identifier, '--', copy])
    const dependencies = appleTool('otool', ['-L', copy]).trimEnd().split('\n').slice(1)
    if (!dependencies.length || dependencies.some(line => !/^\s*(?:\/usr\/lib\/|\/System\/Library\/)/u.test(line))) {
      throw new Error('The pinned encoder must use only system libraries')
    }
  } finally {
    await rm(stage, { recursive: true, force: true })
  }
  const provenance = { platform, build: encoderBuild, frozenWebVersion: pins.frozenWebVersion,
    frozenWebArchiveSha256: pins.frozenWebArchiveSha256, appleIdentifier: pins.identifier,
    files: pins.files, correspondingSources, installedRelativePath: 'bundled-encoder/' + executableSha256 + '/ffmpeg' }
  return { provenance, files: bodies, sourceFiles }
}

/** Verify the frozen encoder bytes and corresponding source assets without running it. */
export async function verifyMacEncoderDistribution(options) {
  return (await readVerifiedMacEncoder(options)).provenance
}

/** Verify an installed encoder and the LaunchAgent hint, without loading the service. */
export async function verifyMacEncoderService({ installRoot, servicePlist, provenance }) {
  const pins = JSON.parse(await readRegular(encoderPins, 8192))
  const { bytes, sha256: expected } = pins.files.ffmpeg
  const installedRelativePath = 'bundled-encoder/' + expected + '/ffmpeg'
  if (!isDeepStrictEqual(provenance?.files, pins.files) || provenance.platform !== pins.platform ||
      provenance.installedRelativePath !== installedRelativePath) {
    throw new Error('The service needs the pinned macOS encoder')
  }
  const root = await realpath(installRoot)
  const base = join(root, 'bundled-encoder')
  const version = join(base, expected)
  const executable = join(version, 'ffmpeg')
  const plist = await readRegular(servicePlist, 256 * 1024)
  const stage = await mkdtemp(join(tmpdir(), 'godbot-encoder-service-'))
  try {
    const copy = join(stage, 'service.plist')
    await writeFile(copy, plist, { flag: 'wx', mode: 0o600 })
    const property = readPlist(copy).EnvironmentVariables?.GODBOT_DESKTOP_FFMPEG
    if (property !== executable) throw new Error('LaunchAgent does not bind the pinned bundled encoder')
    for (const directory of [base, version]) {
      if (!(await lstat(directory)).isDirectory()) throw new Error('Unsafe installed encoder directory')
    }
    const file = await lstat(executable)
    if (!file.isFile() || file.uid !== process.getuid() || !(file.mode & 0o100) || file.mode & 0o022 ||
        sha256(await readRegular(executable, bytes)) !== expected) {
      throw new Error('Installed encoder does not match its package')
    }
    return { environmentKey: 'GODBOT_DESKTOP_FFMPEG', installedRelativePath,
      executableSha256: expected, plistSha256: sha256(plist) }
  } finally {
    await rm(stage, { recursive: true, force: true })
  }
}

async function readVerifiedComputerBundle({ bundle, candidate, publisherKey, platform, encoder, sources }) {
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
    const verifiedEncoder = await readVerifiedMacEncoder({ encoder, sources, platform })
    const proof = { schema: 'godbot.macos-computer-bundle.v1', platform, bundleIdentifier,
      version: artifact.version, buildId: artifact.buildId, clientSha256: artifact.clientSha256,
      hostManifestSha256: artifact.manifestSha256, hostArchiveSha256: artifact.archiveSha256,
      hostExecutableSha256: artifact.sha256, normalizedBinarySha256, graphicalLeafSha256: pinned,
      encoder: verifiedEncoder.provenance,
      bundle: {
        [appInfo]: sha256(plist),
        [appBinaryPath]: sha256(appBinary),
        [appCodeResources]: sha256(resources),
      },
    }
    return { proof, app: { [appInfo]: plist, [appBinaryPath]: appBinary, [appCodeResources]: resources },
      encoder: verifiedEncoder.files, sources: verifiedEncoder.sourceFiles }
  } finally {
    await rm(scratch, { recursive: true, force: true })
  }
}

/** Bind a signed graphical bundle to the separately signed host release archive. */
export async function verifyComputerBundle(options) {
  return (await readVerifiedComputerBundle(options)).proof
}

function computerArchiveName(version, platform) {
  return `godbot-computer-${version}-${platform}.tar.gz`
}

function archiveMembers(pins) {
  return new Map([
    ['proof.json', 65536],
    [appName + '/' + appInfo, 65536],
    [appName + '/' + appBinaryPath, binaryLimit],
    [appName + '/' + appCodeResources, 1024 * 1024],
    ...Object.entries(pins.files).map(([name, file]) => ['encoder/' + name, file.bytes]),
    ...encoderSources.map(({ name }) => ['sources/' + name, 12 * 1024 * 1024]),
  ])
}

function releaseTar(args, input, maxBuffer) {
  return execFileSync('/usr/bin/tar', args, { input, maxBuffer, timeout: 60_000, stdio: ['pipe', 'pipe', 'pipe'],
    env: { PATH: '/usr/bin:/bin:/usr/sbin:/sbin', COPYFILE_DISABLE: '1' } })
}

async function writeReleaseAsset(root, name, bytes) {
  const path = join(root, name)
  await mkdir(dirname(path), { recursive: true, mode: 0o700 })
  await writeFile(path, bytes, { flag: 'wx', mode: name.endsWith('/godbot') || name.endsWith('/ffmpeg') ? 0o700 : 0o600 })
}

// Only verified native and encoder bytes may enter the companion release archive.
export async function packComputerRelease(options) {
  const verified = await readVerifiedComputerBundle(options)
  const pins = JSON.parse(await readRegular(encoderPins, 8192))
  const members = archiveMembers(pins)
  const staging = await mkdtemp(join(tmpdir(), 'godbot-pack-mac-desktop-'))
  try {
    await writeReleaseAsset(staging, 'proof.json', JSON.stringify(verified.proof, null, 2) + '\n')
    for (const [prefix, files] of [[appName, verified.app], ['encoder', verified.encoder], ['sources', verified.sources]]) {
      for (const [name, bytes] of Object.entries(files)) await writeReleaseAsset(staging, prefix + '/' + name, bytes)
    }
    const name = computerArchiveName(verified.proof.version, verified.proof.platform)
    const archive = releaseTar(['-C', staging, '-czf', '-', ...members.keys()], undefined, releaseArchiveLimit)
    await writeFile(join(options.output, name), archive, { flag: 'wx', mode: 0o600 })
    return { name, sha256: sha256(archive), proof: verified.proof }
  } finally {
    await rm(staging, { recursive: true, force: true })
  }
}

function decodeReleaseBase64(text, length) {
  const bytes = Buffer.from(text.trim(), 'base64')
  if (bytes.length !== length || bytes.toString('base64') !== text.trim()) throw new Error('Invalid companion key or signature encoding')
  return bytes
}

async function readComputerReleaseArchive(directory, filename, publisherKey) {
  const raw = decodeReleaseBase64(publisherKey, 32)
  const key = createPublicKey({ key: Buffer.concat([Buffer.from('302a300506032b6570032100', 'hex'), raw]), format: 'der', type: 'spki' })
  const catalog = await readRegular(join(directory, releaseCatalog), 512)
  const signature = await readRegular(join(directory, releaseSignature), 256)
  if (!verify(null, catalog, key, decodeReleaseBase64(String(signature), 64))) throw new Error('Invalid companion publisher signature')
  const row = /^([0-9a-f]{64})  ([-.a-zA-Z0-9]+)\n$/u.exec(String(catalog))
  if (row?.[2] !== filename) throw new Error('Signed companion catalog does not name this host version and architecture')
  const archive = await readRegular(join(directory, filename), releaseArchiveLimit)
  if (sha256(archive) !== row[1]) throw new Error('Computer Host companion checksum mismatch')
  return archive
}

async function readVerifiedComputerRelease(options) {
  const { manifest } = await verifyHostManifest(options.candidate, options.publisherKey)
  const pins = JSON.parse(await readRegular(encoderPins, 8192))
  if (options.platform !== pins.platform) throw new Error('No audited macOS encoder for ' + options.platform)
  const filename = computerArchiveName(manifest.version, options.platform)
  const bytes = await readComputerReleaseArchive(options.releaseDirectory, filename, options.publisherKey)
  const members = archiveMembers(pins)
  const archive = (args, limit) => releaseTar(args, bytes, limit)
  const listing = String(archive(['-tzf', '-'], 4000)).trimEnd().split('\n').sort()
  const types = String(archive(['-tvzf', '-'], 8000)).trimEnd().split('\n')
  if (!isDeepStrictEqual(listing, [...members.keys()].sort()) || types.length !== members.size ||
      types.some(entry => !entry.startsWith('-'))) throw new Error('Invalid Computer Host companion archive members')
  const staging = await mkdtemp(join(tmpdir(), 'godbot-unpack-mac-desktop-'))
  try {
    // Materialize bounded, known files only. No archive path is extracted to disk.
    for (const [name, limit] of members) {
      await writeReleaseAsset(staging, name, archive(['-xOzf', '-', name], limit))
    }
    const recorded = JSON.parse(await readRegular(join(staging, 'proof.json'), 65536))
    const verified = await readVerifiedComputerBundle({ ...options, bundle: join(staging, appName),
      encoder: join(staging, 'encoder'), sources: join(staging, 'sources') })
    if (!isDeepStrictEqual(recorded, verified.proof)) throw new Error('Computer Host companion does not match this host candidate')
    return verified
  } finally {
    await rm(staging, { recursive: true, force: true })
  }
}

async function privateInstallParent(requested) {
  const info = await lstat(requested)
  if (!info.isDirectory() || info.uid !== process.getuid() || info.mode & 0o077) {
    throw new Error('The macOS Computer Host needs an existing private installation parent owned by this user')
  }
  const path = await realpath(requested)
  const canonical = await lstat(path)
  if (info.dev !== canonical.dev || info.ino !== canonical.ino) {
    throw new Error('The macOS Computer Host installation parent changed')
  }
  return { path, device: info.dev, inode: info.ino }
}

/** Prepare exactly the verified bytes in a new private directory without loading a service. */
export async function prepareComputerInstall(options) {
  const target = resolve(options.output)
  const parent = await privateInstallParent(dirname(target))
  const output = join(parent.path, basename(target))
  if (/[\x00\r\n]/u.test(output)) throw new Error('Invalid macOS Computer Host installation path')
  const existing = await lstat(output).catch(error => {
    if (error.code !== 'ENOENT') throw error
  })
  if (existing) throw new Error('The macOS Computer Host installation path already exists')
  const verified = await (options.releaseDirectory ? readVerifiedComputerRelease(options) : readVerifiedComputerBundle(options))
  if (!isDeepStrictEqual(await privateInstallParent(dirname(target)), parent)) {
    throw new Error('The macOS Computer Host installation parent changed')
  }

  // mkdir reserves a previously nonexistent path. An existing installation
  // stays intact, including during overlapping prepare requests.
  await mkdir(output, { mode: 0o700 })
  try {
    const proof = verified.proof
    const application = join(output, appName)
    const executable = join(application, appBinaryPath)
    const encoder = join(output, proof.encoder.installedRelativePath)
    for (const [path, data] of Object.entries(verified.app)) {
      const installed = join(application, path)
      await mkdir(dirname(installed), { mode: 0o700, recursive: true })
      await writeFile(installed, data, { flag: 'wx', mode: path === appBinaryPath ? 0o700 : 0o600 })
    }
    await mkdir(dirname(encoder), { mode: 0o700, recursive: true })
    for (const [name, data] of Object.entries(verified.encoder)) {
      await writeFile(join(dirname(encoder), name), data, { flag: 'wx', mode: name === 'ffmpeg' ? 0o700 : 0o600 })
    }

    const plan = { schema: 'godbot.macos-computer-install.v1', proof, application, executable, encoder,
      launchd: {
        ProgramArguments: [executable, 'computer', 'graphical'],
        EnvironmentVariables: { GODBOT_DESKTOP_FFMPEG: encoder },
      },
    }
    // Consumers must ignore an interrupted preparation without the final manifest.
    const pending = join(output, '.' + installManifestName)
    await writeFile(pending, JSON.stringify(plan, null, 2) + '\n', { flag: 'wx', mode: 0o600 })
    await rename(pending, join(output, installManifestName))
    return plan
  } catch (error) {
    await rm(output, { recursive: true, force: true })
    throw error
  }
}

async function main() {
  const [action, ...args] = process.argv.slice(2)
  const { values } = parseArgs({ args, options: {
    binary: { type: 'string' }, output: { type: 'string' }, platform: { type: 'string' },
    bundle: { type: 'string' }, candidate: { type: 'string' }, 'go-publisher-key': { type: 'string' },
    encoder: { type: 'string' }, 'encoder-sources': { type: 'string' },
    'service-plist': { type: 'string' }, 'install-root': { type: 'string' }, 'release-directory': { type: 'string' },
  } })
  if (process.platform !== 'darwin') throw new Error('macOS graphical bundle preparation requires the Apple verification tools')
  if (platformCPU.has(values.platform)) {
    const encoder = values.encoder && resolve(values.encoder)
    const sources = values['encoder-sources'] && resolve(values['encoder-sources'])
    const servicePlist = values['service-plist'] && resolve(values['service-plist'])
    const installRoot = values['install-root'] && resolve(values['install-root'])
    const releaseDirectory = values['release-directory'] && resolve(values['release-directory'])
    if (action === 'stage' && values.binary && values.output && !values.bundle && !values.candidate && !values['go-publisher-key'] &&
        !encoder && !sources && !servicePlist && !installRoot && !releaseDirectory) {
      const result = await stageComputerBundle({ binary: resolve(values.binary), output: resolve(values.output), platform: values.platform })
      console.log(JSON.stringify(result, null, 2))
      return
    }
    let result
    if (action === 'verify' && values.bundle && values.candidate && values['go-publisher-key'] && encoder && sources &&
        !values.binary && !servicePlist && !installRoot && !releaseDirectory) {
      result = await verifyComputerBundle({ bundle: resolve(values.bundle), candidate: resolve(values.candidate),
        publisherKey: await readFile(values['go-publisher-key'], 'utf8'), platform: values.platform, encoder, sources })
    }
    if (action === 'prepare-install' && values.bundle && values.candidate && values['go-publisher-key'] &&
        encoder && sources && values.output && !values.binary && !servicePlist && !installRoot && !releaseDirectory) {
      const plan = await prepareComputerInstall({ bundle: resolve(values.bundle), candidate: resolve(values.candidate),
        publisherKey: await readFile(values['go-publisher-key'], 'utf8'), platform: values.platform, encoder, sources,
        output: resolve(values.output) })
      process.stdout.write(JSON.stringify(plan, null, 2) + '\n')
      return
    }
    if (action === 'pack-release' && values.bundle && values.candidate && values['go-publisher-key'] && encoder && sources &&
        values.output && !values.binary && !servicePlist && !installRoot && !releaseDirectory) {
      const archive = await packComputerRelease({ bundle: resolve(values.bundle), candidate: resolve(values.candidate),
        publisherKey: await readFile(values['go-publisher-key'], 'utf8'), platform: values.platform, encoder, sources,
        output: resolve(values.output) })
      process.stdout.write(JSON.stringify(archive, null, 2) + '\n')
      return
    }
    if (releaseDirectory && values.candidate && values['go-publisher-key'] && !values.bundle && !values.binary &&
        !encoder && !sources && !servicePlist && !installRoot) {
      const options = { releaseDirectory, candidate: resolve(values.candidate),
        publisherKey: await readFile(values['go-publisher-key'], 'utf8'), platform: values.platform }
      if (action === 'verify-release') result = (await readVerifiedComputerRelease(options)).proof
      if (action === 'prepare-install' && values.output) {
        const plan = await prepareComputerInstall({ ...options, output: resolve(values.output) })
        process.stdout.write(JSON.stringify(plan, null, 2) + '\n')
        return
      }
    }
    if (action === 'encoder' && !values.binary && !values.bundle && !values.candidate && !values['go-publisher-key'] && !releaseDirectory &&
        Boolean(servicePlist) === Boolean(installRoot)) {
      const provenance = await verifyMacEncoderDistribution({ encoder, sources, platform: values.platform })
      const service = servicePlist && await verifyMacEncoderService({ installRoot, servicePlist, provenance })
      result = { encoder: provenance, ...(service ? { service } : {}) }
    }
    if (result) {
      const json = JSON.stringify(result, null, 2) + '\n'
      if (values.output) await writeFile(values.output, json, { flag: 'wx', mode: 0o600 })
      process.stdout.write(json)
      return
    }
  }
  throw new Error('Usage: macos-computer-bundle.mjs stage --binary FILE --output NEW_DIR --platform darwin-arm64|darwin-amd64\n' +
    '       macos-computer-bundle.mjs verify --bundle APP --candidate candidate.json --go-publisher-key PUB --platform PLATFORM --encoder DIR --encoder-sources DIR [--output FILE]\n' +
    '       macos-computer-bundle.mjs prepare-install --bundle APP --candidate candidate.json --go-publisher-key PUB --platform PLATFORM --encoder DIR --encoder-sources DIR --output NEW_INSTALL_DIR\n' +
    '       macos-computer-bundle.mjs pack-release --bundle APP --candidate candidate.json --go-publisher-key PUB --platform PLATFORM --encoder DIR --encoder-sources DIR --output DIST\n' +
    '       macos-computer-bundle.mjs verify-release --release-directory DIST --candidate candidate.json --go-publisher-key PUB --platform PLATFORM\n' +
    '       macos-computer-bundle.mjs prepare-install --release-directory DIST --candidate candidate.json --go-publisher-key PUB --platform PLATFORM --output NEW_INSTALL_DIR\n' +
    '       macos-computer-bundle.mjs encoder --platform PLATFORM --encoder DIR --encoder-sources DIR [--service-plist FILE --install-root DIR] [--output FILE]')
}

if (import.meta.main) main().catch(error => { console.error(error.message); process.exitCode = 1 })
