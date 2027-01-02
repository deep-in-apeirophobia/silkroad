// Run by run.sh inside our PDS image. See there.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { createHash, generateKeyPairSync, randomBytes, sign } from 'node:crypto'
import { readFileSync, readdirSync, writeFileSync } from 'node:fs'
import http from 'node:http'
import net from 'node:net'
import { after, before, test } from 'node:test'
import { setTimeout as sleep } from 'node:timers/promises'

const ISSUER = 'https://pds.atrin.dev'
const HOST = 'pds.atrin.dev'
const ALICE = 'alice.pds.atrin.dev'
const BOB = 'bob.pds.atrin.dev'
const ALICE_TG = 777
const OWNER_TG = 555
const ADMIN_PW = randomBytes(16).toString('hex')
const BOB_PW = 'bob has an old password'
const BOT = '1:test-bot-token'
const REDIRECT = 'http://127.0.0.1/cb'
const clientId = (scope) => `http://localhost?redirect_uri=${encodeURIComponent(REDIRECT)}&scope=${encodeURIComponent(scope)}`
const SCOPE = 'atproto transition:generic'
const CLIENT = clientId(SCOPE)
const TRUSTED = clientId('atproto')

// ---- fakes ----

const json = (res, code, v) => res.writeHead(code, { 'content-type': 'application/json' }).end(JSON.stringify(v))
async function bodyOf(req) {
  const chunks = []
  for await (const c of req) chunks.push(c)
  return Buffer.concat(chunks).toString()
}

const telegram = { sent: [], deleted: [], updates: [], nextUpdate: 1 }
const telegramServer = http.createServer(async (req, res) => {
  const body = JSON.parse((await bodyOf(req)) || '{}')
  const method = req.url.split('/').pop()
  const ok = (result) => json(res, 200, { ok: true, result })
  if (method === 'getMe') return ok({ id: 1, username: 'test_bot' })
  if (method === 'sendMessage') {
    telegram.sent.push(body)
    return ok({ message_id: telegram.sent.length })
  }
  if (method === 'deleteMessage') {
    telegram.deleted.push(body.message_id)
    return ok(true)
  }
  if (method === 'getUpdates') {
    telegram.updates = telegram.updates.filter((u) => u.update_id >= body.offset)
    if (!telegram.updates.length) await sleep(50)
    return ok(telegram.updates)
  }
  ok(true)
})
function say(from, text) {
  telegram.updates.push({
    update_id: telegram.nextUpdate++,
    message: { message_id: 9000 + telegram.nextUpdate, date: Math.floor(Date.now() / 1000), text, from: { id: from }, chat: { id: from, type: 'private' } },
  })
}

const plc = new Map()
const plcServer = http.createServer(async (req, res) => {
  const did = decodeURIComponent(req.url.split('/')[1])
  if (req.method === 'POST') {
    plc.set(did, JSON.parse(await bodyOf(req)))
    return json(res, 200, {})
  }
  const op = plc.get(did)
  if (!op) return json(res, 404, { message: 'not found' })
  json(res, 200, {
    '@context': ['https://www.w3.org/ns/did/v1'],
    id: did,
    alsoKnownAs: op.alsoKnownAs,
    verificationMethod: Object.entries(op.verificationMethods).map(([k, v]) => ({
      id: `${did}#${k}`, type: 'Multikey', controller: did, publicKeyMultibase: v.replace('did:key:', ''),
    })),
    service: [{ id: '#atproto_pds', type: 'AtprotoPersonalDataServer', serviceEndpoint: op.services.atproto_pds.endpoint }],
  })
})

const mails = []
const smtpServer = net.createServer((sock) => {
  let data = null
  sock.on('error', () => {})
  sock.write('220 test\r\n')
  sock.on('data', (chunk) => {
    for (const line of chunk.toString().split('\r\n')) {
      if (data !== null) {
        if (line !== '.') data += line + '\n'
        else (mails.push(data), (data = null), sock.write('250 ok\r\n'))
      } else if (/^DATA/i.test(line)) (data = ''), sock.write('354 go\r\n')
      else if (/^QUIT/i.test(line)) sock.end('221 bye\r\n')
      else if (line) sock.write('250 ok\r\n')
    }
  })
})

// ---- processes ----

