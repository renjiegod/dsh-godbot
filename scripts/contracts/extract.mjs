// Reads Godbot's public interfaces out of the JS host source, so the frozen
// contract in contracts/ can be compared with what the code actually serves.
// Everything here is static analysis: no module under src/ is imported or run.
import { spawnSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs'
import { join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'
import ts from 'typescript'

// ---------------------------------------------------------------------------
// Source access and AST helpers

export function createSource(root) {
  const cache = new Map()
  const parse = (file) => {
    if (!cache.has(file)) {
      const path = join(root, file)
      if (!existsSync(path)) throw new Error(`contract source missing: ${file}`)
      const kind = file.endsWith('.ts') ? ts.ScriptKind.TS : ts.ScriptKind.JS
      cache.set(file, ts.createSourceFile(file, readFileSync(path, 'utf8'), ts.ScriptTarget.Latest, true, kind))
    }
    return cache.get(file)
  }
  return { root, parse }
}

const walk = (node, visit) => {
  const go = (n) => { if (visit(n) !== false) ts.forEachChild(n, go) }
  go(node)
}

const nameOf = (node) => {
  const name = node?.name
  if (!name) return undefined
  if (ts.isIdentifier(name) || ts.isStringLiteral(name) || ts.isPrivateIdentifier(name)) return name.text
  return undefined
}

// The first function-like node named `name`: a declaration, a const bound to a
// function, a class method, or an object property. `Class.method` narrows to a class.
export function findFunction(sf, name) {
  const [owner, member] = name.includes('.') ? name.split('.') : [undefined, name]
  let found
  walk(sf, (node) => {
    if (found) return false
    if (owner && ts.isClassDeclaration(node) && nameOf(node) !== owner) return false
    if ((ts.isFunctionDeclaration(node) || ts.isMethodDeclaration(node)) && nameOf(node) === member) found = node
    else if ((ts.isVariableDeclaration(node) || ts.isPropertyAssignment(node)) && nameOf(node) === member
      && node.initializer && (ts.isArrowFunction(node.initializer) || ts.isFunctionExpression(node.initializer))) found = node.initializer
    else if (ts.isBinaryExpression(node) && node.operatorToken.kind === ts.SyntaxKind.EqualsToken && ts.isPropertyAccessExpression(node.left)
      && node.left.name.text === member && (ts.isArrowFunction(node.right) || ts.isFunctionExpression(node.right))) found = node.right
  })
  if (!found) throw new Error(`function ${name} not found in ${sf.fileName}`)
  return found
}

const exprText = node => node.getText().replace(/\s+/g, '')

// String labels of `switch (<discriminant>)` statements inside `scope`.
export function switchCases(scope, discriminants) {
  const out = []
  walk(scope, (node) => {
    if (ts.isSwitchStatement(node) && discriminants.includes(exprText(node.expression))) {
      for (const clause of node.caseBlock.clauses) {
        if (ts.isCaseClause(clause) && ts.isStringLiteralLike(clause.expression)) out.push(clause.expression.text)
      }
    }
  })
  return out
}

// String literals compared with `===` to one of `subjects` inside `scope`.
export function comparedLiterals(scope, subjects, { guard } = {}) {
  const out = []
  walk(scope, (node) => {
    // `guard`: only comparisons on the right of `<guard> && …`.
    if (guard !== undefined && !(ts.isBinaryExpression(node.parent) && node.parent.operatorToken.kind === ts.SyntaxKind.AmpersandAmpersandToken
      && node.parent.right === node && exprText(node.parent.left) === guard)) return
    if (ts.isBinaryExpression(node) && node.operatorToken.kind === ts.SyntaxKind.EqualsEqualsEqualsToken) {
      const [a, b] = [node.left, node.right]
      if (ts.isStringLiteralLike(b) && subjects.includes(exprText(a))) out.push(b.text)
      else if (ts.isStringLiteralLike(a) && subjects.includes(exprText(b))) out.push(a.text)
    }
  })
  return out
}

// Prefixes routed with `<subject>.startsWith('prefix')` inside `scope`.
export function startsWithPrefixes(scope, subjects) {
  const out = []
  walk(scope, (node) => {
    if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression)
      && node.expression.name.text === 'startsWith' && subjects.includes(exprText(node.expression.expression))
      && node.arguments[0] && ts.isStringLiteralLike(node.arguments[0])) out.push(node.arguments[0].text)
  })
  return out
}

// Every string literal in `scope` that matches `pattern` exactly.
export function literalsMatching(scope, pattern) {
  const out = []
  walk(scope, (node) => {
    if (ts.isStringLiteralLike(node) && pattern.test(node.text)) out.push(node.text)
  })
  return out
}

