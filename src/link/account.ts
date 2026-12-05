import { ed25519 } from '@noble/curves/ed25519'
import { scryptAsync } from '@noble/hashes/scrypt'
import { deviceIdFor, fromBase64Url, toBase64Url } from './keys.ts'

export type RelayAccountLinkKind = 'team-host' | 'team-client' | 'workbench-client' | 'computer-host' | 'computer-client'

export interface RelayAccountLink {
  deviceId: string
  identityKey: string
  role: 'host' | 'client'
  kind: RelayAccountLinkKind
  signature: string
  online?: boolean
}

export interface RelayAccountDevice {
  deviceId: string
  name: string
  links: RelayAccountLink[]
  lastSeen: number
}

export interface RelayAccountSession {
  accountId: string
  deviceId: string
  username: string
  token: string
  accountKey: string
  provider?: 'github'
}

export interface RelayGitHubFlow {
  flowToken: string
  authorizationURL: string
  expiresInMs: number
  pollAfterMs: number
}

export type RelayGitHubPoll =
  | { status: 'pending' }
  | { status: 'complete'; session: RelayAccountSession }

export function relayGitHubAuthorizationURL(value: string): string {
  const invalid = () => new Error('The relay returned an invalid GitHub authorization address.')
  let url: URL
  try { url = new URL(value) } catch { throw invalid() }
  const query = url.searchParams
  if (url.origin !== 'https://github.com' || url.pathname !== '/login/oauth/authorize' ||
      url.username || url.password || url.hash || query.has('scope') ||
      ['state', 'client_id', 'code_challenge', 'code_challenge_method'].some(key => query.getAll(key).length !== 1 || !query.get(key)) ||
      query.get('code_challenge_method') !== 'S256') throw invalid()
  return url.href
}

const utf8 = new TextEncoder()
const usernamePattern = /^[a-z0-9][a-z0-9._-]{2,63}$/
const uuidPattern = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/

export async function deriveRelayAccount(server: string, username: string, password: string) {
  const normalized = username.trim().toLowerCase()
  const pass = utf8.encode(password)
  if (!usernamePattern.test(normalized)) throw new Error('Use a username of 3–64 letters, numbers, dots, underscores or hyphens.')
  if (pass.length < 12 || pass.length > 1024) throw new Error('Use a password at least 12 characters long and no longer than 1024 bytes.')
  const salt = utf8.encode(['godbot-relay-account-v1', relayAccountServer(server), normalized].join('\0'))
  const derived = await scryptAsync(pass, salt, { N: 32768, r: 8, p: 1, dkLen: 64 })
  const signingSeed = toBase64Url(derived.subarray(32))
  const accountKey = toBase64Url(ed25519.getPublicKey(derived.subarray(32)))
  const loginProof = toBase64Url(derived.subarray(0, 32))
  derived.fill(0)
  pass.fill(0)
  return { username: normalized, loginProof, accountKey, signingSeed }
}

function linkMessage(accountId: string, accountDeviceId: string, link: Omit<RelayAccountLink, 'signature'>) {
  return utf8.encode(['godbot-account-link-v1', accountId, accountDeviceId, link.deviceId, link.identityKey, link.kind, link.role].join('\0'))
}

export function signRelayAccountLink(signingSeed: string, accountId: string, accountDeviceId: string, link: Omit<RelayAccountLink, 'signature'>): string {
  return toBase64Url(ed25519.sign(linkMessage(accountId, accountDeviceId, link), fromBase64Url(signingSeed)))
}

export function verifyRelayAccountLink(accountKey: string, accountId: string, accountDeviceId: string, link: RelayAccountLink): boolean {
  try {
    if (!uuidPattern.test(accountId) || !uuidPattern.test(accountDeviceId) || deviceIdFor(link.identityKey) !== link.deviceId) return false
    return ed25519.verify(fromBase64Url(link.signature), linkMessage(accountId, accountDeviceId, link), fromBase64Url(accountKey), { zip215: false })
  } catch {
    return false
  }
}

export function relayAccountServer(server: string): string {
  const url = new URL(server.trim())
  if (url.username || url.password || url.search || url.hash || !url.hostname ||
      !['/', '/v1/link', ''].includes(url.pathname) ||
      (url.protocol !== 'wss:' && !(url.protocol === 'ws:' && ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname)))) {
    throw new Error('Enter a secure wss:// Godbot relay address.')
  }
  url.pathname = '/v1/link'
  return url.toString()
}

export async function relayAccountRequest<T>(
  server: string,
  path: string,
  options: { method?: 'GET' | 'POST' | 'PATCH' | 'DELETE'; token?: string; body?: unknown; signal?: AbortSignal } = {},
): Promise<T> {
  if (!/^\/v1\/account\/(register|login|providers|github\/(?:start|complete|flow)|devices(?:\/links|\/[a-f0-9-]{36})?)$/.test(path)) throw new Error('Invalid account endpoint.')
  const url = new URL(relayAccountServer(server))
  url.protocol = url.protocol === 'wss:' ? 'https:' : 'http:'
  url.pathname = path
  const headers: Record<string, string> = { Accept: 'application/json' }
  if (options.token) headers.Authorization = 'Bearer ' + options.token
  if (options.body !== undefined) headers['Content-Type'] = 'application/json'
  const response = await fetch(url.toString(), {
    method: options.method ?? 'GET', headers, redirect: 'error', signal: options.signal,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
  })
  if (response.status === 204) return undefined as T
  if (!response.ok) {
    const messages: Record<number, string> = {
      401: 'The username or password is wrong, or the device has been signed out.',
      403: 'This relay denied account access.',
      404: 'This relay does not support accounts or the device has already been removed.',
      409: 'That username or device is already in use.',
      429: 'Too many account requests. Try again shortly.',
    }
    const failure = await response.json().catch(() => null)
    const code = typeof failure?.code === 'string' && /^[A-Z_]{1,64}$/.test(failure.code) ? failure.code : undefined
    throw Object.assign(new Error(messages[response.status] ?? 'The relay could not complete the account request.'), { status: response.status, code })
  }
  return await response.json() as T
}
