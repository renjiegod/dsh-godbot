// Serves the e2e fixture model (test/e2e/model.mjs) to Go tests.
//
// argv[2] is the path of model.mjs. Protocol, one JSON object per line:
//   stdout first: {"url": "<base URL ending in /v1>"}
//   stdin:  {"seq": n, "reply": <text or Messages blocks>}  or  {"seq": n, "failure": {status, message, retryAfter?}}
//           queues one scripted answer; stdout acknowledges with {"queued": n}.
//   stdout: {"call": {"id", "sessionId", "body"}} for every request, in arrival order.
// With nothing queued the fixture's default reply answers. EOF on stdin stops the server.
import { createInterface } from 'node:readline'
import { pathToFileURL } from 'node:url'

const { startModel } = await import(pathToFileURL(process.argv[2]).href)
const write = value => process.stdout.write(JSON.stringify(value) + '\n')
const queue = []
const model = await startModel(call => write({ call: { id: call.id, sessionId: call.sessionId ?? null, body: call.body } }))
const fallback = model.reply
model.reply = async (body, call) => {
  const next = queue.shift()
  if (next === undefined) return fallback(body, call)
  return next.failure ? { failure: next.failure } : next.reply
}
const lines = createInterface({ input: process.stdin })
lines.on('line', line => {
  if (!line.trim()) return
  const entry = JSON.parse(line)
  queue.push(entry)
  write({ queued: entry.seq })
})
lines.on('close', async () => {
  await model.close()
  process.exit(0)
})
write({ url: model.url })
