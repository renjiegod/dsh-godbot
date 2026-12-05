import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { setTimeout as delay } from 'node:timers/promises'
import { until } from '../host.mjs'
import { openBotChat, openFullTeam } from '../native-ui.mjs'

// New session in a Bot's own chat: the labelled button in the chat's top bar and the
// sidebar menu each start one fresh part, the view stays on the Bot, and a part nobody
// has talked in yet (a greeting, or a New session just made) gets no second one on top.
// While the Bot works, the part it leaves keeps running in the background and the fresh
// one still opens as the Bot's own chat. Sessions are named by the first thing the user
// asked in them, and any of them opens from the chat's session menu while another works.
// The details panel keeps no session list of its own.
export default async function newSession({ makeHost, candidate, note }) {
  const host = await makeHost()
  await host.install(candidate)
  await host.start()
  await openFullTeam(host)
  const { page } = host
  const tag = randomUUID().slice(0, 8)
  const isGo = candidate.kind === 'go'
  const modelCallsOf = sessionId => host.model.calls.filter(call => call.sessionId === sessionId && (call.body.tools ?? []).length > 0)
  host.model.reply = body => 'Fixture reply ' + tag + ' #' + body.messages.length
  const bot = await host.bot('create-bot', { name: 'Session Tester', model: 'deepseek-official/deepseek-flash' })
  await until(async () => (await host.bot('chat', { botId: bot.id })).items?.some(item => item.kind === 'bot'), 'the Bot greeted the user')
  await openBotChat(host, bot)

  const button = page.locator('.bt-head .bt-new-session')
  // The state of this Bot's button: the chat on screen must stay this Bot's throughout.
  const stateOf = async () => {
    const name = await page.locator('.bt-head .bt-pill-name').first().textContent({ timeout: 1000 }).catch(() => '')
    return name?.trim().startsWith(bot.name) ? button.getAttribute('data-state', { timeout: 1000 }).catch(() => null) : 'away'
  }
  const waitState = (wanted, why) => until(async () => (await stateOf()) === wanted, why)
  const partsOf = async () => {
    const value = (await host.bot('state')).bots.find(entry => entry.id === bot.id)
    return { current: value.sessionId ?? value.id, earlier: value.parts ?? [] }
  }
  const talk = async (text) => {
    await host.bot('send', { sessionId: bot.id, text })
    await until(async () => (await host.bot('chat', { botId: bot.id })).items?.some(item => item.kind === 'user' && item.text?.includes(text)), 'the message reached the current part')
    await waitState('ready', 'the part was talked in')
  }
  // Waits as long as the fixture takes to move a part on, then checks that none moved.
  const staysAt = async (parts, why) => {
    await delay(2500)
    assert.deepEqual(await partsOf(), parts, why)
  }

  // A part with only the Bot's greeting is already a fresh conversation.
  await waitState('empty', 'a greeting-only part reads as a new session')
  assert.equal(await button.getAttribute('aria-disabled'), 'true')
  assert.equal(await button.innerText(), '新会话')
  const first = await partsOf()
  assert.equal(await host.bot('bot-new-part', { botId: bot.id }), false, 'the host turns a New session on a greeting-only part away')
  await staysAt(first, 'a greeting-only part got no New session')

  await talk('First question ' + tag)
  await host.capture('new-session-top-bar-ready')
  await button.click()
  const second = await until(async () => {
    const parts = await partsOf()
    return parts.earlier.length === 1 && parts.current !== first.current ? parts : undefined
  }, 'the button started a fresh part')
  await waitState('empty', 'the fresh part reads as a new session')
  const line = page.locator('.bt-part-line[data-fresh]')
  await line.waitFor()
  await until(async () => /^新会话 · /u.test(await line.innerText()), 'the fresh part\'s line says when it began')
  await page.locator('.bt-part-fresh').waitFor()
  // Sessions show apart, as in DSH: nothing of the session it left is drawn under the
  // line, not even a link to it. The top bar's session menu opens that one.
  const scroller = page.locator('[data-conversation-scroll]')
  assert.equal(await scroller.locator('.bt-earlier').count(), 0, 'no earlier session is stacked above the new one')
  assert.equal(await scroller.getByText('First question ' + tag, { exact: true }).count(), 0, 'the earlier session\'s messages stay in it')
  assert.equal(await page.locator('.bt-part-start button').count(), 0, 'the new session draws no link to the one the user left')
  await page.locator('.bt-head .bt-smenu-btn').waitFor()
  await host.capture('new-session-fresh-part')

  // Nothing in it yet: the button (quiet, but still clickable) and the host both leave
  // it as it is.
  await button.click({ force: true })
  assert.equal(await host.bot('bot-new-part', { botId: bot.id }), false, 'the host turns a New session on an empty part away')
  await staysAt(second, 'an empty part got no second New session')

  // A new conversation carries no chat from the one it left.
  if (isGo) {
    assert.ok(!(await host.bot('state')).partsRunning?.[second.current], 'the empty conversation is idle')
    assert.equal(modelCallsOf(second.current).length, 0, 'opening the conversation sends no model request')
  }
  const calls = host.model.calls.length
  await talk('Second question ' + tag)
  const sent = host.model.calls.slice(calls).filter(call => (call.body.tools ?? []).length > 0).map(call => JSON.stringify(call.body.messages))
  let handoffs
  if (isGo) {
    const real = modelCallsOf(second.current)
    assert.equal(real.length, 1, 'the first message starts one model request')
    assert.ok(JSON.stringify(real[0].body.messages).includes('Second question ' + tag))
  } else {
    handoffs = sent.map(text => (text.match(/\[Handoff · new conversation\]/gu) ?? []).length)
    assert.ok(handoffs.length > 0 && handoffs.every(count => count === 1), 'each request of the fresh part opens with one opening: ' + JSON.stringify(handoffs))
  }
  assert.ok(sent.every(text => !text.includes('First question ' + tag) && !/\[Handoff · part \d+\]/u.test(text)), 'nothing of the session it left came over')
  await page.locator('.bt-part-fresh').waitFor({ state: 'detached' })

  // The chat's top bar lists the Bot's sessions in a menu beside New session: a button
  // that opens them, each by the first thing the user asked in it.
  const menuButton = page.locator('.bt-head .bt-smenu-btn')
  const menuItems = page.locator('.bt-smenu-item')
  const menuFirst = menuItems.first().locator('.bt-smenu-title')
  const openMenu = async () => {
    if (await menuItems.count() > 0) return
    await menuButton.click()
    await menuItems.first().waitFor()
  }
  const closeMenu = async () => {
    if (await menuItems.count() === 0) return
    await menuButton.click()
    await menuItems.first().waitFor({ state: 'detached' })
  }
  // Picking a session closes the menu; wait until it is gone before the next one.
  const pick = async (item) => {
    await openMenu()
    await item.click()
    await menuItems.first().waitFor({ state: 'detached' })
  }

  // The details panel holds no session list and starts no session.
  const panel = page.locator('.bt-panel .bt-drawer-id')
  if (!(await panel.isVisible())) {
    await page.locator('.bt-head .bt-pill').click()
    await panel.waitFor()
  }
  assert.equal(await page.locator('.bt-panel .bt-section-title').filter({ hasText: /^会话$/u }).count(), 0, 'the details panel has no Sessions section')
  assert.equal(await page.locator('.bt-panel .bt-new-session, .bt-panel .bt-agent-session').count(), 0, 'the details panel lists no sessions')
  await host.capture('new-session-details-panel')
  await page.keyboard.press('Escape')
  await until(async () => (await page.locator('.bt-head .bt-pill').getAttribute('aria-expanded')) !== 'true', 'the details panel closed')

  // Each session is listed by the first thing the user asked in it.
  const openEarlier = async ({ session, message, otherMessage }) => {
    const label = message + tag
    await pick(menuItems.getByText(label, { exact: true }))
    await until(async () => (await partsOf()).current === session, `${label} became the Bot's current part`)
    await scroller.getByText(message + tag, { exact: true }).waitFor()
    assert.equal(await scroller.getByText(otherMessage + tag, { exact: true }).count(), 0, 'the other transcript stays in its own session')
    await openMenu()
    assert.equal(await menuItems.filter({ hasText: label }).getAttribute('aria-checked'), 'true', 'the menu checks the session the user clicked')
    await closeMenu()
  }
  const firstSession = { session: first.current, message: 'First question ', otherMessage: 'Second question ' }
  const secondSession = { session: second.current, message: 'Second question ', otherMessage: 'First question ' }
  await openEarlier(firstSession)
  await openEarlier(secondSession)

  const reopenFirst = () => host.bot('bot-open-part', { botId: bot.id, sessionId: first.current })
  const repeated = await Promise.all([reopenFirst(), reopenFirst()])
  assert.deepEqual(repeated.toSorted(), [false, true], 'a repeated request switches to the same session once')
  assert.deepEqual(await partsOf(), { current: first.current, earlier: [second.current] })
  // The part on screen was archived by a switch made elsewhere: the window stays with
  // this Bot instead of falling back to the Main Bot.
  await page.waitForTimeout(6000)
  assert.equal((await page.locator('.bt-head .bt-pill-name').first().textContent())?.trim(), bot.name, 'the view stays with the Bot whose part moved')
  await openBotChat(host, bot)
  await openEarlier(secondSession)

  await button.click()
  const third = await until(async () => {
    const parts = await partsOf()
    return parts.earlier.length === 2 ? parts : undefined
  }, 'the top bar started a third part')
  await waitState('empty', 'the third part reads as a new session')

  // Two clicks in a row make one part.
  await talk('Third question ' + tag)
  await button.dblclick()
  const fourth = await until(async () => {
    const parts = await partsOf()
    return parts.earlier.length === 3 ? parts : undefined
  }, 'a double click started a fresh part')
  await waitState('empty', 'the double-click part reads as a new session')
  await staysAt(fourth, 'a double click made one part')

  // The sidebar row offers a New session only while there is something to leave.
  const row = page.locator(`[data-bot-id="${bot.id}"]`)
  const menuItem = page.getByRole('menuitem', { name: '新会话', exact: true })
  await row.click({ button: 'right' })
  await page.getByRole('menu').waitFor()
  assert.equal(await menuItem.count(), 0, 'an empty session offers no New session in the menu')
  await page.keyboard.press('Escape')
  await talk('Fourth question ' + tag)
  await row.click({ button: 'right' })
  await menuItem.click()
  const fifth = await until(async () => {
    const parts = await partsOf()
    return parts.earlier.length === 4 ? parts : undefined
  }, 'the sidebar menu started a fresh part')
  await waitState('empty', 'the menu part reads as a new session')

  // The session list: newest first, the empty current session named for what it is and
  // every other one by the first thing the user asked in it.
  assert.equal(await button.getAttribute('aria-disabled'), 'true', 'the empty current session offers no New session')
  await openMenu()
  await until(async () => (await menuItems.count()) === 5, 'the menu lists the five sessions')
  const named = ['Fourth question ' + tag, 'Third question ' + tag, 'Second question ' + tag, 'First question ' + tag]
  let names
  await until(async () => {
    names = await page.locator('.bt-smenu-title').allInnerTexts()
    return JSON.stringify(names) === JSON.stringify(['新会话', ...named])
  }, 'the sessions are named by their first message, newest first').catch((error) => { throw new Error(error.message + ' ' + JSON.stringify(names)) })
  await host.capture('new-session-session-menu')

  // While the Bot is working, a New session leaves the part it works in running in the
  // background and opens one with nothing carried over. DSH needs an opening turn to
  // keep its composer visible. The standalone host displays its composer immediately.
  const holds = new Map()
  const replies = host.model.reply
  host.model.reply = async (body, call) => {
    const last = JSON.stringify(body.messages.at(-1) ?? '')
    for (const [text, held] of holds) {
      if (!last.includes(text)) continue
      await held
      return 'Answer to ' + text
    }
    return replies(body, call)
  }
  const state = () => host.bot('state')
  const threadNow = async () => {
    const value = (await state()).bots.find(entry => entry.id === bot.id)
    return { current: value.sessionId ?? value.id, earlier: value.parts ?? [], open: (value.openParts ?? []).map(part => part.sessionId) }
  }
  const busyNewSession = async (text) => {
    let release
    holds.set(text, new Promise(resolve => { release = resolve }))
    const before = await threadNow()
    await host.bot('send', { sessionId: bot.id, text })
    await until(() => host.model.calls.some(call => JSON.stringify(call.body.messages.at(-1) ?? '').includes(text)), 'the Bot is working on ' + text)
    await waitState('ready', 'the working part was talked in')
    const clickedAt = Date.now()
    await button.click()
    const after = await until(async () => {
      const now = await threadNow()
      return now.current !== before.current ? now : undefined
    }, 'a New session while the Bot works opened a fresh part')
    return { release, left: before.current, after, clickedAt }
  }

  const busyText = 'Busy question ' + tag
  const busy = await busyNewSession(busyText)
  assert.deepEqual(busy.after.earlier, [], 'the fresh part begins a thread of its own')
  assert.deepEqual(busy.after.open, [busy.left], 'the part it left goes on in the background')
  assert.equal((await state()).partsRunning?.[busy.left], true, 'the part it left is still working')
  await waitState('empty', 'the busy-time part reads as a new session')
  const busyHint = page.locator('.bt-part-fresh[data-opening]')
  await busyHint.waitFor()
  assert.match(await busyHint.innerText(), /会话列表/u, 'the hint says where the earlier conversation went')
  assert.equal(await page.locator('[class*="composerHero"]').count(), 0, 'the Bot keeps its own message box, not DSH\'s workspace picker')
  const top = await host.bot('earlier', { sessionId: busy.after.current })
  assert.ok(top.startedAt >= busy.clickedAt - 5000, 'the new thread begins when it was made, not with the Bot: ' + top.startedAt)
  if (isGo) {
    assert.ok(!(await state()).partsRunning?.[busy.after.current], 'the fresh conversation stays idle with the previous one still running')
  } else {
    await until(async () => (await state()).partsRunning?.[busy.after.current] !== true, 'the opening turn ended')
  }
  assert.equal(modelCallsOf(busy.after.current).length, 0, 'opening the part asked the model nothing')
  const opened = await host.bot('chat', { botId: bot.id })
  assert.equal(opened.sessionId, busy.after.current)
  assert.ok(!opened.items.some(item => item.kind === 'bot'), 'the opening shows no reply: ' + JSON.stringify(opened.items))
  await openMenu()
  // The earlier sessions went on with the running one's thread and stay in the list.
  await until(async () => JSON.stringify(await page.locator('.bt-smenu-title').allInnerTexts()) === JSON.stringify([busyText, '新会话', ...named]),
    'the menu pins the running session above the newer empty session')
  await until(async () => (await menuItems.filter({ hasText: busyText }).getAttribute('data-tone').catch(() => null)) === 'run', 'the background session is marked running')
  await host.capture('new-session-busy-fresh-part')
  await closeMenu()

  // The part it left answers in the background. Going back to it leaves the busy-time
  // part nobody talked in out of the list.
  busy.release()
  await until(async () => (await state()).partsRunning?.[busy.left] !== true, 'the background part finished its answer')
  await pick(menuItems.filter({ hasText: busyText }))
  await until(async () => (await threadNow()).current === busy.left, 'the background part became current again')
  await until(async () => (await state()).emptyParts?.[bot.id]?.includes(busy.after.current), 'the host counts the busy-time part as empty')
  // The part it went back to and its four earlier ones, all talked in; the busy-time part
  // would make a sixth row.
  let listed
  await openMenu()
  await until(async () => {
    listed = await page.locator('.bt-smenu-title').allInnerTexts()
    return listed.length === 5
  }, 'the list leaves the empty busy-time part out').catch(async (error) => {
    const now = await state()
    const value = now.bots.find(entry => entry.id === bot.id)
    throw new Error(error.message + ' ' + JSON.stringify({ listed, current: value.sessionId, parts: value.parts, open: value.openParts, empty: now.emptyParts?.[bot.id], running: now.partsRunning }))
  })
  await closeMenu()
  await page.getByText('Answer to ' + busyText).first().waitFor()

  // A busy-time part answers like any other once the user talks in it, with nothing from
  // the part it left.
  const againText = 'Busy again ' + tag
  const again = await busyNewSession(againText)
  await waitState('empty', 'the second busy-time part reads as a new session')
  const beforeTalk = host.model.calls.length
  if (isGo) assert.equal(modelCallsOf(again.after.current).length, 0, 'the new conversation has made no request')
  await talk('After the busy one ' + tag)
  // The part's own turns; a memory review that names the part carries no tools.
  const freshCalls = host.model.calls.slice(beforeTalk)
    .filter(call => call.sessionId === again.after.current && (call.body.tools ?? []).length > 0)
    .map(call => JSON.stringify(call.body.messages))
  assert.ok(freshCalls.length > 0, 'the busy-time part asked the model')
  if (isGo) {
    assert.equal(freshCalls.length, 1, 'the first message starts one request while the prior conversation runs')
    assert.equal((await state()).partsRunning?.[again.left], true, 'the previous conversation is still running')
  } else {
    assert.ok(freshCalls.every(text => (text.match(/\[Handoff · new conversation\]/gu) ?? []).length === 1), 'each request opens with the one opening')
  }
  assert.ok(freshCalls.every(text => !text.includes(againText) && !text.includes(busyText)), 'nothing from the part it left came over')
  again.release()
  await until(async () => (await state()).partsRunning?.[again.left] !== true, 'the second background part finished its answer')

  // While the Bot works, any earlier session opens, one of the background thread's
  // included: the session at work goes on in the background, and the one opened takes the
  // user's messages at once instead of waiting for the other to finish.
  const parallelText = 'Parallel question ' + tag
  let releaseParallel
  holds.set(parallelText, new Promise(resolve => { releaseParallel = resolve }))
  const working = (await threadNow()).current
  await host.bot('send', { sessionId: bot.id, text: parallelText })
  await until(() => host.model.calls.some(call => JSON.stringify(call.body.messages.at(-1) ?? '').includes(parallelText)), 'the Bot is working on ' + parallelText)
  await pick(menuItems.filter({ hasText: 'First question ' + tag }))
  await until(async () => (await threadNow()).current === first.current, 'an earlier session opened while the Bot works')
  assert.ok((await threadNow()).open.includes(working), 'the session at work went on in the background')
  assert.equal((await state()).partsRunning?.[working], true, 'and is still working')
  await scroller.getByText('First question ' + tag, { exact: true }).waitFor()
  assert.equal(await page.locator('.bt-error[role=alert]').count(), 0, 'opening it reported no error')
  const composer = page.locator('[data-composer-card] [role=textbox]')
  const meanwhile = 'Meanwhile ' + tag
  await composer.fill(meanwhile)
  await composer.press('Enter')
  await until(() => host.model.calls.some(call => call.sessionId === first.current && JSON.stringify(call.body.messages).includes(meanwhile)), 'the opened session answers while the other one works')
  assert.equal((await state()).partsRunning?.[working], true, 'the background session is still working')
  // The chat's top bar lists the Bot's sessions in a menu, the running one marked and the
  // open one checked; the sidebar lists none.
  const firstLabel = 'First question ' + tag
  const secondLabel = 'Second question ' + tag
  await until(async () => (await menuButton.locator('.bt-smenu-dot').count()) === 1, 'the menu button shows a session at work elsewhere')
  await openMenu()
  const workingItem = menuItems.filter({ hasText: 'After the busy one ' + tag })
  await until(async () => (await workingItem.getAttribute('data-tone').catch(() => null)) === 'run', 'the menu marks the session at work')
  await until(async () => (await state()).partsRunning?.[first.current] !== true, 'the more recent session finished')
  await until(async () => (await menuFirst.textContent()) === 'After the busy one ' + tag, 'the older running session comes first')
  assert.equal(await menuItems.filter({ hasText: firstLabel }).getAttribute('aria-checked'), 'true', 'the menu checks the open session')
  assert.equal(await page.locator('.bt-bot-sub-row, .bt-bot-sub').count(), 0, 'the sidebar lists no sessions')
  // Once it has settled, every row is on top: the transcript under the top bar never
  // draws over the list.
  await delay(400)
  assert.ok(await menuItems.evaluateAll(items => items.every((item) => {
    const box = item.getBoundingClientRect()
    return item.contains(document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2))
  })), 'the session menu is drawn above the transcript')
  await host.capture('new-session-open-earlier-while-busy')
  await closeMenu()
  releaseParallel()
  await until(async () => (await state()).partsRunning?.[working] !== true, 'the background session finished its answer')
  await until(async () => (await state()).partsRunning?.[first.current] !== true, 'the opened session finished its answer')
  // Back to it from the menu; its answer is there.
  await openMenu()
  await until(async () => (await menuFirst.textContent()) === firstLabel, 'the finished session falls back into timestamp order')
  await workingItem.click()
  await until(async () => (await threadNow()).current === working, 'the menu opened the session that worked in the background')
  await scroller.getByText('Answer to ' + parallelText).first().waitFor()
  // An earlier session of a background thread opens while the Bot is idle too: the idle
  // one joins the earlier sessions.
  await pick(menuItems.filter({ hasText: 'Second question ' + tag }))
  await until(async () => (await threadNow()).current === second.current, 'an earlier session of a background thread opened')
  assert.ok((await threadNow()).earlier.includes(working), 'the idle session joined the earlier ones')

  // Opening an older session leaves the Bot where it is in the sidebar: Bots sort by
  // their latest activity in any of their sessions, not by the one that is open.
  const witness = await host.bot('create-bot', { name: 'Order Witness', model: 'deepseek-official/deepseek-flash' })
  await until(async () => (await host.bot('chat', { botId: witness.id })).items?.some(item => item.kind === 'bot'), 'the second Bot greeted the user')
  await talk('Latest ' + tag)
  const rowOrder = () => page.locator('.bt-row[data-bot-id]').evaluateAll(found => found.map(row => row.dataset.botId))
  await until(async () => {
    const ids = await rowOrder()
    return ids.includes(witness.id) && ids.indexOf(bot.id) < ids.indexOf(witness.id)
  }, 'the Bot that talked last is listed first')
  const orderBefore = await rowOrder()
  await openMenu()
  await until(async () => (await menuFirst.textContent()) === secondLabel, 'the newer timestamp leads the menu')
  await menuItems.filter({ hasText: firstLabel }).click()
  await until(async () => (await threadNow()).current === first.current, 'the oldest session opened from the menu')
  await delay(1500)
  assert.deepEqual(await rowOrder(), orderBefore, 'opening an older session left the Bot where it was in the sidebar')
  await openMenu()
  assert.equal(await menuFirst.textContent(), secondLabel, 'opening the older session did not change its time order')
  await talk('Follow-up in the old session ' + tag)
  await until(async () => (await state()).partsRunning?.[first.current] !== true, 'the follow-up turn finished')
  await until(async () => (await menuFirst.textContent()) === firstLabel, 'the already open menu moved the recently active session to the top')
  assert.equal(await menuItems.first().getAttribute('aria-checked'), 'true')
  await closeMenu()

  // The names come back after a restart: each one is read from its session's record,
  // archived sessions included, as for sessions made before names were kept.
  await host.restart()
  const expected = { [first.current]: 'First question ' + tag, [second.current]: 'Second question ' + tag, [third.current]: 'Third question ' + tag, [fourth.current]: 'Fourth question ' + tag, [working]: 'After the busy one ' + tag }
  let restored
  await until(async () => {
    restored = (await host.bot('state')).partTitles ?? {}
    return Object.entries(expected).every(([id, title]) => restored[id] === title)
  }, 'the session names were read back after a restart').catch((error) => { throw new Error(error.message + ' ' + JSON.stringify(restored)) })

  // A New session opens at once: none of them asked the model for a handoff note.
  const noteAsks = host.model.calls.filter(call => JSON.stringify(call.body).includes('Your conversation is long')).length
  assert.equal(noteAsks, 0, 'no New session asked the model for a handoff note')
  note('new-session', { botId: bot.id, parts: [first, second, third, fourth, fifth].map(parts => parts.current), handoffsPerRequest: handoffs, busyParts: [busy.after.current, again.after.current] })
}
