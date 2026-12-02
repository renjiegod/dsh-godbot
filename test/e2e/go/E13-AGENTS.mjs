import assert from 'node:assert/strict'
import { mkdir, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { prepareProviderAccounts } from '../fixtures/provider-account-setup.mjs'
import { until } from '../host.mjs'
import { openProviderSettingsFromTeam } from '../provider-settings.mjs'

// E13 (cases/E13.mjs) on the Go host without its sandbox accounts (P6): the frozen
// file stops at E13.mjs:90, the sandbox settings page. Here the same fixture CLIs,
// the same page and the same actions, in E13's order, minus every step that reads
// or writes a sandbox account: the provider list shows each provider once and the
// three account-capable CLIs their host account as the default (E13.mjs:107-119,
// the host account of its three), OpenCode keeps its own setup and names the
// synthetic CLI (120-123), Refresh finds a CLI installed after start (126-131), and
// a custom ACP agent is added, listed on the usage page, renamed with the same id
// and removed after a confirmation (checkCustomAgent, 39-66); browsing powered on
// no guest (133-134); the New Bot picker offers Antigravity once and saves a Bot on
// it (184-196, with the host account); nothing asked the model (240).
const routes = { antigravity:'local-antigravity', claude:'local-claude-code', codex:'local-codex-cli' }
const selector = (kind, value) => '[' + kind + '="' + value + '"]'

function row(view,route) {
  return view.locator(selector('data-provider-route',route))
}

function entry(detail,id) {
  return detail.locator(selector('data-account-id',id))
}

async function openDetail(view,route) {
  const button = row(view,route)
  await button.first().waitFor()
  assert.equal(await button.count(),1,route+' appears exactly once in the provider list')
  await button.click()
  const detail = view.locator(selector('data-provider-detail',route))
  await detail.waitFor()
  return detail
}

async function back(view) {
  await view.getByRole('button', {name:'返回提供商列表'}).click()
}

// E13.mjs:39-66, unchanged.
async function checkCustomAgent(host,view) {
  const command = join(host.bin,'opencode')
  await view.locator('[data-agent-action="add-custom"]').click()
  const form = view.locator('.bt-set-form')
  const inputs = form.locator('input')
  await inputs.nth(0).fill('Synthetic ACP')
  await inputs.nth(1).fill(command)
  await inputs.nth(2).fill('acp')
  await form.getByRole('button',{name:/^(保存|Save)$/u}).click()
  const added = await until(async () => (await host.bot('local-agents')).custom.find(item=>item.name==='Synthetic ACP'),'custom route created')
  const usageRow = view.locator(selector('data-usage-provider',added.route))
  await view.locator('[data-agent-action="usage"]').click()
  await usageRow.waitFor()
  await view.locator('[data-agent-action="providers"]').click()
  const detail = await openDetail(view,added.route)
  await detail.locator('[data-agent-action="edit-custom"]').click()
  await form.locator('input').nth(0).fill('Synthetic ACP renamed')
  await form.getByRole('button',{name:/^(保存|Save)$/u}).click()
  await until(async () => (await host.bot('local-agents')).custom.some(item=>item.id===added.id && item.name==='Synthetic ACP renamed'),'custom route updated without changing identity')
  await detail.locator('[data-agent-action="remove-custom"]').click()
  assert.ok((await host.bot('local-agents')).custom.some(item=>item.id===added.id),'first click requests confirmation')
  await detail.locator('[data-agent-action="remove-custom"]').click()
  await until(async () => !(await host.bot('local-agents')).custom.some(item=>item.id===added.id),'confirmed custom route removal')
  await until(async () => await row(view,added.route).count()===0,'removed custom row')
  await view.locator('[data-agent-action="usage"]').click()
  await usageRow.waitFor({ state:'detached' })
  await view.locator('[data-agent-action="providers"]').click()
  return added
}

export default async function run({ makeHost, candidate, note, scratch }) {
  const registry = join(scratch,'provider-settings-fixture')
  await mkdir(registry,{mode:0o700})
  // The fixture also writes two sandbox manifests: the Go host has no sandbox
  // accounts yet (P6) and never reads them.
  const host = await makeHost({env:{GODBOT_SANDBOX_ACCOUNTS_DIR:registry}})
  const fixture = await prepareProviderAccounts(scratch,host,registry)
  await host.install(candidate)
  await host.start()
  const view = await openProviderSettingsFromTeam(host)
  const allRoutes = await view.locator('[data-provider-route]').evaluateAll(nodes => nodes.map(n=>n.dataset.providerRoute))
  assert.equal(allRoutes.length,new Set(allRoutes).size,'every builtin and detected provider occurs only once')
  for (const route of Object.values(routes)) {
    const detail = await openDetail(view,route)
    const accounts = await until(async () => {
      const values = await detail.locator('[data-account-id]').evaluateAll(nodes => nodes.map(n=>n.dataset.accountId).sort())
      return values.length === 1 && values
    },'the host account hydrated on '+route)
    assert.deepEqual(accounts,['local'])
    assert.equal(await entry(detail,'local').getAttribute('data-account-default'),'true')
    await back(view)
  }
  assert.equal(await view.locator('[data-provider-route^="local-sandbox-"]').count(),0,'account-specific routes do not duplicate providers')
  const upstream = await openDetail(view,'local-opencode')
  assert.equal(await upstream.locator('[data-account-id]').count(),0,'unrelated ACP providers retain their own setup')
  assert.ok((await upstream.innerText()).includes(join(host.bin,'opencode')),'upstream executable is the synthetic CLI')
  await back(view)
  await writeFile(join(host.bin,'goose'),'#!/bin/sh\necho "Goose fixture 1.0"\n',{mode:0o700})
  await view.locator('[data-agent-action="refresh"]').click()
  await until(() => row(view,'local-goose').isVisible(),'refresh discovers newly installed synthetic provider')
  const discovered = await openDetail(view,'local-goose')
  assert.ok((await discovered.innerText()).includes(join(host.bin,'goose')))
  await back(view)
  const custom = await checkCustomAgent(host,view)
  assert.deepEqual(await fixture.audit(),[],'browsing the provider list powers on no guest')

  // The New Bot picker (E13.mjs:184-196) with the host account: Antigravity once,
  // and the Bot its form saves runs on it.
  await host.page.locator('.bt-settings-nav:visible').getByRole('button',{name:/^(Bot|Bots|机器人)$/u}).click()
  await host.page.getByRole('button',{name:/^(新 Bot|New Bot|新建 Bot)$/u}).click()
  await host.page.getByRole('button',{name:/^(本地 Agent|Local agent)$/u}).and(host.page.locator('button[aria-pressed]')).click()
  const agyPick = host.page.locator('button.bt-cli-pick').filter({hasText:'Antigravity'})
  await agyPick.first().waitFor()
  assert.equal(await agyPick.count(),1,'new Bot picker lists Antigravity once')
  await agyPick.click()
  const form = host.page.locator('.bt-create-inline')
  const newName = 'Preferred sandbox Bot'
  await form.locator('.bt-field input.bt-input').fill(newName)
  await form.locator('button.bt-create-go').click()
  const created = await until(async () => (await host.bot('state')).bots.find(b => b.name === newName), 'new Bot saved by its settings form')
  assert.match(created.model ?? created.appliedModel ?? '',/^local-antigravity\//u)
  assert.equal(created.accountProfileId ?? null,null,'the host account runs it')
  assert.equal(host.model.calls.length,0,'settings operations did not dispatch an inference')
  note('local-agent-settings',{providers:Object.keys(routes),hostAccountDefault:true,refreshedNewExecutable:true,customAgentCrud:true,
    customRoute:custom.route,newBotPicker:true,newBotId:created.id})
}
