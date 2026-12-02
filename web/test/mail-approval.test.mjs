import assert from 'node:assert/strict'
import test from 'node:test'
import { createElement as h } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { MailDock } from '../../src/client/team-ui/connectors.js'

test('unconfirmed mail remains visible without a tool call and cannot be resubmitted', () => {
  const bot = { id: 'bot-mail', name: 'Mail fixture', sessionId: 'session-mail' }
  const roster = {
    byId: { 'session-mail': bot },
    mailRequests: { 'bot-mail': [{
      id: 'imported-card',
      status: 'delivery-unknown',
      account: 'mail-account',
      subject: 'MIME fixture',
      to: 'fixture@example.test',
      deliveryMessageId: 'fixture@godbot.invalid',
    }] },
  }
  const html = renderToStaticMarkup(h(MailDock, {
    sessionId: bot.sessionId, useRoster: select => select(roster), actions: {},
  }))
  assert.match(html, /投递未确认|Delivery unconfirmed/)
  assert.match(html, /fixture@godbot\.invalid/)
  assert.doesNotMatch(html, /已丢弃|Discarded/)
  assert.doesNotMatch(html, /<button[^>]*>\s*(?:发送|Send)\s*</)
})
