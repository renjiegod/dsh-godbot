// Modified for Godbot. See THIRD_PARTY_NOTICES.
import {
  ACCOUNT_CAPABILITY,
  MAX_PUSH_HOSTS,
  PROTOCOL_VERSION,
  PUSH_CAPABILITY,
  acceptNegotiatedCapabilities,
  createControlFrame,
  decodeControlFrame,
  encodeControlFrame,
  type ConnectAcceptedPayload,
  type ConnectRequestPayload,
  type ControlFrameByteLimits,
  type ControlFrameType,
  type HelloAckPayload,
  type HelloPayload,
  type PushRegisterPayload,
  type PushResult,
  type PushResultPayload,
  type RelayPayload,
  type SecureHandshakePayload,
  type TransportStats,
} from './frames.ts'
import { fromBase64Url, toBase64Url } from './keys.ts'
import { BaseTransport, type SecureHandshakeTransport, waitForRelayCapacity } from './transport.ts'

export interface RelayTransportOptions {
  deviceId: string
  identityKey: string
  accessToken: string
  accountToken?: string
  targetDeviceId: string
  capabilities?: string[]
  handshakeTimeoutMs?: number
  /** How often a ready socket's silence is checked; default 5 s. */
  watchdogIntervalMs?: number
  /** Silence after which a ready socket is probed; default 15 s. */
  watchdogSilenceMs?: number
  /** Silence after a probe that declares the link dead; default 10 s. */
  probeTimeoutMs?: number
  createSocket?: (url: string) => WebSocket
  /** Offer the push extension, so registerPush() works when the Server supports it. */
  push?: boolean
}

const RELAY_CAPABILITY = 'transport.relay'
const PUSH_RESULT_TIMEOUT_MS = 10_000

/** Client side of the Server's Relay: the Server only forwards ciphertext. */
export class RelayTransport extends BaseTransport implements SecureHandshakeTransport {
  private readonly handshakeHandlers = new Set<(step: number, data: Uint8Array) => void>()
  private socket?: WebSocket
  private bytesSent = 0
  private bytesReceived = 0
  private connectionId?: string
  private relayCounter = 0
  /** Why the Host or Server dropped a connection that was already set up, such as a phone no longer paired. */
  closeReason?: Error
  private readyResolve?: () => void
  private readyReject?: (error: Error) => void
  private handshakeTimer?: ReturnType<typeof setTimeout>
  private controlFrameLimits: ControlFrameByteLimits = {}
  /** Last frame heard from the current socket, unanswered probe start/last ping timestamps (0 = none), and its timer. */
  private lastHeard = 0
  private probeAt = 0
  private pingSentAt = 0
  private probeDeadline = 0
  private probeTimer?: ReturnType<typeof setTimeout>
  /** Ends the current socket (reports its close once, without waiting for its close event). */
  private endCurrent?: (reason?: Error, emit?: boolean) => void
  private readonly url: string
  private readonly options: RelayTransportOptions
  private pushNegotiated = false
  private readonly pushWaiters = new Map<string, { resolve: (result: PushResult) => void, timer: ReturnType<typeof setTimeout> }>()

  constructor(url: string, options: RelayTransportOptions) {
    super()
    this.url = url
    this.options = options
  }

