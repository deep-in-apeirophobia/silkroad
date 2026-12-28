# panel

The owner's read-only web panel: services, pages, identities and grants,
recent messages, the agent environments, platform pods and node totals, on
one server-rendered page with a detail page and log tail per service. One
static Go binary, no JavaScript, no database, no Kubernetes API access. It
only ever sends `GET` to its sources. The contract is the "Panel" section of
[`../docs/panel-observability.md`](../docs/panel-observability.md).

## Two listeners

| Listener | Default | Who | Login |
|---|---|---|---|
| tailnet | `:8080` | `https://panel.<tailnet>.ts.net` through the Tailscale operator | none: being on the tailnet is the authentication |
| public | `:8081` | a public hostname, later | Bluesky (AT Protocol OAuth), one DID |

Both serve the same pages. The tailnet listener also serves `/healthz`
(liveness only, calls nothing) and `/metrics`. It accepts only `GET` and
`HEAD`, and only for Host names that are its own (`panel.<PANEL_TAILNET_DOMAIN>`,
`panel`, `panel.agent-platform[.svc[.cluster.local]]`, `localhost`, IP
literals) so a DNS-rebinding page in the owner's browser cannot read it.

The public listener checks the Host against `PANEL_PUBLIC_URL` first. Then
exactly four paths, compared as exact strings with no cleaning or prefix
matching, work without a session: `/login`, `/oauth/callback`,
`/oauth-client-metadata.json` and `/static/panel.css`. Every other request
must carry a valid session cookie before it is routed at all; without one a
`GET` is redirected to `/login` (a fixed path) and anything else is `403`.
`/metrics` and `/healthz` are not served there.

## Login

AT Protocol OAuth with
[`github.com/bluesky-social/indigo/atproto/auth/oauth`](https://pkg.go.dev/github.com/bluesky-social/indigo/atproto/auth/oauth)
(pseudo-version `v0.0.0-20261204211442-b198a45c3726`), Bluesky's own Go
SDK, as a public web client:

1. `GET /login` shows a button; the form carries a CSRF token bound to a
   random cookie. `POST /login` also passes Go's
   `http.CrossOriginProtection` (Sec-Fetch-Site / Origin) and a rate limit
   (bursts of 6, then one per 10 s, shared with the callback).
2. The panel never asks for a handle. It resolves **`PANEL_ALLOWED_DID`**
   (did:plc through plc.directory, or did:web) to its DID document, takes the
   PDS from it, the authorization server from the PDS's
   `/.well-known/oauth-protected-resource`, and that server's metadata from
   `/.well-known/oauth-authorization-server`, which indigo validates (issuer
   equals the origin, PAR required, `S256`, `ES256` DPoP, `iss` in the
   response, client metadata documents supported, ...).
3. Pushed authorization request with PKCE `S256`, a fresh ES256 DPoP key
   (nonce retry included), scope `atproto` only, `login_hint` = the DID. The
   browser goes to the server's authorization endpoint with only `client_id`
   and `request_uri`; the OAuth `state` is bound to the browser with a
   signed, 10-minute cookie.
4. `GET /oauth/callback`: the state must match the browser's binding and is
   usable once (pending logins: in memory, 10 minutes, at most 32); `iss`
   must equal the issuer the flow started with; the code is exchanged with
   the PKCE verifier and the same DPoP key; the token's `sub` must equal the
   DID the flow started with (indigo). The panel then additionally requires:
   `sub` is `PANEL_ALLOWED_DID`; the granted scope includes `atproto`; and a
   fresh resolution of the DID document names a PDS whose protected-resource
   metadata names this same authorization server. So the server that
   vouched for the DID is the one the DID delegates to now, checked in both
   directions, and neither a handle nor a claim inside a token is trusted.
5. The OAuth access and refresh tokens are revoked in the background and
   never stored; the panel needs only the identity. It sets its own session
   cookie and redirects to `/`.

Session cookie: `__Host-panel_session`, `Secure`, `HttpOnly`,
`SameSite=Lax`, `Path=/`, 12 hours, HMAC-SHA256. The MAC key is derived from
`PANEL_SESSION_KEY` and `PANEL_ALLOWED_DID`, and the DID inside is compared
on every request, so changing the allowed DID (or rotating the key) ends
every session. Logout is a `POST` with a per-session CSRF token; the logged
out session ID is remembered in memory until it would have expired. After a
restart a stolen, logged-out cookie would work again until its 12 hours are
up; rotate `PANEL_SESSION_KEY` to end every session for certain.

Outbound requests of the login flow go through indigo's SSRF-hardened
transport (no private, loopback or link-local addresses), with a 10 s
timeout and a 1 MiB cap per response. Nothing secret is logged or put in a
URL: request logs carry the path only, never the query.

Specifications followed (read 2026-12-08): the AT Protocol OAuth profile at
<https://atproto.com/specs/oauth> (no version marker on the page; it notes
that as of October 2026 the client metadata document is still the IETF draft
`draft-ietf-oauth-client-id-metadata-document`), with OAuth 2.1
(`draft-ietf-oauth-v2-1`), PKCE (RFC 7636), PAR (RFC 9126), DPoP (RFC 9449),
authorization server metadata (RFC 8414) and protected resource metadata
(RFC 9728).

