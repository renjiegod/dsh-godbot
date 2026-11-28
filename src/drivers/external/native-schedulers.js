// What a local agent CLI offers for doing something later: a timer, loop or wake-up in
// its own process, or a schedule in its vendor's cloud. Godbot closes an idle CLI process
// a few minutes after its turn, which ends the first kind before it fires, and a cloud run
// answers where the chat never hears it. A Bot schedules with Godbot's `automation` tool
// instead (team-runtime/core/schedules.js), so a CLI that can take its own scheduling
// tools off at launch does. One that cannot is told so in the local-agent prompt.

// Claude Code: session cron (CronCreate and the rest), the self-paced wake-ups of /loop,
// cloud routines (RemoteTrigger), and the two skills that drive them. The skills also
// leave the slash menu Godbot shows for a Claude Code Bot (slash-catalog.js).
export const CLAUDE_SCHEDULING_SKILLS = Object.freeze(['loop', 'schedule'])
export const CLAUDE_SCHEDULING_TOOLS = Object.freeze(['CronCreate', 'CronDelete', 'CronList', 'ScheduleWakeup', 'RemoteTrigger',
  ...CLAUDE_SCHEDULING_SKILLS.map(name => `Skill(${name})`)])

// The launch arguments that take them off: the tools leave the CLI's list, and a call
// of either skill comes back "blocked by permission rules".
export const claudeSchedulingDenial = () => ['--disallowedTools', CLAUDE_SCHEDULING_TOOLS.join(',')]
