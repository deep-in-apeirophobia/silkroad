// Passwordless sign-in for the Bluesky PDS: a one-time code from the
// agent-platform Telegram bot instead of a password. See docs/pds-login.md.
//
// Load it before the image's own entrypoint, which stays as shipped:
//
//   node --enable-source-maps --import ./telegram-login.mjs index.ts
//
// The PDS remains the OAuth authorization server. This module only replaces
// the step where the person proves who they are: once the gateway confirms a
// code, it records the same device session the password form records, and the
// stock page takes over for account choice, consent and tokens.
//
// It uses parts of @atproto/pds that are not a public API, so it refuses to
// start on any version but the one it was tested with.
import { createHash, randomBytes } from 'node:crypto'
import { readFile } from 'node:fs/promises'
import { createRequire } from 'node:module'
import { PDS } from '@atproto/pds'
import pkg from '@atproto/pds/package.json' with { type: 'json' }

const TESTED_PDS = '0.7.1'
const REQUEST_URI_PREFIX = 'urn:ietf:params:oauth:request_uri:'
const API = '/telegram-login/'
const MAX_BODY = 4096
const FRESH_MS = 10 * 60_000

const config = readConfig(process.env)
if (config) {
  if (pkg.version !== TESTED_PDS) {
    throw new Error(
      `telegram-login was tested with @atproto/pds ${TESTED_PDS}, not ${pkg.version}. ` +
        'Run pds/test/run.sh against the new image, then update TESTED_PDS.',
    )
  }
  const run = PDS.run
  PDS.run = (opts = {}) =>
    run.call(PDS, {
      ...opts,
      onCreated: async (pds) => {
        await opts.onCreated?.(pds)
        install(pds, config)
      },
    })
}

function readConfig(env) {
  const gateway = env.TELEGRAM_LOGIN_GATEWAY_URL
  const tokenFile = env.TELEGRAM_LOGIN_TOKEN_FILE
  if (!gateway && !tokenFile) return null
  if (!gateway || !tokenFile) {
    throw new Error('Set TELEGRAM_LOGIN_GATEWAY_URL and TELEGRAM_LOGIN_TOKEN_FILE together')
  }
  return { gateway: gateway.replace(/\/+$/, ''), tokenFile }
}