const logs = { pds: '', gateway: '' }
const procs = {}
function start(name, cmd, args, env) {
  const p = spawn(cmd, args, { cwd: '/app', env: { PATH: process.env.PATH, HOME: '/tmp', ...env } })
  for (const s of [p.stdout, p.stderr]) s.on('data', (d) => (logs[name] = (logs[name] ?? '') + d))
  p.done = new Promise((r) => p.on('exit', r))
  return (procs[name] = p)
}
async function stop(name) {
  procs[name]?.kill('SIGTERM')
  await procs[name]?.done
}
async function until(what, f, ms = 30_000) {
  const end = Date.now() + ms
  for (;;) {
    const v = await Promise.resolve().then(f).catch(() => null)
    if (v) return v
    if (Date.now() > end) throw new Error(`timed out: ${what}\n${logs.pds.slice(-3000)}\n${logs.gateway.slice(-3000)}`)
    await sleep(50)
  }
}

const adminKey = 'ap_' + randomBytes(32).toString('hex')
const startGateway = async () => {
  start('gateway', '/bin-test/gateway', [], {
    AP_LISTEN_ADDR: '127.0.0.1:8080', AP_DB_PATH: '/tmp/gateway.db', AP_SA_AUTH: 'off',
    AP_ADMIN_KEY_HASH: createHash('sha256').update(adminKey).digest('hex'),
    AP_TELEGRAM_BOT_TOKEN: BOT, AP_TELEGRAM_API_URL: `http://127.0.0.1:${telegramServer.address().port}`,
    AP_OWNER_TELEGRAM_CHAT_ID: String(OWNER_TG), AP_PDS_LOGIN_IDENTITY: 'pds',
  })
  await until('gateway', () => gw('GET', '/healthz').then((r) => r.status === 200))
}
const gw = async (method, path, body) => {
  const r = await fetch('http://127.0.0.1:8080' + path, { method, headers: { authorization: `Bearer ${adminKey}` }, body: body && JSON.stringify(body) })
  return { status: r.status, body: await r.json().catch(() => null) }
}

// The deployed settings, with outside services pointed at the fakes.
const deployed = Object.fromEntries(
  [...readFileSync('pds.yaml', 'utf8').split('\n---')[0].matchAll(/^ {2}(PDS_\w+): "?([^"\n]*)"?$/gm)].map((m) => [m[1], m[2]]),
)
const secrets = {
  PDS_JWT_SECRET: randomBytes(16).toString('hex'),
  PDS_ADMIN_PASSWORD: ADMIN_PW,
  PDS_PLC_ROTATION_KEY_K256_PRIVATE_KEY_HEX: randomBytes(32).toString('hex'),
  PDS_DPOP_SECRET: randomBytes(32).toString('hex'),
}
const startPDS = async (login = true) => {
  const [cmd, ...args] = login ? JSON.parse(process.env.IMAGE_CMD) : ['node', '--enable-source-maps', 'index.ts']
  start('pds', cmd, args, {
    ...deployed, ...secrets, NODE_ENV: 'production', LOG_ENABLED: 'true', LOG_LEVEL: 'debug',
    PDS_DID_PLC_URL: `http://127.0.0.1:${plcServer.address().port}`, PDS_DISABLE_SSRF_PROTECTION: 'true',
    PDS_EMAIL_SMTP_URL: `smtp://127.0.0.1:${smtpServer.address().port}`, PDS_EMAIL_FROM_ADDRESS: 'pds@example.org',
    PDS_CRAWLERS: '', PDS_OAUTH_TRUSTED_CLIENTS: TRUSTED,
    ...(login && { TELEGRAM_LOGIN_GATEWAY_URL: 'http://127.0.0.1:8080', TELEGRAM_LOGIN_TOKEN_FILE: '/tmp/pds-token' }),
  })
  await until('pds', () => raw('GET', '/xrpc/_health').then((r) => r.status === 200))
}

// ---- HTTP as seen behind Traefik ----

function raw(method, path, { headers = {}, body } = {}) {
  return new Promise((resolve, reject) => {
    const req = http.request(
      { host: '127.0.0.1', port: 3000, method, path, headers: { host: HOST, 'x-forwarded-proto': 'https', 'x-forwarded-for': '203.0.113.7', ...headers } },
      async (res) => resolve({ status: res.statusCode, headers: res.headers, text: await bodyOf(res) }),
    )
    req.on('error', reject)
    req.end(body)
  })
}
const xrpc = async (method, nsid, { auth, body } = {}) => {
  const r = await raw(method, `/xrpc/${nsid}`, {
    headers: { ...(auth && { authorization: auth }), ...(body && { 'content-type': 'application/json' }) },
    body: body && JSON.stringify(body),
  })
  return { ...r, body: JSON.parse(r.text || 'null') }
}