  async connect(): Promise<void> {
    if (this.socket !== undefined) return
    this.socket = this.options.createSocket?.(this.url) ?? new WebSocket(this.url)
    this.controlFrameLimits = {}
    this.relayCounter = 0
    this.closeReason = undefined
    this.socket.binaryType = 'arraybuffer'
    await new Promise<void>((resolve, reject) => {
      this.readyResolve = resolve
      this.readyReject = reject
      this.handshakeTimer = setTimeout(
        () => this.failConnection(Object.assign(new Error('Relay control handshake timed out'), { code: 'SERVER_UNREACHABLE' })),
        this.options.handshakeTimeoutMs ?? 10_000,
      )
      const socket = this.socket!
      // Every event from this socket counts only while it is still the current
      // one: a timed-out or replaced socket may still deliver late events, and
      // a stale close must never clear the live connection.
      const stale = () => this.socket !== socket
      // Giving up on this socket reports its close at once — on a half-open
      // link the socket's own close event can take minutes to arrive.
      let ended = false
      let watchdog: ReturnType<typeof setInterval> | undefined
      const endSocket = (reason?: Error, emit = true) => {
        if (ended) return
        ended = true
        this.settlePushes()
        if (reason !== undefined) this.closeReason = reason
        socket.close()
        if (this.socket === socket) {
          this.socket = undefined
          this.connectionId = undefined
          this.endCurrent = undefined
        }
        if (watchdog !== undefined) clearInterval(watchdog)
        this.clearProbe()
        if (emit) this.emitClose()
      }
      this.endCurrent = endSocket
      this.lastHeard = Date.now()
      this.clearProbe()
      socket.onmessage = event => { if (!stale()) { this.lastHeard = Date.now(); this.clearProbe(); this.handleSocketMessage(event.data) } }
      socket.onopen = () => {
        if (stale()) return
        this.sendControl('hello', {
          role: 'client',
          deviceId: this.options.deviceId,
          identityKey: this.options.identityKey,
          accessToken: this.options.accessToken,
          accountToken: this.options.accountToken,
          protocols: [PROTOCOL_VERSION],
          capabilities: this.offeredCapabilities(),
        } satisfies HelloPayload)
      }
      socket.onerror = () => { if (!stale()) this.failConnection(Object.assign(new Error(`RelayTransport failed to connect to ${this.url}`), { code: 'SERVER_UNREACHABLE' })) }
      socket.onclose = () => {
        if (ended) return
        // Only a newer socket makes this close stale: a socket that
        // failConnection or close() cleared still has to report the close.
        if (this.socket !== undefined && stale()) return
        ended = true
        this.settlePushes()
        if (watchdog !== undefined) clearInterval(watchdog)
        this.clearProbe()
        if (this.readyReject !== undefined) this.failConnection(Object.assign(new Error('Relay control channel closed before it was ready'), { code: 'SERVER_UNREACHABLE' }))
        this.socket = undefined
        this.connectionId = undefined
        this.emitClose()
      }
      watchdog = setInterval(() => {
        if (ended || this.socket !== socket || this.connectionId === undefined) return
        const now = Date.now()
        if (this.probeAt > 0) {
          if (now - Math.max(this.lastHeard, this.probeAt) >= (this.options.probeTimeoutMs ?? 10_000)) {
            endSocket(Object.assign(new Error('The Server stopped answering'), { code: 'SERVER_UNREACHABLE' }))
          }
          return
        }
        if (now - this.lastHeard >= (this.options.watchdogSilenceMs ?? 15_000)) this.probeNow()
      }, this.options.watchdogIntervalMs ?? 5_000)
    })
  }

  async send(data: Uint8Array): Promise<void> {
    if (this.socket?.readyState !== 1) throw new Error('relay transport is not connected')
    if (this.connectionId === undefined) throw new Error('relay connection has not been authorized')
    const socket = this.socket
    const frame = encodeControlFrame(createControlFrame('relay', {
      connectionId: this.connectionId,
      targetDeviceId: this.options.targetDeviceId,
      counter: this.relayCounter,
      ciphertext: toBase64Url(data),
    } satisfies RelayPayload), this.controlFrameLimits)
    await waitForRelayCapacity(socket, new TextEncoder().encode(frame).byteLength)
    socket.send(frame)
    this.bytesSent += data.byteLength
    this.relayCounter += 1
  }

  connectionInfo(): { connectionId: string; localDeviceId: string; remoteDeviceId: string } {
    if (this.connectionId === undefined) throw new Error('relay connection has not been authorized')
    return {
      connectionId: this.connectionId,
      localDeviceId: this.options.deviceId,
      remoteDeviceId: this.options.targetDeviceId,
    }
  }

  async sendHandshake(step: number, data: Uint8Array): Promise<void> {
    if (this.socket?.readyState !== 1 || this.connectionId === undefined) {
      throw new Error('relay connection has not been authorized')
    }
    this.sendControl('secure.handshake', {
      connectionId: this.connectionId,
      targetDeviceId: this.options.targetDeviceId,
      step,
      data: toBase64Url(data),
    } satisfies SecureHandshakePayload)
  }

  /** Whether the Server took the push extension on the current connection. */
  get pushAvailable(): boolean { return this.pushNegotiated }

  /**
   * Tells the Server this phone's FCM token (null to forget it) and which computers may push to
   * it. Resolves with the Server's answer; never throws.
   */
  registerPush(token: string | null, hosts: string[]): Promise<PushResult> {
    if (!this.pushNegotiated || this.socket?.readyState !== 1) return Promise.resolve({ ok: false, code: 'PUSH_UNAVAILABLE' })
    const unique = [...new Set(hosts)].slice(0, MAX_PUSH_HOSTS)
    let id: string
    try { id = this.sendControl('push.register', { token, hosts: unique } satisfies PushRegisterPayload) }
    catch { return Promise.resolve({ ok: false, code: 'PUSH_UNAVAILABLE' }) }
    return new Promise(resolve => {
      const timer = setTimeout(() => {
        this.pushWaiters.delete(id)
        resolve({ ok: false, code: 'TIMEOUT' })
      }, PUSH_RESULT_TIMEOUT_MS)
      this.pushWaiters.set(id, { resolve, timer })
    })
  }

