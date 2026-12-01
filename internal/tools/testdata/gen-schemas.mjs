// Regenerates internal/tools/schemas.json from the frozen references: the tool
// plugins of the dsh install (0.2.2-rc.5) and Godbot's team-runtime modules
// (src/host/team-runtime, 0.2.71). Each plugin or module is loaded against a
// permissive fake context, so every optional capability (jobs, the sandbox,
// escalation) reads as present, as it is in the macOS e2e profile the golden
// traces were recorded on. Only names, descriptions and parameter schemas are
// kept: they are what a model request carries.
//
//   node internal/tools/testdata/gen-schemas.mjs <dsh @deepseek-ai dir> <repo root>
import { pathToFileURL } from 'node:url'
import { join, resolve } from 'node:path'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'

const [dshArg, repoArg] = process.argv.slice(2)
if (!dshArg || !repoArg) {
  console.error('usage: gen-schemas.mjs <dsh @deepseek-ai dir> <repo root>')
  process.exit(2)
}
const dshDir = resolve(dshArg)
const repo = resolve(repoArg)

function fake(path, capture, real = {}) {
  const fn = function () {}
  return new Proxy(fn, {
    get(_t, prop) {
      if (prop in real) return real[prop]
      if (prop === 'then') return undefined
      if (prop === Symbol.iterator) return function* () {}
      if (prop === Symbol.asyncIterator) return async function* () {}
      if (prop === Symbol.toPrimitive) return () => ''
      if (prop === 'register' && path.endsWith('.tools')) return (def) => { capture(def); return () => {} }
      if (prop === 'effect') {
        return (body) => {
          try {
            const out = body()
            if (out && typeof out.next === 'function') for (let step = out.next(); !step.done; step = out.next()) { /* drain */ }
          } catch { /* a body that needs real services registers nothing more */ }
          return () => {}
        }
      }
      return fake(path + '.' + String(prop), capture)
    },
    set(_t, prop, value) { real[prop] = value; return true },
    apply(_t, _this, args) {
      // ctx.inject(['jobs'], sub => ...) and the like register inside the callback.
      if (/\.(inject|plugin|using|accept)$/.test(path)) {
        for (const arg of args) {
          if (typeof arg !== 'function') continue
          try { const out = arg(fake(path + '()', capture)); if (out && typeof out.catch === 'function') out.catch(() => {}) } catch { /* see effect */ }
        }
      }
      return fake(path + '()', capture)
    },
    construct() { return fake(path + 'new', capture) },
  })
}

// An async install that waits on services the fake cannot give is cut off once
// its synchronous registrations are done.
const settle = value => value && typeof value.then === 'function'
  ? Promise.race([value.catch(() => {}), new Promise(resolve => setTimeout(resolve, 300))])
  : undefined

const pick = def => ({ name: def.name, description: def.description, parameters: def.parameters })

// dsh: the tool plugins the dsh-base composition loads (bash, not pwsh, on macOS
// and Linux), then the ones dsh-web-app's standard preset adds per agent.
const dshPlugins = [
  ['dsh-plugin-manager', 'lib/types/tools.js', {}],
  ['dsh-tool-working-directory', 'lib/index.js', {}],
  ['dsh-tool-bash', 'lib/index.js', {}],
  ['dsh-tool-jobs', 'lib/index.js', {}],
  ['dsh-tool-fs', 'lib/index.js', { applyPatch: false }],
  ['dsh-tool-fs-search', 'lib/index.js', { sampleOverCapGlobResults: true }],
  ['dsh-tool-skill', 'lib/index.js', {}],
  ['dsh-tool-subagent-control', 'lib/index.js', {}],
  ['dsh-tool-subagent', 'lib/index.js', { toolName: 'subagent' }],
  ['dsh-tool-subagent', 'lib/index.js', { toolName: 'subagent_fork' }],
  ['dsh-tool-workflow', 'lib/index.js', {}],
  ['dsh-tool-todo', 'lib/index.js', {}],
  ['dsh-tool-goal', 'lib/index.js', {}],
  ['dsh-tool-web', 'lib/index.js', {}],
  ['dsh-tool-present', 'lib/index.js', {}],
  ['dsh-tool-ask-user', 'lib/index.js', {}],
  ['dsh-tool-schedule', 'lib/index.js', {}],
]
const dsh = []
const seen = new Set()
for (const [pkg, file, config] of dshPlugins) {
  const mod = await import(pathToFileURL(join(dshDir, pkg, file)).href)
  let resolved = config
  try { resolved = mod.Config ? mod.Config(config) : config } catch { resolved = config }
  const defs = []
  const result = mod.apply(fake('ctx', def => defs.push(def)), resolved)
  await settle(result)
  for (const def of defs) {
    if (seen.has(def.name)) continue
    seen.add(def.name)
    dsh.push({ ...pick(def), package: pkg })
  }
}
// The MCP resource tools join when a connector server registers.
const mcp = []
{
  const mod = await import(pathToFileURL(join(dshDir, 'dsh-mcp-resources/lib/index.js')).href)
  const ctx = fake('ctx', def => mcp.push(pick(def)))
  const runtime = new mod.McpResourceRuntime(ctx)
  runtime.ctx = ctx
  runtime.register('server', { request: async () => null })
}

