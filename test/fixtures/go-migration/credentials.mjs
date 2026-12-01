// Validation adapted from @deepseek-ai/dsh-credentials-local and dsh-credentials
// 0.2.2-rc.1 / rc.5. Copyright (c) 2026 DeepSeek (MIT); see licenses/dsh-MIT.txt.
// The dsh credentials document (`<DSH_HOME>/.credentials.yaml`) as the dsh versions
// behind the fixtures read it, and the synthetic document each fixture carries.
//
// Layout (dsh-credentials-local, document version 1). parseCredentialsDocument and
// everything it calls are byte-identical in @deepseek-ai/dsh-credentials-local
// 0.2.2-rc.1 (Godbot 0.1.0) and 0.2.2-rc.5 (Godbot 0.2.70 and 0.2.71), as are the
// name patterns in @deepseek-ai/dsh-credentials:
//
//   version: 1
//   refs:                      # credential ref → the secret itself, a non-empty string
//     DEEPSEEK_API_KEY: <key>
//   records:                   # '<scope>/<id>' → a tagged record
//     client-connection/browser-session: { kind: grant, payload: { version: 1, secret: <32-byte base64url> } }
//
// A provider names its ref in its profile config (`apiKeyEnv`, the DeepSeek plugin
// defaults to DEEPSEEK_API_KEY) and dsh resolves that ref from `refs`.
import { createHash } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { existsSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'
import yaml from 'js-yaml'

const REF_PATTERN = /^[A-Za-z_][A-Za-z0-9_]*$/
const KEY_SEGMENT_PATTERN = /^[a-z][a-z0-9-]*$/
const DOCUMENT_VERSION = 1
const RECORD_FIELDS = { 'api-key': ['kind', 'key', 'env'], grant: ['kind', 'payload'] }

const fail = (message, Type = Error) => { throw new Type(`credentials-local: ${message}`) }

function credentialRef(value) {
  if (!REF_PATTERN.test(value)) fail(`credential ref "${value}" must match ${REF_PATTERN}`, TypeError)
}

function credentialKey(value) {
  const segments = value.split('/')
  if (segments.length !== 2) fail(`credential key "${value}" must be "<scope>/<id>"`, TypeError)
  for (const segment of segments) if (!KEY_SEGMENT_PATTERN.test(segment)) fail(`credential key segment "${segment}" must match ${KEY_SEGMENT_PATTERN}`, TypeError)
}

function section(value, name, filename) {
  if (value === undefined || value === null) return {}
  if (typeof value !== 'object' || Array.isArray(value)) fail(`"${name}" in ${filename} must be a mapping`, TypeError)
  return value
}

function jsonValue(where, value, seen = new Set()) {
  if (value === null || typeof value === 'string' || typeof value === 'boolean') return
  if (typeof value === 'number') {
    if (Number.isFinite(value)) return
    fail(`${where} holds a non-finite number`, TypeError)
  }
  if (typeof value === 'object' && (Object.getPrototypeOf(value) === Object.prototype || Array.isArray(value))) {
    if (seen.has(value)) fail(`${where} is cyclic`, TypeError)
    seen.add(value)
    for (const nested of Object.values(value)) jsonValue(where, nested, seen)
    seen.delete(value)
    return
  }
  fail(`${where} holds a value JSON cannot represent`, TypeError)
}

function record(key, value, filename) {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) fail(`record "${key}" in ${filename} must be a mapping`, TypeError)
  const { kind } = value
  if (kind === undefined) fail(`record "${key}" in ${filename} has no kind`)
  const allowed = RECORD_FIELDS[kind]
  if (allowed === undefined) fail(`record "${key}" in ${filename} has unknown kind ${JSON.stringify(kind)}`)
  for (const field of Object.keys(value)) if (!allowed.includes(field)) fail(`record "${key}" in ${filename} has unknown field "${field}"`)
  if (kind === 'api-key') {
    if (value.key !== undefined && (typeof value.key !== 'string' || value.key.length === 0)) fail(`record "${key}" in ${filename} has a non-string or empty key`, TypeError)
    if (value.env !== undefined) {
      if (typeof value.env !== 'object' || value.env === null || Array.isArray(value.env)) fail(`record "${key}" in ${filename} has a non-mapping env`, TypeError)
      for (const [name, envValue] of Object.entries(value.env)) {
        credentialRef(name)
        if (typeof envValue !== 'string' || envValue.length === 0) fail(`record "${key}" env "${name}" in ${filename} must be a non-empty string`, TypeError)
      }
    }
    return value
  }
  if (!('payload' in value)) fail(`record "${key}" in ${filename} has no payload`)
  jsonValue(`record "${key}" payload in ${filename}`, value.payload)
  return value
}

/**
 * The checks dsh-credentials-local 0.2.2-rc.1 and rc.5 apply in
 * parseCredentialsDocument, for environments without the original package. The
 * fixture tests run the original as well wherever it is installed.
 * @returns {{ refs: Map<string, string>, records: Map<string, object>, ignoredKeys: string[] }}
 */
