// Capture the application frames at the decoded boundary. The scenario still exercises
// the actual Noise connection and relay, including the handshake and revocation checks.
export function tracePhone(client, trace, pairing) {
  if (!trace) return client
  client.onEvent(({ event, data }) => trace.event('phone', event, data))
  return {
    connect: () => trace.exchange('phone', { method: 'connect', pairing }, async () => {
      await client.connect()
      return { connected: true }
    }),
    rpc(method, args, options) {
      const recorded = method === 'push.key' ? { ...args, key: '<secret>' } : args
      return trace.exchange('phone', { method, args: recorded }, () => client.rpc(method, args, options))
    },
    onEvent: handler => client.onEvent(handler),
    close: () => client.close(),
  }
}