// The top-level `const <name> = …` initializer of a file.
export function constInitializer(sf, name) {
  let found
  walk(sf, (node) => {
    if (found) return false
    if (ts.isVariableDeclaration(node) && nameOf(node) === name && node.initializer) found = node.initializer
  })
  if (!found) throw new Error(`const ${name} not found in ${sf.fileName}`)
  return found
}

// Evaluates a literal initializer: objects, arrays, strings, numbers, booleans,
// template strings without substitutions, and identifiers bound to other consts.
export function literalValue(sf, node) {
  if (ts.isParenthesizedExpression(node) || ts.isAsExpression?.(node)) return literalValue(sf, node.expression)
  if (ts.isStringLiteralLike(node)) return node.text
  if (ts.isNumericLiteral(node)) return Number(node.text.replace(/_/g, ''))
  if (node.kind === ts.SyntaxKind.TrueKeyword) return true
  if (node.kind === ts.SyntaxKind.FalseKeyword) return false
  if (node.kind === ts.SyntaxKind.NullKeyword) return null
  if (ts.isPrefixUnaryExpression(node) && node.operator === ts.SyntaxKind.MinusToken) return -literalValue(sf, node.operand)
  if (ts.isBinaryExpression(node)) {
    const [a, b] = [literalValue(sf, node.left), literalValue(sf, node.right)]
    switch (node.operatorToken.kind) {
      case ts.SyntaxKind.AsteriskToken: return a * b
      case ts.SyntaxKind.PlusToken: return a + b
      case ts.SyntaxKind.MinusToken: return a - b
      case ts.SyntaxKind.SlashToken: return a / b
    }
  }
  if (ts.isIdentifier(node)) return literalValue(sf, constInitializer(sf, node.text))
  if (ts.isArrayLiteralExpression(node)) return node.elements.map(element => literalValue(sf, element))
  if (ts.isObjectLiteralExpression(node)) {
    const out = {}
    for (const property of node.properties) {
      if (ts.isPropertyAssignment(property)) out[nameOf(property)] = literalValue(sf, property.initializer)
      else if (ts.isShorthandPropertyAssignment(property)) out[property.name.text] = literalValue(sf, constInitializer(sf, property.name.text))
      else throw new Error(`non-literal property in ${sf.fileName}: ${property.getText()}`)
    }
    return out
  }
  throw new Error(`non-literal value in ${sf.fileName}: ${node.getText().slice(0, 80)}`)
}

// Keys of the object literal a function returns (its first `return { … }`).
export function returnedKeys(fn) {
  let keys
  const unwrap = node => (node && ts.isParenthesizedExpression(node) ? unwrap(node.expression) : node)
  const concise = ts.isArrowFunction(fn) && !ts.isBlock(fn.body) ? unwrap(fn.body) : undefined
  walk(concise ?? fn, (node) => {
    if (keys) return false
    const object = node === concise ? node : ts.isReturnStatement(node) ? unwrap(node.expression) : undefined
    if (object && ts.isObjectLiteralExpression(object)) {
      keys = object.properties.flatMap((property) => {
        if (ts.isSpreadAssignment(property)) {
          // `...(x ? { key } : {})` adds an optional key.
          const inner = []
          walk(property.expression, (n) => {
            if (ts.isObjectLiteralExpression(n)) for (const p of n.properties) if (nameOf(p)) inner.push(`${nameOf(p)}?`)
          })
          return inner
        }
        return nameOf(property) ? [nameOf(property)] : []
      })
    }
  })
  return keys ?? []
}

// A stable digest of a node: printed without comments, so formatting and
// comment edits do not count as drift but any change to the code does.
const printer = ts.createPrinter({ removeComments: true })
export function fingerprint(node) {
  const text = printer.printNode(ts.EmitHint.Unspecified, node, node.getSourceFile())
  return createHash('sha256').update(text).digest('hex').slice(0, 16)
}

const sorted = list => [...new Set(list)].sort()

// ---------------------------------------------------------------------------
// Caller scans: which client code calls an endpoint. Heuristic by design, and
// documented in contracts/README.md: an exact quoted name ('name', "name" or `name`)
// counts only where code passes it to a call — the first or second argument of a
// function that is not a known non-endpoint helper, an `endpoint:` property, or a
// branch of a ternary that is itself such an argument. Translation tables, tests
// and the App's demo host are not scanned.

function filesUnder(dir, extensions) {
  if (!existsSync(dir)) return []
  if (!statSync(dir).isDirectory()) return extensions.some(ext => dir.endsWith(ext)) ? [dir] : []
  return readdirSync(dir).flatMap((entry) => {
    const path = join(dir, entry)
    if (entry === 'node_modules' || entry === 'dist') return []
    if (statSync(path).isDirectory()) return filesUnder(path, extensions)
    return extensions.some(ext => entry.endsWith(ext)) ? [path] : []
  })
}

