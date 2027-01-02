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
import { createHash, generateKeyPairSync, sign } from 'node:crypto'
import { mkdtempSync, openSync, readFileSync, rmSync } from 'node:fs'
import { createRequire } from 'node:module'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'

const website = resolve(process.env.WEBSITE || join(import.meta.dirname, '../../../../website'))
const { chromium } = createRequire(join(website, 'package.json'))('@playwright/test')
const bin = resolve(process.argv[2]), data = mkdtempSync(join(tmpdir(), 'pages-'))
const port = Number(process.env.PORT || 4940), hub = `http://localhost:${port}`, admin = 'a'.repeat(40)
const json = { 'content-type': 'application/json' }, asAdmin = { ...json, authorization: `Bearer ${admin}` }

// a signed chat package, as in docs/MODEL_PACKAGE.md; its keys are in the order that the signature needs
const sha256 = (b) => createHash('sha256').update(b).digest(), publisher = generateKeyPairSync('ed25519')
const publicKey = publisher.publicKey.export({ format: 'der', type: 'spki' }).subarray(-32), weights = Buffer.from('weights')
const unsigned = { accelerators: ['cpu'], file: 'model.gguf', id: 'talk', memoryMB: 900, runtime: 'llama.cpp', schema: 1, sha256: sha256(weights).toString('hex'), task: 'chat', version: '1' }
const manifest = JSON.stringify({ ...unsigned, signature: { keyId: sha256(publicKey).toString('hex').slice(0, 16), sig: sign(null, JSON.stringify(unsigned), publisher.privateKey).toString('base64') } })

