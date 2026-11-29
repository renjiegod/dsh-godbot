import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import { ClaudeTaskBook, plainTaskOutput, readTaskOutput, stopBackgroundTask, tasksNeedingProcess } from '../../src/drivers/external/claude-tasks.js'

const changed = tasks => ({ type: 'system', subtype: 'background_tasks_changed', tasks })
const started = fields => ({ type: 'system', subtype: 'task_started', is_backgrounded: true, ...fields })

describe('the background tasks of a Claude Code process', () => {
  test('a task names the command of the call that started it, whichever frame comes first', () => {
    let clock = 1000
    const book = new ClaudeTaskBook(() => clock)
    book.noteCall({ type: 'tool_use', id: 'toolu_1', name: 'Bash', input: { command: 'sleep 4 && echo done', description: 'Probe sleep', run_in_background: true } })
    // Claude Code sends the level before the task's task_started (claude 2.1.332).
    assert.equal(book.observe(changed([{ task_id: 'b1', task_type: 'local_bash', description: 'Probe sleep' }])), true)
    clock = 1500
    assert.equal(book.observe(started({ task_id: 'b1', tool_use_id: 'toolu_1', description: 'Probe sleep', task_type: 'local_bash' })), false)
    assert.deepEqual(book.view(), [{ id: 'b1', kind: 'shell', title: 'Probe sleep', command: 'sleep 4 && echo done', since: 1000, output: true }])
    assert.deepEqual(book.live.map(task => task.task_id), ['b1'])
  })

  test('a Monitor is a shell task on the wire, told apart by its call', () => {
    const book = new ClaudeTaskBook(() => 5)
    book.noteCall({ type: 'tool_use', id: 'toolu_m', name: 'Monitor', input: { command: 'gh run watch 42', description: 'Watch CI', timeout_ms: 120000 } })
    book.observe(started({ task_id: 'm1', tool_use_id: 'toolu_m', description: 'Watch CI', task_type: 'local_bash' }))
    book.observe(changed([{ task_id: 'm1', task_type: 'local_bash', description: 'Watch CI' }]))
    assert.deepEqual(book.view(), [{ id: 'm1', kind: 'monitor', title: 'Watch CI', command: 'gh run watch 42', since: 5, output: true }])
  })

  test('a subagent names its type and has no command or output; ambient and off-host tasks are not listed', () => {
    const book = new ClaudeTaskBook(() => 7)
    book.noteCall({ type: 'tool_use', id: 'toolu_a', name: 'Agent', input: { prompt: 'Review the diff', subagent_type: 'reviewer' } })
    book.observe(changed([
      { task_id: 'a1', task_type: 'local_agent', subagent_type: 'reviewer', description: 'Review the diff' },
      { task_id: 'w1', task_type: 'monitor_ws', description: 'Watch the PR', ambient: true },
      { task_id: 'r1', task_type: 'mcp_task', description: 'Poll a job', off_host: true },
      { task_id: 'x1', task_type: 'something_new', description: 'New kind' },
    ]))
    assert.deepEqual(book.view(), [
      { id: 'a1', kind: 'agent', title: 'Review the diff', agent: 'reviewer', since: 7 },
      { id: 'x1', kind: 'task', title: 'New kind', since: 7 },
    ])
    assert.deepEqual(tasksNeedingProcess(book.live).map(task => task.task_id), ['a1', 'x1'])
  })

  test('long titles and commands are cut, and a renamed task shows its new title', () => {
    const book = new ClaudeTaskBook(() => 1)
    book.noteCall({ type: 'tool_use', id: 't', name: 'Bash', input: { command: 'x'.repeat(5000) } })
    book.observe(changed([{ task_id: 'b', task_type: 'local_bash', description: 'y'.repeat(300) }]))
    let [task] = book.view()
    assert.equal(task.title.length, 200)
    assert.ok(task.title.endsWith('…'))
    assert.equal(task.command, undefined, 'no task_started names the call yet')
    book.observe(started({ task_id: 'b', tool_use_id: 't', description: 'Build', task_type: 'local_bash' }))
    book.observe({ type: 'system', subtype: 'task_updated', task_id: 'b', patch: { description: 'Build again' } })
    ;[task] = book.view()
    assert.equal(task.title, 'Build again')
    assert.equal(task.command.length, 4000)
  })

  test('an ended task leaves the list, and the calls kept stay bounded', () => {
    let clock = 0
    const book = new ClaudeTaskBook(() => ++clock)
    for (let index = 0; index < 100; index++) book.noteCall({ type: 'tool_use', id: `c${index}`, name: 'Bash', input: { command: `echo ${index}` } })
    assert.ok(book.calls.size <= 64)
    book.observe(started({ task_id: 'old', tool_use_id: 'c99', description: 'Old', task_type: 'local_bash' }))
    book.observe(changed([{ task_id: 'old', task_type: 'local_bash', description: 'Old' }, { task_id: 'new', task_type: 'local_bash', description: 'New' }]))
    assert.deepEqual(book.view().map(task => task.id), ['old', 'new'], 'oldest first')
    book.observe(changed([{ task_id: 'new', task_type: 'local_bash', description: 'New' }]))
    assert.deepEqual(book.view().map(task => task.id), ['new'])
    assert.equal(book.starts.has('old'), false)
    assert.equal(book.observe({ type: 'system', subtype: 'status', status: 'requesting' }), false)
    assert.equal(book.observe({ type: 'assistant' }), false)
  })

  test('output reads as plain text', () => {
    assert.equal(plainTaskOutput('\u001b[32mok\u001b[0m\r\nprogress 10%\rprogress 100%\n\u001b]0;title\u0007done\u0000'), 'ok\nprogress 100%\ndone')
    assert.equal(plainTaskOutput(undefined), '')
  })

  test('output and stop go through the control session', async () => {
    const sent = []
    const control = { control: async (request) => {
      sent.push(request)
      return request.subtype === 'get_task_output' ? { output: '\u001b[1mline\u001b[0m\n', total_bytes: 9000, truncated: true } : {}
    } }
    assert.deepEqual(await readTaskOutput(control, 'b1'), { output: 'line\n', shownBytes: 13, totalBytes: 9000, truncated: true })
    assert.equal(await stopBackgroundTask(control, 'b1'), true)
    assert.deepEqual(sent, [{ subtype: 'get_task_output', task_id: 'b1' }, { subtype: 'stop_task', task_id: 'b1' }])
  })
})
