// Modified for Godbot. See THIRD_PARTY_NOTICES.
// Scheduled tasks. DSH's schedule service stores each task with the Session it belongs
// to and, when it is due, sends its prompt to that Session as a new message. This
// module lists the team's tasks for Settings, creates and removes them there, and moves
// a Bot's tasks along when its chat goes on in a fresh part, so the Bot keeps seeing
// them. A group chat's task lives on the group's own Session, so the reminder reaches
// the group like a message from the user (see reminderText). DSH 0.2.0 mounts the service only with its Automation tasks bundle on, so
// the service is optional and every endpoint reports whether it is there. Bots
// schedule their own work through the automation tool below.
import { randomUUID } from 'node:crypto'
import { defineTool } from '@deepseek-ai/dsh-tools'
import { output } from './tools.js'
import { conversationOf, threadOfPart } from './threads.js'

const MAX_TITLE = 120
// A time input reports HH:mm, or HH:mm:ss when the browser's picker shows seconds.
const TIME = /^([01]\d|2[0-3]):[0-5]\d(:[0-5]\d)?$/
const withSeconds = time => (time.length === 5 ? `${time}:00` : time)

const invalid = message => Object.assign(new Error(message), { code: 'bot/invalid' })

// What a group sees of a due reminder: DSH frames it for one Session's model
// ("[SCHEDULE REMINDER]" with JSON fields); the group gets each prompt as one line.
export function reminderText(text) {
  const prompts = []
  const one = /^reminder_prompt_json: (.*)$/m.exec(text)
  const batch = /^reminders_json: (.*)$/m.exec(text)
  try {
    if (one) prompts.push(JSON.parse(one[1]))
    if (batch) for (const entry of JSON.parse(batch[1])) prompts.push(entry.reminder_prompt)
  } catch {
    // A framing this module cannot read goes to the group as it came.
    return text
  }
  const lines = prompts.filter(prompt => typeof prompt === 'string' && prompt.trim() !== '')
  return lines.length === 0 ? text : lines.map(prompt => `[Scheduled task] ${prompt}`).join('\n')
}

// The create request that gives a stored record its timing again, for a move.
function requestOf(record) {
  const base = { title: record.title, prompt: record.prompt }
  if (record.kind === 'after' || record.kind === 'at') return { ...base, at: record.scheduledAt }
  if (record.kind === 'every') return { ...base, every_seconds: record.everySeconds }
  if (record.kind === 'daily') return { ...base, daily: { time: record.time, time_zone: record.timeZone } }
  if (record.kind === 'weekly') return { ...base, weekly: { time: record.time, time_zone: record.timeZone, weekdays: record.weekdays } }
  if (record.kind === 'cron') return { ...base, cron: { expression: record.expression, time_zone: record.timeZone } }
  return null
}

// DSH 0.2.2 keeps tasks Host-wide, each with a delivery target, and changes them through
// edit(); DSH 0.2.1 keeps them by Session. Both are served.
const hostWide = service => typeof service.edit === 'function'
// The existing Session a task delivers to; a task that opens new Sessions has none.
const sessionOf = entry => entry.target === undefined ? entry.sessionId : entry.target.kind === 'session' ? entry.target.sessionId : undefined
const TIMING_KINDS = { at: 'at', every_seconds: 'every', daily: 'daily', weekly: 'weekly' }
const timingOf = (selector) => {
  const [key] = Object.keys(selector)
  return { kind: TIMING_KINDS[key], [key]: selector[key] }
}

// The settings form's timing as a create request selector.
function selectorOf(when) {
  const zone = typeof when?.timeZone === 'string' && when.timeZone !== '' ? when.timeZone : 'UTC'
  switch (when?.kind) {
    case 'at': {
      const at = new Date(String(when.at ?? ''))
      if (Number.isNaN(at.getTime())) throw invalid('Pick a date and time')
      if (at.getTime() <= Date.now()) throw invalid('Pick a time in the future')
      return { at: at.toISOString() }
    }
    case 'daily':
      if (!TIME.test(String(when.time))) throw invalid('Pick a time of day')
      return { daily: { time: withSeconds(when.time), time_zone: zone } }
    case 'weekly': {
      if (!TIME.test(String(when.time))) throw invalid('Pick a time of day')
      const weekdays = [...new Set((Array.isArray(when.weekdays) ? when.weekdays : []).map(Number))].filter(day => Number.isInteger(day) && day >= 1 && day <= 7).sort()
      if (weekdays.length === 0) throw invalid('Pick at least one day')
      return { weekly: { time: withSeconds(when.time), time_zone: zone, weekdays } }
    }
    case 'every': {
      const minutes = Number(when.minutes)
      if (!Number.isInteger(minutes) || minutes < 1 || minutes > 7 * 24 * 60) throw invalid('Repeat every 1 minute to 7 days')
      return { every_seconds: minutes * 60 }
    }
    default:
      throw invalid('Pick when it runs')
  }
}

