// Godbot owns the conversation, approvals, tool bridge and permissions. Its
// Claude 0.3.8 transport has no settings stream, and advertises four aliases.
// Attach the same native controls used by a direct Godbot session to its child.
import { randomUUID } from 'node:crypto'
import { ClaudeControlSession, configureClaude, configureClaudeSpeed, describeClaude } from '../drivers/external/claude-settings.js'
import { attachClaudeBotTimeline } from './claude-bot-timeline.js'
import { readTaskOutput, stopBackgroundTask } from '../drivers/external/claude-tasks.js'

import { ClaudeEngine } from './team-runtime/core/local-agents/claude.js'
import { claudeSpeedOption } from './team-runtime/core/local-agents/model-options.js'

class TeamClaudeControl extends ClaudeControlSession {
  constructor(session, options) {
    super()
    this.session = session
    this.launchModel = options.model
    this.resumeId = options.resumeId
    attachClaudeBotTimeline(session, {
      cwd: options.cwd,
      usageDelivery: () => this.usageDelivery,
      onControl: response => {
        if (!this.controlRequests?.has(response?.request_id)) return false
        this.receiveControl(response)
        return true
      },
    })
  }

  write(message) {
    const input = this.session.child?.stdin
    if (!input?.writable || this.session.dead) return Promise.reject(new Error('Claude input is closed'))
    return new Promise((resolve, reject) => {
      input.write(JSON.stringify(message) + '\n', (error) => (error ? reject(error) : resolve()))
    })
  }
}

class WorkspaceClaudeEngine extends ClaudeEngine {
  controls = new WeakMap()
  env = { CLAUDE_CODE_CHILD_SESSION: undefined }

  constructor(route, spec, dependencies) {
    super(route, { ...spec, args: [...(spec.args ?? []), '--include-partial-messages'] }, dependencies)
  }

  async open(id, options) {
    const session = await super.open(id, options)
    if (!this.controls.has(session)) this.controls.set(session, new TeamClaudeControl(session, options))
    return session
  }

  async listModels({ cwd }) {
    const id = randomUUID()
    try {
      const session = await this.open(id, { cwd })
      const control = this.controls.get(session)
      const metadata = await describeClaude(control)
      // The adapter caches a successful probe for the route. A slow startup
      // must leave that cache empty so the next model lookup can probe again.
      const timeout = control.metadataTimeout ?? control.settingsTimeout
      if (timeout) throw timeout
      const reasoning = (levels) =>
        metadata.canConfigureEffort && levels?.length ? { efforts: levels } : undefined
      this.defaultReasoning = reasoning(metadata.efforts)
      if (this.defaultReasoning && metadata.currentEffort)
        this.defaultReasoning.defaultEffort = metadata.currentEffort
      // Claude Code lists its default as a model of its own (`default`).
      const speed = claudeSpeedOption(metadata.models.find((model) => model.id === 'default'))
      this.defaultOptions = speed === undefined ? undefined : [speed]
      if (!metadata.models.length) return super.listModels()
      return metadata.models.map((model) => {
        const option = claudeSpeedOption(model)
        return {
          id: model.id,
          name: model.name,
          ...(model.description ? { description: model.description } : {}),
          reasoning: reasoning(model.efforts),
          ...(option === undefined ? {} : { options: [option] }),
        }
      })
    } finally {
      this.forget(id)
    }
  }

  async prompt(session, blocks, { effort, signal, options } = {}) {
    const control = this.controls.get(session)
    // A model or permission change reopens Godbot's CLI process. Clear a
    // previous override only on the process to which we actually applied it.
    const choice = effort ?? null
    if (choice !== (control.lastChoice ?? null)) {
      await configureClaude(control, { effort: choice })
      control.lastChoice = choice
      session.emit({
        type: 'effort',
        effort: control.currentEffort,
        defaultEffort: control.nativeDefaults.get(control.model),
      })
    }
    // Fast mode follows the Bot's speed on a model that has one (true, false, or null
    // for the user's own setting), the same way: only a change reaches the CLI.
    const fast = options?.speed
    if (fast !== undefined && fast !== (control.lastFast ?? null)) {
      await configureClaudeSpeed(control, fast)
      control.lastFast = fast
    }
    signal?.throwIfAborted()
    return super.prompt(session, blocks)
  }

  steer(session, input) {
    return session.prompt(Array.isArray(input) ? input : [{ type: 'text', text: input }], { steer: true })
  }

  // A background shell's or Monitor's output, and a background task's stop, through the
  // control session Godbot attached to the process (claude-tasks.js).
  taskOutput(session, taskId) {
    const control = this.controls.get(session)
    if (control === undefined || session.dead) return Promise.reject(new Error('Claude input is closed'))
    return readTaskOutput(control, taskId)
  }

  stopTask(session, taskId) {
    const control = this.controls.get(session)
    if (control === undefined || session.dead) return Promise.reject(new Error('Claude input is closed'))
    return stopBackgroundTask(control, taskId)
  }

  cancel(session) {
    if (!session.running || session.dead) return
    // Claude requires an ID even if the adapter has already stopped reading.
    session.write({ type: 'control_request', request_id: randomUUID(), request: { subtype: 'interrupt' } })
  }
}

export function createWorkspaceClaudeEngine(route, spec, dependencies) {
  return new WorkspaceClaudeEngine(route, spec, dependencies)
}
