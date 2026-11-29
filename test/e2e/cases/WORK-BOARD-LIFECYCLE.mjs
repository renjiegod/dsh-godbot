import assert from 'node:assert/strict'
import { openBotChat, openFullTeam } from '../native-ui.mjs'
import { until } from '../host.mjs'
import { channel } from './WORK-BOARD.mjs'

const submit = (name, input) => [{ type: 'tool_use', name, input }]

export default async function check({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const lead = await host.bot('create-bot', { name: 'Lifecycle Lead', model: 'deepseek-official/deepseek-flash' })
  const worker = await host.bot('create-bot', { name: 'Lifecycle Verifier', model: 'deepseek-official/deepseek-flash' })
  const chat = bot => host.bot('chat', { botId: bot.id })
  await until(async () => (await chat(lead)).items.some(i => i.kind === 'bot') &&
    (await chat(worker)).items.some(i => i.kind === 'bot'), 'both Bots are ready')
  const view = (search = '') => channel(host, 'board-view', { search })
  const find = async title => (await view(title)).columns.flatMap(column => column.items).find(card => card.title === title)
  const inspect = id => channel(host, 'board-item', { id })
  const action = (card, op, requestId, fields = {}) => channel(host, 'board-action', {
    id: card.id, version: card.version, evidenceRevision: card.evidenceRevision, op, requestId, ...fields,
  })
  const send = (bot, text, requestId) => host.bot('send', { sessionId: bot.id, text, requestId })
  const cardIn = (id, status) => until(async () => {
    const card = await inspect(id)
    return card.lifecycleState === status && card
  }, id + ' reaches ' + status)

  const directTitle = 'LIFECYCLE_DIRECT Write a one-line review note'
  const directReply = 'Both sample inputs are ready to review.'
  const title = 'LIFECYCLE_REQUEST verify the sample calculation'
  const childTitle = 'LIFECYCLE_CHILD verify the second addition'
  const independentTitle = 'Record the two verification cases for reuse'
  const firstMilestone = 'The first sample calculation is ready to check.'
  const childMilestone = 'I traced the verification to the second equation.'
  const revisedEvidence = 'Revised evidence: 2 + 5 equals 7 and 3 + 4 equals 7.'
  let release
  const gate = new Promise(resolve => { release = resolve })
  let allowOpen
  const openGate = new Promise(resolve => { allowOpen = resolve })
  let sawUnbound = false
  let sawGate = false
  let initialSubmitted = false
  let delegated = false
  let ask = true
  let postedFirst = false
  let postedChild = false
  let correctionStep = 0
  host.model.reply = async (body, call) => {
    const input = JSON.stringify(body.messages)
    if (input.includes('LIFECYCLE_DISCUSSION')) {
      if (!postedChild) {
        postedChild = true
        return submit('work_progress', { text: childMilestone })
      }
      return 'The delegated verification checked a second equation.'
    }
    if (input.includes(childTitle) && call.sessionId !== lead.id) return 'Verification evidence: 3 + 4 equals 7.'
    if (input.includes('LIFECYCLE_CORRECTION')) {
      correctionStep++
      if (correctionStep === 1) return submit('work_context', {})
      if (correctionStep === 2) {
        assert.match(input, /requirementsRevision/)
        return submit('work_open', { title: independentTitle, criteria: 'Save both cases as examples.' })
      }
      if (correctionStep === 3) return submit('work_progress', { text: 'Both example calculations were verified.' })
      if (correctionStep === 4) return submit('work_submit', {
        summary: revisedEvidence, requirements_revision: 1, evidence_refs: ['fixture:sample-equations'],
      })
      return 'Both checks are recorded on the work item.'
    }
    if (input.includes(title) && ask) {
      if (!sawUnbound) {
        sawUnbound = true
        await openGate
        return submit('work_open', { title, criteria: 'Verify 2 + 5 equals 7 and request a second check.' })
      }
      if (!postedFirst) {
        postedFirst = true
        return submit('work_progress', { text: firstMilestone })
      }
      sawGate = true
      await gate
      ask = false
      return submit('ask_user', { question: 'Which input should we check?', options: [{ label: 'Sample A' }, { label: 'Sample B' }] })
    }
    if (input.includes('answer_to_pending_question') && !delegated) {
      delegated = true
      return submit('message_bot', { to: worker.name, message: childTitle, title: childTitle, work_intent: 'delegate',
        acceptance: 'Return a second equation that totals 7.', request_id: 'lifecycle-child-delivery' })
    }
    if (input.includes('answer_to_pending_question') || input.includes('Verification evidence:')) {
      if (!initialSubmitted) {
        initialSubmitted = true
        return submit('work_submit', { summary: 'Verified: 2 + 5 equals 7.', requirements_revision: 1 })
      }
      return 'Result: 2 + 5 equals 7. The verification evidence is on the related card.'
    }
    return input.includes(directTitle) ? directReply : 'Thank you.'
  }

  try {
    await openBotChat(host, lead)
    await send(lead, directTitle, 'lifecycle-direct-answer')
    await host.page.locator('p').filter({ hasText: directReply }).waitFor()
    const direct = (await chat(lead)).items.find(item => item.kind === 'user' && item.text === directTitle)
    assert.ok(direct && !direct.workItemId)
    assert.equal(await find(directTitle), undefined)
    await send(lead, title, 'lifecycle-user-request')
    await until(() => sawUnbound, 'the model received an unbound request')
    assert.equal(await find(title), undefined)
    allowOpen()
    await until(() => sawGate, 'the Bot started the work it opened')
    const opened = await find(title)
    assert.ok(opened)
    const first = await cardIn(opened.id, 'running')
    assert.equal(first.owner, lead.id)
    assert.ok(host.model.calls.some(call => JSON.stringify(call.body.messages).includes(first.id)), 'the Bot received the card context')
    const link = host.page.getByRole('button', { name: new RegExp(first.id) }).first()
    await link.waitFor()
    await link.click()
    const detail = host.page.locator('.wb-detail')
    // Comments and Bot progress share the drawer's activity stream; no tab switch is needed.
    const liveComment = detail.locator('.wb-comment').filter({ hasText: firstMilestone })
    await liveComment.getByRole('button', { name: /Open execution conversation|打开执行会话/ }).waitFor()
    assert.ok((await channel(host, 'board-discussion', { id: first.id })).entries.some(entry => entry.body === firstMilestone
      && entry.activity === 'progress' && entry.author === lead.name && entry.conversation.sessionId === first.execution.sessionId))
    await host.capture('board-live-bot-milestone')
    release()
    const waiting = await cardIn(first.id, 'waiting')
    const question = waiting.pending.find(item => item.type === 'question')
    assert.ok(question)
    await channel(host, 'answer-question', { sessionId: question.sessionId, questionId: question.id, answer: { selected: ['Sample A'] } })
    const child = await until(() => find(childTitle), 'the independently assigned child is visible')
    assert.equal(child.parent, first.id)
    const childReview = await cardIn(child.id, 'review')
    assert.equal(childReview.owner, worker.id)
    assert.match(childReview.evidence, /3 \+ 4/)
    const discussion = await channel(host, 'board-comment', {
      id: child.id, op: 'post', body: 'LIFECYCLE_DISCUSSION What did the verification cover?',
      requestId: 'lifecycle-child-comment',
    })
    const replies = await until(async () => {
      const thread = await channel(host, 'board-discussion', { id: child.id, thread: discussion.commentId })
      return thread.entries.some(entry => entry.body === 'The delegated verification checked a second equation.') && thread.entries
    }, 'the Bot answers the triggering comment')
    const progress = replies.find(entry => entry.body === childMilestone)
    const reply = replies.find(entry => entry.body === 'The delegated verification checked a second equation.')
    assert.equal(progress?.activity, 'progress')
    for (const entry of [progress, reply]) {
      assert.equal(entry.parentId, discussion.commentId)
      assert.equal(entry.author, worker.name)
      assert.equal(entry.conversation.sessionId, childReview.execution.sessionId)
    }
    const discussionRuns = await channel(host, 'board-runs', { id: child.id })
    assert.equal(discussionRuns.runs.find(run => run.commentId === discussion.commentId).sessionId, childReview.execution.sessionId)
    assert.equal((await inspect(child.id)).evidenceRevision, childReview.evidenceRevision)
    const submitted = await cardIn(first.id, 'review')
    assert.equal(submitted.attempt, 1)
    const children = (await inspect(first.id)).planning.children
    assert.ok(children.some(item => item.id === child.id))
    await action(submitted, 'reject', 'lifecycle-rework', { text: 'LIFECYCLE_CORRECTION include both checks.' })
    const second = await until(async () => {
      const card = await inspect(first.id)
      return card.lifecycleState === 'review' && card.evidenceRevision === 2 && card
    }, 'rework submits a new evidence version')
    assert.equal(correctionStep, 5)
    assert.equal(second.attempt, 2)
    assert.equal(second.execution.sessionId, first.execution.sessionId)
    assert.equal(second.evidence, revisedEvidence)
    assert.deepEqual(second.evidenceRefs, ['fixture:sample-equations'])
    assert.ok(second.events.some(event => event.kind === 'progress' && event.text === 'Both example calculations were verified.'))
    const independent = await find(independentTitle)
    assert.equal(independent.parent, first.id)
    assert.equal(independent.lifecycleState, 'planned')
    await assert.rejects(action({ ...second, evidenceRevision: 1 }, 'approve', 'lifecycle-stale'))
    await action(second, 'approve', 'lifecycle-approved')
    const done = await cardIn(first.id, 'done')
    assert.deepEqual(done.events.filter(item => item.kind === 'report').map(item => item.attempt), [1, 2])
    const stopTitle = 'LIFECYCLE_STOP check one more receipt'
    let finishStopped
    const stoppedGate = new Promise(resolve => { finishStopped = resolve })
    let holding = true, openedStop = false, submittedStop = false
    host.model.reply = async body => {
      if (JSON.stringify(body.messages).includes(stopTitle)) {
        if (!openedStop) {
          openedStop = true
          return submit('work_open', { title: stopTitle, criteria: 'Verify the final sample receipt.' })
        }
        if (holding) await stoppedGate
        else if (!submittedStop) {
          submittedStop = true
          return submit('work_submit', { summary: 'Verified the final sample receipt.', requirements_revision: 1 })
        }
      }
      return 'Verified the final sample receipt.'
    }
    try {
      await send(worker, stopTitle, 'lifecycle-stop-request')
      const pending = await until(() => find(stopTitle), 'stoppable work is visible')
      const running = await cardIn(pending.id, 'running')
      const run = await until(async () => (await channel(host, 'board-runs', { id: running.id })).runs.find(item => item.canStop), 'the exact turn can be stopped')
      await action(running, 'run-stop', 'lifecycle-stop', { runId: run.id, turnId: run.turnId })
      const stopped = await cardIn(running.id, 'blocked')
      assert.equal(stopped.failure.kind, 'stopped')
      holding = false
      finishStopped()
      await action(stopped, 'retry', 'lifecycle-retry')
      const retried = await cardIn(stopped.id, 'review')
      assert.equal(retried.attempt, 2)
      assert.equal(retried.execution.sessionId, running.execution.sessionId)
      assert.equal(retried.evidenceRevision, 1)
    } finally { finishStopped() }
    await host.restart()
    const after = await inspect(first.id)
    assert.equal(after.lifecycleState, 'done')
    assert.equal(after.evidenceRevision, 2)
    const history = (await channel(host, 'board-discussion', { id: first.id })).entries
    assert.deepEqual(history.filter(entry => entry.activity === 'progress').map(entry => entry.body),
      [firstMilestone, 'Both example calculations were verified.'])
    assert.equal(history.filter(entry => entry.activity === 'reported').length, 2)

    const routeRequest = 'LIFECYCLE_ROUTE_REQUEST delegate an independent measurement'
    const routeChild = 'LIFECYCLE_ROUTE_CHILD measure the final distance'
    const followupRequest = 'LIFECYCLE_UPDATE_REQUEST send the missing input'
    const addedInput = 'Use 525 millimeters for the measurement.'
    let delegatedRoute = false, followedRoute = false, followupId
    host.model.reply = (body, call) => {
      const input = JSON.stringify(body.messages)
      if (call.sessionId === lead.id) {
        if (input.includes(followupRequest) && !followedRoute) {
          followedRoute = true
          return submit('message_bot', {
            to: worker.name, message: addedInput, work_intent: 'follow-up', work_item_id: followupId, request_id: 'board-followup-route',
          })
        }
        if (input.includes(routeRequest) && !delegatedRoute) {
          delegatedRoute = true
          return submit('message_bot', { to: worker.name, message: routeChild, work_intent: 'delegate', new_conversation: true })
        }
        return 'The request was sent to the verifier.'
      }
      if (input.includes(addedInput)) return 'The verified distance is 52.5 centimeters.'
      return 'Thank you.'
    }
    await send(lead, routeRequest, 'board-followup-parent')
    const routeCard = await until(() => find(routeChild), 'the follow-up target has a card')
    const awaitingInput = await cardIn(routeCard.id, 'waiting')
    followupId = awaitingInput.id
    await host.restart()
    await send(lead, followupRequest, 'board-followup-user')
    const measured = await cardIn(followupId, 'review')
    assert.equal(measured.execution.sessionId, awaitingInput.execution.sessionId)
    assert.equal(measured.attempt, awaitingInput.attempt)
    assert.equal(measured.evidence, 'The verified distance is 52.5 centimeters.')
    note('work-board-lifecycle', { parent: first.id, child: child.id, attempt: after.attempt,
      evidenceRevision: after.evidenceRevision, followup: measured.id, followupSession: measured.execution.sessionId })
  } finally { allowOpen(); release() }
}