let nextIP = 10
class Browser {
  cookies = new Map()
  ip = `203.0.113.${nextIP++}`
  constructor(ua = 'Mozilla/5.0 Test') {
    this.ua = ua
  }
  async send(method, path, headers, body) {
    const cookie = [...this.cookies].map(([k, v]) => `${k}=${v}`).join('; ')
    const r = await raw(method, path, { headers: { 'user-agent': this.ua, 'x-forwarded-for': this.ip, ...(cookie && { cookie }), ...headers }, body })
    for (const c of r.headers['set-cookie'] ?? []) {
      const [, k, v] = /^([^=]+)=([^;]*)/.exec(c)
      this.cookies.set(k, v)
    }
    return r
  }
  async open(path) {
    this.page = path
    const r = await this.send('GET', path, { 'sec-fetch-site': 'cross-site', 'sec-fetch-mode': 'navigate', 'sec-fetch-dest': 'document' })
    return { ...r, telegram: r.text.includes('one-time code in Telegram') }
  }
  async post(path, body, headers = {}) {
    const r = await this.send('POST', path, {
      origin: ISSUER, referer: ISSUER + this.page, 'sec-fetch-site': 'same-origin', 'sec-fetch-mode': 'same-origin',
      'content-type': 'application/json', 'x-csrf-token': this.cookies.get('csrf-token') ?? '', ...headers,
    }, JSON.stringify(body))
    return { status: r.status, body: JSON.parse(r.text) }
  }
  get requestUri() {
    return new URL(this.page, ISSUER).searchParams.get('request_uri')
  }
  start(identifier, over = {}) {
    return this.post('/telegram-login/start', { identifier, requestUri: this.requestUri, ...over })
  }
  verify(challenge, code, over = {}) {
    return this.post('/telegram-login/verify', { challenge, code, requestUri: this.requestUri, ...over })
  }
  stock(op, body) {
    return this.post(`/@atproto/oauth-provider/~api/${op}`, body)
  }
}
const sessionsOf = (html) => {
  const m = /window\["__sessions"\]\s*=\s*JSON\.parse\((".*?(?<!\\)")\)/s.exec(html)
  return m ? JSON.parse(JSON.parse(m[1])) : null
}

// ---- a public atproto OAuth client ----

const b64 = (v) => Buffer.from(typeof v === 'string' ? v : JSON.stringify(v)).toString('base64url')
class App {
  key = generateKeyPairSync('ec', { namedCurve: 'P-256' })
  verifier = randomBytes(32).toString('base64url')
  constructor(id = CLIENT) {
    this.id = id
    this.scope = new URL(id).searchParams.get('scope')
  }
  proof(method, url, token) {
    const { kty, crv, x, y } = this.key.publicKey.export({ format: 'jwk' })
    const head = b64({ typ: 'dpop+jwt', alg: 'ES256', jwk: { kty, crv, x, y } })
    const claims = b64({
      jti: randomBytes(12).toString('hex'), htm: method, htu: url, iat: Math.floor(Date.now() / 1000), nonce: this.nonce,
      ...(token && { ath: createHash('sha256').update(token).digest('base64url') }),
    })
    const sig = sign('sha256', Buffer.from(`${head}.${claims}`), { key: this.key.privateKey, dsaEncoding: 'ieee-p1363' })
    return `${head}.${claims}.${sig.toString('base64url')}`
  }
  async dpop(method, path, { form, json, token, query } = {}) {
    for (let i = 0; ; i++) {
      const r = await raw(method, query ? `${path}?${query}` : path, {
        headers: {
          dpop: this.proof(method, ISSUER + path, token),
          ...(token && { authorization: `DPoP ${token}` }),
          ...(form && { 'content-type': 'application/x-www-form-urlencoded' }),
          ...(json && { 'content-type': 'application/json' }),
        },
        body: json ? JSON.stringify(json) : form && new URLSearchParams(form).toString(),
      })
      if (r.headers['dpop-nonce']) this.nonce = r.headers['dpop-nonce']
      if (i || !r.text.includes('use_dpop_nonce')) return { ...r, body: JSON.parse(r.text) }
    }
  }
  async authorizeUrl(extra = {}) {
    const r = await this.dpop('POST', '/oauth/par', {
      form: {
        client_id: this.id, response_type: 'code', redirect_uri: REDIRECT, scope: this.scope, state: 's1',
        code_challenge: createHash('sha256').update(this.verifier).digest('base64url'), code_challenge_method: 'S256', ...extra,
      },
    })
    assert.equal(r.status, 201, r.text)
    return `/oauth/authorize?${new URLSearchParams({ client_id: this.id, request_uri: r.body.request_uri })}`
  }
  token(form) {
    return this.dpop('POST', '/oauth/token', { form: { client_id: this.id, ...form } })
  }
  async finish(consentUrl) {
    const u = new URL(consentUrl)
    assert.equal(u.searchParams.get('state'), 's1')
    const r = await this.token({ grant_type: 'authorization_code', code: u.searchParams.get('code'), redirect_uri: REDIRECT, code_verifier: this.verifier })
    assert.equal(r.status, 200, r.text)
    return (this.tokens = r.body)
  }
  async refresh() {
    const r = await this.token({ grant_type: 'refresh_token', refresh_token: this.tokens.refresh_token })
    assert.equal(r.status, 200, r.text)
    this.tokens = r.body
  }
  async whoami() {
    return (await this.dpop('GET', '/xrpc/com.atproto.server.getSession', { token: this.tokens.access_token })).body
  }
}

