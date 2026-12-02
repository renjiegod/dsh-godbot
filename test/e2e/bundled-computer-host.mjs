import { isAbsolute, join, normalize, relative, sep } from 'node:path'
import { prepareComputerInstall } from '../../scripts/go-rewrite/macos-computer-bundle.mjs'

const platformName = 'darwin-arm64'

export function bundledComputerBlocker({ platform, arch, uid, releaseDirectory, hostManifest }) {
  if (platform !== 'darwin' || arch !== 'arm64' || !uid) return 'The bundled Go host E2E requires a non-root Apple silicon Mac login'
  if (!releaseDirectory || !hostManifest) {
    return 'Pass --go-macos-companion DIR with --artifact and --go-publisher-key to run the bundled Go host E2E'
  }
}

export async function prepareBundledComputerFixture({ scratch, releaseDirectory, hostManifest, publisherKey, artifact },
  prepareInstall = prepareComputerInstall) {
  if (!artifact?.archiveSha256 || !artifact.manifestSha256) throw new Error('The macOS companion needs a verified Go host archive')
  const output = join(scratch, 'prepared-computer')
  const { proof } = await prepareInstall({
    releaseDirectory, candidate: hostManifest, publisherKey, platform: platformName, output,
  })
  const identity = {
    platform: platformName, version: artifact.version, buildId: artifact.buildId, clientSha256: artifact.clientSha256,
    hostArchiveSha256: artifact.archiveSha256, hostManifestSha256: artifact.manifestSha256, hostExecutableSha256: artifact.sha256,
  }
  if (Object.entries(identity).some(([field, value]) => proof?.[field] !== value)) {
    throw new Error('The verified macOS companion does not match the staged Go host')
  }
  return { directory: output, proof }
}

export function bundledComputerHostOptions(options, scratch, directory) {
  const env = options.env ?? {}
  if ('GODBOT_COMPUTER_PREPARED_DESKTOP' in env || 'HOME' in env) throw new Error('The bundled host fixture selects its own local configuration')
  if (!('GODBOT_COMPUTER_HOME' in env)) return options
  const target = env.GODBOT_COMPUTER_HOME
  if (typeof target !== 'string' || !isAbsolute(target) || normalize(target) !== target) {
    throw new Error('The bundled Computer Host target must be inside this case')
  }
  const child = relative(scratch, target)
  if (!child || child === '..' || child.startsWith('..' + sep) || isAbsolute(child)) {
    throw new Error('The bundled Computer Host target must be inside this case')
  }
  return { ...options, env: { ...env, GODBOT_COMPUTER_PREPARED_DESKTOP: directory } }
}
