// SPDX-License-Identifier: Apache-2.0
// The account and dashboard pages in a real browser, against a real hub with a simulated device. From server/:
//
//	go build -o /tmp/pages/ ./cmd/server ./cmd/fakenode
//	node internal/server/pagestest/pages.mjs /tmp/pages
//
// It uses the website's Playwright (website/node_modules, or another checkout's: WEBSITE=…/website), its browser or the one
// in CHROMIUM, and one local port: PORT, or 4940.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { mkdtempSync, openSync, readFileSync, rmSync } from 'node:fs'
import { createRequire } from 'node:module'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'

const website = resolve(process.env.WEBSITE || join(import.meta.dirname, '../../../../website'))
const { chromium } = createRequire(join(website, 'package.json'))('@playwright/test')
const bin = resolve(process.argv[2]), data = mkdtempSync(join(tmpdir(), 'pages-'))
const port = Number(process.env.PORT || 4940), hub = `http://localhost:${port}`, admin = 'a'.repeat(40)
const json = { 'content-type': 'application/json' }, asAdmin = { ...json, authorization: `Bearer ${admin}` }

const children = []
function run(name, args, env) {
  const log = openSync(join(data, name + '.log'), 'a')
  const c = spawn(join(bin, name), args, { env: { PATH: process.env.PATH, HOME: data, ...env }, stdio: ['ignore', log, log] })
  children.push(c)
}
async function stop() {
  for (const c of children) c.kill('SIGTERM')
  await new Promise((r) => setTimeout(r, 1000))
  for (const c of children) if (c.exitCode === null && c.signalCode === null) c.kill('SIGKILL')
}
async function until(what, f) {
  for (let i = 0; i < 100; i++) {
    if (await f().catch(() => false)) return
    await new Promise((r) => setTimeout(r, 100))
  }
  throw new Error('never happened: ' + what)
}
async function call(method, path, body, headers) {
  const res = await fetch(hub + path, { method, headers, body: JSON.stringify(body) })
  assert.ok(res.ok, `${method} ${path}: ${res.status}`)
  return res.json()
}

