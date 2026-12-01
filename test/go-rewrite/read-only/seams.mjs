// Controllable stand-ins for what the read-only endpoints reach outside the Host,
// so a reference capture never touches the network or the machine it runs on:
//
// - startOutboundProxy: an HTTPS_PROXY that answers api.github.com itself (TLS with a
//   throwaway CA the Host trusts through NODE_EXTRA_CA_CERTS) and refuses every other
//   destination. `repo-stars` reads GitHub directly, with no URL setting of its own.
// - startUpdateSource: a GitHub-shaped release feed for GODBOT_UPDATE_API. It offers
//   no newer Godbot, and declares a newer verified DSH so `dsh-update-install` has
//   something to install.
// - writeFakeNpm: the `npm` the Host finds first on its controlled PATH, which records
//   the install DSH asks for instead of running it.
// - startMessagesModel: a Messages endpoint whose replies may stream thinking blocks.
//
// Every exchange is recorded, so the reference keeps the real HTTP receipts.
import { execFileSync } from 'node:child_process'
import { createHash, randomUUID } from 'node:crypto'
import { chmod, mkdir, readFile, writeFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { connect as netConnect } from 'node:net'
import { join } from 'node:path'
import { createSecureContext, TLSSocket } from 'node:tls'

const listen = server => new Promise((resolve, reject) => server.once('error', reject).listen(0, '127.0.0.1', () => resolve(server.address().port)))
const closing = server => new Promise((resolve) => { server.close(() => resolve()); server.closeAllConnections?.() })

/** A throwaway CA and a leaf certificate for `hostnames`, made with openssl. */
export async function makeCertificates(dir, hostnames) {
  await mkdir(dir, { recursive: true, mode: 0o700 })
  const ca = join(dir, 'ca')
  const leaf = join(dir, 'leaf')
  const run = args => execFileSync('openssl', args, { stdio: ['ignore', 'ignore', 'pipe'] })
  run(['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2', '-subj', '/CN=Godbot read-only reference CA',
    '-keyout', ca + '.key', '-out', ca + '.pem', '-addext', 'basicConstraints=critical,CA:TRUE', '-addext', 'keyUsage=critical,keyCertSign,cRLSign'])
  run(['req', '-newkey', 'rsa:2048', '-nodes', '-subj', '/CN=' + hostnames[0], '-keyout', leaf + '.key', '-out', leaf + '.csr'])
  await writeFile(leaf + '.ext', [
    'basicConstraints=CA:FALSE', 'keyUsage=digitalSignature,keyEncipherment', 'extendedKeyUsage=serverAuth',
    'subjectAltName=' + hostnames.map(name => 'DNS:' + name).join(','), '',
  ].join('\n'))
  run(['x509', '-req', '-in', leaf + '.csr', '-CA', ca + '.pem', '-CAkey', ca + '.key', '-CAcreateserial', '-days', '2',
    '-out', leaf + '.pem', '-extfile', leaf + '.ext'])
  return { caFile: ca + '.pem', key: await readFile(leaf + '.key'), cert: await readFile(leaf + '.pem') }
}

/**
 * An HTTP(S) proxy for the Host. CONNECT to api.github.com:443 is answered here with
 * `github(request)`; any other destination gets 403 and is recorded as refused.
 */
export async function startOutboundProxy(dir, { github }) {
  const certificates = await makeCertificates(dir, ['api.github.com'])
  const context = createSecureContext({ key: certificates.key, cert: certificates.cert })
  const exchanges = []
  const refused = []
  // The decrypted side: an HTTP server that never listens, fed the TLS sockets.
  const inner = createServer(async (req, res) => {
    const answer = await github({ method: req.method, path: req.url, headers: req.headers })
    exchanges.push({ host: 'api.github.com', method: req.method, path: req.url, userAgent: req.headers['user-agent'] ?? null, status: answer.status, body: answer.body })
    res.writeHead(answer.status, { 'content-type': 'application/json' })
    res.end(JSON.stringify(answer.body))
  })
  const server = createServer((req, res) => {
    // Plain-HTTP proxying is not offered: nothing the Host calls goes out unencrypted.
    refused.push({ method: req.method, target: req.url })
    res.writeHead(403)
    res.end()
  })
  server.on('connect', (req, socket) => {
    const target = String(req.url)
    if (target !== 'api.github.com:443') {
      refused.push({ method: 'CONNECT', target })
      socket.end('HTTP/1.1 403 Forbidden\r\n\r\n')
      return
    }
    socket.write('HTTP/1.1 200 Connection Established\r\n\r\n')
    const tls = new TLSSocket(socket, { isServer: true, secureContext: context })
    inner.emit('connection', tls)
  })
  const port = await listen(server)
  return {
    url: 'http://127.0.0.1:' + port,
    caFile: certificates.caFile,
    exchanges,
    refused,
    env: () => ({ HTTPS_PROXY: 'http://127.0.0.1:' + port, HTTP_PROXY: 'http://127.0.0.1:' + port, NODE_EXTRA_CA_CERTS: certificates.caFile }),
    close: () => closing(server),
  }
}

/** A connectable check that the proxy really refuses what it does not serve. */
export function refusesThrough(proxyUrl, target) {
  const { hostname, port } = new URL(proxyUrl)
  return new Promise((resolve, reject) => {
    const socket = netConnect(Number(port), hostname, () => socket.write(`CONNECT ${target} HTTP/1.1\r\nHost: ${target}\r\n\r\n`))
    socket.once('data', data => { socket.destroy(); resolve(String(data).split('\r\n')[0]) })
    socket.once('error', reject)
  })
}

/**
 * A release feed shaped like GitHub's releases API for GODBOT_UPDATE_API: the current
 * release only (no Godbot update), whose package.json declares `verifiedDsh`.
 */
export async function startUpdateSource(candidate, { verifiedDsh }) {
  const data = await readFile(candidate.path)
  const name = `dsh-godbot-${candidate.version}.tgz`
  const exchanges = []
  let base
  const server = createServer((req, res) => {
    let status = 404
    let body = null
    if (req.url.startsWith('/repos/renjiegod/godbot/releases?') || req.url === '/repos/renjiegod/godbot/releases/latest') {
      const release = {
        tag_name: 'v' + candidate.version, html_url: base + '/releases/tag/v' + candidate.version, draft: false, prerelease: false, body: '',
        assets: [{ name, size: data.length, digest: 'sha256:' + createHash('sha256').update(data).digest('hex'), browser_download_url: base + '/download/' + name }],
      }
      status = 200
      body = req.url.endsWith('/latest') ? release : [release]
    } else if (req.url === '/repos/renjiegod/godbot/contents/package.json?ref=v' + candidate.version) {
      status = 200
      body = { ...candidate.pkg, godbot: { ...candidate.pkg.godbot, verifiedDsh } }
    }
    exchanges.push({ method: req.method, path: req.url, status })
    res.writeHead(status, { 'content-type': 'application/json' })
    res.end(body === null ? '' : JSON.stringify(body))
  })
  base = 'http://127.0.0.1:' + await listen(server)
  return { url: base, exchanges, close: () => closing(server) }
}

/** An `npm` that records its arguments to `log` and exits 0. */
export async function writeFakeNpm(bin, log) {
  const script = join(bin, 'npm')
  await writeFile(script, [
    '#!/bin/sh',
    '# Godbot read-only reference: records what DSH asked npm to install, installs nothing.',
    `printf '%s\\n' "$*" >> '${log.replaceAll("'", "'\\''")}'`,
    'echo "added 1 package (fixture)"',
    'exit 0',
    '',
  ].join('\n'))
  await chmod(script, 0o755)
  return script
}

/**
 * A Messages endpoint. `reply(body, call)` returns text, or blocks of type text,
 * tool_use or thinking. GET …/models lists `models`.
 */
export async function startMessagesModel(observe) {
  const model = { calls: [], models: ['deepseek-flash', 'reference-model-a'], reply: () => 'Reference model acknowledged the request.' }
  const server = createServer(async (req, res) => {
    try {
      const path = req.url?.split('?')[0] ?? ''
      if (req.method === 'GET' && path.endsWith('/models')) {
        res.writeHead(200, { 'content-type': 'application/json' })
        return res.end(JSON.stringify({ data: model.models.map(id => ({ id, type: 'model', display_name: id })) }))
      }
      if (req.method !== 'POST' || !path.endsWith('/messages')) {
        res.writeHead(404)
        return res.end()
      }
      const parts = []
      for await (const chunk of req) parts.push(chunk)
      const body = JSON.parse(Buffer.concat(parts))
      const call = { id: randomUUID(), sessionId: req.headers['x-godbot-session-id'] ?? req.headers['x-deepseek-harness-session-id'], body }
      model.calls.push(call)
      observe?.(call)
      const output = await model.reply(body, call)
      const blocks = typeof output === 'string' ? [{ type: 'text', text: output }] : output
      const usage = { input_tokens: Math.ceil(JSON.stringify(body.messages).length / 4), output_tokens: Math.ceil(JSON.stringify(blocks).length / 4) }
      const message = { id: call.id, type: 'message', model: body.model, role: 'assistant' }
      const stopReason = blocks.some(block => block.type === 'tool_use') ? 'tool_use' : 'end_turn'
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' })
      const send = event => res.write('event: ' + event.type + '\ndata: ' + JSON.stringify(event) + '\n\n')
      send({ type: 'message_start', message: { ...message, content: [], usage: { ...usage, output_tokens: 0 } } })
      for (const [index, block] of blocks.entries()) {
        if (block.type === 'text') {
          send({ type: 'content_block_start', index, content_block: { type: 'text', text: '' } })
          send({ type: 'content_block_delta', index, delta: { type: 'text_delta', text: block.text } })
        } else if (block.type === 'thinking') {
          send({ type: 'content_block_start', index, content_block: { type: 'thinking', thinking: '', signature: '' } })
          // Spread over time, so the stream records a measurable thinking span.
          for (const piece of block.thinking.match(/.{1,40}/gsu) ?? ['']) {
            send({ type: 'content_block_delta', index, delta: { type: 'thinking_delta', thinking: piece } })
            await new Promise(resolve => setTimeout(resolve, block.pieceMs ?? 60))
          }
          send({ type: 'content_block_delta', index, delta: { type: 'signature_delta', signature: 'reference-signature' } })
        } else if (block.type === 'tool_use') {
          send({ type: 'content_block_start', index, content_block: { type: 'tool_use', id: block.id ?? 'toolu_' + randomUUID().replaceAll('-', ''), name: block.name, input: {} } })
          send({ type: 'content_block_delta', index, delta: { type: 'input_json_delta', partial_json: JSON.stringify(block.input) } })
        } else {
          throw new Error('Unsupported reference block ' + block.type)
        }
        send({ type: 'content_block_stop', index })
      }
      send({ type: 'message_delta', delta: { stop_reason: stopReason, stop_sequence: null }, usage: { output_tokens: usage.output_tokens } })
      send({ type: 'message_stop' })
      res.end()
    } catch (error) {
      model.error = error
      if (!res.headersSent) res.writeHead(500)
      res.end()
    }
  })
  model.url = 'http://127.0.0.1:' + await listen(server) + '/v1'
  model.close = () => closing(server)
  return model
}
