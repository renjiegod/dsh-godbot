// One conversation's composer state that outlives a keystroke: whether a turn runs,
// the sends on their way and the queue the host reports (session/state). The queue
// dock and the steer key read it as the DSH shell's session store; the queue is
// changed through session/updateQueue, the method the DSH composer calls.
import { callRpc } from '../transport/http-client.js'
import { createStoreHook } from './cordis-shim.js'
import { queueProjection, settleSubmissions } from './composer-model.js'

const EMPTY_INBOX = Object.freeze({ 'next-turn': Object.freeze([]) })

function createStore(initial) {
  let value = initial
  const listeners = new Set()
  return {
    getSnapshot: () => value,
    subscribe(fn) {
      listeners.add(fn)
      return () => listeners.delete(fn)
    },
    set(next) {
      const resolved = typeof next === 'function' ? next(value) : next
      if (Object.is(resolved, value)) return
      value = resolved
      for (const fn of [...listeners]) fn()
    },
  }
}

export function createLiveSession(sessionId, { rpc = callRpc, writable = true } = {}) {
  const store = createStore({ sessionId, running: false, pendingSubmissions: [], inbox: EMPTY_INBOX, subagent: null })
  const useStore = createStoreHook(store)
  let reading = 0
  let closed = false
  const session = {
    sessionId,
    store,
    useSession: (selector = value => value) => useStore(selector),
    useProjection: name => useStore(value => (name === 'inbox' ? value.inbox : undefined)),
    setRunning(running) {
      store.set(state => (state.running === running ? state : { ...state, running }))
    },
    addPending(entry) {
      store.set(state => ({ ...state, pendingSubmissions: [...state.pendingSubmissions, entry] }))
    },
    markSent(requestId) {
      store.set(state => ({
        ...state,
        pendingSubmissions: state.pendingSubmissions.map(entry => (entry.requestId === requestId ? { ...entry, sent: true } : entry)),
      }))
    },
    dropPending(requestId) {
      store.set(state => ({ ...state, pendingSubmissions: state.pendingSubmissions.filter(entry => entry.requestId !== requestId) }))
    },
    // A send leaves the pending list once the queue or the chat shows it.
    settle(items) {
      store.set((state) => {
        const next = settleSubmissions(state.pendingSubmissions, { items })
        return next.length === state.pendingSubmissions.length ? state : { ...state, pendingSubmissions: next }
      })
    },
    // Reads the queue again; an older answer never replaces a newer one.
    async refresh() {
      if (!writable || closed) return
      const order = ++reading
      try {
        const result = await rpc('session/state', { request: { sessionId } })
        if (closed || order !== reading || !result?.ok) return
        const inbox = queueProjection(result.value)
        store.set((state) => {
          const same = JSON.stringify(state.inbox) === JSON.stringify(inbox)
          const pendingSubmissions = settleSubmissions(state.pendingSubmissions, {
            queue: inbox['next-turn'], turnRunning: result.value.status === 'running',
          })
          if (same && pendingSubmissions.length === state.pendingSubmissions.length) return state
          return { ...state, inbox: same ? state.inbox : inbox, pendingSubmissions }
        })
      } catch { /* The next event reads it again. */ }
    },
    async updateQueue(itemId, action) {
      const result = await rpc('session/updateQueue', { request: { sessionId, itemId, action } })
      void session.refresh()
      return result
    },
    close() {
      closed = true
    },
  }
  return session
}