function install(pds, { gateway, tokenFile }) {
  const { oauthProvider: provider, accountManager, cfg } = pds.ctx
  if (!provider) throw new Error('telegram-login needs the PDS to be its own OAuth provider')
  const origin = new URL(provider.issuer).origin
  const serviceName = new URL(provider.issuer).host

  // Sign-ins just completed here, by device and OAuth request. They let a
  // client's prompt=login be satisfied by a code; the stock page would ask
  // for the password again.
  const fresh = new Map()
  const freshKey = (deviceId, requestUri) => `${deviceId} ${requestUri}`

  const authorize = provider.authorize
  provider.authorize = async function (query, device) {
    const result = await authorize.call(this, query, device)
    const key = freshKey(device.deviceId, result.requestUri)
    const entry = fresh.get(key)
    if (!result.sessions || !entry || entry.expires < Date.now()) return result
    return {
      ...result,
      selectedDid: entry.did,
      sessions: result.sessions.map((s) =>
        s.account.did === entry.did ? { ...s, loginRequired: false } : s,
      ),
    }
  }

  // An outer app in front of the PDS's own. Same express, same proxy trust,
  // so req.ip (rate limits, device records) means the same on both.
  const express = createRequire(import.meta.resolve('@atproto/pds'))('express')
  const app = express()
  app.disable('x-powered-by')
  app.set('trust proxy', pds.app.get('trust proxy'))
  app.get(['/oauth/authorize', /^\/account(\/.*)?$/], (req, res, next) => {
    showPage(req, res).then((shown) => shown || next(), next)
  })
  app.post(`${API}start`, api(start))
  app.post(`${API}verify`, api(verify))
  const stock = pds.app
  app.use(stock)
  // The PDS's XRPC server patches listen on its own app to also take the
  // WebSockets of com.atproto.sync.subscribeRepos, through which the network
  // gets every post. So that app must open the port; this one only answers the
  // ordinary requests.
  app.listen = (...args) => {
    const server = stock.listen(...args)
    server.removeAllListeners('request')
    server.on('request', app)
    return server
  }
  pds.app = app

  // showPage answers with the Telegram form if this navigation would
  // otherwise end at the stock password form. Everything else, including any
  // invalid request, is the PDS's to answer.
  async function showPage(req, res) {
    const url = new URL(req.originalUrl, origin)
    if (url.searchParams.get('method') === 'password') return false
    if (req.get('sec-fetch-dest') && req.get('sec-fetch-dest') !== 'document') return false
    if (url.pathname === '/account/reset-password') return false
    // The stock page first checks that iOS keeps cookies, with a redirect.
    if (
      req.get('user-agent')?.includes('iPhone OS') &&
      !/(^|;\s*)cookie-test=/.test(req.get('cookie') ?? '') &&
      !(await provider.deviceManager.hasSession(req))
    ) {
      return false
    }

    let request = null
    if (url.pathname === '/oauth/authorize') {
      request = await peekRequest(url)
      if (!request) return false
    }
    const params = request?.data.parameters ?? {}
    if (params.prompt === 'none' || params.prompt === 'create') return false
    const hint = params.login_hint ?? url.searchParams.get('login_hint')?.toLowerCase() ?? ''

    const known = await provider.deviceManager.hasSession(req)
    const device = await provider.deviceManager.load(req, res)
    if (request?.data.deviceId && request.data.deviceId !== device.deviceId) return false
    const sessions = known ? await provider.accountManager.listDeviceAccounts(device.deviceId) : []
    const entry = request && fresh.get(freshKey(device.deviceId, request.uri))
    const signedIn = sessions.some(
      (s) =>
        (!hint || s.account.did === hint || s.account.handle === hint) &&
        !provider.checkLoginRequired(s) &&
        (params.prompt !== 'login' || (entry?.did === s.account.did && entry.expires > Date.now())),
    )
    if (signedIn) return false

    // Ties the request to this browser and extends it, as the stock page does.
    if (request) await provider.requestManager.get(request.uri, device.deviceId, request.data.clientId)
    sendPage(res, {
      service: serviceName,
      domains: cfg.identity.serviceHandleDomains,
      requestUri: request?.uri ?? null,
      app: request ? clientHost(request.data.clientId) : null,
      hint,
    })
    return true
  }

  // peekRequest reads a pushed authorization request without the side effects
  // of requestManager.get, which deletes requests it refuses.
  async function peekRequest(url) {
    const uri = url.searchParams.get('request_uri')
    if (!uri?.startsWith(REQUEST_URI_PREFIX)) return null
    let id
    try {
      id = decodeURIComponent(uri.slice(REQUEST_URI_PREFIX.length))
    } catch {
      return null
    }
    const data = await provider.requestManager.store.readRequest(id)
    if (!data || data.did || data.code || data.expiresAt < new Date()) return null
    if (data.clientId !== url.searchParams.get('client_id')) return null
    return { uri, data }
  }

  async function start({ body, device }) {
    const identifier = normalizeIdentifier(body.identifier, cfg.identity.serviceHandleDomains)
    if (!identifier) throw new Refusal(400, 'Enter your handle, such as alice' + (cfg.identity.serviceHandleDomains[0] ?? '') + '.')
    await limit(device, identifier)
    const request = await boundRequest(body.requestUri, device)
    const account = await accountManager.getAccount(identifier, { includeDeactivated: true })
    // Handles are public, so saying this gives nothing away. Whether the
    // account is linked to Telegram is not, and the page never says.
    if (!account) throw new Refusal(404, `There is no account ${identifier} on ${serviceName}.`)
    const r = await callGateway('start', {
      did: account.did,
      binding: binding(device, body.requestUri),
      app: request ? clientHost(request.clientId) : serviceName,
    })
    if (r.status === 429) {
      const wait = Math.ceil(Number(r.retryAfter || 60) / 60)
      throw new Refusal(429, `Too many codes for this account. Try again in ${wait} minute${wait === 1 ? '' : 's'}.`)
    }
    if (r.status !== 200) throw unavailable('start', r)
    return { challenge: r.body.challenge, expiresIn: r.body.expires_in, handle: account.handle }
  }

  async function verify({ body, device }) {
    const code = String(body.code ?? '').replace(/[\s-]/g, '')
    if (!/^\d{8}$/.test(code) || !/^[0-9a-f]{32}$/.test(body.challenge ?? '')) {
      throw new Refusal(400, 'Enter the 8 digits from Telegram.')
    }
    await limit(device, body.challenge)
    const request = await boundRequest(body.requestUri, device)
    const r = await callGateway('verify', {
      challenge: body.challenge,
      code,
      binding: binding(device, body.requestUri),
    })
    if (r.status === 422) throw new Refusal(422, 'That code is wrong, used or expired.')
    if (r.status !== 200) throw unavailable('verify', r)

    // Looked up again: the account may have been taken down since. This is
    // also what the stock sign-in checks.
    const found = await provider.accountManager.getAccount(r.body.did)
    if (!found) throw new Refusal(403, 'This account cannot sign in.')
    const { account } = found
    await provider.accountManager.upsertDeviceAccount(device.deviceId, account.did)
    if (body.requestUri) {
      for (const [k, v] of fresh) if (v.expires < Date.now()) fresh.delete(k)
      fresh.set(freshKey(device.deviceId, body.requestUri), { did: account.did, expires: Date.now() + FRESH_MS })
    }
    // The stock hook counts sign-ins for telemetry.
    await provider.accountManager.hooks.onSignedIn?.({
      input: { identifier: account.did },
      account,
      remembered: true,
      deviceId: device.deviceId,
      deviceMetadata: device.deviceMetadata,
      clientId: request?.clientId,
    })
    return { ok: true }
  }

  function api(handler) {
    return async (req, res) => {
      res.set('Cache-Control', 'no-store')
      try {
        // The browser sends both on a same-origin POST; a page elsewhere
        // cannot forge them.
        const site = req.get('sec-fetch-site')
        if (req.get('origin') !== origin || (site && site !== 'same-origin')) {
          throw new Refusal(403, 'Cross-site request refused.')
        }
        if (!req.is('application/json')) throw new Refusal(415, 'Expected JSON.')
        const body = await readBody(req)
        if (!(await provider.deviceManager.hasSession(req))) {
          throw new Refusal(400, 'Your browser is not keeping cookies, which sign-in needs.')
        }
        // Always with new session cookies, against fixation, as the stock
        // sign-in does.
        const device = await provider.deviceManager.load(req, res, true)
        res.json(await handler({ body, device }))
      } catch (err) {
        if (!(err instanceof Refusal)) {
          log('request failed', { err: err?.name ?? 'Error', message: String(err?.message ?? '').slice(0, 200) })
          err = new Refusal(500, 'Something went wrong. Try again.')
        }
        res.status(err.status).json({ error: err.message, restart: err.restart })
      }
    }
  }

  // The PDS's own sign-in budget: per IP, and per IP and identifier.
  async function limit(device, identifier) {
    try {
      await provider.rateLimitManager.consume('sign-in', {
        kind: 'device',
        ...device,
        data: { action: 'sign-in', input: { identifier } },
      })
    } catch (err) {
      if (err?.name !== 'RateLimitExceededError') throw err
      throw new Refusal(429, 'Too many attempts. Try again later.')
    }
  }

  // boundRequest checks that an OAuth request is still open and belongs to
  // this browser, and extends it while the person fetches their code.
  async function boundRequest(requestUri, device) {
    if (requestUri == null) return null
    try {
      if (typeof requestUri !== 'string' || !requestUri.startsWith(REQUEST_URI_PREFIX)) throw new Error('malformed')
      return await provider.requestManager.get(requestUri, device.deviceId)
    } catch {
      throw new Refusal(400, 'This sign-in request has expired. Go back to the app and start again.', true)
    }
  }

  async function callGateway(op, payload) {
    // Read each time: the kubelet rotates projected tokens.
    const token = (await readFile(tokenFile, 'utf8')).trim()
    const res = await fetch(`${gateway}/v1/pds/login/${op}`, {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
      body: JSON.stringify(payload),
      redirect: 'error',
      signal: AbortSignal.timeout(10_000),
    })
    const body = await res.json().catch(() => ({}))
    return { status: res.status, retryAfter: res.headers.get('retry-after'), body }
  }

  function unavailable(op, r) {
    log('gateway refused', { op, status: r.status, code: r.body?.error?.code })
    return new Refusal(503, 'Telegram sign-in is unavailable right now. Try again in a minute.')
  }
}

