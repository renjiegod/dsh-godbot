import assert from 'node:assert/strict'
import { readdirSync, readFileSync } from 'node:fs'
import { registerHooks } from 'node:module'
import { after, before, test } from 'node:test'
import { DICTIONARY, hostPattern, hostText, installLocale } from '../../src/client/team-ui/i18n.js'
import { commentText } from '../../src/team/work-board-discussion-format.js'

// The work board host writes English for Bots and people alike; the interface translates
// what people read with hostText(). These tests keep every such message translatable.
const hostDir = new URL('../../src/host/', import.meta.url)
const hostFiles = readdirSync(hostDir).filter(name => /^work-board.*\.js$/.test(name))
const lifecycleSource = readFileSync(new URL('work-board-lifecycle.js', hostDir), 'utf8')

// Text only Bots read: the prompts that deliver work and comments to a Bot.
const botOnly = [
  /^The user posted the following comment on the work item\./,
  /^Earlier comments for context:/,
  /^Quoted text and review notes:/,
  /^The user attached: /,
  /^Acceptance criteria: /,
  /^Review or retry note: /,
]
const sql = /\b(?:SELECT|INSERT|UPDATE|DELETE|JOIN|CASE WHEN|ROLLBACK|SAVEPOINT|json_each|json_extract)\b/
const cjk = /[㐀-鿿]/