### Testing the real login (not done by the author)

The tests run the whole flow against an in-process fake of PLC, the PDS and
the authorization server (`internal/oauthtest`, which verifies DPoP
signatures, PKCE, nonces and one-time codes). A login with a real Bluesky
account has **not** been tried. Two ways to try it:

**Without a public hostname**, using the atproto loopback client (the
authorization server derives the client metadata from the `client_id`):

```sh
cd panel && CGO_ENABLED=0 go build -o /tmp/panel ./cmd/panel
PANEL_TAILNET_ADDR=127.0.0.1:8080 \
PANEL_PUBLIC_ADDR=127.0.0.1:8081 PANEL_PUBLIC_URL=http://127.0.0.1:8081 \
PANEL_ALLOWED_DID=did:plc:<yours> \
PANEL_SESSION_KEY="$(openssl rand -base64 48)" \
PANEL_GATEWAY_URL=http://127.0.0.1:9 /tmp/panel
```

Open `http://127.0.0.1:8081/` (exactly that host), sign in at bsky.social,
and you should land on the panel with every section "unavailable" (no
sources). Then repeat with `PANEL_ALLOWED_DID` set to someone else's DID:
the authorization server should offer only that account (login hint), and
signing in with yours must fail. Loopback mode uses cookies without
`Secure` and without the `__Host-` prefix, because the page is plain HTTP.

**With the public hostname**, once public exposure exists: route the
hostname to port 8081 (`PANEL_PUBLIC_URL=https://<host>`), check that
`https://<host>/oauth-client-metadata.json` is reachable from the internet
with status 200 and `application/json` (no redirect, no Cloudflare
challenge), then sign in, sign out, and sign in with a second account to
see it refused.

## Untrusted text

Everything shown that came from an agent, a service or a store (names,
owners, messages, statuses, error messages, log lines, metric label values)
passes through one cleaning function before html/template escapes it:
control, bidi and other format characters become visible `‹U+XXXX›` markers,
ANSI colour codes are stripped from logs, runs of combining marks are
capped, and every field has a length limit. Links are rendered only to
`https://svc.<PANEL_TAILNET_DOMAIN>/...`,
`https://pages.<PANEL_TAILNET_DOMAIN>/...` and slug share URLs on
`PANEL_SHARE_HOSTS` or under `PANEL_SHARE_WILDCARD_DOMAINS`; any other URL is shown as text.
Service names are used in a path or a LogsQL query only if they match
`^[a-z][a-z0-9-]{0,39}$`.

Every response carries `Content-Security-Policy: default-src 'none';
style-src 'self'; form-action ...; frame-ancestors 'none'; base-uri 'none'`
(no script source at all), `X-Content-Type-Options: nosniff`,
`X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`,
`Cross-Origin-Opener-Policy`/`-Resource-Policy: same-origin`,
`Cache-Control: no-store`, and HSTS on the public listener. The login page
allows `form-action 'self' https:` because the `POST /login` response
redirects to the authorization server and browsers apply `form-action` to
that redirect.

## Degrading per source

Each section is built from its own calls, run concurrently with a 4 s
timeout each. A failing gateway, metrics store or logs store (down, slow,
erroring, missing endpoint, bad JSON, response over 4 MiB) marks only the
sections that need it as "unavailable: <reason>"; the rest render. Services
still list without metrics. The log tail falls back from the logs store to
the gateway's `GET /v1/services/{name}/logs`.

