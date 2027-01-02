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
  run('fakenode', ['-hub', `ws://localhost:${port}`, '-token', nodeToken, '-device-key', join(data, 'device-key'), '-models', 'stub-embed:image-embedding,stub-llm:chat'], {})
  await until('the device is online', async () => { await page.goto(hub + '/account/devices'); return await page.locator('.badge.on').count() === 1 })

  console.log('the sealing vectors, on the page that seals and under its policy')
  await page.goto(hub + '/account/try')
  const vectors = JSON.parse(readFileSync(join(import.meta.dirname, '../../../sealing/testdata/vectors.json'), 'utf8'))
  const sealing = await page.evaluate(async (v) => {
    const x = await import(document.querySelector('script[type=module]').src), subtle = crypto.subtle
    const bytes = (h) => Uint8Array.from(h.match(/../g) ?? [], (b) => parseInt(b, 16)), b64url = (b) => btoa(String.fromCharCode(...b)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=/g, '')
    const pair = async (secret, pub) => {
      const key = { kty: 'OKP', crv: 'X25519', x: b64url(bytes(pub)) }
      return { privateKey: await subtle.importKey('jwk', { ...key, d: b64url(bytes(secret)) }, { name: 'X25519' }, false, ['deriveBits']), publicKey: await subtle.importKey('jwk', key, { name: 'X25519' }, true, []) }
    }
    const refused = (p) => p.then(() => false, () => true), flipped = (b) => b.map((c, i) => i === b.length - 20 ? c ^ 1 : c)
    const got = {}, rfc = v.rfc9180, q = v.request, job = bytes(v.jobKey.jobPub), first = rfc.encryptions[0]
    got.aead = x.hex(x.aeadSeal(bytes(rfc.key), bytes(rfc.baseNonce), bytes(first.aad), bytes(first.pt))) === first.ct
    for (const name of ['jobKey', 'jobKeyES256']) {
      const { bundle, now, fingerprint } = v[name]
      got[name] = x.hex(await x.checkJobKey(bundle, now)) === v.jobKey.jobPub && await x.fingerprint(bundle) === fingerprint
      got[name + ' changed'] = await refused(x.checkJobKey({ ...bundle, exp: bundle.exp - 1 }, now))
    }
    const ephemeral = await pair(q.ephemeralSk, q.envelope.slice(28, 92)), response = await pair(q.responseSk, q.responsePub)
    const sent = await x.seal(job, q.node, q.model, q.contentType, bytes(q.body), { now: q.iat * 1000, ephemeral, response })
    got.request = x.hex(sent.envelope) === q.envelope
    const answer = await x.open(sent, bytes(v.response.envelope))
    got.response = x.hex(answer.body) === v.response.body && answer.type === v.response.contentType
    got['response with a flipped bit'] = await refused(x.open(sent, flipped(bytes(v.response.envelope))))
    got['response to another request'] = await refused(x.open(await x.seal(job, q.node, q.model, q.contentType, bytes(q.body)), bytes(v.response.envelope)))
    return got
  }, vectors)
  assert.equal(Object.keys(sealing).length, 9)
  for (const [what, ok] of Object.entries(sealing)) assert.ok(ok, 'sealing vectors: ' + what)

  console.log('a known device is never passed over for an unknown one')
  const chosen = await page.evaluate(async ({ jobKey: a, jobKeyES256: b }) => {
    const x = await import(document.querySelector('script[type=module]').src)
    const phone = { node: 'phone', jobKey: a.bundle }, tv = { node: 'tv', jobKey: b.bundle }, broken = { ...phone, jobKey: { ...a.bundle, exp: a.bundle.exp - 1 } }
    const choose = (pins, ...entries) => {
      for (const node of ['phone', 'tv', 'old name']) localStorage.removeItem('kinherd.device.' + node)
      for (const [node, print] of Object.entries(pins)) x.pin(node, print)
      return x.choose(entries, a.now).then((d) => d.node, (e) => e.code ?? e.message)
    }
    const got = {
      'first use': await choose({}, broken, tv, phone),
      known: await choose({ phone: a.fingerprint }, tv, phone),
      'known, wrong signature': await choose({ phone: a.fingerprint }, broken, tv),
      'known by its key, wrong signature': await choose({ 'old name': a.fingerprint }, tv, broken),
      'known, with a price': await choose({ phone: a.fingerprint }, { ...phone, price: { credits: 1 } }, tv),
      'known, without a key': await choose({ phone: a.fingerprint }, { node: 'phone' }, tv) !== 'tv',
      'known by its key, new name': await choose({ phone: b.fingerprint }, tv, phone),
      'known name, another key': await choose({ phone: '0'.repeat(64) }, tv, phone),
      'known name, another key, wrong signature': await choose({ phone: '0'.repeat(64) }, tv, broken),
    }
    await choose({})
    return got
  }, vectors)
  const wrong = "The device's key has a wrong signature."
  assert.deepEqual(chosen, { 'first use': 'tv', known: 'phone', 'known, wrong signature': wrong, 'known by its key, wrong signature': wrong,
    'known, with a price': 'This device asks for credits, and this page spends none.', 'known, without a key': true, 'known by its key, new name': 'tv',
    'known name, another key': 'device_changed', 'known name, another key, wrong signature': wrong })

  console.log('a message and a picture to the own device, sealed')
  const bodies = []
  page.on('request', (r) => { if (r.url().includes('/account/api/try/run')) bodies.push(r.postDataBuffer()) })
  const answered = async (what) => {
    await page.click('#try-send')
    await until(what, async () => /^Answered by tv .* in .* 0 credits\.$/.test(await page.locator('#try-state').textContent()))
    return page.locator('#try-answer').textContent()
  }
  await page.selectOption('#try-model', 'stub-llm')
  await page.fill('#try-text', 'a private word '.repeat(12))
  assert.match(await answered('the chat answers'), /a private word/)
  const print = await page.evaluate(() => localStorage.getItem('kinherd.device.alice.tv'))
  assert.match(await page.locator('#try-state').textContent(), new RegExp(`^Answered by tv \\(sealing key ${print.slice(0, 20).match(/..../g).join(' ')}\\) in `))
  assert.ok(await page.locator('#try-answer').evaluate((x) => x.scrollWidth <= x.clientWidth), 'a long answer runs off sideways')
  await page.selectOption('#try-model', 'stub-embed')
  await page.setInputFiles('#try-picture', { name: 'a.png', mimeType: 'image/png', buffer: await page.screenshot() })
  assert.match(await answered('the picture is answered'), /^8 numbers/)
  assert.deepEqual(bodies.map((b) => b.subarray(0, 5).toString()), ['AIGW\x01', 'AIGW\x01'])
  assert.ok(!bodies[0].includes('a private word'), 'the message left the page unsealed')

  const shown = await page.evaluate(async () => {
    const x = await import(document.querySelector('script[type=module]').src), canvas = document.createElement('canvas')
    canvas.width = canvas.height = 8 // nothing is drawn on it, so it is transparent
    const jpeg = await x.smallPicture(await new Promise((done) => canvas.toBlob(done)))
    const draw = canvas.getContext('2d')
    draw.drawImage(await createImageBitmap(new Blob([jpeg])), 0, 0)
    return { pixel: [...draw.getImageData(4, 4, 1, 1).data], empty: x.asText({ choices: [{ message: { content: '' } }] }) }
  })
  assert.deepEqual(shown, { pixel: [255, 255, 255, 255], empty: 'The model gave no text.' })

  console.log('a device that stopped serving is told in words for a person')
  const gone = async (what, status) => {
    await page.click('#try-send')
    await until(what, async () => /^None of your devices can run this model now\. /.test(await page.locator('#try-state').textContent()))
    await until('the browser logs the refusal', async () => broken.length === 1)
    assert.match(broken.pop(), new RegExp(`status of ${status}`))
  }
  await page.route('**/account/api/try/run?*', (r) => r.fulfill({ status: 409, json: { error: { code: 'job_key_unknown', message: 'fetch GET /v1/sealing/keys again' } } }))
  await gone('it stopped after its key was read', 409)
  await page.unroute('**/account/api/try/run?*')
  await page.locator('#try-model').evaluate((x) => { x.selectedOptions[0].value = 'nap' })
  await gone('it stopped after the page was opened', 404)
  bodies.length = 2 // the 409 above counted

  console.log('a device with another key is refused until the person accepts it')
  const known = await page.evaluate(() => { const k = 'kinherd.device.alice.tv', v = localStorage.getItem(k); localStorage.setItem(k, '0'.repeat(64)); return v })
  await page.reload()
  await page.selectOption('#try-model', 'stub-llm')
  await page.fill('#try-text', 'again')
  await page.click('#try-send')
  await page.locator('#try-changed').waitFor()
  assert.match(await page.locator('#try-changed').textContent(), /The key of tv is not the one this browser knows, so nothing was sent/)
  assert.equal(bodies.length, 2, 'nothing was sent')
  await page.click('#try-accept')
  await until('the accepted device answers', async () => /^Answered by tv/.test(await page.locator('#try-state').textContent()))
  assert.equal(await page.evaluate(() => localStorage.getItem('kinherd.device.alice.tv')), known)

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
  await wide(page, ['/account', '/account/devices', '/account/try', '/account/credits', '/account/groups', '/account/security'])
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