  private settlePushes(): void {
    this.pushNegotiated = false
    for (const [id, waiter] of this.pushWaiters) {
      clearTimeout(waiter.timer)
      this.pushWaiters.delete(id)
      waiter.resolve({ ok: false, code: 'CONNECTION_FAILED' })
    }
  }

  onHandshake(cb: (step: number, data: Uint8Array) => void): () => void {
    this.handshakeHandlers.add(cb)
    return () => this.handshakeHandlers.delete(cb)
  }

  /** Ask the Server for a liveness reply now; a dead socket ends itself promptly. */
  probe(timeoutMs?: number): void {
    const socket = this.socket
    if (socket === undefined || this.connectionId === undefined) return
    if (socket.readyState > 1) {
      this.endCurrent?.(Object.assign(new Error('The connection to the Server closed'), { code: 'SERVER_UNREACHABLE' }))
      return
    }
    if (socket.readyState !== 1) return
    const limit = timeoutMs ?? (this.options.probeTimeoutMs ?? 10_000)
    const now = Date.now()
    if (this.probeAt === 0 || now - this.pingSentAt >= Math.min(limit, 1_000)) this.probeNow(now)
    const deadline = now + limit
    if (this.probeTimer !== undefined && deadline >= this.probeDeadline) return
    if (this.probeTimer !== undefined) clearTimeout(this.probeTimer)
    this.probeDeadline = deadline
    this.probeTimer = setTimeout(() => {
      this.probeTimer = undefined
      this.probeDeadline = 0
      if (this.socket !== socket || this.probeAt === 0) return
      // Incoming frames already clear probeAt via socket.onmessage; reaching this
      // deadline means zero bytes arrived since the first unanswered probe.
      this.endCurrent?.(Object.assign(new Error('The Server stopped answering'), { code: 'SERVER_UNREACHABLE' }))
    }, Math.max(0, limit))
  }

  private clearProbe(): void {
    this.probeAt = 0
    this.pingSentAt = 0
    this.probeDeadline = 0
    if (this.probeTimer !== undefined) {
      clearTimeout(this.probeTimer)
      this.probeTimer = undefined
    }
  }

  private probeNow(now = Date.now()): void {
    if (this.socket === undefined) return
    if (this.probeAt === 0) this.probeAt = now
    this.pingSentAt = now
    // Runs from a timer: a throw here would be uncaught (a redbox on the phone).
    try { this.sendControl('ping', { nonce: now }) }
    catch { this.endCurrent?.(Object.assign(new Error('The Server stopped answering'), { code: 'SERVER_UNREACHABLE' })) }
  }

  async close(): Promise<void> {
    this.clearHandshake()
    this.clearProbe()
    const end = this.endCurrent
    if (end !== undefined) { end(); return }
    this.socket?.close()
    this.socket = undefined
    this.connectionId = undefined
  }

  getStats(): TransportStats {
    const connected = this.socket?.readyState === 1
    return { mode: connected ? 'Relay' : 'Disconnected', connected, bytesSent: this.bytesSent, bytesReceived: this.bytesReceived }
  }

  private offeredCapabilities(): string[] {
    const base = this.options.capabilities ?? [RELAY_CAPABILITY]
    const capabilities = this.options.push === true && !base.includes(PUSH_CAPABILITY) ? [...base, PUSH_CAPABILITY] : base
    return this.options.accountToken && !capabilities.includes(ACCOUNT_CAPABILITY) ? [...capabilities, ACCOUNT_CAPABILITY] : capabilities
  }