const children = []
function run(name, args, env) {
  const log = openSync(join(data, name + '.log'), 'a')
  const c = spawn(join(bin, name), args, { env: { PATH: process.env.PATH, HOME: data, ...env }, stdio: ['ignore', log, log] })
  children.push(c)
  return c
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

const hard = setTimeout(async () => { console.error('the test hangs'); await stop(); process.exit(2) }, 120_000)
let browser
try {
  // A hosted hub with credits has every switch of the account pages.
  run('server', [], { AIGW_LISTEN: `127.0.0.1:${port}`, AIGW_DATA_DIR: data, AIGW_ADMIN_KEY: admin, AIGW_PUBLIC_BASE: hub, AIGW_LAN_LISTEN: 'off', AIGW_MDNS: 'off',
    AIGW_HOSTED: '1', AIGW_ACCOUNTS: 'true', AIGW_ACCOUNTS_REGISTRATION: 'open', AIGW_MARKETPLACE: 'on', AIGW_MARKET_PRICE_TABLE: '1',
    AIGW_MARKET_MIN_PRICE: '1', AIGW_MARKET_MAX_PRICE: '100', AIGW_PUBLISHER_KEYS: publicKey.toString('base64'), AIGW_TRUSTED_PROXIES: '127.0.0.1' })
  await until('the hub answers', async () => (await fetch(hub + '/healthz')).ok)
  const prices = (version, models) => call('PUT', '/v1/admin/credits/prices', { version, sizeMultipliers: { S: 1, M: 4, L: 16 }, maxPrice: 100, welcomeGrant: 20, models }, asAdmin)
  await prices('t1', { 'stub-embed': 1, talk: 3, birds: 1, twins: 2 })
  const upload = new FormData()
  upload.append('file', new Blob([manifest]), 'manifest.json')
  upload.append('file', new Blob([weights]), 'model.gguf')
  const uploaded = await fetch(hub + '/v1/admin/packages', { method: 'POST', headers: { authorization: asAdmin.authorization }, body: upload })
  assert.equal(uploaded.status, 201, await uploaded.text())

  browser = await chromium.launch({ executablePath: process.env.CHROMIUM })
  const phone = { viewport: { width: 390, height: 844 } }
  const ctx = await browser.newContext(phone), page = await ctx.newPage()
  const broken = []
  page.on('pageerror', (e) => broken.push(String(e)))
  page.on('console', (m) => { if (m.type() === 'error' && !m.text().includes('429')) broken.push(m.text()) })
  const register = async (page, handle) => {
    const cdp = await page.context().newCDPSession(page)
    await cdp.send('WebAuthn.enable')
    await cdp.send('WebAuthn.addVirtualAuthenticator', { options: { protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true,
      isUserVerified: true, automaticPresenceSimulation: true } })
    await page.goto(hub + '/account/register')
    await page.fill('input[name=handle]', handle)
    await page.click('form[data-action=register] button[type=submit]')
    await page.waitForURL('**/account/welcome')
  }

  console.log('register with a passkey')
  await register(page, 'alice')

  const pair = async (name, page) => {
    await page.goto(hub + '/account/devices')
    await page.click('form[action="/account/devices/pair"] button')
    const code = (await page.locator('dd.usercode').textContent()).trim()
    return (await call('POST', '/v1/nodes/pair', { code, name }, json)).nodeToken
  }
  const device = (token, name, models, ...more) => run('fakenode', ['-hub', `ws://localhost:${port}`, '-token', token, '-device-key', join(data, name + '-key'), '-models', models, ...more], {})

  console.log('the page to try the devices, without one')
  await page.goto(hub + '/account/try')
  assert.match(await page.locator('main').innerText(), /You have no device yet/)
  await page.click('main a.button')
  await page.waitForURL('**/account/devices')

  console.log('pair a device')
  device(await pair('tv', page), 'tv', 'stub-embed:image-embedding,stub-llm:chat,stub-names:image-classification')
  await until('the device is online', async () => { await page.goto(hub + '/account/devices'); return await page.locator('.badge.on').count() === 1 })

  console.log('the sealing vectors, on the page that seals and under its policy')
  await page.goto(hub + '/account/try')
  const vectors = JSON.parse(readFileSync(join(import.meta.dirname, '../../../sealing/testdata/vectors.json'), 'utf8'))
  const sealing = await page.evaluate(async (v) => {
    const x = await import('/account/static/sealed.js'), subtle = crypto.subtle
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
    // the same answer with a shorter content: its key and nonce are the last two HMACs that open makes
    const macs = [], sign = SubtleCrypto.prototype.sign, sealedAnswer = bytes(v.response.envelope)
    SubtleCrypto.prototype.sign = async function (...a) { const mac = await sign.apply(this, a); macs.push(new Uint8Array(mac)); return mac }
    await x.open(sent, sealedAnswer)
    SubtleCrypto.prototype.sign = sign
    const aad = Uint8Array.from([...sealedAnswer.slice(0, 14), ...new TextEncoder().encode('aigw-resp-v1\0'), ...sent.enc])
    const holding = (...plain) => x.open(sent, Uint8Array.from([...sealedAnswer.slice(0, 46), ...x.aeadSeal(macs.at(-2), macs.at(-1).slice(0, 12), aad, Uint8Array.from(plain))]))
    got['an empty answer'] = (await holding(0, 0)).body.length === 0
    for (const plain of [[], [0], [0, 5]]) got['an answer of ' + plain.length + ' bytes'] = await holding(...plain).then(() => false, (e) => e.message === 'The sealed answer is malformed.')
    return got
  }, vectors)
  assert.equal(Object.keys(sealing).length, 13)
  for (const [what, ok] of Object.entries(sealing)) assert.ok(ok, 'sealing vectors: ' + what)

  console.log('a known device is never passed over for an unknown one')
  const chosen = await page.evaluate(async ({ jobKey: a, jobKeyES256: b }) => {
    const x = await import('/account/static/sealed.js')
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
  const sizes = await page.evaluate(async ({ jobKey: a }) => {
    const x = await import('/account/static/sealed.js'), body = new Uint8Array(70), type = 'application/json'
    const job = Uint8Array.from(a.jobPub.match(/../g), (b) => parseInt(b, 16)), broken = { node: 'a', jobKey: { ...a.bundle, exp: a.bundle.exp - 1 } }
    x.pin('pinned', a.fingerprint)
    const taken = await x.chooseOther([broken, { node: 'b', jobKey: a.bundle, price: { credits: { S: '3' } } }], a.now).then((d) => d.node)
    localStorage.removeItem('kinherd.device.pinned')
    return { same: x.sealedSize(type, body) === (await x.seal(job, 'n', 'm', type, body)).envelope.length, taken }
  }, vectors)
  assert.deepEqual(sizes, { same: true, taken: 'b' }, 'the size before sealing, and the first device of others with a valid key')
  const wrong = "The device's key has a wrong signature."
  assert.deepEqual(chosen, { 'first use': 'tv', known: 'phone', 'known, wrong signature': wrong, 'known by its key, wrong signature': wrong,
    'known, with a price': 'This device asks for credits, and this page spends none.', 'known, without a key': true, 'known by its key, new name': 'tv',
    'known name, another key': 'device_changed', 'known name, another key, wrong signature': wrong })

  const credits = async () => { await page.goto(hub + '/account'); return page.locator('[data-market] b').textContent() }
  const balance = await credits(), market = '[data-market] a[href="/account/try"]'
  assert.equal(await page.locator(market).count(), 0, 'nobody offers a model, and the overview leads to them')
  await page.goto(hub + '/account/try')
  const form = (kind) => page.locator(`form[data-kind=${kind}]`), card = (kind) => page.locator('section', { has: form(kind) }), answer = (kind) => card(kind).locator('.answer')
  const send = (kind) => form(kind).locator('button[type=submit]').click()
  const says = async (kind, text) => { await until(`${kind} says ${text}`, async () => text.test(await answer(kind).innerText())); return answer(kind).innerText() }
  const by = (name) => new RegExp(`Answered by ${name} in [\\d.]+ seconds\\. 0 credits\\.$`)
  const bodies = []
  page.on('request', (r) => { if (r.url().includes('/account/api/try/run')) bodies.push(r.postDataBuffer()) })

  console.log('a question, with the keyboard alone')
  await form('chat').locator('textarea').focus()
  await page.keyboard.type('a private word '.repeat(12))
  await page.keyboard.press('Tab')
  await page.keyboard.press('Enter')
  assert.match(await says('chat', by('tv')), /a private word/)
  assert.ok(!bodies[0].includes('a private word'), 'the question left the page unsealed')
  assert.ok(await answer('chat').evaluate((x) => x.scrollWidth <= x.clientWidth), 'a long answer runs off sideways')
  await until('the button has the focus again', () => form('chat').locator('button').evaluate((x) => x === document.activeElement))
  const print = await page.evaluate(() => localStorage.getItem('kinherd.device.alice.tv'))
  await page.click('.protected summary')
  assert.ok((await page.locator('#try-key').innerText()).includes(`Sealing key of tv, which answered last: ${print.slice(0, 20).match(/..../g).join(' ')}.`))

  console.log('names for a picture, and two pictures compared')
  const picture = { name: 'a.png', mimeType: 'image/png', buffer: await page.screenshot() }, other = { ...picture, buffer: await card('chat').screenshot() }
  const choose = (kind, file, i = 0) => form(kind).locator('.picture').nth(i).locator('label:not(.camera) input').setInputFiles(file)
  await send('labels')
  await says('labels', /^The picture is missing\. Choose one\.$/)
  await choose('labels', picture)
  await form('labels').locator('img').waitFor()
  const told = (kind) => form(kind).locator('[role=status]').allInnerTexts() // what a screen reader hears: the field itself is empty again
  assert.deepEqual(await told('labels'), ['Picture chosen.'])
  const status = form('labels').locator('[role=status]')
  await status.evaluate((x) => { x.heard = []; new MutationObserver(() => x.heard.push(x.textContent)).observe(x, { childList: true }) })
  await choose('labels', picture)
  await until('the second choice is told too', async () => (await status.evaluate((x) => x.heard.join())) === ',Picture chosen.')
  await send('labels')
  assert.match(await says('labels', by('tv')), /^stub\s+90 %\s+other\s+10 %/)
  await choose('labels', { name: 'a.txt', mimeType: 'text/plain', buffer: Buffer.from('no picture') })
  await says('labels', /^This browser cannot open that picture\. Try a JPEG or PNG\.$/)
  assert.equal(await form('labels').locator('img').isVisible(), false, 'the picture before it is still there')
  assert.deepEqual(await told('labels'), [''])

  await choose('embedding', picture)
  await send('embedding')
  await says('embedding', /^The second picture is missing\. Choose one\.$/)
  await choose('embedding', picture, 1)
  await send('embedding')
  assert.match(await says('embedding', by('tv')), /^They are 100 of 100 alike\.\s+The same picture gives 100\. /)
  assert.deepEqual(await told('embedding'), ['First picture chosen.', 'Second picture chosen.'])
  await choose('embedding', other, 1)
  assert.equal(await answer('embedding').innerText(), '', 'the answer about the picture before it is still there')
  await send('embedding')
  const number = Number((await says('embedding', by('tv'))).match(/(\d+) of 100/)[1])
  assert.ok(number < 100, `two other pictures: ${number}`)
  assert.equal(bodies.length, 6)
  for (const body of bodies) assert.equal(body.subarray(0, 5).toString(), 'AIGW\x01')

  console.log('a picture is upright, small and on white; numbers and words')
  const shown = await page.evaluate(async () => {
    const x = await import(document.querySelector('script[type=module]').src), canvas = document.createElement('canvas'), draw = canvas.getContext('2d', { willReadFrequently: true })
    const blob = (type) => new Promise((done) => canvas.toBlob(done, type, 1))
    const small = async (file) => {
      const { url } = x.jpegOf(await x.openPicture(file)), p = new Image()
      p.src = url
      await p.decode()
      canvas.width = p.width
      canvas.height = p.height
      draw.drawImage(p, 0, 0)
      return { type: url.slice(0, 15), exif: atob(url.slice(23)).includes('Exif'), size: [p.width, p.height], top: [...draw.getImageData(p.width / 2, 2, 1, 1).data], low: [...draw.getImageData(p.width / 2, p.height - 3, 1, 1).data] }
    }
    canvas.width = canvas.height = 8 // nothing is drawn on it, so it is transparent
    const clear = await small(await blob('image/png'))
    canvas.width = 3000
    canvas.height = 1500
    draw.fillStyle = 'red'
    draw.fillRect(0, 0, 1500, 1500)
    draw.fillStyle = 'blue'
    draw.fillRect(1500, 0, 1500, 1500)
    const lying = await blob('image/jpeg') // as a phone held upright saves it: lying on its side, with a note to turn it clockwise
    const note = Uint8Array.from([0xff, 0xe1, 0, 34, 69, 120, 105, 102, 0, 0, 77, 77, 0, 42, 0, 0, 0, 8, 0, 1, 1, 18, 0, 3, 0, 0, 0, 1, 0, 6, 0, 0, 0, 0, 0, 0])
    const photo = await small(new Blob([lying.slice(0, 2), note, lying.slice(2)]))
    // which of its JPEGs a picture becomes for somebody else's device, when they make requests of so many bytes
    const full = await x.openPicture(new Blob([lying])), real = HTMLCanvasElement.prototype.toDataURL, S = 65536 - 114 // the envelope around a JPEG has 114
    const fits = (...sizes) => {
      const made = []
      HTMLCanvasElement.prototype.toDataURL = function (type, quality) {
        made.push(`${this.width}x${this.height} ${quality}`)
        return type + ',' + btoa('x'.repeat(sizes[made.length - 1]))
      }
      const { body, side } = x.fitting(full)
      HTMLCanvasElement.prototype.toDataURL = real
      return [made.at(-1), body.length - S, side]
    }
    const fitting = [fits(S), fits(S + 1, S), fits(S + 1, S + 1, S), fits(S + 9, S + 9, S + 1, S), fits(S + 9, S + 8, S + 7, S + 1)]
    const words = (f, ...a) => { const out = document.createElement('div'); f(out, ...a); return out.textContent }
    const label = (label, score) => ({ label, score }), now = new Date(2027, 0, 31, 23, 0)
    return { clear: clear.top, photo, fitting,
      alike: [x.alike([1, 0], [0, 1]), x.alike([2, 0], [5, 0]), x.alike([1, 0], [-1, 0]), x.alike([1, 0], [1, 1])],
      noNumbers: [[[0, 0], [1, 0]], [[1], [1, 0]], [undefined, undefined]].map(([a, b]) => { try { return x.alike(a, b) } catch (e) { return e.message } }),
      five: words(x.showLabels, [0.5, 0.2, 0.1, 0.05, 0.04, 0.03].map((s, i) => label('abcdef'[i], s))), raw: words(x.showLabels, [label('owl', 8.31), label('kite', 0.4), label('dog', -2)]), zeros: words(x.showLabels, [label('zebra', 0.9), label('tench', 0), label('goldfish', 0)]),
      cut: words(x.showChat, { message: { content: 'so' }, finish_reason: 'length' }), cutSooner: words(x.showChat, { message: { content: 'so' }, finish_reason: 'length' }, 256), onlyThought: words(x.showChat, { message: { content: '' }, finish_reason: 'length' }),
      nothing: words(x.showChat, { message: { content: '\n' }, finish_reason: 'stop' }), asks: x.chatBody('Why?'),
      device: [x.refusal('pc', 'node paused: user active'), x.refusal('tv', "paused by the owner's protections: screen on"), x.refusal('tv', 'no free memory')],
      again: ['could not read your account; try again', 'odd', ''].map((message) => x.explain({ status: 503, message })),
      after: [0, 1, 20, 600, 7200].map((s) => x.after(s, now)),
      others: [[402, 'insufficient_credits'], [402, 'max_price_exceeded', , true], [402, 'max_price_exceeded'], [429, 'busy', 'every device for talk is busy'], [429, 'rate_limited', 'no device takes requests'], [429, 'busy', , true], [503, 'unavailable', , true]]
        .map(([status, code, message, asked]) => x.explain({ status, code, message, wait: 20 }, asked && "Somebody else's device")),
      bills: [[[], 1], [[3], 1], [[], 1, true], [[], 2], [[2], 2], [[2, 0], 2], [[2, 8], 2], [[2], 2, true], [[0.1, 0.2], 2]].map((a) => x.bill(...a)),
      limits: [[401], [403], [429, 'quota_exceeded', 600], [429, 'busy', 1], [429, 'rate_limited', 20], [413], [504, 'timeout'], [524], [503, 'unavailable', 5], [409, 'job_key_unknown'], [500]].map(([status, code, wait]) => x.explain({ status, code, wait }, 'tv').split('. ')[0]) }
  })
  const { photo } = shown
  assert.deepEqual([photo.type, photo.size, photo.exif], ['data:image/jpeg', [512, 1024], false])
  assert.ok(photo.top[0] > 200 && photo.top[2] < 50 && photo.low[2] > 200 && photo.low[0] < 50, 'the photo is not upright: ' + JSON.stringify(photo))
  delete shown.photo
  assert.deepEqual(shown.fitting, [['1024x512 0.9', 0, 1024], ['1024x512 0.8', 0, 1024], ['768x384 0.8', 0, 768], ['768x384 0.7', 0, 768], ['768x384 0.7', 9, 1024]], 'the first that fits, and else the first of all')
  delete shown.fitting
  const no = 'The model gave no numbers that can be compared.', away = 'tv went away before it answered'
  assert.deepEqual(shown, { clear: [255, 255, 255, 255], alike: [0, 100, 0, 71], noNumbers: [no, no, no], five: 'a50 %b20 %c10 %d5 %e4 %', raw: 'owlkitedog', zeros: 'zebra90 %',
    cut: 'soThe answer stops here because it reached 500 tokens.', cutSooner: 'soThe answer stops here because it reached 256 tokens.', onlyThought: 'It used its 500 tokens before it came to an answer. Some models think for long first, also when they are asked not to. Try another model.', nothing: 'The model gave no text.',
    asks: { messages: [{ role: 'user', content: 'Answer in the language of the question, in plain text without Markdown, in at most 200 words.\n\nWhy?' }], max_tokens: 500, chat_template_kwargs: { enable_thinking: false } },
    device: ['pc', 'tv'].map((d) => d + ' has just paused. Reload this page to see what it waits for.').concat('tv could not do it: no free memory'),
    again: ['It did not work: could not read your account. Try again.', 'It did not work: odd. Try again.', 'It did not work. Try again.'],
    after: ['in a moment', 'in 1 second', 'in 20 seconds', 'after 23:10', 'after 1 February at 01:00'],
    others: ['You do not have enough credits for this. A device of your own answers for free.', 'The price has gone up. Ask again to see the new one.', 'This model costs more than the suggested price now, and this page pays no more than that.',
      'All devices with this model are busy. Try again in 20 seconds.', 'No device takes your requests to this model now. Try again in 20 seconds.', "Somebody else's device is busy. Try again in a moment.", "Somebody else's device gave no answer. Try again."],
    bills: ['It cost no credits.', 'It cost 3 credits.', 'The page Credits shows whether it cost something.', 'It cost no credits.', 'The first picture cost 2 credits, the second one nothing.', 'The first picture cost 2 credits, the second one nothing.',
      'It cost 10 credits.', 'The first picture cost 2 credits. The page Credits shows whether the second one cost something too.', 'It cost 0.3 credits.'],
    limits: ['You are signed out', 'This page is out of date', shown.limits[2], 'Another request is still running', 'That was a lot in a short time', 'That is too much to send at once',
      'tv took too long, so there is no answer', 'tv took too long, so there is no answer', away, away, 'It did not work'] })
  assert.match(shown.limits[2], /^Your account has used up its limit$/)

  console.log('an answer with Markdown is readable, and nothing in it becomes a tag, a link or a picture')
  const marked = await page.evaluate(async () => {
    const x = await import(document.querySelector('script[type=module]').src), card = document.querySelector('.answer')
    const show = (text) => { const out = document.createElement('div'); x.showText(out, text); return out }
    const html = (text) => show(text).innerHTML.replace(/ class=""/g, '')
    const shown = { marks: html('## The *sky*\nIt is **blue, `b*c*` too**, `a**b**`.\nReally.\n\n---\n* one\n\n* two\n  more\n    - deep\n3. three\n\n4) four\nEnd\n```js\na < b\n  **c**\n```\nafter'),
      plain: html('2*3*4 and 2 * 3 * 4, snake_case, #1, 5.5, a - b, -3, x** y** z'), unclosed: html('**a `b *c\n```\nopen'),
      single: html('If `x` is 3 and ``y`` is 4. **A** is, **B** is, *C* is.'), first: html('*Note:* this\n- *Homo sapiens*: human\n\n***both***'),
      powers: html('2**10 is 1024 and 2**20 is 1048576, x**2 + (y+1)**2, 2**-1 = 1/2**(3-2), (a)*2 + (b)*3, **so** it is'), japanese: html('これは**太字**です。2*3 is (*six*)') }
    const hostile = ['<img src=/x onerror="window.hit=1"><script>window.hit=1</'+'script><a href=/x>a</a>', '**<svg onload="window.hit=1">** `<b>` *<i>*', '# <iframe src="javascript:window.hit=1">', '- [a](javascript:window.hit=1) ![b](https://example.com/b.png)',
      '<https://example.com> https://example.com', '```\n</pre><script>window.hit=1</'+'script>\n```', '999999999. <p>'].join('\n')
    const out = show(hostile)
    card.append(out)
    await new Promise((r) => setTimeout(r, 100))
    shown.tags = [...new Set([...out.querySelectorAll('*')].map((e) => e.localName))].sort().join()
    shown.attributes = [...new Set([...out.querySelectorAll('*')].flatMap((e) => e.getAttributeNames()))].sort().join()
    shown.kept = ['onerror="window.hit=1"', '</a>', '<svg onload', '<iframe', '![b](https://example.com/b.png)', '</pre>'].every((t) => out.textContent.includes(t))
    shown.hit = Boolean(window.hit)
    const long = ['w'.repeat(20000), '**' + 'b'.repeat(900) + '**', '`' + 'c'.repeat(900) + '`', '- ' + 'i'.repeat(900), '```', 'p'.repeat(900), '```'].join('\n')
    out.replaceChildren()
    x.showText(out, '- one\n  - deep')
    const [one, deep] = [...out.querySelectorAll('li')].map((e) => e.getBoundingClientRect().left)
    shown.indented = deep > one
    out.replaceChildren()
    x.showText(out, long)
    shown.sideways = document.documentElement.scrollWidth - innerWidth
    out.remove()
    const started = performance.now()
    for (const s of ['**a ', '*a ', '`a', '``', '`', '*', '# ', '- ', ' ', '**', '1. ']) show(s.repeat(100_000 / s.length))
    shown.fast = performance.now() - started < 5000
    return shown
  })
  assert.deepEqual(marked, {
    marks: '<p class="text"><strong>The <em>sky</em></strong></p><p class="text">It is <strong>blue, <code>b*c*</code> too</strong>, <code>a**b**</code>.\nReally.</p>' +
      '<ul class="text"><li>one</li><li>two\nmore</li><li class="deep">deep</li></ul><ol class="text"><li value="3">three</li><li value="4">four</li></ol><p class="text">End</p><pre>a &lt; b\n  **c**\n</pre><p class="text">after</p>',
    plain: '<p class="text">2*3*4 and 2 * 3 * 4, snake_case, #1, 5.5, a - b, -3, x** y** z</p>', unclosed: '<p class="text">**a `b *c</p><pre>open\n</pre>',
    single: '<p class="text">If <code>x</code> is 3 and <code>y</code> is 4. <strong>A</strong> is, <strong>B</strong> is, <em>C</em> is.</p>',
    first: '<p class="text"><em>Note:</em> this</p><ul class="text"><li><em>Homo sapiens</em>: human</li></ul><p class="text"><strong><em>both</em></strong></p>',
    powers: '<p class="text">2**10 is 1024 and 2**20 is 1048576, x**2 + (y+1)**2, 2**-1 = 1/2**(3-2), (a)*2 + (b)*3, <strong>so</strong> it is</p>', japanese: '<p class="text">これは<strong>太字</strong>です。2*3 is (<em>six</em>)</p>',
    tags: 'code,em,li,ol,p,pre,strong,ul', attributes: 'class,value', kept: true, hit: false, indented: true, sideways: 0, fast: true })

  console.log('a limit of the hub, and no device for the model any more')
  const refused = async (kind, status, text) => {
    await send(kind)
    await says(kind, text)
    await until('the browser logs the refusal', async () => status === 429 || broken.length === 1)
    if (status !== 429) assert.match(broken.pop(), new RegExp(`status of ${status}`))
  }
  await page.route('**/account/api/try/keys?*', (r) => r.fulfill({ status: 429, headers: { 'retry-after': '20' }, json: { error: { code: 'rate_limited', message: 'for programs' } } }))
  await refused('chat', 429, /^That was a lot in a short time\. Try again in 20 seconds\.$/)
  await page.unroute('**/account/api/try/keys?*')
  await form('chat').locator('[data-model]').evaluate((x) => { x.value = 'nap' })
  await refused('chat', 404, /^None of your devices can run this model now\. /)

  console.log('a device that goes away while it works, and one that waits')
  const slow = device(await pair('pc', page), 'pc', 'slow-names:image-classification', '-latency', '60s')
  const tablet = new WebSocket(`ws://localhost:${port}/v1/nodes/connect`, { headers: { authorization: `Bearer ${await pair('tablet', page)}` } })
  tablet.onopen = () => tablet.send(JSON.stringify({ type: 'hello', name: 'tablet', appVersion: '1', models: [{ id: 'stub-embed', version: '1', task: 'image-embedding', backend: 'cpu', state: 'loaded' }],
    device: { manufacturer: 'Example', model: 'Tablet', os: 'Android' }, protections: { requireCharging: true, requireIdle: true, idleMinutes: 5, screenOff: true, serving: false, reason: 'on battery; screen on' } }))
  const quiet = page.locator('#try-quiet + ul li')
  await until('both are on the page', async () => { await page.goto(hub + '/account/try'); return await quiet.count() === 1 && await page.locator('option[value=slow-names]').count() === 1 && /battery/.test(await quiet.innerText()) })
  assert.match(await quiet.innerText(), /^tablet on battery screen on, or just switched off\s+Waiting until it is plugged in and its screen is off for 5 minutes\.\s*stub-embed$/)
  assert.equal(await card('embedding').locator('.where strong').innerText(), 'tv', 'the waiting device is offered')
  await form('labels').locator('select').selectOption('stub-names')
  await choose('labels', picture)
  await send('labels')
  await says('labels', by('tv'))
  await form('labels').locator('select').selectOption('slow-names')
  assert.equal(await answer('labels').innerText(), '', 'the answer of the model before it is still there')
  await send('labels')
  await says('labels', /^pc is looking at it, [2-9] s$/)
  assert.ok(await form('labels').locator('button').isDisabled(), 'a second click sends again')
  slow.kill('SIGKILL')
  await says('labels', /^pc went away before it answered\. Check that it is on and connected, then try again\.$/)
  await until('the browser logs the refusal', async () => broken.length === 1)
  assert.match(broken.pop(), /status of 503/)
  await page.click('main form[action="/account/try"] button')
  await until('the device that left is named', async () => { await page.goto(hub + '/account/try'); return /^pc not connected\s+It answers as soon as it is switched on and connected\.$/m.test(await page.locator('#try-quiet + ul').innerText()) })
  tablet.close()

  console.log('a device with another key is refused until the person accepts it')
  const known = await page.evaluate(() => { const k = 'kinherd.device.alice.tv', v = localStorage.getItem(k); localStorage.setItem(k, '0'.repeat(64)); return v })
  await form('chat').locator('textarea').fill('again')
  const sent = bodies.length
  await send('chat')
  await says('chat', /^The key of tv is not the one this browser knows, so nothing was sent\./)
  assert.ok((await answer('chat').innerText()).includes(known.slice(0, 20).match(/..../g).join(' ')))
  assert.equal(bodies.length, sent, 'something was sent')
  await answer('chat').locator('button').click()
  await says('chat', by('tv'))
  assert.equal(await page.evaluate(() => localStorage.getItem('kinherd.device.alice.tv')), known)
  assert.equal(await credits(), balance, 'the balance changed')

  console.log("a question to somebody else's device, for credits")
  const others = page.locator('#try-others input'), turn = (p = page) => p.click('#try-others label.switch')
  await page.goto(hub + '/account/try')
  assert.equal(await others.count(), 0, 'the switch is there although nobody offers a model')
  assert.match(await page.locator('main').innerText(), /Other people's devices have no more models for you here now\./)
  const bob = await (await browser.newContext(phone)).newPage()
  await register(bob, 'bob')
  device(await pair('laptop', bob), 'laptop', `talk:chat:${sha256(manifest).toString('hex')},birds:image-classification,twins:image-embedding`)
  await until('the models can be shared', async () => { await bob.goto(hub + '/account/credits'); return await bob.locator('label.switch').count() === 3 })
  for (const i of [0, 1, 2]) {
    await bob.locator('label.switch').nth(i).click()
    await until('it is shared', async () => await bob.locator('[data-state]').nth(i).textContent() === 'Shared now')
  }
  await ctx.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.7' }) // people on the network of a device cannot use it for credits
  const facts = page.locator('#try-others ul'), which = (kind) => form(kind).locator('select'), costs = (kind) => form(kind).locator('[data-costs]')
  await until('the page has the switch', async () => { await page.goto(hub + '/account/try'); return await others.count() === 1 })
  assert.equal(await facts.isVisible(), false)
  assert.deepEqual(await which('chat').locator('option').evaluateAll((os) => os.map((o) => [o.textContent, o.disabled])), [['tv: stub-llm', false], ["somebody else's device: talk", true]])
  await turn()
  assert.ok(await facts.isVisible())
  assert.equal(await costs('chat').innerText(), 'Your own device answers. It costs 0 credits.')
  await form('chat').locator('textarea').fill('a word to a stranger')
  const before = bodies.length
  await send('chat')
  await says('chat', by('tv')) // the own device has this model: no price, no question
  await which('chat').selectOption('talk')
  assert.equal(await costs('chat').innerText(), 'A question costs 3 credits, a very long text more.')
  await form('chat').locator('textarea').focus()
  await page.keyboard.press('Tab')
  await page.keyboard.press('Enter')
  await says('chat', /^Somebody else's device answers this message for 3 credits\. Nothing is sent yet\. The owner of the device can read it\.\s+You have 20 credits\.\s/)
  await page.keyboard.press('Enter') // a second Enter buys nothing
  assert.equal(bodies.length, before + 1, 'something was sent before the person agreed')
  await answer('chat').getByRole('button', { name: 'Do not send it' }).click()
  await says('chat', /^Nothing was sent, and it cost no credits\.$/)
  await send('chat')
  const yes = (kind) => answer(kind).locator('[data-yes]')
  await yes('chat').waitFor()
  assert.equal(await yes('chat').innerText(), 'Send it for 3 credits')
  await yes('chat').click()
  const paid = (credits) => new RegExp(`Answered by somebody else's device in [\\d.]+ seconds\\. ${credits}\\.$`)
  assert.match(await says('chat', paid('3 credits')), /a word to a stranger/)
  assert.equal(bodies.length, before + 2)
  assert.ok(!bodies.at(-1).includes('a word to a stranger'), 'the question left the page unsealed')

  console.log("pictures to somebody else's device: the price of each size first, and both pictures at once")
  const drawn = await page.evaluate(() => [8, 1024, 28].map((side, i) => { // noise: the second one stays above 64 KiB
    const canvas = document.createElement('canvas'), draw = canvas.getContext('2d'), image = draw.createImageData(side, side)
    canvas.width = canvas.height = side
    for (let i = 0; i < image.data.length; i++) image.data[i] = i % 4 === 3 ? 255 : Math.random() * 256
    draw.putImageData(image, 0, 0)
    if (i < 2) return canvas.toDataURL().split(',')[1]
    const photo = document.createElement('canvas') // soft spots: below 64 KiB at 768 pixels, and not at 1024
    photo.width = 2048
    photo.height = 1536
    photo.getContext('2d').drawImage(canvas, 0, 0, 2048, 1536)
    return photo.toDataURL().split(',')[1]
  }))
  const [small, large, snapshot] = drawn.map((b) => ({ ...picture, buffer: Buffer.from(b, 'base64') }))
  const sends = async (kind, text, n) => { // the price shows and nothing is sent; then it costs just that
    const sent = bodies.length
    await send(kind)
    await says(kind, text)
    assert.equal(bodies.length, sent, 'a picture was sent before the person agreed')
    await yes(kind).click()
    await says(kind, paid(n))
  }
  await which('labels').selectOption('birds')
  assert.equal(await costs('labels').innerText(), 'A picture costs 1 credit, or 4 if this page cannot make it small enough.')
  await choose('labels', small)
  await send('labels')
  await yes('labels').waitFor()
  await turn() // off: an open price goes too
  await says('labels', /^Nothing was sent, and it cost no credits\.$/)
  assert.equal(await which('labels').inputValue(), 'stub-names', 'the switch is off, and the other device is still chosen')
  assert.match(await answer('chat').innerText(), paid('3 credits'), 'an answer that was paid is gone')
  await turn()
  await which('labels').selectOption('birds')
  await sends('labels', /^Somebody else's device looks at this picture for 1 credit\. Nothing is sent yet\. The owner of the device can see it\.\s+You have 17 credits\.\s/, '1 credit')
  assert.ok(bodies.at(-1).length <= 65536)
  await which('labels').selectOption('stub-names')
  await choose('labels', snapshot)
  await send('labels')
  await says('labels', by('tv'))
  assert.ok(bodies.at(-1).length > 65536, 'an own device gets a smaller picture')
  await which('embedding').selectOption('twins')
  await choose('embedding', small)
  await choose('embedding', large, 1)
  await sends('embedding', /^Somebody else's device looks at these two pictures for 10 credits\. Each picture counts: 2 credits for the first and 8 credits for the second\. Nothing is sent yet\. The owner of the device can see them\.\s+You have 16 credits\.\s/, '10 credits')
  assert.ok(bodies.at(-2).length <= 65536 && bodies.at(-1).length > 65536 && bodies.at(-1).length <= 1 << 20, 'the sizes: ' + bodies.slice(-2).map((b) => b.length))

  console.log('the second picture gets no answer: what was paid, and what not')
  await choose('embedding', small, 1)
  for (const [fail, text] of [[(r) => r.fulfill({ status: 503, json: { error: { code: 'unavailable', message: 'gone' } } }), /^Somebody else's device gave no answer\. Try again\. The first picture cost 2 credits, the second one nothing\.$/],
    [(r) => r.abort(), /^There is no connection\. Check your internet, then try again\. The first picture cost 2 credits\. The page Credits shows whether the second one cost something too\.$/]]) {
    let n = 0
    await page.route('**/account/api/try/run?*', (r) => ++n === 2 ? fail(r) : r.continue())
    await send('embedding')
    await yes('embedding').click()
    await says('embedding', text)
    await until('the browser logs the failure', async () => broken.length === 1)
    broken.pop()
    await page.unroute('**/account/api/try/run?*')
  }
  const last = bodies.length
  await send('embedding')
  await says('embedding', /^This costs 4 credits, and you have 2 credits\. Nothing was sent\.$/)
  await choose('embedding', large, 1)
  await send('embedding')
  await says('embedding', /^You do not have enough credits for this\. /)
  await until('the browser logs the refusal', async () => broken.length === 1)
  assert.match(broken.pop(), /status of 402/)
  assert.equal(bodies.length, last, 'a picture was sent that the person cannot pay')
  assert.deepEqual(await page.evaluate(() => Object.keys(localStorage).filter((k) => k.startsWith('kinherd.device.'))), ['kinherd.device.alice.tv'], "a stranger's device is not one of the person's own")
  assert.equal(await credits(), String(balance - 3 - 1 - 10 - 2 - 2), 'the balance is not what the page said')
  await page.goto(hub + '/account/try')
  assert.equal(await others.isChecked(), false, 'the switch is remembered')

  console.log('switched off while the page looks for a device; another key under the same name for the second picture')
  const sentBefore = bodies.length
  await turn()
  await which('chat').selectOption('talk')
  await form('chat').locator('textarea').fill('a word')
  await page.route('**/account/api/try/keys?*', async (r) => { await turn(); await r.fulfill({ headers: { 'x-credits-available': '9' }, response: await r.fetch() }) })
  await page.evaluate(() => { const get = Response.prototype.json; Response.prototype.json = async function () { const x = await get.call(this); for (const k of x.keys ?? []) window.stranger = k; return x } })
  await prices('t1b', { 'stub-embed': 1, talk: 1, birds: 1, twins: 1 })
  await send('chat')
  await says('chat', /^Nothing was sent, and it cost no credits\.$/)
  await page.unroute('**/account/api/try/keys?*')
  const stranger = await page.evaluate(() => { localStorage.removeItem('kinherd.device.alice.tv'); return window.stranger })
  let asked = 0
  await page.route('**/account/api/try/keys?*', async (r) => ++asked === 2 ? r.fulfill({ json: { keys: [{ ...stranger, node: 'alice.tv', price: { own: true } }] } }) : r.continue())
  await choose('embedding', small)
  await choose('embedding', small, 1)
  await send('embedding')
  await says('embedding', /^The key of tv is not the one this browser knows/)
  assert.equal(bodies.length, sentBefore + 1, 'the second picture went to another key')
  assert.equal(await page.evaluate(() => localStorage.getItem('kinherd.device.alice.tv')), known)
  await page.unroute('**/account/api/try/keys?*')

  console.log("an own device goes away while the page is open: the price of somebody else's with the same model")
  const den = device(await pair('den', page), 'den', 'birds:image-classification,twins:image-embedding')
  await until('only a chat is left to others', async () => { await page.goto(hub + '/account/try'); return await page.locator('option[data-others]').count() === 1 && await page.locator('option[value=birds]').count() === 1 })
  assert.match(await page.locator('#try-others .switch .h').innerText(), /^For credits, from 1\. The owner of the device can see the picture or read the question you send\.$/)
  await turn()
  den.kill('SIGKILL')
  await until('the device is gone', () => page.evaluate(async () => (await (await fetch('/account/try')).text()).includes('somebody else\'s device: birds')))
  await which('labels').selectOption('birds')
  await which('embedding').selectOption('twins')
  await choose('labels', small)
  await choose('embedding', small)
  await choose('embedding', small, 1)
  const unsent = bodies.length
  for (const [kind, text] of [['labels', /^Somebody else's device looks at this picture for 1 credit\. /], ['embedding', /^Somebody else's device looks at these two pictures for 2 credits\. /]]) {
    await send(kind)
    await says(kind, text)
  }
  await turn()
  assert.equal(bodies.length, unsent)
  await ctx.setExtraHTTPHeaders({})

  console.log("somebody without a device: what to do, and somebody else's device")
  const carol = await (await browser.newContext({ ...phone, extraHTTPHeaders: { 'X-Forwarded-For': '203.0.113.8' } })).newPage()
  carol.on('pageerror', (e) => broken.push(String(e)))
  await register(carol, 'carol')
  await carol.goto(hub + '/account/try')
  assert.match(await carol.locator('main').innerText(), /^Try it\s+Somebody else's device can look at a picture or answer a question for you, for credits: from 1 each time\. A device of your own does it for free\./)
  const hers = (kind) => carol.locator('section', { has: carol.locator(`form[data-kind=${kind}]`) })
  for (const kind of ['labels', 'embedding', 'chat']) {
    assert.match(await hers(kind).locator('.where:visible').innerText(), /^None of your own devices can do this now\. Turn on Ask other people's devices too to use somebody else's\.$/)
    assert.equal(await hers(kind).locator('select').isVisible(), false)
    await hers(kind).locator('button[type=submit]').click()
    await until('the button says why', async () => /^None of your own devices can do this now\. Turn on the switch at the top of this page /.test(await hers(kind).locator('.answer').innerText()))
  }
  await turn(carol)
  for (const kind of ['labels', 'embedding', 'chat']) assert.equal(await hers(kind).locator('.answer').innerText(), '', 'the switch is on, and the form still asks for it')
  await hers('labels').locator('label.pick:not(.camera) input').setInputFiles(large)
  await hers('labels').locator('button[type=submit]').click()
  await hers('labels').locator('[data-yes]').click()
  await until('the answer', async () => paid('4 credits').test(await hers('labels').locator('.answer').innerText()))

  console.log('a photo is made smaller when that costs less, and the page says so')
  const hersSent = []
  let most
  carol.on('request', (r) => { if (r.url().includes('/account/api/try/run')) { hersSent.push(r.postDataBuffer().length); most = r.headers()['x-max-price'] } })
  await hers('labels').locator('label.pick:not(.camera) input').setInputFiles(snapshot)
  await hers('labels').locator('button[type=submit]').click()
  await hers('labels').locator('[data-yes]').waitFor()
  assert.match(await hers('labels').locator('.answer').innerText(), /^Somebody else's device looks at this picture for 1 credit\. .*\s+The picture was made smaller, 768 pixels on its longer side, so that it costs the small price\.\s+You have 16 credits\./)
  await hers('labels').locator('[data-yes]').click()
  await until('the answer', async () => paid('1 credit').test(await hers('labels').locator('.answer').innerText()))
  for (const [i, file] of [large, snapshot].entries()) await hers('embedding').locator('label.pick:not(.camera) input').nth(i).setInputFiles(file)
  await hers('embedding').locator('button[type=submit]').click()
  await hers('embedding').locator('[data-yes]').waitFor()
  assert.match(await hers('embedding').locator('.answer').innerText(), /for 10 credits\. Each picture counts: 8 credits for the first and 2 credits for the second\. .*\s+The second picture was made smaller, 768 pixels on its longer side, so that it costs the small price\.\s+You have 15 credits\./)
  await hers('embedding').locator('[data-no]').click()
  assert.ok(hersSent.length === 1 && hersSent[0] <= 65536, 'sent: ' + hersSent)
  assert.equal(await carol.evaluate(() => Object.keys(localStorage).filter((k) => k.startsWith('kinherd.device.')).length), 0)

  console.log('an answer that was paid and does not open, or holds nothing for the form')
  await carol.route('**/account/api/try/keys?*', async (r) => { // a device that has the id for another task comes first
    const res = await r.fetch(), list = await res.json()
    await r.fulfill({ response: res, json: { ...list, keys: [{ ...list.keys[0], node: 'another', task: 'speech' }, ...list.keys] } })
  })
  await carol.route('**/account/api/try/run?*', async (r) => { // and the answer arrives damaged
    const res = await r.fetch(), answer = await res.json(), sealed = Buffer.from(answer.sealed ?? '', 'base64')
    sealed[sealed.length - 1] ^= 1
    await r.fulfill({ response: res, json: { ...answer, sealed: sealed.toString('base64') } })
  })
  const fails = async (kind, text) => {
    await hers(kind).locator('button[type=submit]').click()
    await hers(kind).locator('[data-yes]').click()
    await until('it says ' + text, async () => text.test(await hers(kind).locator('.answer').innerText()))
  }
  await hers('chat').locator('textarea').fill('a word')
  await hers('embedding').locator('label.pick:not(.camera) input').nth(0).setInputFiles(small)
  await fails('chat', /^The sealed answer does not open\. It cost 1 credit\.$/)
  await fails('labels', /^The sealed answer does not open\. It cost 1 credit\.$/)
  await fails('embedding', /^The sealed answer does not open\. The first picture cost 2 credits, the second one nothing\.$/) // it was not sent
  await carol.unrouteAll()
  const decode = await carol.evaluateHandle(() => { const f = TextDecoder.prototype.decode; TextDecoder.prototype.decode = () => '{}'; return f })
  await fails('chat', /^The model gave no text\. It cost 1 credit\.$/)
  await fails('labels', /^The model found no name for this picture\. It cost 1 credit\.$/)
  await fails('embedding', /^The model gave no numbers that can be compared\. It cost 4 credits\.$/)
  await carol.evaluate((f) => { TextDecoder.prototype.decode = f }, decode)
  const hasLeft = async (credits) => { await carol.goto(hub + '/account'); assert.equal(await carol.locator('[data-market] b').textContent(), credits) }
  await hasLeft('5')
  await carol.click(market)
  await carol.waitForURL('**/account/try')

  console.log('the same device, shared in a group: free, and no price to agree to')
  const post = (p, path) => p.locator(`form[action="/account/groups/${path}"]`)
  await bob.goto(hub + '/account/groups')
  await post(bob, 'create').locator('input[name=name]').fill('Family')
  await post(bob, 'create').locator('button').click()
  await post(bob, 'invite').locator('input[name=handle]').fill('carol')
  await post(bob, 'invite').locator('button').click()
  await post(bob, 'share').locator('button').click()
  await post(bob, 'unshare').waitFor()
  await carol.goto(hub + '/account/groups')
  await post(carol, 'join').locator('button').click()
  await post(carol, 'leave').waitFor()
  await carol.goto(hub + '/account/try')
  assert.match(await carol.locator('main').innerText(), /^Try it\s+Somebody else's device can look at a picture or answer a question for you\. A device of your own, or one that is shared with you in a group, does it for free\./)
  await turn(carol)
  assert.equal(await hers('embedding').locator('[data-costs]').innerText(), 'It is shared with you in a group. It costs 0 credits.')
  await hers('embedding').locator('label.pick:not(.camera) input').nth(0).setInputFiles(snapshot)
  await hers('embedding').locator('label.pick:not(.camera) input').nth(1).setInputFiles(large)
  const free = async (kind) => {
    await hers(kind).locator('button[type=submit]').click()
    await until('the answer', async () => paid('0 credits').test(await hers(kind).locator('.answer').innerText()))
  }
  await free('embedding')
  assert.ok(hersSent.at(-2) > 65536, 'a picture for a free device was made smaller')
  await hers('chat').locator('textarea').fill('a word')
  await free('chat')
  assert.equal(most, '0', 'a device that is no longer free could take credits')
  await carol.route('**/account/api/try/keys?*', async (r) => { await turn(carol); await r.continue() })
  await hers('chat').locator('button[type=submit]').click()
  await until('it is not sent', async () => await hers('chat').locator('.answer').innerText() === 'Nothing was sent, and it cost no credits.')
  await carol.unrouteAll()
  await hasLeft('5')

  console.log('without a script: one sentence, and nothing to fill in')
  const plain = await (await browser.newContext({ ...phone, javaScriptEnabled: false })).newPage()
  await plain.context().addCookies(await ctx.cookies())
  await plain.goto(hub + '/account/try')
  assert.ok(await plain.locator('noscript p').isVisible())
  assert.equal(await plain.locator('.try').isVisible(), false)
  for (const f of await plain.locator('.try button, .try textarea, .try input:not([type=hidden])').all()) assert.ok(await f.isDisabled())

  console.log('a browser that cannot seal says so')
  const old = await (await browser.newContext(phone)).newPage()
  await old.context().addCookies(await ctx.cookies())
  await old.addInitScript(() => { SubtleCrypto.prototype.generateKey = () => Promise.reject(new Error('unknown algorithm')) })
  await old.goto(hub + '/account/try')
  await old.locator('#try-unfit').waitFor()
  assert.equal(await old.locator('.try').isVisible(), false)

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

  console.log('the switch ends a pause, and the page no longer speaks of one')
  await call('PUT', '/v1/listings', { node: 'alice.tv', model: 'stub-embed', enabled: false }, asAdmin)
  await page.reload()
  const block = page.locator('li', { has: box })
  assert.match(await block.innerText(), /^Paused: nobody can use it now[^]*^Paused$/m)
  for (const state of ['Shared now', 'Private']) {
    await page.click('label.switch')
    await page.waitForFunction((want) => document.querySelector('[data-state]').textContent === want, state)
    await until('the switch can be used again', () => box.isEnabled())
    assert.doesNotMatch(await block.innerText(), /Paused/)
  }

  console.log('the button that stops all, and a switch used after it')
  const stopAll = page.locator('#stop-all'), notice = page.locator('.notice')
  await page.click('label.switch')
  await stopAll.locator('summary').click()
  await stopAll.locator('button').click()
  await page.waitForURL('**/account/credits?stopped=*')
  assert.match(await notice.innerText(), /^Switched off: stub-embed on tv\. Strangers can no longer start a request/)
  assert.equal(await stopAll.isVisible(), false)
  await page.click('label.switch')
  await stopAll.waitFor()
  assert.equal(await notice.count(), 0, 'the page says that nothing is offered, and something is')
  await page.reload()
  assert.equal(await notice.count(), 0, 'the same after a reload')
  await page.click('label.switch')
  await stopAll.waitFor({ state: 'hidden' })

  console.log('the button stays as long as a paused offer stands')
  await prices('t2', { 'stub-embed': 1, 'stub-names': 1, talk: 3, birds: 1, twins: 2 })
  await page.click('label.switch')
  await stopAll.waitFor()
  await call('PUT', '/v1/listings', { node: 'alice.tv', model: 'stub-embed', enabled: false }, asAdmin)
  await page.reload()
  const names = page.locator('li', { hasText: 'stub-names' }).locator('label.switch'), state = page.locator('li', { hasText: 'stub-names' }).locator('[data-state]')
  for (const text of ['Shared now', 'Private']) {
    await names.click()
    await until(text, async () => (await state.textContent()) === text)
    assert.ok(await stopAll.isVisible(), 'the button went although the paused offer stands')
  }
  await stopAll.locator('summary').click()
  await stopAll.locator('button').click()
  await page.waitForURL('**/account/credits?stopped=*')
  assert.match(await notice.innerText(), /^Switched off: stub-embed on tv \(still paused\)\./)
  assert.equal(await stopAll.isVisible(), false)

  console.log('a switch used while signed out leads to sign-in')
  const cookies = await ctx.cookies()
  await ctx.clearCookies()
  await page.locator('label.switch').first().click()
  await page.waitForURL('**/account/signin?next=*')
  await ctx.addCookies(cookies)

  console.log('sign out and in')
  await page.goto(hub + '/account')
  await page.locator('form[action="/account/signout"] button').click()
  await page.waitForURL('**/account/signin*')
  await page.click('[data-action=signin]')
  await page.waitForURL(hub + '/account')

  console.log('the overview leads to the page to try the devices')
  await page.click('[data-own=ready] a[href="/account/try"]')
  await page.waitForURL('**/account/try')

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
    '/admin/accounts', '/admin/waitlist', '/admin/usage', '/admin/audit', '/admin/pair', '/public/registry', '/public/market'])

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