const NOT_CALLER = /(dictionar|i18n|locale|\.test\.|\/demo\.ts$)/i
// The recorder and comparator inspect endpoint names but do not exercise them.
const E2E_OBSERVER = /\/(?:compare-golden|golden|trace-http|trace-phone)\.mjs$/

export function corpus(dirs, extensions, { exclude = NOT_CALLER } = {}) {
  return dirs.flatMap(dir => filesUnder(dir, extensions))
    .filter(file => !exclude.test(file))
    .map(file => readFileSync(file, 'utf8'))
    .join('\n')
}

const escape = text => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
// Helpers whose string arguments are never team endpoints.
const NOT_ENDPOINT_CALLS = new Set(['h', 't', 'openSettings', 'has', 'get', 'set', 'includes', 'startsWith', 'endsWith',
  'addEventListener', 'removeEventListener', 'setPhase', 'useState', 'querySelector', 'getAttribute', 'createElement',
  'add', 'delete', 'push', 'test', 'match', 'split', 'replace', 'join', 'indexOf', 'shadow', 'setView', 'setLang'])
const CALL_BEFORE = /(?:^|[^\w$.])([\w$.]*[\w$])(?:<[^<>()]*>)?\(\s*(?:[\w$.]+\s*,\s*)?(?:[^()]*\?\s*(?:['"`][\w.-]+['"`]\s*:\s*)?)?$/
// `endpoint: 'x'`, or `const endpoint = cond ? 'x' : 'y'`.
const ENDPOINT_KEY = /\bendpoint\s*[:=]\s*(?:[^;\n]*\?\s*(?:['"`][\w.-]+['"`]\s*:\s*)?)?$/

// Whether `text` passes `name` to a call (see the comment above).
export function names(text, name) {
  const pattern = new RegExp(`['"\`]${escape(name)}['"\`]`, 'g')
  for (const match of text.matchAll(pattern)) {
    const before = text.slice(Math.max(0, match.index - 120), match.index).split('\n').at(-1)
    if (ENDPOINT_KEY.test(before)) return true
    const call = CALL_BEFORE.exec(before)
    if (call && !NOT_ENDPOINT_CALLS.has(call[1].split('.').at(-1))) return true
  }
  return false
}

// Whether `text` quotes `name` anywhere (tests and capability lists).
export const quotes = (text, name) => new RegExp(`['"\`]${escape(name)}['"\`]`).test(text)

// ---------------------------------------------------------------------------
// Contract areas

const CHANNEL = 'src/host/team-runtime/core/channel.js'
const COMPUTER = 'src/host/team-runtime/core/computer/index.js'
const MOBILE = 'src/host/team-runtime/core/mobile.js'
const PHONE = 'src/host/team-runtime/core/phone.js'
const FEED = 'src/host/team-runtime/core/feed.js'
const CONSTANTS = 'src/host/team-runtime/core/constants.js'
const REMOTE = 'src/host/team-runtime/core/remote.js'
const DSH_REMOTE = 'src/host/dsh-remote.js'
const PLUGIN = 'src/host/plugin.js'
const SERVICE = 'src/host/service.js'
const CLI = 'bin/godbot.mjs'
const AUTOMATION_API = 'src/host/automation-api.js'
const SHARED_WORKSPACE = 'src/host/shared-workspace.js'
const SHARED_OIDC = 'src/host/shared-oidc.js'
const UPDATE_RELEASE = 'src/host/team-runtime/core/update-release.js'
const UPDATE = 'src/host/team-runtime/core/update.js'

function readSet(sf, name) {
  // `const NAME = new Set([...])` plus every `NAME.add('x')` in the file.
  const init = constInitializer(sf, name)
  if (!ts.isNewExpression(init) || !init.arguments?.[0]) throw new Error(`${name} is not a Set literal`)
  const values = literalValue(sf, init.arguments[0])
  walk(sf, (node) => {
    if (ts.isCallExpression(node) && exprText(node.expression) === `${name}.add` && ts.isStringLiteralLike(node.arguments[0])) values.push(node.arguments[0].text)
  })
  return values
}

// Calls the scan cannot see (a name held in a constant or a tuple), each checked by
// hand. The check still requires the quoted name to exist in that client's code.
function manualCallers(root) {
  const path = join(root, 'contracts/callers.manual.json')
  return existsSync(path) ? JSON.parse(readFileSync(path, 'utf8')).endpoints : {}
}

function teamChannel(src, scans) {
  const manual = manualCallers(src.root)
  const channel = src.parse(CHANNEL)
  const handle = findFunction(channel, 'handle')
  const cases = switchCases(handle, ['endpoint'])
  const duplicates = cases.filter((name, index) => cases.indexOf(name) !== index)
  if (duplicates.length) throw new Error(`duplicate channel cases: ${duplicates.join(', ')}`)
  const browserOnly = comparedLiterals(handle, ['endpoint'], { guard: 'browser' })
  const prefixes = startsWithPrefixes(handle, ['endpoint'])
  if (prefixes.join() !== 'computer-') throw new Error(`unexpected channel prefix routes: ${prefixes.join(', ')}`)
  const computer = switchCases(findFunction(src.parse(COMPUTER), 'computerEndpoint'), ['endpoint']).map(name => `computer-${name}`)
  const reads = new Set(readSet(channel, 'READS'))

  // What the other transports refuse before the handler sees the call.
  const remoteCall = findFunction(src.parse(REMOTE), 'TeamRemote.call')
  const remoteRefusedPrefixes = startsWithPrefixes(remoteCall, ['name'])
  const remoteRefused = comparedLiterals(remoteCall, ['name'])
  const phoneRefusedPrefixes = startsWithPrefixes(findFunction(src.parse(PHONE), 'callBot'), ['endpoint'])

  const endpoint = (name, source) => {
    const transports = ['web']
    if (!browserOnly.includes(name)) {
      if (!phoneRefusedPrefixes.some(prefix => name.startsWith(prefix))) transports.push('phone-link')
      if (!remoteRefusedPrefixes.some(prefix => name.startsWith(prefix)) && !remoteRefused.includes(name)) transports.push('typert-remote')
    }
    const callers = []
    const byHand = manual[name] ?? {}
    for (const client of Object.keys(byHand)) {
      const text = client === 'web' ? scans.web : client === 'app' ? scans.app : undefined
      if (text !== undefined && !quotes(text, name)) throw new Error(`contracts/callers.manual.json: ${client} no longer names ${name}`)
    }
    if (names(scans.web, name) || byHand.web) callers.push('web')
    if (scans.app !== undefined && (names(scans.app, name) || byHand.app)) callers.push('app')
    else if (scans.appShared !== undefined && names(scans.appShared, name)) callers.push('app-shared')
    if (quotes(scans.e2e, name)) callers.push('e2e')
    return {
      name,
      source,
      readOnly: reads.has(name),
      transports,
      callers,
    }
  }
  const endpoints = [
    ...cases.map(name => endpoint(name, `${CHANNEL}#handle`)),
    ...computer.map(name => endpoint(name, `${COMPUTER}#computerEndpoint`)),
    ...browserOnly.map(name => endpoint(name, `${CHANNEL}#handle (browser only)`)),
  ].sort((a, b) => a.name.localeCompare(b.name))
  const unknownReads = [...reads].filter(name => !endpoints.some(entry => entry.name === name))
  if (unknownReads.length) throw new Error(`READS names endpoints that do not exist: ${unknownReads.join(', ')}`)

  const constants = src.parse(CONSTANTS)
  return {
    route: { method: 'POST', path: literalValue(constants, constInitializer(constants, 'ROUTE')), body: '{ endpoint, payload }', reply: '{ ok: true, value } | { ok: false, error: { code, message, details } }' },
    errorCodes: sorted(literalsMatching(channel, /^bot\/[a-z-]+$/)),
    remoteRefused: { prefixes: remoteRefusedPrefixes, names: remoteRefused },
    phoneRefused: { prefixes: phoneRefusedPrefixes },
    endpoints,
  }
}

function feedEvents(src) {
  const feed = src.parse(FEED)
  const constants = src.parse(CONSTANTS)
  const route = `${literalValue(constants, constInitializer(constants, 'ROUTE'))}/feed`
  const events = new Map()
  const note = (name, file) => events.set(name, sorted([...(events.get(name) ?? []), file]))
  // `hello` opens every SSE stream and every tap subscription.
  note('hello', FEED)
  for (const file of hostFiles(src)) {
    const sf = src.parse(file)
    walk(sf, (node) => {
      if (!ts.isCallExpression(node) || !node.arguments[0] || !ts.isStringLiteralLike(node.arguments[0])) return
      const callee = exprText(node.expression)
      if (/(^|\.)publishFeed$/.test(callee) || (file === FEED && callee === 'publish')) note(node.arguments[0].text, file)
    })
  }
  return {
    route: { method: 'GET', path: route, framing: 'text/event-stream: "event: <name>\\ndata: <json>\\n\\n"; ": keepalive" comment every 20 s' },
    keepaliveMs: literalValue(feed, constInitializer(feed, 'KEEPALIVE_MS')),
    maxQueued: literalValue(feed, constInitializer(feed, 'MAX_QUEUED')),
    // `api` and the notice cursor (`boot`, `seq`) join once the mobile API is installed.
    helloFields: [...returnedKeys(findFunction(feed, 'feedHello')), ...returnedKeys(findFunction(src.parse(MOBILE), 'noticeCursor')).map(key => `${key}?`)],
    transports: ['sse', 'phone-link (feed tap)', 'typert-remote godbotTeam/feed'],
    events: [...events].map(([name, sources]) => ({ name, sources })).sort((a, b) => a.name.localeCompare(b.name)),
  }
}

const hostFiles = src => filesUnder(join(src.root, 'src/host'), ['.js', '.mjs'])
  .map(path => relative(src.root, path))
  .filter(file => !file.endsWith('mobile-link.js') && !file.includes('/assets/'))

// `action`, `req.action`, `request.action`, … — what a dispatcher branches on.
const ACTION_SUBJECT = /^(?:[\w$]+\.)?action$/
const isEquality = kind => kind === ts.SyntaxKind.EqualsEqualsEqualsToken || kind === ts.SyntaxKind.ExclamationEqualsEqualsToken

// The action names a file branches on: `===`/`!==` comparisons, `case` labels of a
// switch on the action, and `[…].includes(<action>)`. A local bound to
// `<x>.action.slice('<prefix>'.length)` stands for the rest of the name, so its
// comparisons count as `<prefix><literal>`. Strings anywhere else — labels, payloads
// sent to another dispatcher, log text — are not actions.
export function branchedActions(sf) {
  const aliases = []
  walk(sf, (node) => {
    if (!ts.isVariableDeclaration(node) || !ts.isIdentifier(node.name) || !node.initializer) return
    const init = node.initializer
    if (ts.isCallExpression(init) && ts.isPropertyAccessExpression(init.expression) && init.expression.name.text === 'slice'
      && ACTION_SUBJECT.test(exprText(init.expression.expression)) && init.arguments[0]
      && ts.isPropertyAccessExpression(init.arguments[0]) && init.arguments[0].name.text === 'length'
      && ts.isStringLiteralLike(init.arguments[0].expression)) {
      let scope = node.parent
      while (scope && !ts.isFunctionLike(scope)) scope = scope.parent
      aliases.push({ name: node.name.text, prefix: init.arguments[0].expression.text, scope })
    }
  })
  // The prefix an expression's value lacks: '' for the action itself, the alias
  // prefix for a sliced local, undefined for anything else.
  const prefixOf = (expr) => {
    if (ts.isIdentifier(expr)) {
      for (let up = expr.parent; up; up = up.parent) {
        const alias = aliases.find(entry => entry.scope === up && entry.name === expr.text)
        if (alias) return alias.prefix
      }
    }
    return ACTION_SUBJECT.test(exprText(expr)) ? '' : undefined
  }
  const out = []
  walk(sf, (node) => {
    if (ts.isBinaryExpression(node) && isEquality(node.operatorToken.kind)) {
      for (const [subject, value] of [[node.left, node.right], [node.right, node.left]]) {
        const prefix = ts.isStringLiteralLike(value) ? prefixOf(subject) : undefined
        if (prefix !== undefined) out.push(prefix + value.text)
      }
    } else if (ts.isSwitchStatement(node)) {
      const prefix = prefixOf(node.expression)
      if (prefix !== undefined) {
        for (const clause of node.caseBlock.clauses) if (ts.isCaseClause(clause) && ts.isStringLiteralLike(clause.expression)) out.push(prefix + clause.expression.text)
      }
    } else if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression) && node.expression.name.text === 'includes'
      && ts.isArrayLiteralExpression(node.expression.expression) && node.arguments[0]) {
      const prefix = prefixOf(node.arguments[0])
      if (prefix !== undefined) for (const element of node.expression.expression.elements) if (ts.isStringLiteralLike(element)) out.push(prefix + element.text)
    }
  })
  return out
}

// Methods a hand-applied `Remote` decorator registers: `decorate(Class, 'name', …)`
// calls, or a `for (const name of [...])` loop that calls `Remote(Class.prototype[name], …)`.
// Each must exist on the class; a method that is defined but not registered is not exposed.
function registeredMethods(scope, className) {
  const registered = []
  walk(scope, (node) => {
    if (ts.isCallExpression(node) && exprText(node.expression) === 'decorate' && node.arguments[0]?.getText() === className
      && ts.isStringLiteralLike(node.arguments[1])) registered.push(node.arguments[1].text)
    if (ts.isForOfStatement(node) && ts.isArrayLiteralExpression(node.expression)
      && node.statement.getText().includes(`Remote(${className}.prototype[`)) {
      for (const element of node.expression.elements) if (ts.isStringLiteralLike(element)) registered.push(element.text)
    }
  })
  const defined = []
  walk(scope, (node) => {
    if (ts.isClassLike(node) && nameOf(node) === className) {
      for (const member of node.members) if (ts.isMethodDeclaration(member) && nameOf(member) !== 'constructor') defined.push(nameOf(member))
    }
  })
  const missing = registered.filter(name => !defined.includes(name))
  if (missing.length) throw new Error(`${className} registers methods it does not define: ${missing.join(', ')}`)
  return { registered, unregistered: defined.filter(name => !registered.includes(name)) }
}

function rpc(src) {
  const dshRemote = src.parse(DSH_REMOTE)
  const godbot = registeredMethods(findFunction(dshRemote, 'createGodbotRemote'), 'GodbotRemote')
  const remote = src.parse(REMOTE)
  const namespace = literalValue(remote, constInitializer(remote, 'RPC_NAMESPACE'))
  const team = registeredMethods(findFunction(remote, 'createRemoteService'), 'TeamRemote')

  // The routes: what the plugin and service dispatchers match exactly or by prefix.
  const plugin = src.parse(PLUGIN)
  const service = src.parse(SERVICE)
  const pluginDispatch = findFunction(plugin, 'dispatch')
  const dispatch = findFunction(service, 'dispatch')
  const exact = new Set([...comparedLiterals(pluginDispatch, ['request.action']), ...comparedLiterals(dispatch, ['action'])])
  const prefixes = sorted([...startsWithPrefixes(pluginDispatch, ['request.action']), ...startsWithPrefixes(dispatch, ['action'])])
  const routed = name => exact.has(name) || prefixes.some(prefix => name.startsWith(prefix) && name.length > prefix.length)
  // The actions: names some host file branches on that a route reaches.
  const actions = new Map()
  for (const file of hostFiles(src)) {
    for (const name of branchedActions(src.parse(file))) {
      if (routed(name) && !prefixes.includes(name)) actions.set(name, sorted([...(actions.get(name) ?? []), file]))
    }
  }
  const readActions = readSet(service, 'readActions')
  return {
    namespaces: [
      { name: 'godbot', source: `${DSH_REMOTE}#createGodbotRemote`, access: 'profile owner only (requireOwner)', methods: sorted(godbot.registered), unregistered: godbot.unregistered },
      { name: namespace, source: `${REMOTE}#TeamRemote`, access: 'any gateway peer; profileOwner decides owner-only endpoints', methods: sorted(team.registered.map(method => `${namespace}/${method}`)), unregistered: team.unregistered },
    ],
    dispatch: {
      source: `${PLUGIN}#dispatch → ${SERVICE}#dispatch`,
      exactRoutes: sorted([...exact]),
      prefixRoutes: prefixes,
      readOnlyAllowed: sorted(readActions),
      readOnlyUnhandled: sorted(readActions.filter(name => !actions.has(name))),
      actions: [...actions].map(([name, sources]) => ({ name, sources, readOnly: readActions.includes(name) })).sort((a, b) => a.name.localeCompare(b.name)),
    },
    machine: {
      source: 'src/host/remote-computers.js',
      actions: sorted(branchedActions(src.parse('src/host/remote-computers.js'))),
    },
    machineHost: {
      source: 'src/host/bundled-computer-host.js',
      actions: sorted(branchedActions(src.parse('src/host/bundled-computer-host.js'))),
    },
  }
}

// The phone link: wire names and limits from src/link (the one source the host
// bundle, the App copy and the relay tests are built from), and a fingerprint of
// each module, since the Go host must stay byte-compatible with all of it.
const LINK_DIR = 'src/link'
function linkFiles(src) {
  return readdirSync(join(src.root, LINK_DIR)).filter(file => file.endsWith('.ts') && !file.endsWith('.d.ts')).sort().map(file => `${LINK_DIR}/${file}`)
}

export function linkExports(src) {
  const constants = {}
  for (const file of linkFiles(src)) {
    const sf = src.parse(file)
    for (const statement of sf.statements) {
      if (!ts.isVariableStatement(statement) || !statement.modifiers?.some(m => m.kind === ts.SyntaxKind.ExportKeyword)) continue
      for (const declaration of statement.declarationList.declarations) {
        if (!declaration.initializer || !ts.isIdentifier(declaration.name)) continue
        try { constants[declaration.name.text] = literalValue(sf, declaration.initializer) } catch { /* not a literal: covered by the fingerprint */ }
      }
    }
  }
  return constants
}

function link(src) {
  const constants = linkExports(src)
  const errorCodes = []
  const controlSent = []
  for (const file of linkFiles(src)) {
    const sf = src.parse(file)
    walk(sf, (node) => {
      if (ts.isPropertyAssignment(node) && nameOf(node) === 'code' && ts.isStringLiteralLike(node.initializer) && /^[A-Z][A-Z_]+$/.test(node.initializer.text)) errorCodes.push(node.initializer.text)
      if (ts.isCallExpression(node) && /(^|\.)sendControl$/.test(exprText(node.expression)) && ts.isStringLiteralLike(node.arguments[0])) controlSent.push(node.arguments[0].text)
    })
  }
  return {
    source: LINK_DIR,
    constants,
    controlFramesSent: sorted(controlSent),
    errorCodes: sorted(errorCodes),
    fingerprints: Object.fromEntries(linkFiles(src).map(file => [file, fingerprint(src.parse(file))])),
  }
}

function mobileApi(src, scans) {
  const mobile = src.parse(MOBILE)
  const capabilities = literalValue(mobile, constInitializer(mobile, 'CAPABILITIES'))
  const hello = findFunction(mobile, 'hello')
  // `rpc` joins the list only where a Typert gateway serves the team methods.
  const conditional = literalsMatching(hello, /^rpc$/)
  const phone = src.parse(PHONE)
  const phoneHandle = findFunction(phone, 'handle')
  // `method === 'bot'` or `method === PUSH_KEY_METHOD`, the constant read from src/link.
  const wire = linkExports(src)
  const methods = []
  walk(phoneHandle, (node) => {
    if (!ts.isBinaryExpression(node) || node.operatorToken.kind !== ts.SyntaxKind.EqualsEqualsEqualsToken || exprText(node.left) !== 'method') return
    if (ts.isStringLiteralLike(node.right)) methods.push(node.right.text)
    else if (ts.isIdentifier(node.right)) {
      if (typeof wire[node.right.text] !== 'string') throw new Error(`phone link method ${node.right.text} is not a string constant in src/link`)
      methods.push(wire[node.right.text])
    }
  })
  return {
    apiVersion: literalValue(mobile, constInitializer(mobile, 'API_VERSION')),
    apiMin: literalValue(mobile, constInitializer(mobile, 'API_MIN')),
    pluginName: JSON.parse(readFileSync(join(src.root, 'package.json'), 'utf8')).name,
    capabilities: capabilities.map(name => ({ name, callers: [
      ...(quotes(scans.web, name) ? ['web'] : []),
      ...(scans.app !== undefined && quotes(scans.app, name) ? ['app'] : []),
    ] })),
    conditionalCapabilities: conditional,
    noticeKinds: literalValue(mobile, constInitializer(mobile, 'NOTICE_KINDS')),
    pushKinds: literalValue(phone, constInitializer(phone, 'PUSH_KINDS').arguments[0]),
    helloFields: returnedKeys(hello),
    mobileEndpoints: sorted(switchCases(findFunction(mobile, 'mobileEndpoint'), ['endpoint'])),
    linkRpcMethods: sorted(methods),
    phoneFile: literalValue(phone, constInitializer(phone, 'FILE')),
  }
}

function cliMcp(src) {
  const cli = src.parse(CLI)
  const help = literalValue(cli, constInitializer(cli, 'help'))
  const commands = help.split('\n').filter(line => line.startsWith('godbot ')).map(line => line.trim())
  // Exit statuses as the CLI really produces them (scripts/contracts/cli-probe.mjs runs
  // it against a fake automation API), beside the source's own map and literals.
  const probe = spawnSync(process.execPath, [fileURLToPath(new URL('./cli-probe.mjs', import.meta.url)), join(src.root, CLI)], { encoding: 'utf8', timeout: 120_000 })
  if (probe.status !== 0) throw new Error(`CLI exit probe failed: ${probe.stderr || probe.error?.message || probe.status}`)
  const exitCodes = JSON.parse(probe.stdout)
  const exitAssignments = []
  walk(cli, (node) => {
    if (ts.isBinaryExpression(node) && node.operatorToken.kind === ts.SyntaxKind.EqualsToken && exprText(node.left) === 'process.exitCode'
      && ts.isNumericLiteral(node.right)) exitAssignments.push(Number(node.right.text))
  })
  const definitions = literalValue(cli, constInitializer(cli, 'definitions'))
  const serve = findFunction(cli, 'serveMcp')
  const mcpMethods = comparedLiterals(serve, ['msg.method'])
  let protocolVersion
  walk(serve, (node) => {
    if (ts.isPropertyAssignment(node) && nameOf(node) === 'protocolVersion') protocolVersion = literalValue(cli, node.initializer)
  })
  const env = sorted(literalsMatching(cli, /^GODBOT_[A-Z_]+$/).concat(cli.text.match(/process\.env\.(GODBOT_[A-Z_]+)/g)?.map(m => m.slice(12)) ?? []))
  return {
    source: CLI,
    commands,
    exitCodes,
    stateCodes: literalValue(cli, constInitializer(cli, 'codes')),
    exitAssignments: sorted(exitAssignments),
    env,
    mcp: {
      protocolVersion,
      methods: sorted(mcpMethods),
      jsonRpcErrors: sorted(cli.text.match(/code: -32\d{3}/g)?.map(m => Number(m.slice(6))) ?? []).map(Number),
      tools: Object.entries(definitions).map(([name, def]) => ({ name, required: def.required, properties: Object.keys(def.properties).sort() })),
    },
    automationPaths: sorted(literalsMatching(findFunction(cli, 'execute'), /^\/runs/)),
  }
}

function automationHttp(src) {
  const api = src.parse(AUTOMATION_API)
  const handle = findFunction(api, 'AutomationApi.handle')
  const routes = []
  walk(handle, (node) => {
    if (ts.isRegularExpressionLiteral(node)) routes.push(node.text)
  })
  const shared = src.parse(SHARED_WORKSPACE)
  const sharedHandle = findFunction(shared, 'SharedWorkspace.handle')
  const sharedRoutes = sorted([
    ...comparedLiterals(sharedHandle, ['route']),
    ...literalsMatching(sharedHandle, /^\/share\//),
  ])
  const sharedPatterns = []
  walk(sharedHandle, (node) => { if (ts.isRegularExpressionLiteral(node)) sharedPatterns.push(node.text) })
  return {
    runs: {
      source: `${AUTOMATION_API}#AutomationApi.handle`,
      paths: sorted(comparedLiterals(handle, ['path'])),
      patterns: routes,
      methods: sorted(comparedLiterals(handle, ['req.method'])),
      scopes: sorted(literalsMatching(handle, /^(run|inspect|export)$/)),
      headers: sorted(literalsMatching(handle, /^x-godbot-[a-z-]+$/)),
      grantFormat: 'Authorization: Bearer <uuid>.<64 hex>',
      webhookSignature: 'hex(HMAC-SHA256(hook.key, deliveryId + "\\n" + rawBody)) in x-godbot-signature',
      fingerprint: fingerprint(handle),
    },
    share: {
      source: `${SHARED_WORKSPACE}#SharedWorkspace.handle`,
      paths: sharedRoutes,
      patterns: sharedPatterns,
      oidcCallback: literalsMatching(src.parse(SHARED_OIDC), /^\/share\/oidc\/callback$/)[0] ?? null,
      fingerprint: fingerprint(sharedHandle),
    },
  }
}

function updateSource(src) {
  const release = src.parse(UPDATE_RELEASE)
  const update = src.parse(UPDATE)
  return {
    source: UPDATE_RELEASE,
    githubApi: literalValue(release, constInitializer(release, 'GITHUB_API')),
    env: sorted([...literalsMatching(release, /^GODBOT_[A-Z_]+$/), ...(release.text.match(/env\.(GODBOT_[A-Z_]+)/g) ?? []).map(m => m.slice(4)),
      ...(update.text.match(/process\.env\.(GODBOT_[A-Z_]+)/g) ?? []).map(m => m.slice(12))]),
    releaseList: '/repos/<owner>/<repo>/releases?per_page=30',
    releaseListFingerprint: fingerprint(findFunction(release, 'newestRelease')),
    assetName: fingerprint(constInitializer(release, 'assetName')),
    assetPattern: '<package name>-<version>.tgz, checksum asset <package name>-<version>.tgz.sha256',
    packageName: JSON.parse(readFileSync(join(src.root, 'package.json'), 'utf8')).name,
    repository: JSON.parse(readFileSync(join(src.root, 'package.json'), 'utf8')).repository?.url ?? null,
  }
}

// ---------------------------------------------------------------------------

export const AREAS = ['team-channel', 'feed-events', 'rpc', 'mobile-api', 'link', 'cli-mcp', 'automation-http', 'update-source']

export function extract(root, { app } = {}) {
  const src = createSource(root)
  const scans = {
    web: corpus([join(root, 'src/client'), join(root, 'src/team'), join(root, 'src/host/team-runtime/shared')], ['.js']),
    e2e: corpus([join(root, 'test/e2e')], ['.js', '.mjs'], { exclude: E2E_OBSERVER }),
    // The App's own code, and the shared modules it copies from this repository.
    app: app ? corpus([join(app, 'src'), join(app, 'App.tsx')], ['.ts', '.tsx', '.js']) : undefined,
    appShared: app ? corpus([join(app, 'godbot')], ['.ts', '.tsx', '.js']) : undefined,
  }
  return {
    'team-channel': teamChannel(src, scans),
    'feed-events': feedEvents(src),
    rpc: rpc(src),
    'mobile-api': mobileApi(src, scans),
    link: link(src),
    'cli-mcp': cliMcp(src),
    'automation-http': automationHttp(src),
    'update-source': updateSource(src),
  }
}