const codes = [] // every code issued, to look for in logs and on disk
async function nextCode(act) {
  const n = telegram.sent.length
  const r = await act()
  assert.equal(r.status, 200, JSON.stringify(r.body))
  const msg = await until('a code', () => telegram.sent[n])
  const [, a, b] = /^(\d{4}) (\d{4}) /.exec(msg.text)
  codes.push(a + b)
  return { ...r.body, code: a + b, msg, id: n + 1 }
}
async function signIn(browser, who = 'alice') {
  await resetThrottle()
  const c = await nextCode(() => browser.start(who))
  const v = await browser.verify(c.challenge, c.code)
  assert.equal(v.status, 200, JSON.stringify(v.body))
  return c
}
// The per-account limit lives in the gateway's memory.
async function resetThrottle() {
  await stop('gateway')
  await startGateway()
}

let link, legacy, main, app, appPassword

before(async () => {
  await Promise.all([telegramServer, plcServer, smtpServer].map((s) => new Promise((r) => s.listen(0, '127.0.0.1', r))))
  await startGateway()
  const id = await gw('POST', '/v1/identities', { name: 'pds', kind: 'agent' })
  writeFileSync('/tmp/pds-token', id.body.api_key + '\n', { mode: 0o600 })
  await startPDS(false)
})
after(async () => {
  for (const name of Object.keys(procs)) procs[name].kill('SIGKILL')
  telegramServer.closeAllConnections()
  telegramServer.close()
  plcServer.close()
  smtpServer.close()
})

test('before: a password account on the stock PDS, with a legacy session', async () => {
  const inv = await xrpc('POST', 'com.atproto.server.createInviteCode', { auth: 'Basic ' + Buffer.from(`admin:${ADMIN_PW}`).toString('base64'), body: { useCount: 1 } })
  const r = await xrpc('POST', 'com.atproto.server.createAccount', { body: { handle: BOB, email: 'bob@example.org', password: BOB_PW, inviteCode: inv.body.code } })
  assert.equal(r.status, 200, r.text)
  legacy = r.body
  const ap = await xrpc('POST', 'com.atproto.server.createAppPassword', { auth: `Bearer ${legacy.accessJwt}`, body: { name: 'phone' } })
  appPassword = ap.body.password
  const b = new Browser()
  const page = await b.open(await new App().authorizeUrl())
  assert.equal(page.status, 200)
  assert.ok(!page.telegram)
  await stop('pds')
  await startPDS()
})

test('ap pds user create: verified Telegram user first, then the account', async () => {
  const p = start('ap', '/bin-test/ap', ['pds', 'user', 'create', 'alice', '--email', 'alice@example.org', '--telegram-id', String(ALICE_TG)], {
    AP_GATEWAY_URL: 'http://127.0.0.1:8080', AP_API_KEY: adminKey, AP_PDS_URL: 'http://127.0.0.1:3000', PDS_ADMIN_PASSWORD: ADMIN_PW,
  })
  link = await until('the link', () => /https:\/\/t\.me\/test_bot\?start=(\S+)/.exec(logs.ap))
  say(888, `/start ${link[1]}`) // someone else has the link
  await until('the refusal', () => telegram.sent.some((m) => m.chat_id === 888))
  assert.equal(plc.size, 1, 'no account before Telegram is verified')
  say(ALICE_TG, `/start ${link[1]}`)
  assert.equal(await p.done, 0, logs.ap)
  const u = (await gw('GET', '/v1/pds/users')).body.users
  assert.equal(u.length, 1)
  assert.equal(u[0].status, 'active')
  assert.ok(plc.has(u[0].did))
})

