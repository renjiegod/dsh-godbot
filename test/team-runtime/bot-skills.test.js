import assert from 'node:assert/strict'
import { mkdir, mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'
import { botSkillsDirectory, install } from '../../src/host/team-runtime/core/bot-skills.js'
import { isReadTool } from '../../src/host/team-runtime/core/governance.js'

test('Bot skills are resolved by conversation owner and only accept ordinary files inside that skill', async t => {
  const home = await mkdtemp(join(tmpdir(), 'godbot-bot-skills-'))
  t.after(() => rm(home, { recursive: true, force: true }))
  const owners = { first: 'a', later: 'a', groupMember: 'a', other: 'b' }
  const bots = { a: { id: 'a' }, b: { id: 'b' } }
  let context
  let policy = 'workspace-write'
  let saveError
  const rt = {
    home,
    ctx: {
      effect: callback => callback(),
      systemPrompt: { context: entry => { context = entry } },
      get: () => ({ resolve: () => ({ mode: policy }) }),
    },
    teamTools: [],
    load: async () => {},
    save: async () => { if (saveError) throw saveError },
    readOnly: () => undefined,
    isBotSession: id => Object.hasOwn(owners, id),
    selfOf: id => owners[id],
    botOf: id => bots[id],
  }
  install(rt)
  const exec = (tool, id, input) => rt.teamTools.find(entry => entry.name === tool).execute(input, {
    agent: { id, session: { id } },
  })
  const read = (id, args) => exec('read_bot_skill', id, args)
  const save = (id, args) => exec('save_bot_skill', id, args)
  const catalog = id => context.text({ agent: { id } })
  const name = 'check'
  const content = '---\nname: check\ndescription: >\n  Check the\n  first workflow.\n---\nRepeatable steps.\n'
  const directory = join(botSkillsDirectory(home, 'a'), name)
  assert.equal(catalog('first'), '')
  assert.equal(isReadTool('read_bot_skill'), true)
  assert.equal(isReadTool('save_bot_skill'), false)
  await save('first', { name, content })
  assert.equal(await readFile(join(directory, 'SKILL.md'), 'utf8'), content)
  assert.match(catalog('groupMember'), /Check the first workflow\./)
  assert.equal(catalog('other'), '')
  assert.equal(await read('later', { name }), content)
  await assert.rejects(read('other', { name }), /No such file/)
  await assert.rejects(read('relay', {}), /available in Bot conversations/)

  await mkdir(join(directory, 'references'))
  await writeFile(join(directory, 'references', 'steps.md'), 'Supporting steps.')
  assert.equal(await read('first', { name, file: 'references/steps.md' }), 'Supporting steps.')
  await assert.rejects(read('first', { name, file: '../notes.md' }), /relative/)
  await symlink(join(directory, 'references', 'steps.md'), join(directory, 'link.md'))
  await assert.rejects(read('first', { name, file: 'link.md' }), /ordinary files/)
  const settings = rt.botSkillSettings
  assert.deepEqual(settings.flags(bots.a), [])
  assert.deepEqual(settings.list('a').map(skill => skill.name), [name])
  assert.deepEqual(settings.list('b'), [])
  await settings.set({ botId: 'a', name, enabled: false })
  assert.deepEqual(settings.flags(bots.a), [name])
  assert.doesNotMatch(catalog('groupMember'), /Check the first workflow/)
  assert.doesNotMatch(await read('first', {}), /- check:/)
  await assert.rejects(read('later', { name }), /disabled/)
  await assert.rejects(read('first', { name, file: 'references/steps.md' }), /disabled/)
  assert.equal(await readFile(join(directory, 'SKILL.md'), 'utf8'), content)
  saveError = new Error('Could not save')
  await assert.rejects(settings.set({ botId: 'a', name, enabled: true }), saveError)
  assert.deepEqual(settings.flags(bots.a), [name])
  saveError = undefined
  await settings.set({ botId: 'a', name, enabled: true })
  assert.match(catalog('groupMember'), /Check the first workflow/)
  policy = 'read-only'
  await assert.rejects(save('first', { name, content: content.replace('first', 'updated') }), /read-only/)
  assert.equal(await read('first', { name }), content)
})