// Never pass bodies, codes, challenges or cookies here.
function log(msg, fields) {
  console.error(JSON.stringify({ level: 50, name: 'telegram-login', time: Date.now(), msg, ...fields }))
}

class Refusal extends Error {
  constructor(status, message, restart = false) {
    super(message)
    this.status = status
    this.restart = restart
  }
}

function binding(device, requestUri) {
  return createHash('sha256')
    .update(JSON.stringify([device.deviceId, requestUri ?? null]))
    .digest('hex')
}

function clientHost(clientId) {
  try {
    return new URL(clientId).hostname
  } catch {
    return 'an app'
  }
}

// Handles and DIDs only. An email address would tell a stranger whether it
// has an account here.
function normalizeIdentifier(value, domains) {
  if (typeof value !== 'string' || value.length > 260) return null
  let v = value.trim().replace(/^@/, '').toLowerCase()
  if (/^did:(plc:[a-z2-7]{24}|web:[a-z0-9.-]+)$/.test(v)) return v
  if (/^[a-z0-9-]+$/.test(v) && domains.length) v += domains[0]
  return /^([a-z0-9-]{1,63}\.)+[a-z][a-z0-9-]*$/.test(v) ? v : null
}

async function readBody(req) {
  let size = 0
  const chunks = []
  for await (const chunk of req) {
    size += chunk.length
    if (size > MAX_BODY) throw new Refusal(413, 'Request too large.')
    chunks.push(chunk)
  }
  try {
    const body = JSON.parse(Buffer.concat(chunks).toString('utf8'))
    if (body && typeof body === 'object') return body
  } catch {}
  throw new Refusal(400, 'Invalid JSON.')
}