## Run locally

```sh
cd panel
PANEL_PUBLIC_ADDR= \
PANEL_GATEWAY_URL=http://127.0.0.1:8080 PANEL_GATEWAY_TOKEN_FILE=./viewer-key \
PANEL_METRICS_URL=http://127.0.0.1:8428 PANEL_LOGS_URL=http://127.0.0.1:9428 \
PANEL_TAILNET_ADDR=127.0.0.1:8090 go run ./cmd/panel
```

`viewer-key` holds an `ap_` API key of a `viewer` identity (or any
token the gateway accepts). Tests: `go test ./...`; every source and the
OAuth servers are in-process fakes.

## Environment

| Variable | Default | Meaning |
|---|---|---|
| `PANEL_TAILNET_ADDR` | `:8080` | tailnet listener |
| `PANEL_PUBLIC_ADDR` | `:8081` | public listener; set to an empty value to disable it |
| `PANEL_PUBLIC_URL` | none | public origin, `https://host` without port or path (required with the public listener) |
| `PANEL_ALLOWED_DID` | none | the one DID allowed to log in (required with the public listener) |
| `PANEL_SESSION_KEY` | none | at least 32 bytes (required with the public listener) |
| `PANEL_TAILNET_DOMAIN` | none | e.g. `tail1234.ts.net`: link targets and the accepted tailnet Host |
| `PANEL_SHARE_WILDCARD_DOMAINS` | none | comma-separated parents of subdomain shares; `https://<slug>.<domain>/` is rendered as a link |
| `PANEL_SHARE_HOSTS` | none | comma-separated public share hosts whose slug URLs are rendered as links |
| `PANEL_GATEWAY_URL` | `http://gateway.agent-platform.svc.cluster.local:8080` | gateway |
| `PANEL_GATEWAY_TOKEN_FILE` | `/var/run/secrets/agent-platform/token` | bearer token, re-read on every call |
| `PANEL_METRICS_URL` | `http://victoria-metrics.observability.svc.cluster.local:8428` | VictoriaMetrics |
| `PANEL_LOGS_URL` | `http://victoria-logs.observability.svc.cluster.local:9428` | VictoriaLogs |

Startup fails if the public listener is enabled without its three settings,
if `PANEL_PUBLIC_URL` is not an https origin without port, or if the DID is
not a `did:plc`/`did:web`. Startup makes no network calls.

## In the cluster

`infra/apps/panel`: Deployment, Service (port 8080 only), ServiceAccount
`panel` with the projected gateway token (no Kubernetes API token),
tailnet Ingress `panel`, and a NetworkPolicy that lets only the tailnet
proxy and `observability` reach 8080 and only Traefik reach 8081. The
gateway must list `sa:agent-platform:panel` in `AP_VIEWER_IDENTITIES`.

Memory: idle RSS about 16 MB; about 30 MB at the peak of 250 overview loads,
20 at a time. Limit 64 MiB with `GOMEMLIMIT=48MiB`. An overview costs 14
upstream calls (5 gateway, 9 metrics); about 7 ms against local fakes.

## Metrics

| Metric | Labels | Meaning |
|---|---|---|
| `ap_panel_http_requests_total` | `listener`, `route`, `code` | requests |
| `ap_panel_source_errors_total` | `source` (`gateway`, `metrics`, `logs`) | failed source calls |
| `ap_panel_logins_total` | `result` (`ok`, `wrong_account`, `failed`, `csrf`, `unbound`, `rate_limited`) | login attempts |
| `ap_panel_go_memory_bytes`, `ap_panel_go_heap_objects_bytes`, `ap_panel_go_goroutines` | | Go runtime |

## Layout

```
cmd/panel           main, env config, the two listeners
internal/web        routing per listener, pages, templates, cleaning, view models
internal/auth       OAuth login for one DID (indigo), signed cookies, CSRF
internal/source     gateway, VictoriaMetrics and VictoriaLogs clients
internal/oauthtest  fake PLC, PDS and authorization server for tests
internal/metrics    minimal Prometheus registry (copy of the pages server's)
```

The binary is about 13 MB, most of it indigo's dependencies
(prometheus client, protobuf, secp256k1), pulled in by its identity package.