  private handleSocketMessage(raw: unknown): void {
    try {
      if (typeof raw !== 'string') throw new Error('Relay control frames must be text JSON')
      const frame = decodeControlFrame(raw, this.controlFrameLimits)
      if (frame.type === 'hello.ack') {
        const payload = frame.payload as Partial<HelloAckPayload>
        if (payload.protocol !== PROTOCOL_VERSION) throw new Error('Server selected an unsupported protocol version')
        const negotiated = acceptNegotiatedCapabilities(this.offeredCapabilities(), payload.capabilities)
        this.controlFrameLimits = {
          maxControlFrameBytes: payload.maxControlFrameBytes,
          maxRelayFrameBytes: payload.maxRelayFrameBytes,
        }
        if (!negotiated.includes(RELAY_CAPABILITY)) throw new Error('Server did not negotiate the required Relay capability')
        if (this.options.accountToken && !negotiated.includes(ACCOUNT_CAPABILITY)) throw new Error('The relay did not authenticate this account device')
        this.pushNegotiated = negotiated.includes(PUSH_CAPABILITY)
        const request: ConnectRequestPayload = { hostDeviceId: this.options.targetDeviceId }
        if (this.options.accountToken) request.account = true
        this.sendControl('connect.request', request)
        return
      }
      if (frame.type === 'push.result') {
        const payload = frame.payload as Partial<PushResultPayload>
        const waiter = typeof payload.ref === 'string' ? this.pushWaiters.get(payload.ref) : undefined
        if (waiter !== undefined) {
          clearTimeout(waiter.timer)
          this.pushWaiters.delete(payload.ref!)
          waiter.resolve(payload.ok === true ? { ok: true } : { ok: false, code: typeof payload.code === 'string' ? payload.code : 'PUSH_FAILED' })
        }
        return
      }
      if (frame.type === 'connect.accepted') {
        const payload = frame.payload as Partial<ConnectAcceptedPayload>
        if (typeof payload.connectionId !== 'string' || payload.connectionId.length === 0) {
          throw new Error('connect.accepted did not include a connectionId')
        }
        this.connectionId = payload.connectionId
        this.finishConnection()
        return
      }
      if (frame.type === 'connect.rejected' || frame.type === 'error') {
        const payload = frame.payload as { message?: unknown; code?: unknown }
        const message = typeof payload.message === 'string' ? payload.message : 'Server rejected the relay connection'
        throw Object.assign(new Error(message), { code: payload.code })
      }
      if (frame.type === 'relay') {
        const payload = frame.payload as Partial<RelayPayload>
        if (payload.connectionId !== this.connectionId
          || payload.targetDeviceId !== this.options.deviceId
          || !Number.isSafeInteger(payload.counter)
          || typeof payload.ciphertext !== 'string') {
          throw new Error('Received a relay frame for an unknown connection')
        }
        const data = fromBase64Url(payload.ciphertext)
        this.bytesReceived += data.byteLength
        this.emit(data)
        return
      }
      if (frame.type === 'secure.handshake') {
        const payload = frame.payload as Partial<SecureHandshakePayload>
        if (payload.connectionId !== this.connectionId
          || payload.targetDeviceId !== this.options.deviceId
          || !Number.isSafeInteger(payload.step)
          || typeof payload.data !== 'string') {
          throw new Error('Received a secure handshake frame for an unknown connection')
        }
        const data = fromBase64Url(payload.data)
        for (const handler of this.handshakeHandlers) handler(payload.step!, data)
        return
      }
      if (frame.type === 'ping') this.sendControl('pong', frame.payload)
    } catch (error) {
      this.failConnection(error instanceof Error ? error : new Error('Invalid relay control frame'))
    }
  }

  /** Sends one control frame and returns its id. */
  private sendControl(type: ControlFrameType, payload: unknown): string {
    if (this.socket?.readyState !== 1) throw new Error('relay control socket is not open')
    const frame = createControlFrame(type, payload)
    this.socket.send(encodeControlFrame(frame, this.controlFrameLimits))
    return frame.id
  }

  private finishConnection(): void {
    this.clearHandshake()
    this.readyResolve?.()
    this.readyResolve = undefined
    this.readyReject = undefined
  }

  private failConnection(error: Error): void {
    this.clearHandshake()
    const reject = this.readyReject
    this.readyResolve = undefined
    this.readyReject = undefined
    if (reject === undefined) {
      // Already ready: giving up on the socket is a close, reported at once.
      const end = this.endCurrent
      if (end !== undefined) { end(error); return }
      this.closeReason = error
      this.socket?.close()
      this.socket = undefined
      this.connectionId = undefined
      return
    }
    reject(error)
    // A socket that never became ready is ended quietly — its late close
    // event must not be reported as a dropped connection.
    const end = this.endCurrent
    if (end !== undefined) { end(undefined, false); return }
    this.socket?.close()
    this.socket = undefined
    this.connectionId = undefined
  }

  private clearHandshake(): void {
    if (this.handshakeTimer !== undefined) clearTimeout(this.handshakeTimer)
    this.handshakeTimer = undefined
  }
}
