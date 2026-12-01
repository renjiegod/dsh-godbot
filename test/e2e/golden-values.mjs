// Observable business fields of the public reads. Live activity, a running
// turn's preview and inferred defaults are covered by their dedicated flows.
const pick = (value, fields) => Object.fromEntries(fields.filter(key => Object.hasOwn(value, key))
  .map(key => [key, value[key]]))

export function teamRequest(request) {
  const body = request.body ?? request.args
  return body?.payload?.args ?? body
}

function sessionOwners(bots) {
  const owners = new Map()
  for (const bot of bots) {
    // The current part can move during a background turn. The durable fact is
    // which Bot owns that part. Full rosters expose the conversation membership.
    const parts = Array.isArray(bot.conversations)
      ? bot.conversations.flatMap(({ id, head, parts }) => [id, head, ...(parts ?? [])])
      : [bot.sessionId]
    for (const id of [bot.id, ...(bot.parts ?? []), ...parts]) {
      if (typeof id !== 'string') continue
      if (!owners.has(id)) owners.set(id, new Set())
      owners.get(id).add(bot.id)
    }
  }
  return owners
}

function roster(value) {
  const view = pick(value, ['mainBotId', 'mainBotIds'])
  if (Array.isArray(value.bots)) {
    const owners = sessionOwners(value.bots)
    view.bots = value.bots.map(bot => ({
      ...pick(bot, ['id', 'name', 'role', 'model', 'effort', 'section', 'sectionId', 'accountProfileId',
        'capabilities', 'disabledSkills', 'instructions', 'sandboxKind']),
      sessionOwners: typeof bot.sessionId === 'string' ? [...(owners.get(bot.sessionId) ?? [])] : bot.sessionId,
    }))
  }
  if (Array.isArray(value.rooms)) view.rooms = value.rooms.map(room => pick(room,
    ['id', 'sessionId', 'name', 'members', 'admin', 'mode', 'notice']))
  if (Array.isArray(value.sections)) view.sections = value.sections.map(section => pick(section, ['id', 'name', 'description']))
  if (Array.isArray(value.tasks)) view.tasks = value.tasks.map(task => pick(task,
    ['id', 'ownerId', 'title', 'criteria', 'requesterId', 'teamId']))
  return view
}

function chat(value) {
  const view = pick(value, ['botId', 'sessionId', 'roomId'])
  if (!Array.isArray(value.items)) return view
  const turns = new Map()
  const tools = new Map()
  view.items = value.items.map(item => {
    const message = pick(item, ['kind', 'role', 'text', 'body', 'who', 'name', 'author', 'botId',
      'sessionId', 'roomId', 'workItemId', 'taskId', 'deliveryId', 'conversationId', 'questionId', 'parentId',
      'replyTo'])
    if (item.turn !== undefined) {
      if (!turns.has(item.turn)) turns.set(item.turn, turns.size + 1)
      message.turn = turns.get(item.turn)
    }
    if (item.toolId !== undefined) {
      if (!tools.has(item.toolId)) tools.set(item.toolId, tools.size + 1)
      message.toolId = tools.get(item.toolId)
    }
    return message
  })
  return view
}

export function businessValue(endpoint, value) {
  if (!value || typeof value !== 'object') return undefined
  switch (endpoint) {
    case 'hello': {
      const view = pick(value, ['api', 'apiMin', 'apiMax', 'feed', 'rpc', 'readOnly'])
      if (Array.isArray(value.capabilities)) view.capabilities = [...value.capabilities].sort()
      if (value.plugin) view.plugin = pick(value.plugin, ['name', 'version'])
      return view
    }
    case 'state':
    case 'snapshot': return roster(value)
    case 'chat':
    case 'room-chat': return chat(value)
    case 'board-item': return pick(value, ['id', 'title', 'description', 'criteria', 'owner', 'parent', 'taskId'])
  }
}