// Godbot: the modules that push to rt.teamTools, in runtime.js's install order.
const teamModules = ['core/tools.js', 'core/memory.js', 'core/groups.js', 'core/goals.js', 'core/tasks.js',
  'core/schedules.js', 'core/secrets.js', 'core/connectors/index.js', 'core/bot-skills.js', 'core/bot-goals.js']
const runtimeDir = join(repo, 'src/host/team-runtime')
const team = []
for (const file of teamModules) {
  const pushed = []
  const list = new Proxy([], { get(t, p) { if (p === 'push') return (...defs) => { pushed.push(...defs); return t.push(...defs) }; return Reflect.get(t, p) } })
  const rt = fake('rt', () => {}, { config: {}, home: '/nonexistent-godbot-home', load: () => Promise.resolve(), teamTools: list,
    state: { bots: {}, rooms: {}, sections: [] }, ctx: fake('ctx', def => pushed.push(def)) })
  const mod = await import(pathToFileURL(join(runtimeDir, file)).href)
  await settle(mod.install(rt))
  for (const def of pushed) if (!team.some(t => t.name === def.name)) team.push({ ...pick(def), module: file })
}

// The Bot browser in the web profile (browser-viewer.js: core/browser/refs.js's
// tools with the separate-browser note, then browser_status) and the
// local-agent permission bridge (local-agents.js), compiled by the same defineTool.
const require = createRequire(join(runtimeDir, 'local-agents.js'))
const { defineTool } = await import(pathToFileURL(require.resolve('@deepseek-ai/dsh-tools')).href)
const output = { schema: { type: 'string' }, render: () => [] }
const refs = await import(pathToFileURL(join(runtimeDir, 'core/browser/refs.js')).href)
const viewer = readFileSync(join(runtimeDir, 'browser-viewer.js'), 'utf8')
const note = /description: `\$\{def\.description\}([^`]+)`/.exec(viewer)?.[1]
const statusDescription = /name: 'browser_status', parameters: \{\},\s*description: '([^']+)'/.exec(viewer)?.[1]
if (note === undefined || statusDescription === undefined) throw new Error('browser-viewer.js changed')
const browser = [...refs.toolDefs.map(spec => ({ ...spec, description: spec.description + note })),
  { name: 'browser_status', description: statusDescription, parameters: {} }]
  .map(spec => pick(defineTool({ name: spec.name, description: spec.description, parameters: spec.parameters ?? {}, output, execute: async () => '' })))
const local = readFileSync(join(runtimeDir, 'local-agents.js'), 'utf8')
const approve = /rt\.localAgentTools = \[defineTool\(\{\s*name: '([^']+)',\s*description: '([^']+)',\s*parameters: (\{[\s\S]*?\n {4}\}),/.exec(local)
if (approve === null) throw new Error('approve_agent_action not found in local-agents.js')
// eslint-disable-next-line no-new-func
const approveParams = new Function(`return ${approve[3]}`)()
const localAgent = [pick(defineTool({ name: approve[1], description: approve[2], parameters: approveParams, output, execute: async () => '' }))]

const dshVersion = JSON.parse(readFileSync(join(dshDir, 'dsh-tools/package.json'), 'utf8')).version
process.stdout.write(JSON.stringify({ source: { dsh: dshVersion }, dsh, team, browser, localAgent, mcpResources: mcp }, null, 1) + '\n',
  () => process.exit(0))