// String literals of a host file, with `'text ' + count + ' more'` joined into one message
// and a sample number in place of the expression, as hostText() will see it at run time.
function literals(source) {
  const name = '[A-Za-z_$][\\w$.]*'
  const text = source
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/(^|[\s;{}(),])\/\/.*$/gm, '$1')
    .replace(new RegExp(`(['"])([^'"\\n]*)\\1 \\+ ${name} \\+ (['"])([^'"\\n]*)\\3`, 'g'), (_m, _q, a, _q2, b) => `'${a}7${b}'`)
    .replace(new RegExp(`(['"])([^'"\\n]*)\\1 \\+ ${name}(?![\\w$.(])`, 'g'), (_m, _q, a) => `'${a}7'`)
    .replace(new RegExp(`(?<![\\w$.])${name} \\+ (['"])([^'"\\n]*)\\1`, 'g'), (_m, _q, b) => `'7${b}'`)
  return [...text.matchAll(/(['"])((?:\\.|(?!\1)[^\\\n])*)\1/g)].map(match => match[2])
}

// A sentence for people: starts with a capital or a number, has three words or more and
// some lowercase, and is not SQL, a log format or a Bot prompt.
const prose = text => /^[A-Z0-9]\S*\s+\S+\s+\S+/.test(text) && /[a-z]/.test(text)
  && !sql.test(text) && !text.includes('%s') && !botOnly.some(pattern => pattern.test(text))

// The reasons the lifecycle blocks work with. block() also files each one as the Bot's
// blocker comment, which people read in the activity stream.
function blockReasons(source) {
  const named = Object.fromEntries([...source.matchAll(/^const (\w+) = '([^'\n]+)'$/gm)].map(match => [match[1], match[2]]))
  const reasons = []
  for (const call of source.matchAll(/this\.block\(/g)) {
    let depth = 1
    let end = call.index + call[0].length
    for (; end < source.length && depth; end++) {
      if (source[end] === '(') depth++
      else if (source[end] === ')') depth--
    }
    const args = source.slice(call.index + call[0].length, end - 1)
    for (const text of literals(args)) if (prose(text)) reasons.push(text)
    const last = args.split(',').at(-1).trim()
    if (Object.hasOwn(named, last)) reasons.push(named[last])
  }
  return reasons
}

let active = 'zh'
let vocabulary
let hooks
let uninstall

before(async () => {
  hooks = registerHooks({
    resolve(specifier, context, nextResolve) {
      if (specifier === 'react') return { url: 'mock:react', shortCircuit: true }
      return nextResolve(specifier, context)
    },
    load(url, context, nextLoad) {
      if (url !== 'mock:react') return nextLoad(url, context)
      return {
        format: 'module',
        shortCircuit: true,
        source: `
          export const useCallback = (fn) => fn;
          export const useEffect = () => {};
          export const useRef = (v) => ({ current: v });
          export const useState = (v) => [v, () => {}];
        `,
      }
    },
  })
  vocabulary = await import('../../src/host/team-runtime/shared/work-board.js')
  uninstall = installLocale({
    register() {},
    getLocale: () => ({ active }),
    bind: () => key => DICTIONARY[active]?.[key] ?? key,
  })
})

after(() => {
  uninstall?.()
  hooks?.deregister()
})

test('the work board host writes English, and every message people read has Chinese', () => {
  const missing = []
  for (const file of hostFiles) {
    for (const text of literals(readFileSync(new URL(file, hostDir), 'utf8'))) {
      assert.doesNotMatch(text, cjk, `${file} writes Chinese; write English and translate it in i18n.js: ${text}`)
      if (!prose(text)) continue
      const shown = hostText(text)
      if (shown === text || !cjk.test(shown)) missing.push(`${file}: ${text}`)
    }
  }
  assert.deepEqual(missing, [], 'Add these work board messages to WORK_BOARD_HOST_ZH or HOST_ERRORS in i18n.js')
})

test('hostText translates host messages only, in the interface language', () => {
  active = 'zh'
  assert.equal(hostText('Waiting for the successor turn.'), '等待接续的回合。')
  assert.equal(hostText('A comment can be at most 20000 characters long.'), '评论最多 20000 个字符。')
  assert.equal(hostText('Deliveries waiting for review: 3'), '3 项交付等待验收')
  assert.equal(hostText('Automatic failover from Codex.'), '已从 Codex 自动切换。')
  assert.equal(hostText('Automatic failover from the previous Bot.'), '已从上一个 Bot 自动切换。')
  // A Bot's own progress passes through untouched.
  assert.equal(hostText('Waiting for the successor turn. Then I ship it.'), 'Waiting for the successor turn. Then I ship it.')
  assert.equal(hostText('SOL 空单止损规则正常'), 'SOL 空单止损规则正常')
  // The Android client translates numbers and names with the same patterns.
  assert.equal(hostPattern('Deliveries waiting for review: 2', 'zh'), '2 项交付等待验收')
  assert.equal(hostPattern('Waiting for the successor turn.', 'zh'), null)
  active = 'zh-TW'
  assert.equal(hostText('The goal is paused.'), '目標已暫停。')
  active = 'en'
  assert.equal(hostText('Waiting for the successor turn.'), 'Waiting for the successor turn.')
  active = 'zh'
})

test('activity comments the host files show its words in the interface language', () => {
  const reasons = blockReasons(lifecycleSource)
  assert.ok(reasons.includes('The host restarted. Waiting for an attributable continuation or delivery receipt.'), reasons.join('\n'))
  assert.ok(reasons.includes('Failover delivery needs checking before this work can be retried.'), reasons.join('\n'))
  assert.ok(reasons.length >= 15, reasons.join('\n'))
  active = 'zh'
  const english = reasons.filter(body => !cjk.test(commentText({ activity: 'blocked', body }, hostText)))
  assert.deepEqual(english, [], 'Blocker comments the host files read in English')
  assert.equal(commentText({ activity: 'blocked', body: 'The queued input was withdrawn.' }, hostText), '排队中的消息已撤回。')
  // A Bot's own words, and every comment a person or Bot posts, read as written.
  assert.equal(commentText({ activity: 'progress', body: 'Waiting for the successor turn. Then I ship it.' }, hostText),
    'Waiting for the successor turn. Then I ship it.')
  assert.equal(commentText({ body: 'Waiting for the successor turn.' }, hostText), 'Waiting for the successor turn.')
  assert.equal(commentText({ activity: 'started', body: '' }, hostText), '')
  active = 'en'
  assert.equal(commentText({ activity: 'blocked', body: 'The queued input was withdrawn.' }, hostText), 'The queued input was withdrawn.')
  active = 'zh'
  // The activity stream shows each comment through commentText(), never the raw body.
  const discussion = readFileSync(new URL('../../src/client/work-board-discussion.js', import.meta.url), 'utf8')
  assert.match(discussion, /MarkdownText, \{ text: commentText\(entry, hostText\)/)
  assert.doesNotMatch(discussion, /MarkdownText, \{ text: entry\.body\b/)
})

test('board names and history phrases have Chinese in both clients', () => {
  const { phaseNames, sourceNames, markNames, actionNames, eventPhrases, lifecycleNames, auditFields, otherEventPhrase } = vocabulary
  const maps = { phaseNames, sourceNames, markNames, actionNames, eventPhrases, lifecycleNames, auditFields, other: { otherEventPhrase } }
  const missing = []
  for (const [name, map] of Object.entries(maps)) {
    for (const [key, text] of Object.entries(map)) {
      if (!Object.hasOwn(DICTIONARY.zh, text)) missing.push(`${name}.${key}: ${text}`)
    }
  }
  assert.deepEqual(missing, [])
})

test('every history event the lifecycle writes reads as a phrase', () => {
  const { eventPhrase, eventPhrases } = vocabulary
  const kinds = new Set()
  for (const match of lifecycleSource.matchAll(/this\.(?:move|write)\([^,)\n]+, [^,)\n]+, '([a-z-]+)'/g)) kinds.add(match[1])
  for (const match of lifecycleSource.matchAll(/this\.(?:move|write)\([^)\n]*?\bkind: '([a-z-]+)'/g)) kinds.add(match[1])
  assert.ok(kinds.has('dependency') && kinds.has('requirements') && kinds.has('budget'), [...kinds].join(' '))
  assert.deepEqual([...kinds].filter(kind => !Object.hasOwn(eventPhrases, kind)), [])

  // A blocked move records its failure code as the kind; it reads by where the work went.
  assert.equal(eventPhrase({ kind: 'stopped', from: 'running', state: 'blocked' }), 'marked the work blocked')
  assert.equal(eventPhrase({ kind: 'restart', from: 'queued', state: 'blocked' }), 'marked the work blocked')
  assert.equal(eventPhrase({ kind: 'dependency', state: 'waiting' }), 'updated the subtask status')
  assert.equal(eventPhrase({ kind: 'something-new', state: 'running' }), 'updated the work')
})