const escapeHtml = (s) =>
  String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c])

function sendPage(res, data) {
  const nonce = randomBytes(16).toString('base64')
  res.set({
    'Cache-Control': 'no-store',
    'Content-Security-Policy': [
      "default-src 'none'",
      `script-src 'nonce-${nonce}'`,
      `style-src 'nonce-${nonce}'`,
      "connect-src 'self'",
      "base-uri 'none'",
      "form-action 'none'",
      "frame-ancestors 'none'",
    ].join('; '),
    'Cross-Origin-Opener-Policy': 'same-origin',
    'Referrer-Policy': 'same-origin',
    'X-Content-Type-Options': 'nosniff',
    'X-Frame-Options': 'DENY',
    'X-Robots-Tag': 'noindex',
  })
  const json = JSON.stringify(data).replace(/</g, '\\u003c')
  const domain = data.domains[0] ?? ''
  res.type('html').send(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in to ${escapeHtml(data.service)}</title>
<style nonce="${nonce}">
  :root { color-scheme: light dark; --line: light-dark(#c9ced6, #444b56); --muted: light-dark(#59616e, #a3abb8); --accent: light-dark(#0b5cad, #7db7f5); --on-accent: light-dark(#fff, #08192b); --bad: light-dark(#b3261e, #ffb4ab); }
  * { box-sizing: border-box; }
  body { margin: 0; min-height: 100dvh; display: grid; place-items: center; padding: 1.5rem 1rem; font: 1rem/1.5 system-ui, sans-serif; background: light-dark(#f6f7f9, #14171c); color: light-dark(#171a1f, #eceff3); }
  main { width: 100%; max-width: 24rem; }
  h1 { font-size: 1.5rem; line-height: 1.25; margin: 0 0 .5rem; }
  p { margin: 0 0 1.25rem; color: var(--muted); }
  label { display: block; font-weight: 600; margin-bottom: .375rem; }
  input { width: 100%; font: inherit; padding: .75rem; border: 1px solid var(--line); border-radius: .5rem; background: light-dark(#fff, #1d2128); color: inherit; }
  #code { font-size: 1.5rem; letter-spacing: .15em; font-variant-numeric: tabular-nums; }
  button { width: 100%; margin-top: 1rem; padding: .75rem; font: inherit; font-weight: 600; border: 0; border-radius: .5rem; background: var(--accent); color: var(--on-accent); cursor: pointer; }
  button:disabled { opacity: .6; cursor: default; }
  button.plain { background: none; color: var(--accent); margin-top: .25rem; }
  :focus-visible { outline: 3px solid var(--accent); outline-offset: 2px; }
  [role=alert] { color: var(--bad); margin: .75rem 0 0; }
  [role=alert]:empty { display: none; }
  .note { margin: 1rem 0 0; font-size: .875rem; }
  footer { margin-top: 1.5rem; padding-top: 1rem; border-top: 1px solid var(--line); text-align: center; }
  a { color: var(--accent); }
  [hidden] { display: none; }
</style>
<main>
  <h1>Sign in to ${escapeHtml(data.service)}</h1>
  <form id="ask">
    <p>${data.app ? `To continue to <b>${escapeHtml(data.app)}</b>, get` : 'Get'} a one-time code in Telegram.</p>
    <label for="handle">Handle</label>
    <input id="handle" name="username" autocomplete="username" autocapitalize="none" spellcheck="false" required maxlength="260" placeholder="alice${escapeHtml(domain)}" value="${escapeHtml(data.hint)}"${data.hint ? ' readonly' : ' autofocus'}>
    <button>Send code</button>
  </form>
  <form id="check" hidden>
    <p>If <b id="who"></b> is linked to Telegram, its code is on the way. It works for 5 minutes, in this browser only.</p>
    <label for="code">Code</label>
    <input id="code" name="code" inputmode="numeric" autocomplete="one-time-code" required maxlength="11" placeholder="0000 0000">
    <button>Sign in</button>
    <button type="button" class="plain" id="again">Start over</button>
  </form>
  <p class="note">This browser then stays signed in for 7 days. On a shared computer, use a private window.</p>
  <p role="alert" id="error"></p>
  <footer><a id="password" href="#">Use a password instead</a></footer>
</main>
<script nonce="${nonce}">
  const data = ${json}
  const $ = (id) => document.getElementById(id)
  let challenge
  const alt = new URL(location.href)
  alt.searchParams.set('method', 'password')
  $('password').href = alt.href

  async function post(op, body) {
    const res = await fetch('${API}' + op, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ ...body, requestUri: data.requestUri }),
    })
    const out = await res.json().catch(() => ({}))
    if (!res.ok) throw Object.assign(new Error(out.error || 'Something went wrong. Try again.'), out)
    return out
  }
  function step(asking) {
    $('ask').hidden = !asking
    $('check').hidden = asking
    $('error').textContent = ''
    $('code').value = ''
    $(asking ? 'handle' : 'code').focus()
  }
  function onSubmit(form, run) {
    form.addEventListener('submit', async (e) => {
      e.preventDefault()
      const button = form.querySelector('button')
      button.disabled = true
      $('error').textContent = ''
      try {
        await run()
      } catch (err) {
        $('error').textContent = err instanceof TypeError ? 'Could not reach the server. Check your connection.' : err.message
        if (err.restart) for (const b of document.querySelectorAll('button')) b.hidden = true
      }
      button.disabled = false
    })
  }
  onSubmit($('ask'), async () => {
    const out = await post('start', { identifier: $('handle').value })
    challenge = out.challenge
    $('who').textContent = out.handle
    step(false)
  })
  onSubmit($('check'), async () => {
    await post('verify', { challenge, code: $('code').value })
    // The browser now has a session, so the same address shows the PDS's page.
    location.reload()
  })
  $('again').addEventListener('click', () => step(true))
</script>
`)
}