// The network gets every post through this. XRPC's WebSockets are easy to lose
// when something is put in front of the PDS's app.
test('subscribeRepos still streams', async () => {
  const first = await new Promise((resolve, reject) => {
    const req = http.request({
      host: '127.0.0.1', port: 3000, path: '/xrpc/com.atproto.sync.subscribeRepos?cursor=0',
      headers: { host: HOST, connection: 'Upgrade', upgrade: 'websocket', 'sec-websocket-version': '13', 'sec-websocket-key': randomBytes(16).toString('base64') },
    })
    req.setTimeout(10_000, () => req.destroy(new Error('no message')))
    req.on('response', (res) => reject(new Error(`HTTP ${res.statusCode}, no WebSocket`)))
    req.on('error', reject)
    req.on('upgrade', (res, socket, head) => {
      const got = (data) => (socket.destroy(), resolve({ status: res.statusCode, data }))
      if (head.length) return got(head)
      socket.once('data', got)
      socket.on('error', reject)
    })
    req.end()
  })
  assert.equal(first.status, 101)
  assert.equal(first.data[0], 0x82, 'a whole binary message')
})

test('OAuth: a code signs in, then the stock consent page and tokens', async () => {
  main = new Browser()
  app = new App()
  const url = await app.authorizeUrl()
  const page = await main.open(url)
  assert.ok(page.telegram)
  assert.match(page.headers['content-security-policy'], /frame-ancestors 'none'/)
  const c = await signIn(main)
  assert.equal(c.msg.chat_id, ALICE_TG)
  assert.equal(c.msg.protect_content, true)
  assert.match(c.msg.text, /alice\.pds\.atrin\.dev/)
  await until('the message to be deleted', () => telegram.deleted.includes(c.id))

  const again = await main.verify(c.challenge, c.code)
  assert.equal(again.status, 422, 'a code works once')

  const consent = await main.open(url)
  assert.ok(!consent.telegram && consent.status === 200)
  assert.deepEqual(sessionsOf(consent.text)?.map((s) => [s.account.handle, s.loginRequired]), [[ALICE, false]])
  const did = sessionsOf(consent.text)[0].account.did
  assert.match(consent.text, new RegExp(`selectedDid\\\\":\\\\"${did}`), 'goes straight to consent')
  const ok = await main.stock('consent', { did })
  assert.equal(ok.status, 200, JSON.stringify(ok.body))
  const tokens = await app.finish(ok.body.url)
  assert.equal(tokens.sub, did)
  assert.equal((await app.whoami()).handle, ALICE)
  await app.refresh()
  assert.equal((await app.whoami()).handle, ALICE)
})

test('a signed-in browser needs no new code, also after restarts', async () => {
  await stop('pds')
  await stop('gateway')
  await startGateway()
  await startPDS()
  const n = telegram.sent.length
  const second = new App()
  const page = await main.open(await second.authorizeUrl())
  assert.ok(!page.telegram)
  const ok = await main.stock('consent', { did: sessionsOf(page.text)[0].account.did })
  await second.finish(ok.body.url)
  assert.equal((await second.whoami()).handle, ALICE)
  await app.refresh()
  assert.equal((await app.whoami()).handle, ALICE)
  assert.equal(telegram.sent.length, n)
})

test('a code works only in the browser and OAuth request that asked', async () => {
  const mine = new Browser(), other = new Browser()
  await mine.open(await new App().authorizeUrl())
  await other.open(await new App().authorizeUrl())
  await resetThrottle()
  const c = await nextCode(() => mine.start('alice'))
  assert.equal((await other.verify(c.challenge, c.code)).status, 422)
  // The other browser cannot use my request either; trying ends it, as on the stock page.
  assert.equal((await other.verify(c.challenge, c.code, { requestUri: mine.requestUri })).status, 400)

  await mine.open(await new App().authorizeUrl())
  const first = mine.requestUri
  await resetThrottle()
  const d = await nextCode(() => mine.start('alice'))
  await mine.open(await new App().authorizeUrl())
  assert.equal((await mine.verify(d.challenge, d.code)).status, 422, 'another request in the same browser')
  assert.equal((await mine.verify(d.challenge, d.code, { requestUri: null })).status, 422, 'no request')
  assert.equal((await mine.verify(d.challenge, d.code, { requestUri: first })).status, 200)
})