const hard = setTimeout(async () => { console.error('the test hangs'); await stop(); process.exit(2) }, 90_000)
let browser
try {
  // A hosted hub with credits has every switch of the account pages.
  run('server', [], { AIGW_LISTEN: `127.0.0.1:${port}`, AIGW_DATA_DIR: data, AIGW_ADMIN_KEY: admin, AIGW_PUBLIC_BASE: hub, AIGW_LAN_LISTEN: 'off', AIGW_MDNS: 'off',
    AIGW_HOSTED: '1', AIGW_ACCOUNTS: 'true', AIGW_ACCOUNTS_REGISTRATION: 'open', AIGW_MARKETPLACE: 'on', AIGW_MARKET_PRICE_TABLE: '1',
    AIGW_MARKET_MIN_PRICE: '1', AIGW_MARKET_MAX_PRICE: '100' })
  await until('the hub answers', async () => (await fetch(hub + '/healthz')).ok)
  await call('PUT', '/v1/admin/credits/prices', { version: 't1', sizeMultipliers: { S: 1, M: 4, L: 16 }, maxPrice: 100, welcomeGrant: 20, models: { 'stub-embed': 1 } }, asAdmin)

  browser = await chromium.launch({ executablePath: process.env.CHROMIUM })
  const phone = { viewport: { width: 390, height: 844 } }
  const ctx = await browser.newContext(phone), page = await ctx.newPage(), cdp = await ctx.newCDPSession(page)
  const broken = []
  page.on('pageerror', (e) => broken.push(String(e)))
  page.on('console', (m) => { if (m.type() === 'error' && !m.text().includes('429')) broken.push(m.text()) })
  await cdp.send('WebAuthn.enable')
  await cdp.send('WebAuthn.addVirtualAuthenticator', { options: { protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true,
    isUserVerified: true, automaticPresenceSimulation: true } })

  console.log('register with a passkey')
  await page.goto(hub + '/account/register')
  await page.fill('input[name=handle]', 'alice')
  await page.click('form[data-action=register] button[type=submit]')
  await page.waitForURL('**/account/welcome')

  console.log('pair a device')
  await page.goto(hub + '/account/devices')
  await page.click('form[action="/account/devices/pair"] button')
  const code = (await page.locator('dd.usercode').textContent()).trim()
  const { nodeToken } = await call('POST', '/v1/nodes/pair', { code, name: 'tv' }, json)
  run('fakenode', ['-hub', `ws://localhost:${port}`, '-token', nodeToken, '-device-key', join(data, 'device-key')], {})
  await until('the device is online', async () => { await page.goto(hub + '/account/devices'); return await page.locator('.badge.on').count() === 1 })

  console.log('share a model on and off')
  const box = page.locator('input[data-autosubmit]')
  await until('the model can be shared', async () => { await page.goto(hub + '/account/credits'); return await box.count() === 1 })
  for (const on of [true, false, true, false]) {
    const request = page.waitForRequest((r) => r.method() === 'POST')
    const answer = page.waitForResponse((r) => r.request().method() === 'POST')
    await page.click('label.switch')
    assert.deepEqual(new URLSearchParams((await request).postData()).getAll('on'), on ? ['0', '1'] : ['0'], 'what the switch sends')
    await answer
    await page.waitForFunction((want) => document.querySelector('[data-state]').textContent === want, on ? 'Shared now' : 'Private')
    await page.reload()
    assert.equal(await box.isChecked(), on, 'the switch after a reload')
  }

  console.log('a switch used while signed out leads to sign-in')
  const cookies = await ctx.cookies()
  await ctx.clearCookies()
  await page.click('label.switch')
  await page.waitForURL('**/account/signin?next=*')
  await ctx.addCookies(cookies)

  console.log('sign out and in')
  await page.goto(hub + '/account')
  await page.locator('form[action="/account/signout"] button').click()
  await page.waitForURL('**/account/signin*')
  await page.click('[data-action=signin]')
  await page.waitForURL(hub + '/account')

  console.log('no page is wider than a phone')
  const wide = async (p, paths) => {
    for (const path of paths) {
      const res = await p.goto(hub + path)
      assert.equal(res.status(), 200, path)
      assert.equal(await p.evaluate(() => document.documentElement.scrollWidth - innerWidth), 0, path + ' scrolls sideways')
    }
  }
  await wide(page, ['/account', '/account/devices', '/account/credits', '/account/groups', '/account/security'])
  assert.deepEqual(broken, [], 'script errors and refused files')

  console.log('the dashboard, without a script')
  const desk = await (await browser.newContext({ ...phone, javaScriptEnabled: false })).newPage()
  await desk.goto(hub + '/admin/login')
  await desk.fill('input[name=key]', admin)
  await desk.click('button[type=submit]')
  await desk.goto(hub + '/admin/keys')
  await desk.fill('input[name=name]', 'lamp')
  await desk.click('form.grid button')
  await desk.goto(hub + '/admin/keys')
  const lamp = desk.locator('tr', { hasText: 'lamp' })
  await lamp.locator('summary').click() // Revoke asks first
  assert.equal(await lamp.count(), 1, 'the first click revokes nothing')
  await lamp.getByRole('button', { name: 'Yes, revoke' }).click()
  await desk.waitForURL('**/admin/keys')
  assert.equal(await lamp.count(), 0, 'the second click revokes')

  const wideDesk = await (await browser.newContext(phone)).newPage()
  await wideDesk.context().addCookies(await desk.context().cookies())
  await wide(wideDesk, ['/admin', '/admin/nodes', '/admin/devices/add', '/admin/recipes', '/admin/packages', '/admin/models', '/admin/registry', '/admin/keys',
    '/admin/accounts', '/admin/waitlist', '/admin/usage', '/admin/audit', '/admin/pair', '/public/registry'])

  console.log('too many attempts: the page says when to try again')
  await ctx.clearCookies()
  await page.goto(hub + '/account/signin')
  const error = page.locator('[data-role=error]').first()
  await until('the limit', () => page.evaluate(async () => (await fetch('/account/api/signin/begin', { method: 'POST', body: '{}',
    headers: { 'content-type': 'application/json', 'X-CSRF-Token': document.querySelector('main').dataset.csrf } })).status === 429))
  await page.click('[data-action=signin]')
  await error.waitFor()
  assert.match(await error.textContent(), /^Too many attempts\. Try again in \d+ minutes?\.$/)
  console.log('ok')
} catch (e) {
  process.exitCode = 1
  console.error(e)
  for (const name of ['server', 'fakenode']) try { console.error(readFileSync(join(data, name + '.log'), 'utf8').split('\n').slice(-15).join('\n')) } catch { /* not started */ }
} finally {
  clearTimeout(hard)
  await browser?.close()
  await stop()
  rmSync(data, { recursive: true, force: true })
}
