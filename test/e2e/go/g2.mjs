import { randomUUID } from 'node:crypto'
import { until } from '../host.mjs'

// What the G2 parts of the frozen cases share. Where a frozen case types into the
// Web composer (P2.7), its G2 part sends what the composer sends: the team
// channel's send, or session/prompt for a steer.

export const send = (host, sessionId, text, extra = {}) => host.bot('send', { sessionId, text, requestId: randomUUID(), ...extra })

export const greeted = (host, bot) => until(async () => (await host.bot('chat', { botId: bot.id })).items?.some(item => item.kind === 'bot') &&
  !(await host.bot('state')).partsRunning?.[bot.sessionId ?? bot.id], bot.name + ' greeted the user')

export const idle = (host, part) => until(async () => !(await host.bot('state')).partsRunning?.[part], 'the Bot is idle')

export const replied = (host, bot, text, extra = {}) => until(async () => (await host.bot('chat', { botId: bot.id ?? bot, ...extra })).items
  .find(item => item.kind === 'bot' && item.text === text), 'the conversation shows ' + text.slice(0, 60))

export const lastUser = body => JSON.stringify(body.messages?.findLast(message => message.role === 'user')?.content ?? '')

// Whether the model is reading a tool's result: the last user message carries one.
export const afterTool = body => lastUser(body).includes('"tool_result"')