test('requests from other sites, without cookies or malformed are refused', async () => {
  const b = new Browser()
  await b.open(await new App().authorizeUrl())
  const n = telegram.sent.length
  const body = { identifier: 'alice', requestUri: b.requestUri }
  assert.equal((await b.post('/telegram-login/start', body, { origin: 'https://evil.example' })).status, 403)
  assert.equal((await b.post('/telegram-login/start', body, { 'sec-fetch-site': 'same-site' })).status, 403)
  assert.equal((await b.post('/telegram-login/start', body, { 'content-type': 'text/plain' })).status, 415)
  assert.equal((await b.start('alice@example.org')).status, 400, 'no lookup by email')
  assert.equal((await b.start('nobody')).status, 404)
  assert.equal((await b.start('alice', { requestUri: 'urn:x' })).status, 400)
  assert.equal((await b.start('x'.repeat(5000))).status, 413)
  const bare = new Browser()
  bare.page = b.page
  assert.equal((await bare.start('alice')).status, 400)
  await sleep(200)
  assert.equal(telegram.sent.length, n)
})

test('codes are throttled per account', async () => {
  const b = new Browser()
  await b.open(await new App().authorizeUrl())
  await resetThrottle()
  await nextCode(() => b.start('alice'))
  const r = await b.start('alice')
  assert.equal(r.status, 429)
  assert.match(r.body.error, /Try again in 1 minute\./)
})

test('an account without Telegram gets the same answer and no message', async () => {
  const b = new Browser()
  await b.open(await new App().authorizeUrl())
  const n = telegram.sent.length
  const r = await b.start('bob')
  assert.equal(r.status, 200)
  assert.deepEqual(Object.keys(r.body), ['challenge', 'expiresIn', 'handle'])
  assert.equal((await b.verify(r.body.challenge, '00000000')).status, 422)
  assert.equal(telegram.sent.length, n)
})

test('password accounts keep working: OAuth page, legacy session, app password', async () => {
  const b = new Browser()
  const page = await b.open((await new App().authorizeUrl()) + '&method=password')
  assert.ok(!page.telegram)
  const r = await b.stock('sign-in', { locale: 'en', identifier: BOB, password: BOB_PW, remember: true })
  assert.equal(r.status, 200, JSON.stringify(r.body))
  const refreshed = await xrpc('POST', 'com.atproto.server.refreshSession', { auth: `Bearer ${legacy.refreshJwt}` })
  assert.equal(refreshed.body.handle, BOB)
  for (const password of [BOB_PW, appPassword]) {
    assert.equal((await xrpc('POST', 'com.atproto.server.createSession', { body: { identifier: BOB, password } })).status, 200)
  }
})

test('gap: passwordless accounts have no way into legacy clients', async () => {
  const s = await xrpc('POST', 'com.atproto.server.createSession', { body: { identifier: ALICE, password: codes[0] } })
  assert.equal(s.status, 401)
  const r = await app.dpop('POST', '/xrpc/com.atproto.server.createAppPassword', { token: app.tokens.access_token, json: { name: 'x' } })
  assert.equal(r.status, 403, r.text)
  assert.match(r.body.message, /OAuth credentials are not supported/)
})

test('which page is shown', async () => {
  // login_hint for an account that is not signed in here.
  let page = await main.open(await new App().authorizeUrl({ login_hint: BOB }))
  assert.ok(page.telegram && page.text.includes(`value="${BOB}" readonly`))
  page = await main.open(await new App().authorizeUrl({ login_hint: ALICE }))
  assert.ok(!page.telegram)
  // prompt=none and invalid requests stay with the PDS.
  page = await new Browser().open(await new App(TRUSTED).authorizeUrl({ prompt: 'none' }))
  assert.equal(page.status, 303)
  assert.match(page.headers.location, /error=login_required/)
  page = await new Browser().open(`/oauth/authorize?client_id=${encodeURIComponent(CLIENT)}&request_uri=urn:ietf:params:oauth:request_uri:req-x`)
  assert.ok(!page.telegram && page.status === 400)
  // The stock cookie test on iOS runs first, then the code page.
  const ios = new Browser('Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)')
  const url = await new App().authorizeUrl()
  page = await ios.open(url)
  assert.ok(!page.telegram && page.text.includes('redirect-test'))
  page = await ios.open(url + '&redirect-test=1')
  assert.ok(page.telegram)
})

