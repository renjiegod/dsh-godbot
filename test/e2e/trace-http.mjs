import { setTimeout as delay } from 'node:timers/promises'

function bodyOf(text) {
  if (!text) return undefined
  try { return JSON.parse(text) } catch { return { text } }
}

async function payload(response, contentType) {
  // Assets and arbitrary downloads do not belong to the contract trace.
  if (typeof contentType !== 'string' || !/^(?:application\/(?:[^;]+\+)?json|text\/plain)(?:;|$)/iu.test(contentType)) return undefined
  return bodyOf(await response.text())
}

export function tapBrowser(context, origin, trace) {
  const requests = new WeakMap()
  context.on('request', request => {
    const url = new URL(request.url())
    if (url.origin !== origin || !/^\/(?:api\/(?:godbot(?:\/|Team\/)|dsBot\/)|share\/api\/)/u.test(url.pathname)) return
    if (url.pathname.endsWith('/feed')) return // the authenticated feed tap records frames
    requests.set(request, trace.begin('browser', { method: request.method(), path: url.pathname + url.search, body: bodyOf(request.postData()) }))
  })
  context.on('requestfailed', request => {
    requests.get(request)?.({ transportError: request.failure()?.errorText ?? 'request-failed' })
  })
  context.on('response', response => {
    const finish = requests.get(response.request())
    if (!finish) return
    const status = response.status()
    trace.wait(payload(response, response.headers()['content-type'])
      .then(body => finish({ status, body }))
      // Aborted reads during navigation keep the observed HTTP status.
      .catch(() => finish({ status, bodyUnavailable: true })))
  })
}

export async function postJson(context, origin, path, data, options, trace) {
  const finish = trace?.begin('http', { method: 'POST', path, body: data })
  try {
    const response = await context.request.post(origin + path, { data, headers: { Origin: origin }, ...options })
    if (finish) finish({ status: response.status(), body: await payload(response, response.headers()['content-type']) })
    return response
  } catch (error) {
    finish?.({ transportError: error.code ?? error.name })
    throw error
  }
}

export async function fetchObserved(url, options, trace) {
  if (!trace) return fetch(url, options)
  const finish = trace.begin('http', { method: options?.method ?? 'GET', path: new URL(url).pathname, body: bodyOf(options?.body) })
  try {
    const response = await fetch(url, options)
    trace.wait(payload(response.clone(), response.headers.get('content-type')).then(body => finish({ status: response.status, body })))
    return response
  } catch (error) {
    finish({ transportError: error.code ?? error.name })
    throw error
  }
}

// The playback browser may never open the board. A separate authenticated feed observes
// the same public SSE stream for every case, including calls made by the scenario itself.
export async function openFeed(context, origin, trace) {
  const path = '/api/godbot/team/feed'
  const abort = new AbortController()
  const ready = Promise.withResolvers()
  let established = false
  const read = async () => {
    const cookie = (await context.cookies(origin)).map(({ name, value }) => name + '=' + value).join('; ')
    const finish = trace.begin('sse', { method: 'GET', path })
    let response
    try {
      response = await fetch(origin + path, { headers: { Cookie: cookie }, signal: abort.signal })
    } catch (error) {
      finish({ transportError: error.name })
      throw error
    }
    finish({ status: response.status })
    if (!response.ok || !response.headers.get('content-type')?.startsWith('text/event-stream')) {
      await response.body?.cancel()
      throw new Error('The host feed returned HTTP ' + response.status)
    }
    let buffer = ''
    for await (const chunk of response.body.pipeThrough(new TextDecoderStream())) {
      buffer += chunk
      for (let match; (match = /\r?\n\r?\n/u.exec(buffer));) {
        const frame = buffer.slice(0, match.index)
        buffer = buffer.slice(match.index + match[0].length)
        const lines = frame.split(/\r?\n/u)
        const event = lines.find(line => line.startsWith('event:'))?.slice(6).trim() ?? 'message'
        const data = lines.filter(line => line.startsWith('data:')).map(line => line.slice(5).replace(/^ /u, ''))
        if (!data.length) continue
        trace.event('sse', event, JSON.parse(data.join('\n')))
        if (event === 'hello') {
          established = true
          ready.resolve()
        }
      }
    }
    if (!established && !abort.signal.aborted) throw new Error('Host feed closed before hello')
  }
  const stream = (async () => {
    while (!abort.signal.aborted) {
      try {
        await read()
      } catch (error) {
        if (abort.signal.aborted) break
        if (!established) {
          ready.reject(error)
          break
        }
        // During an in-place DSH restart the port and cookie can be temporarily unavailable.
        if (error instanceof SyntaxError) throw error
      }
      if (!abort.signal.aborted) await delay(250, undefined, { signal: abort.signal }).catch(() => {})
    }
  })()
  trace.wait(stream)
  const timeout = setTimeout(() => ready.reject(new Error('Timed out waiting for the Host feed hello')), 12_000)
  try { await ready.promise } catch (error) { abort.abort(); throw error }
  finally { clearTimeout(timeout) }
  return async () => { abort.abort(); await stream.catch(() => {}) }
}
