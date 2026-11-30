import { createHash, randomUUID } from 'node:crypto'
import { closeSync, constants, fstatSync, lstatSync, mkdirSync, openSync, readdirSync, readSync } from 'node:fs'
import { unlink, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { defineTool } from '@deepseek-ai/dsh-tools'
import { JSON_SCHEMA, load } from 'js-yaml'
import { replaceFile } from './files.js'
import { output } from './tools.js'

export const BOT_SKILLS_CONTEXT = 'godbot-bot-skills'
const SKILL_FILE = 'SKILL.md'
const MAX_BYTES = 64 * 1024
const NAME = /^[a-z0-9]+(?:-[a-z0-9]+)*$/u
const validName = name => typeof name === 'string' && name.length <= 64 && NAME.test(name)
const botFolder = id => /^[\w-]{1,128}$/u.test(id) ? id : createHash('sha256').update(id).digest('hex')
const foldersFor = id => ['skills', 'bots', botFolder(id)]

export const botSkillsDirectory = (home, id) => join(home, ...foldersFor(id))

// This is the host data directory. Never follow a link in a Bot-controlled path.
function checkedDirectory(root, folders, create = false) {
  let directory = root
  for (const folder of folders) {
    directory = join(directory, folder)
    if (create) {
      try { mkdirSync(directory, { mode: 0o700 }) }
      catch (error) { if (error.code !== 'EEXIST') throw error }
    }
    if (!lstatSync(directory).isDirectory()) throw new Error('Bot skill directories must be ordinary directories.')
  }
  return directory
}

function readSkillFile(path) {
  if (!lstatSync(path).isFile()) throw new Error('Bot skill files must be ordinary files.')
  const file = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
  try {
    const info = fstatSync(file)
    if (!info.isFile()) throw new Error('Bot skill files must be ordinary files.')
    if (info.size > MAX_BYTES) throw new Error('Bot skill files are limited to 64 KiB.')
    const buffer = Buffer.allocUnsafe(MAX_BYTES + 1)
    let length = 0
    while (length < buffer.length) {
      const count = readSync(file, buffer, length, buffer.length - length, null)
      if (count === 0) break
      length += count
    }
    if (length > MAX_BYTES) throw new Error('Bot skill files are limited to 64 KiB.')
    return buffer.toString('utf8', 0, length)
  } finally {
    closeSync(file)
  }
}

function metadata(name, markdown) {
  const header = /^\uFEFF?---[ \t]*\r?\n([\s\S]*?)^---[ \t]*(?:\r?\n|$)/mu.exec(markdown)
  if (header?.index !== 0) throw new Error('SKILL.md needs YAML frontmatter with name and description.')
  const fields = load(header[1], { schema: JSON_SCHEMA })
  if (fields?.name !== name || typeof fields.description !== 'string' || fields.description.trim() === '') {
    throw new Error('SKILL.md needs a name matching its folder and a nonempty description.')
  }
  return {
    name,
    description: fields.description.trim().replace(/\s+/gu, ' ').slice(0, 500),
    discoverable: fields['disable-model-invocation'] !== true,
  }
}

function skillsIn(home, id) {
  let directory
  try { directory = checkedDirectory(home, foldersFor(id)) }
  catch (error) {
    if (error.code === 'ENOENT') return []
    throw error
  }
  const entries = readdirSync(directory, { withFileTypes: true })
    .filter(entry => entry.isDirectory() && validName(entry.name))
    .sort((a, b) => a.name.localeCompare(b.name, 'en'))
  const skills = []
  for (const { name } of entries) {
    try {
      const skillDir = checkedDirectory(directory, [name])
      skills.push(metadata(name, readSkillFile(join(skillDir, SKILL_FILE))))
    } catch { /* An incomplete or invalid skill does not hide the other skills. */ }
  }
  return skills
}

const formatList = skills => skills.map(({ name, description }) => `- ${name}: ${description}`).join('\n')
const disabledSkills = bot => Array.isArray(bot.disabledSkills) ? bot.disabledSkills : []
const enabledFor = (bot, name) => !disabledSkills(bot).includes(name)

export function install(rt) {
  const { ctx, home } = rt
  const supportsBotSkills = bot => !rt.isRemoteAgentRef?.(bot.model ?? bot.appliedModel)
  const caller = id => rt.isBotSession(id) ? rt.botOf(rt.selfOf(id)) : undefined
  const requireBot = async exec => {
    await rt.load()
    const bot = caller(exec.agent?.id)
    if (!bot) throw new Error('This tool is available in Bot conversations.')
    return bot
  }

  if (typeof ctx.systemPrompt?.context === 'function') ctx.effect(() => ctx.systemPrompt.context({
    name: BOT_SKILLS_CONTEXT,
    order: 701,
    required: true,
    interpolate: false,
    text: context => {
      const bot = caller(context?.agent?.id)
      if (!bot || !supportsBotSkills(bot)) return ''
      let skills
      try { skills = skillsIn(home, bot.id).filter(skill => skill.discoverable && enabledFor(bot, skill.name)) }
      catch { return '' }
      if (!skills.length && !disabledSkills(bot).length) return ''
      return [
        'Skills for this Bot. Call read_bot_skill with the skill name before applying it, even if you used it in an earlier turn. Only use skills the tool currently allows.',
        formatList(skills),
      ].filter(Boolean).join('\n')
    },
  }), 'godbot: Bot skills context')

  rt.teamTools.push(defineTool({
    name: 'read_bot_skill',
    description: 'Read a skill maintained for this Bot. Omit name to list your skills and find their directory. Read SKILL.md before applying a skill.',
    parameters: {
      name: { type: 'string', description: 'Skill name from this Bot’s skill list' },
      file: { type: 'string', description: 'Optional UTF-8 supporting file relative to the skill directory, such as references/checklist.md. Defaults to SKILL.md.' },
    },
    output,
    async execute({ name, file }, exec) {
      const bot = await requireBot(exec)
      if (name === undefined && file === undefined) {
        const list = formatList(skillsIn(home, bot.id).filter(skill => enabledFor(bot, skill.name))) || 'No enabled personal skills.'
        return `Your skills directory: ${botSkillsDirectory(home, bot.id)}\n${list}`
      }
      if (!validName(name)) throw new Error('Use the skill name, with lowercase letters, digits and single hyphens.')
      if (!enabledFor(bot, name)) throw new Error(`The user disabled "${name}" in Bot Details.`)
      const parts = (file ?? SKILL_FILE).split('/')
      if (parts.some(part => !part || part === '.' || part === '..' || /[\\:\0]/u.test(part) || /[ .]$/u.test(part))) {
        throw new Error('Use a file path relative to the skill directory.')
      }
      try {
        const directory = checkedDirectory(home, [...foldersFor(bot.id), name])
        const markdown = readSkillFile(join(directory, SKILL_FILE))
        metadata(name, markdown)
        if (parts.length === 1 && parts[0] === SKILL_FILE) return markdown
        const leaf = parts.pop()
        return readSkillFile(join(checkedDirectory(directory, parts), leaf))
      } catch (error) {
        if (error.code === 'ENOENT') throw new Error(`No such file in your skill "${name}".`)
        throw error
      }
    },
  }), defineTool({
    name: 'save_bot_skill',
    description: 'Create or update this Bot’s own SKILL.md when the user asks to maintain a skill for you. Read an existing skill before editing it. Shared capabilities are managed separately.',
    parameters: {
      name: { type: 'string', required: true, description: 'Skill name with lowercase letters, digits and single hyphens' },
      content: { type: 'string', required: true, description: 'Complete SKILL.md including YAML frontmatter with matching name and a description' },
    },
    output,
    async execute({ name, content }, exec) {
      const bot = await requireBot(exec)
      const writable = () => {
        const readOnly = rt.readOnly()
        if (readOnly !== undefined) throw new Error(readOnly)
        const policy = ctx.get?.('sandboxPolicy')?.resolve({ session: exec.agent.session })
        if (policy?.mode === 'read-only') throw new Error('This conversation has read-only permissions.')
        if (caller(exec.agent.id)?.id !== bot.id) throw new Error('This conversation no longer belongs to the Bot.')
        exec.signal?.throwIfAborted()
      }
      writable()
      if (!validName(name)) throw new Error('Use a skill name with lowercase letters, digits and single hyphens, up to 64 characters.')
      if (Buffer.byteLength(content, 'utf8') > MAX_BYTES) throw new Error('Bot skill files are limited to 64 KiB.')
      metadata(name, content)
      const folders = [...foldersFor(bot.id), name]
      const directory = checkedDirectory(home, folders, true)
      const path = join(directory, SKILL_FILE)
      const temp = join(directory, `.${randomUUID()}.tmp`)
      const check = () => {
        writable()
        checkedDirectory(home, folders)
        const existing = lstatSync(path, { throwIfNoEntry: false })
        if (existing && !existing.isFile()) throw new Error('SKILL.md must be an ordinary file.')
      }
      try {
        await writeFile(temp, content, { flag: 'wx', mode: 0o600 })
        check()
        await replaceFile(temp, path, check)
      } finally {
        await unlink(temp).catch(() => {})
      }
      return enabledFor(bot, name)
        ? `Saved ${path}. You can read it now. The catalog refreshes in your next turn.`
        : `Saved ${path}. The skill is disabled in Bot Details.`
    },
  }))

  function settingsBot(id) {
    const bot = rt.botOf(id)
    if (!bot) throw new Error('Unknown Bot.')
    if (!supportsBotSkills(bot)) throw new Error('This Bot uses a remote Agent’s skills.')
    return bot
  }

  // Serialize settings changes so a failed save can restore exactly the prior choice.
  let writes = Promise.resolve()
  function setBotSkill({ botId, name, enabled }) {
    const run = writes.then(async () => {
      const bot = settingsBot(botId)
      const readOnly = rt.readOnly()
      if (readOnly !== undefined) throw new Error(readOnly)
      if (!validName(name) || typeof enabled !== 'boolean') throw new Error('Choose a skill and whether to enable it.')
      if (!skillsIn(home, bot.id).some(skill => skill.name === name)) throw new Error('This skill is no longer available. Refresh the list.')
      if (enabledFor(bot, name) === enabled) return true
      const previous = bot.disabledSkills
      bot.disabledSkills = enabled ? disabledSkills(bot).filter(skill => skill !== name) : [...disabledSkills(bot), name]
      try { await rt.save({ required: true }) }
      catch (error) {
        if (previous === undefined) delete bot.disabledSkills
        else bot.disabledSkills = previous
        throw error
      }
      return true
    })
    writes = run.catch(() => {})
    return run
  }

  rt.botSkillSettings = {
    flags: bot => supportsBotSkills(bot) ? disabledSkills(bot) : undefined,
    list: id => skillsIn(home, settingsBot(id).id).map(({ name, description }) => ({ name, description })),
    set: setBotSkill,
  }
}