test('prompt=login asks for a new code, and one code satisfies it', async () => {
  const url = await new App(TRUSTED).authorizeUrl({ prompt: 'login' })
  assert.ok((await main.open(url)).telegram, 'signed in, but the app wants a new sign-in')
  await signIn(main)
  const page = await main.open(url)
  assert.ok(!page.telegram)
  assert.deepEqual(sessionsOf(page.text).map((s) => s.loginRequired), [false])
  assert.ok((await main.open(await new App(TRUSTED).authorizeUrl({ prompt: 'login' }))).telegram)
})

// The two owner procedures in docs/pds-login.md.
const admin = (nsid, body) => xrpc('POST', nsid, { auth: 'Basic ' + Buffer.from(`admin:${ADMIN_PW}`).toString('base64'), body })

test('stopgap: an app password for a legacy client', async () => {
  const did = (await app.whoami()).did
  const setPassword = (password) => admin('com.atproto.admin.updateAccountPassword', { did, password })
  const login = (password) => xrpc('POST', 'com.atproto.server.createSession', { body: { identifier: ALICE, password } })
  assert.equal((await setPassword('temporary password')).status, 200)
  const s = await login('temporary password')
  const made = await xrpc('POST', 'com.atproto.server.createAppPassword', { auth: `Bearer ${s.body.accessJwt}`, body: { name: 'old-app' } })
  assert.equal((await setPassword(randomBytes(32).toString('hex'))).status, 200)
  assert.equal((await login('temporary password')).status, 401)
  assert.equal((await login(made.body.password)).status, 200)
  assert.equal((await app.whoami()).handle, ALICE)
})

test('stolen account: takedown and restore end tokens, not browser sessions', async () => {
  const b = new Browser(), client = new App()
  await b.open(await client.authorizeUrl())
  await signIn(b)
  const page = await b.open(`${b.page}`)
  const did = sessionsOf(page.text)[0].account.did
  await client.finish((await b.stock('consent', { did })).body.url)
  const subject = { $type: 'com.atproto.admin.defs#repoRef', did }
  for (const applied of [true, false]) {
    assert.equal((await admin('com.atproto.admin.updateSubjectStatus', { subject, takedown: { applied } })).status, 200)
  }
  const r = await client.token({ grant_type: 'refresh_token', refresh_token: client.tokens.refresh_token })
  assert.equal(r.status, 400, r.text)
  assert.ok(!(await b.open(await new App().authorizeUrl())).telegram, 'the browser is still signed in')
  // Later tests need a working client again.
  app = new App()
  await b.open(await app.authorizeUrl())
  await app.finish((await b.stock('consent', { did })).body.url)
})

// Private data has to work for someone who signed in with a code: Bob has a
// space, and Alice's app writes in it only once Bob made her a member.
test('private spaces: members write through OAuth, others see nothing', async () => {
  const collection = 'com.example.note'
  const record = { $type: collection, text: 'secret' }
  const client = new App(clientId(`atproto space:com.example.group?authority=*&collection=${collection}`))
  const did = (await app.whoami()).did
  await main.open(await client.authorizeUrl({ login_hint: ALICE }))
  const granted = await client.finish((await main.stock('consent', { did })).body.url)
  assert.match(granted.scope, /space:com\.example\.group/)

  const s = await xrpc('POST', 'com.atproto.server.createSession', { body: { identifier: BOB, password: BOB_PW } })
  const bob = (method, nsid, body) => xrpc(method, nsid, { auth: `Bearer ${s.body.accessJwt}`, body })
  const made = await bob('POST', 'com.atproto.space.createSpace', { spaceType: 'com.example.group', policy: { $type: 'com.atproto.memberspace.policy' } })
  assert.equal(made.status, 200, made.text)
  const { space } = made.body
  const added = await bob('POST', 'com.atproto.memberspace.putMembers', { space, members: [{ did, read: true, write: true }] })
  assert.equal(added.status, 200, added.text)

  const wrote = await client.dpop('POST', '/xrpc/com.atproto.space.createRecord', { token: client.tokens.access_token, json: { space, repo: did, collection, record } })
  assert.equal(wrote.status, 200, wrote.text)
  const list = `com.atproto.space.listRecords?${new URLSearchParams({ space, repo: did, collection })}`
  const mine = await client.dpop('GET', '/xrpc/' + list.split('?')[0], { token: client.tokens.access_token, query: list.split('?')[1] })
  assert.equal(mine.body.records?.length, 1, mine.text)
  assert.equal((await xrpc('GET', list)).status, 401, 'anyone')
  assert.ok((await bob('GET', list)).status >= 400, "a session reads only its own account's records; the rest takes a space credential")
  const elsewhere = await app.dpop('POST', '/xrpc/com.atproto.space.createRecord', { token: app.tokens.access_token, json: { space, repo: did, collection, record } })
  assert.equal(elsewhere.status, 403, 'an app without the space scope: ' + elsewhere.text)
})