// The automation tool: what a Bot can do with the automations of its own chat.
const AUTOMATION_ACTIONS = ['create', 'list', 'update', 'pause', 'resume', 'run', 'delete']
const AUTOMATION_OFF = 'Automation tasks are off in DSH. The user switches on Automation tasks on the Plugins page in Settings.'
const OTHER_CHAT_REFUSAL = 'This automation belongs to another chat. A Bot sees and changes only the automations of its own chat.'
const EVERY_MAX = 7 * 24 * 60
const WEEKDAY_NAMES = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun']
const hostZone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'

function zoneOf(value) {
  if (value === undefined || value === null || String(value).trim() === '') return hostZone()
  const zone = String(value).trim()
  try {
    Intl.DateTimeFormat('en-US', { timeZone: zone })
  } catch {
    throw invalid(`time_zone ${zone} is not an IANA time zone such as Asia/Shanghai`)
  }
  return zone
}

// The one timing a create or update names, as the Automation page's schedule. An update
// may name none and keep the timing it had.
export function whenOf(args, required) {
  const given = ['every_minutes', 'at', 'time', 'cron'].filter(key => args[key] !== undefined && args[key] !== null && args[key] !== '')
  const days = args.weekdays === undefined || args.weekdays === null || (Array.isArray(args.weekdays) && args.weekdays.length === 0) ? undefined : args.weekdays
  if (given.length === 0) {
    if (days !== undefined) throw invalid('weekdays go with time')
    if (required) throw invalid('Say when it runs: every_minutes, at, time (with weekdays for chosen days), or cron')
    return undefined
  }
  if (given.length > 1) throw invalid(`Give one timing, not ${given.join(' and ')}`)
  if (days !== undefined && given[0] !== 'time') throw invalid('weekdays go with time')
  switch (given[0]) {
    case 'every_minutes': {
      const minutes = Number(args.every_minutes)
      if (!Number.isInteger(minutes) || minutes < 1 || minutes > EVERY_MAX) throw invalid(`every_minutes is a whole number from 1 to ${EVERY_MAX}`)
      return { kind: 'every', minutes }
    }
    case 'at': {
      const at = new Date(String(args.at))
      if (Number.isNaN(at.getTime())) throw invalid('at is a date and time such as 2026-11-29T09:00:00+08:00')
      if (at.getTime() <= Date.now()) throw invalid('at must be in the future')
      return { kind: 'at', at: at.toISOString() }
    }
    case 'time': {
      const time = String(args.time).trim()
      if (!TIME.test(time)) throw invalid('time is HH:MM in 24-hour form')
      const timeZone = zoneOf(args.time_zone)
      if (days === undefined) return { kind: 'daily', time, timeZone }
      const weekdays = [...new Set((Array.isArray(days) ? days : [days]).map(Number))].sort((a, b) => a - b)
      if (weekdays.length === 0 || weekdays.some(day => !Number.isInteger(day) || day < 1 || day > 7)) throw invalid('weekdays are numbers from 1 (Monday) to 7 (Sunday)')
      return { kind: 'weekly', time, timeZone, weekdays }
    }
    default: {
      const expression = String(args.cron).trim()
      if (expression.split(/\s+/).length !== 5) throw invalid('cron is a 5-field expression such as "7 * * * *"')
      return { kind: 'cron', expression, timeZone: zoneOf(args.time_zone) }
    }
  }
}

// A create is keyed by its tool call, so a call that is retried does not make a second one.
export function requestIdOf(callId) {
  const id = String(callId ?? '').replace(/[^a-zA-Z0-9_-]/g, '_').slice(-120)
  return id === '' ? randomUUID() : id
}

// A time the way the user reads it on this computer.
function localTime(iso) {
  const at = new Date(iso)
  if (Number.isNaN(at.getTime())) return String(iso)
  const zone = hostZone()
  const part = Object.fromEntries(new Intl.DateTimeFormat('en-CA', {
    timeZone: zone, year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hourCycle: 'h23',
  }).formatToParts(at).map(({ type, value }) => [type, value]))
  return `${part.year}-${part.month}-${part.day} ${part.hour}:${part.minute} ${zone}`
}