export function parseCredentialsDocument(text, filename) {
  let root
  try {
    root = yaml.load(text) ?? {}
  } catch (error) {
    fail(`invalid document at ${filename}: ${error.reason ?? error.name}`)
  }
  if (typeof root !== 'object' || root === null || Array.isArray(root)) fail(`${filename} must be a mapping`, TypeError)
  const keys = Object.keys(root)
  if (keys.length === 0) return { refs: new Map(), records: new Map(), ignoredKeys: [] }
  if (!('version' in root)) fail(`${filename} uses the pre-release flat layout`)
  if (root.version !== DOCUMENT_VERSION) fail(`${filename} declares version ${JSON.stringify(root.version)}; this build reads version ${DOCUMENT_VERSION}`)
  const refs = new Map()
  for (const [key, value] of Object.entries(section(root.refs, 'refs', filename))) {
    credentialRef(key)
    if (typeof value !== 'string') fail(`the value for "${key}" in ${filename} must be a string`, TypeError)
    if (value.length === 0) fail(`the value for "${key}" in ${filename} is empty; remove the key instead`)
    refs.set(key, value)
  }
  const records = new Map()
  for (const [key, value] of Object.entries(section(root.records, 'records', filename))) {
    credentialKey(key)
    records.set(key, record(key, value, filename))
  }
  return { refs, records, ignoredKeys: keys.filter(key => !['version', 'refs', 'records'].includes(key)) }
}

/**
 * The original parsers available here: each path in GODBOT_DSH_CREDENTIALS_LIBS
 * (separated by the platform's path delimiter; a dsh-credentials-local package
 * directory or its lib/index.js), and the one inside a global `dsh` install
 * (the CI test job installs the verified dsh globally).
 * @returns {Promise<{ version: string, path: string, parse: Function }[]>}
 */
export async function originalCredentialParsers() {
  const candidates = (process.env.GODBOT_DSH_CREDENTIALS_LIBS ?? '').split(process.platform === 'win32' ? ';' : ':').filter(Boolean)
  try {
    const globalRoot = execFileSync('npm', ['root', '-g'], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'], timeout: 10_000 }).trim()
    candidates.push(join(globalRoot, '@deepseek-ai', 'dsh', 'node_modules', '@deepseek-ai', 'dsh-credentials-local'))
  } catch { /* no npm on PATH: the env list only */ }
  const found = []
  for (const candidate of candidates) {
    const dir = candidate.endsWith('.js') ? join(candidate, '..', '..') : candidate
    const lib = candidate.endsWith('.js') ? candidate : join(candidate, 'lib', 'index.js')
    if (!existsSync(lib) || found.some(entry => entry.path === lib)) continue
    const { version } = JSON.parse(readFileSync(join(dir, 'package.json'), 'utf8'))
    const { parseCredentialsDocument: parse } = await import(pathToFileURL(lib).href)
    if (typeof parse === 'function') found.push({ version, path: lib, parse })
  }
  return found
}

// ---------------------------------------------------------------------------
// The synthetic document

const base64url = bytes => Buffer.from(bytes).toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')

/** Each provider the fixture profile configures, with the ref it reads its key from. */
export const FIXTURE_PROVIDERS = [
  { plugin: 'llm-deepseek', provider: 'deepseek', ref: 'DEEPSEEK_API_KEY' },
  { plugin: 'llm-pi-ai', provider: 'fixture-openai', ref: 'FIXTURE_OPENAI_KEY' },
  { plugin: 'llm-pi-ai', provider: 'fixture-responses', ref: 'FIXTURE_RESPONSES_KEY' },
]

/** The synthetic key a provider's ref holds in one fixture version: it names both. */
export const fixtureKey = (provider, versionTag) => `synthetic-${provider}-${versionTag.replace(/\./g, '')}-key`

/** The browser session secret dsh's client connection keeps: 32 deterministic bytes. */
export const fixtureBrowserSecret = versionTag => base64url(createHash('sha256').update(`godbot-fixture-browser-session:${versionTag}`).digest())

/** The `.credentials.yaml` text of one fixture version, in the layout its dsh writes. */
export function credentialsDocumentText(versionTag) {
  return [
    'version: 1',
    'records:',
    '  client-connection/browser-session:',
    '    kind: grant',
    '    payload:',
    '      version: 1',
    `      secret: ${fixtureBrowserSecret(versionTag)}`,
    'refs:',
    ...FIXTURE_PROVIDERS.map(({ provider, ref }) => `  ${ref}: ${fixtureKey(provider, versionTag)}`),
    '',
  ].join('\n')
}

/**
 * Which ref each provider of a profile's cordis.patch.yml reads its key from:
 * the DeepSeek plugin's `apiKeyEnv` (default DEEPSEEK_API_KEY) and each pi-ai
 * provider's `apiKeyEnv`.
 */
export function providerRefs(cordis) {
  const out = []
  for (const entry of cordis) {
    if (entry?.id === 'llm-deepseek') out.push({ plugin: entry.id, provider: 'deepseek', ref: entry.config?.apiKeyEnv ?? 'DEEPSEEK_API_KEY' })
    if (entry?.id === 'llm-pi-ai') {
      for (const [provider, profile] of Object.entries(entry.config?.providers ?? {})) out.push({ plugin: entry.id, provider, ref: profile.apiKeyEnv })
    }
  }
  return out
}