test('the account page', async () => {
  const b = new Browser()
  assert.ok((await b.open('/account')).telegram)
  assert.ok(!(await b.open('/account/reset-password')).telegram)
  await b.open('/account')
  await signIn(b)
  assert.ok(!(await b.open('/account')).telegram)
})

test('the gateway being down does not touch anyone signed in', async () => {
  const b = new Browser()
  await b.open(await new App().authorizeUrl())
  await stop('gateway')
  const r = await b.start('alice')
  assert.ok(r.status >= 500 && r.body.error, JSON.stringify(r))
  await app.refresh()
  assert.equal((await app.whoami()).handle, ALICE)
  await startGateway()
})

test('without Telegram: a password by email gets the person in', async () => {
  const b = new Browser()
  await b.open('/account/reset-password')
  const asked = await b.stock('reset-password-request', { locale: 'en', identifier: 'alice@example.org' })
  assert.equal(asked.status, 200, JSON.stringify(asked.body))
  const mail = await until('the email', () => mails.find((m) => /password reset code/.test(m)))
  assert.match(mail, /^To: alice@example\.org$/m)
  const token = /code is ([A-Z2-7]{5}-[A-Z2-7]{5})/.exec(mail.replace(/\n[ \t]/g, ' '))[1]
  const password = 'set by email, once'
  const done = await b.stock('reset-password-confirm', { token, password })
  assert.equal(done.status, 200, JSON.stringify(done.body))
  await b.open((await new App().authorizeUrl()) + '&method=password')
  const r = await b.stock('sign-in', { locale: 'en', identifier: ALICE, password, remember: true })
  assert.equal(r.status, 200, JSON.stringify(r.body))
})

test('unlink: no more codes, sessions stay', async () => {
  const b = new Browser()
  await b.open(await new App().authorizeUrl())
  await resetThrottle()
  const c = await nextCode(() => b.start('alice'))
  assert.equal((await gw('DELETE', `/v1/pds/users/${ALICE}`)).status, 204)
  assert.equal((await b.verify(c.challenge, c.code)).status, 422)
  assert.equal((await app.whoami()).handle, ALICE)
})

test('other PDS versions are refused', async () => {
  const src = readFileSync('telegram-login.mjs', 'utf8').replace(/TESTED_PDS = '.*'/, "TESTED_PDS = '0.0.1'")
  // Resolve @atproto/pds from /app although the copy is in /tmp.
  writeFileSync('/tmp/other.mjs', src.replaceAll("'@atproto/pds", "'/app/node_modules/@atproto/pds").replace("/@atproto/pds'\nimport pkg", "/@atproto/pds/dist/index.js'\nimport pkg"))
  const p = start('other', 'node', ['--import', '/tmp/other.mjs', '-e', '0'], { TELEGRAM_LOGIN_GATEWAY_URL: 'x', TELEGRAM_LOGIN_TOKEN_FILE: 'x' })
  assert.notEqual(await p.done, 0)
  assert.match(logs.other, /was tested with @atproto\/pds 0\.0\.1/)
})

test('no secrets in logs, on disk or left in the chat', async () => {
  assert.ok(codes.length >= 6)
  assert.ok(logs.pds.length > 10_000 && logs.gateway.length > 1000)
  const texts = { ...logs, ap: '' } // ap shows the link to the owner on purpose
  for (const f of readdirSync('/tmp').filter((f) => f.startsWith('gateway.db'))) texts[f] = readFileSync(`/tmp/${f}`, 'latin1')
  assert.ok(texts['gateway.db'].includes(ALICE) || texts['gateway.db-wal']?.includes(ALICE), 'reading the right database')
  const token = readFileSync('/tmp/pds-token', 'utf8').trim()
  for (const [name, text] of Object.entries(texts)) {
    for (const s of [...codes, ...codes.map((c) => `${c.slice(0, 4)} ${c.slice(4)}`), link[1], token, BOT, ADMIN_PW]) {
      assert.ok(!text.includes(s), `${name} contains a secret: ${s.slice(0, 4)}…`)
    }
  }
  await stop('gateway') // deletes what is still open
  telegram.sent.forEach((m, i) => {
    if (/^\d{4} \d{4} /.test(m.text)) assert.ok(telegram.deleted.includes(i + 1), `message ${i + 1} was left`)
  })
})