function timingText(when) {
  switch (when?.kind) {
    case 'once': return `once at ${localTime(when.at)}`
    case 'interval': return when.minutes % 60 === 0 ? `every ${when.minutes / 60} hour${when.minutes === 60 ? '' : 's'}` : `every ${when.minutes} minutes`
    case 'daily': return `daily at ${when.time} ${when.timeZone}`
    case 'weekly': return `${(when.weekdays ?? []).map(day => WEEKDAY_NAMES[day - 1] ?? day).join(', ')} at ${when.time} ${when.timeZone}`
    case 'cron': return `cron "${when.expression}" ${when.timeZone}`
    case 'rrule': return `rrule ${when.rrule}`
    default: return 'on its own timing'
  }
}

// One automation as a list line: id, name, timing, state, next run, and where it runs
// when the caller can tell (`where`).
export function automationLine(item, where = '') {
  const next = item.nextAt ? `next ${localTime(item.nextAt)}` : 'no next run'
  return `- ${item.id} · "${item.title}" · ${timingText(item.trigger?.when)} · ${item.status} · ${next}${item.checkOnly ? ' · check only' : ''}${where ? ` · ${where}` : ''}`
}

export function install(rt) {
  const { ctx } = rt
  let service = null

  const attach = (sub) => {
    const own = sub.schedule
    service = own
    sub.effect(() => () => { if (service === own) service = null }, 'godbot: schedule service')
  }
  if (typeof ctx.inject === 'function') ctx.inject(['schedule'], attach)
  else if (ctx.get?.('schedule') !== undefined) attach({ schedule: ctx.get('schedule'), effect: (execute, label) => ctx.effect(execute, label) })

  // The Bot (and group chat) a task's Session speaks for, the group chat for a group's
  // own Session, or nothing for a Session outside the team.
  const ownerOf = (sessionId) => {
    const chat = rt.chatOwners.get(sessionId)
    if (chat !== undefined) return { botId: chat }
    const room = rt.roomOf(sessionId)
    if (room !== undefined) return { roomId: room.id }
    return rt.groupOwners.get(sessionId) ?? rt.pastOwners.get(sessionId)
  }
  const known = owner => owner !== undefined && (owner.botId === undefined ? rt.roomOf(owner.roomId) !== undefined : rt.botOf(owner.botId) !== undefined)

  async function schedulesView() {
    if (service === null) return { available: false, tasks: [] }
    const now = Date.now()
    const tasks = []
    for (const entry of await service.catalog()) {
      const sessionId = sessionOf(entry)
      const owner = sessionId === undefined ? undefined : ownerOf(sessionId)
      if (!known(owner)) continue
      // The state DSH derives for its own view: a task past its next firing reads
      // overdue; a paused one stays paused; any other is finished. catalog() carries
      // the status but not this state, so it is derived the same way here.
      const state = entry.status === 'active' ? (now >= Date.parse(entry.scheduledAt) ? 'overdue' : 'scheduled')
        : entry.status === 'paused' ? 'paused' : 'finished'
      tasks.push({ ...entry, sessionId, ...owner, state })
    }
    return { available: true, tasks }
  }

  const endpoints = {
    schedules: () => schedulesView(),
    async 'schedule-create'(body) {
      if (service === null) throw invalid('Automation tasks are off in DSH')
      const bot = rt.botOf(body.target)
      const room = rt.roomOf(body.target)
      if (bot === undefined && room === undefined) throw invalid('No such Bot or group chat')
      const title = String(body.title ?? '').trim()
      const prompt = String(body.prompt ?? '').trim()
      if (title === '') throw invalid('Give the task a name')
      if (title.length > MAX_TITLE) throw invalid(`Keep the name under ${MAX_TITLE} characters`)
      if (prompt === '') throw invalid('Say what the Bot should do')
      const sessionId = bot ? rt.chatOf(bot.id) : rt.sessionOfRoom(room)
      const selector = selectorOf(body.when)
      if (hostWide(service)) await service.create({ title, prompt, timing: timingOf(selector), target: { kind: 'session', sessionId } })
      else await service.create(sessionId, { title, prompt, ...selector })
      return schedulesView()
    },
    async 'schedule-delete'(body) {
      if (service === null) throw invalid('Automation tasks are off in DSH')
      if (ownerOf(body.sessionId) === undefined) throw invalid('No such task')
      if (hostWide(service)) {
        // Ids are Host-wide here, so the task must still deliver to the team Session named.
        const entry = (await service.catalog()).find(task => task.id === body.id)
        if (entry === undefined || sessionOf(entry) !== body.sessionId) throw invalid('No such task')
        await service.edit({ id: body.id, action: 'delete' })
      } else {
        await service.delete({ sessionId: body.sessionId, id: body.id })
      }
      return schedulesView()
    },
  }

  // A fresh part takes over the earlier part's active tasks: each is created again on
  // the fresh Session before the old one goes, so a failure leaves it where it was.
  async function moveSchedules(fromId, toId) {
    if (service === null) return
    // A Host-wide task changes its target in place and keeps its next firing; a
    // paused one moves too, so it resumes in the Bot's current part.
    if (hostWide(service)) {
      for (const entry of await service.catalog()) {
        if (entry.status === 'ended' || sessionOf(entry) !== fromId) continue
        await service.edit({ id: entry.id, action: 'update', patch: { target: { kind: 'session', sessionId: toId } } })
      }
      return
    }
    const records = await service.list({ sessionId: fromId })
    for (const record of records) {
      const request = requestOf(record)
      if (request === null || (request.at !== undefined && Date.parse(request.at) <= Date.now())) continue
      // A failed read or copy must prevent stopActivity from deleting an unmoved
      // task. Equal requests can be separate tasks; copy each source record.
      await service.create(toId, request)
      try {
        await service.delete({ sessionId: fromId, id: record.id })
      } catch (error) {
        // The copy is safe; archiving the earlier part will remove its old task.
        rt.warn('godbot: earlier copy of task %s not removed: %s', record.title, error?.message ?? error)
      }
    }
  }

  // The Bot-facing way to the same automations the user manages under Automation, for a
  // Bot on a model and on a local agent CLI alike: a Bot's automation delivers its
  // instructions to the Bot's own chat at each set time, so it outlives the turn, the CLI
  // process Godbot closes when it idles, and a restart. It goes through automationSetup,
  // the path the Automation page takes, so validation, check-only runs and history match.
  // DSH's own schedule_* tools are hidden from Bots (tools.js): this is the one way in.
  rt.teamTools.push(defineTool({
    name: 'automation',
    description: 'Schedule work for later or on a repeat: a reminder, an hourly check, a daily report. An automation sends its instructions as a new message at each set time to the conversation you create it in (from a group chat, to your own chat), and you do them in that turn, even when nothing else is running; if the user closes that conversation, it goes on in the one they continue in. The user sees and changes it under Automation. Your CLI\'s own timers, loops and cloud schedules, if you have any, do not last: use this instead, and never promise a check that is not scheduled here. create takes a title, the instructions, and exactly one timing: every_minutes, at, time (with weekdays for chosen days), or cron. Write the instructions as the message you want to receive, with every detail the run needs (ids, links, limits, who to tell and where), since nothing else from this conversation comes with it. check_only makes every run read-only: it checks and reports, and leaves files and outside systems unchanged. list shows your automations with their ids, next run and the conversation each runs in; update, pause, resume, run (once, now) and delete take an id. You see and change only the automations of your own chat.',
    parameters: {
      action: { type: 'string', required: true, enum: AUTOMATION_ACTIONS, description: 'What to do' },
      id: { type: 'string', description: 'update, pause, resume, run, delete: the automation id from list or create' },
      title: { type: 'string', description: `create, update: a short name the user sees under Automation, up to ${MAX_TITLE} characters` },
      instructions: { type: 'string', description: 'create, update: what to do each time, written as the message you will receive' },
      every_minutes: { type: 'number', description: 'Timing: repeat every this many minutes, 1 to 10080 (60 is hourly)' },
      at: { type: 'string', description: 'Timing: run once at this date and time, ISO 8601 with its offset, e.g. 2026-11-29T09:00:00+08:00' },
      time: { type: 'string', description: 'Timing: run every day at this time, HH:MM in 24-hour form; with weekdays, only on those days' },
      weekdays: { type: 'array', items: { type: 'number' }, description: 'With time: the days to run, 1 = Monday … 7 = Sunday' },
      cron: { type: 'string', description: 'Timing: a 5-field cron expression, e.g. "7 * * * *" for minute 7 of every hour' },
      time_zone: { type: 'string', description: 'IANA time zone for time and cron, e.g. Asia/Shanghai; this computer\'s zone when left out' },
      check_only: { type: 'boolean', description: 'create: every run only checks and reports, read-only' },
    },
    output,
    async execute(args, exec) {
      await rt.load()
      const bot = rt.botOf(rt.selfOf(exec.agent?.id))
      if (bot === undefined) return 'Only Bots on the team can use automation.'
      if (typeof rt.automationSetup !== 'function') return 'Automation is not available in this Godbot.'
      const action = String(args.action ?? '')
      if (!AUTOMATION_ACTIONS.includes(action)) throw invalid(`action is one of ${AUTOMATION_ACTIONS.join(', ')}`)
      const view = async () => {
        const { available, items } = await rt.automationSetup({ action: 'automation.setup.view' })
        if (available === false) throw invalid(AUTOMATION_OFF)
        return items ?? []
      }
      // A Bot's own automations deliver to its chat: the Automation page lists them with
      // the Bot as their target, whichever part of the chat they run in.
      const own = item => item.source === 'message' && item.target?.kind === 'message' && item.target.id === bot.id
      // Each one runs in one conversation of that chat: the one it was made in, while that
      // one is live, whichever is on screen. The call's own conversation, when it comes
      // from the Bot's own chat rather than a group, tells the Bot which runs where.
      const caller = exec.agent?.id
      const here = conversationOf(bot, caller)
      const whereOf = (item) => {
        const conversation = conversationOf(bot, item.sessionId)
        if (conversation === undefined) return ''
        return conversation.id === here?.id ? 'runs in this conversation' : `runs in conversation ${conversation.id}`
      }
      if (action === 'list') {
        const mine = (await view()).filter(own)
        return mine.length === 0 ? 'You have no automations.' : ['Your automations:', ...mine.map(item => automationLine(item, whereOf(item)))].join('\n')
      }
      if (action === 'create') {
        const title = String(args.title ?? '').trim()
        const instructions = String(args.instructions ?? '').trim()
        if (title === '') throw invalid('Give the automation a title')
        if (title.length > MAX_TITLE) throw invalid(`Keep the title under ${MAX_TITLE} characters`)
        if (instructions === '') throw invalid('Say in instructions what to do each time')
        const when = whenOf(args, true)
        await view()
        // Made from a part of the Bot's own chat, it runs in that part's conversation;
        // from a group, in the Bot's current conversation.
        const from = threadOfPart(bot, caller) !== undefined ? { sessionId: caller } : {}
        const created = await rt.automationSetup({
          action: 'automation.setup.create', requestId: requestIdOf(exec.callId),
          target: { kind: 'message', id: bot.id, ...from }, trigger: { kind: 'schedule', when },
          title, instructions, checkOnly: args.check_only === true,
        })
        const item = (await view()).find(entry => own(entry) && entry.id === created?.id)
        const where = item === undefined ? '' : whereOf(item)
        const runs = where === 'runs in this conversation' ? 'It runs in this conversation' : 'It runs in your own chat'
        return `Created: ${item ? automationLine(item).slice(2) : created?.id}. ${runs}; the user sees it under Automation.`
      }
      const id = String(args.id ?? '').trim()
      if (id === '') throw invalid(`${action} takes the id of one of your automations; list shows them`)
      const item = (await view()).find(entry => entry.source === 'message' && entry.id === id)
      if (item === undefined) throw invalid(`No automation ${id}. list shows yours.`)
      if (!own(item)) throw invalid(OTHER_CHAT_REFUSAL)
      const changes = action !== 'update' ? {} : (() => {
        const when = whenOf(args, false)
        const title = args.title === undefined ? undefined : String(args.title).trim()
        const instructions = args.instructions === undefined ? undefined : String(args.instructions).trim()
        if (title === undefined && instructions === undefined && when === undefined) throw invalid('update takes a new title, instructions or timing')
        if (title !== undefined && (title === '' || title.length > MAX_TITLE)) throw invalid(`Keep the title between 1 and ${MAX_TITLE} characters`)
        if (instructions === '') throw invalid('instructions cannot be empty')
        return { title, instructions, ...(when === undefined ? {} : { when }) }
      })()
      await rt.automationSetup({
        action: 'automation.setup.change', source: 'message', operation: action,
        id, sessionId: item.sessionId, updatedAt: item.updatedAt, ...changes,
      })
      if (action === 'delete') return `Deleted ${id}.`
      const after = (await view()).find(entry => own(entry) && entry.id === id)
      const done = { update: 'Updated', pause: 'Paused', resume: 'Resumed', run: 'Started a run of' }[action]
      return `${done}: ${after ? automationLine(after, whereOf(after)).slice(2) : id}.`
    },
  }))

  Object.assign(rt, { scheduleEndpoint: (endpoint, body) => endpoints[endpoint](body ?? {}), moveSchedules })
}
