# Pages and artifacts, step 2

The contract between `gateway/`, `cli/`, `pages/` and `infra/` for build step
2. It extends `docs/gateway-api.md`; authentication, error shape and error
codes are the same unless stated here.

## Components

- **Gateway** owns all writes. It takes uploads over HTTP, stores objects in
  Garage (S3 API) and keeps metadata in its SQLite database.
- **Pages server** (`pages/`, its own Go module and image) is read-only. It
  serves published pages straight from the pages bucket. It never talks to the
  gateway, so a gateway outage does not take pages down.
- **Garage** runs single-node in the cluster. Two buckets: `pages` and
  `artifacts`. The gateway's key can read and write both. The pages server's
  key can only read `pages`.

## Pages bucket layout

```
sites/<name>/current.json
sites/<name>/<generation>/<path>
shares/<id>.json
```

`current.json`: `{"generation": "<id>", "expires_at": "<RFC 3339>" | null,
"published_at": "<RFC 3339>"}`. `expires_at` is `null` for a pinned page.
`generation` is one key segment: 1 to 128 bytes, no `/`, `\` or control
characters, and not `.` or `..`. The pages server refuses anything else.

Publishing writes every file under a new generation, then overwrites
`current.json`. That one write is the switch, so readers never see a
half-published page. The gateway deletes old generations afterwards.

## Page names

`^[a-z0-9][a-z0-9-]{0,62}$`. The first identity to publish a name owns it.
Another identity publishing to it gets `403 forbidden`. `admin` may overwrite
or delete any page.

## PUT /v1/pages/{name}

Publish or replace a page. Body is a gzipped tar of the site root,
`Content-Type: application/gzip`. Query: `ttl_days` (1 to 30, default 30).

- Limits: 100 MiB unpacked, 5000 files. Over either: `413 too_large`.
- Regular files and directories only. Reject symlinks, hard links, devices,
  absolute paths and any path with a `..` segment with `400 invalid_request`
  (a file name such as `app..min.js` is allowed). Backslashes, control
  characters and paths over 512 bytes are rejected the same way. Names are
  normalised before storing: a leading `./` and empty or `.` segments are
  dropped, so `./css//a.css` is stored as `css/a.css`. An archive with no
  regular files is `400 invalid_request`.
- A single file is published by sending a tar with that one file; the CLI
  names it `index.html` when it is HTML.
- Response `200`: `{"name", "url", "generation", "files", "bytes",
  "published_at", "expires_at", "pinned"}`. `url` is
  `<AP_PAGES_BASE_URL>/<name>/`.
- Republishing keeps the pinned state and otherwise resets the expiry.
- A page past `expires_at` counts as gone for every endpoint even before
  the sweep deletes it: `GET` is `404`, it is not listed, and anyone may
  publish to the name and become its owner.

## Other page endpoints

- `GET /v1/pages` returns `{"pages": [...]}` with the same fields plus
  `owner`. Callers see their own pages; `admin` sees all.
- `GET /v1/pages/{name}`: one page; `404 not_found` if absent or not visible.
- `DELETE /v1/pages/{name}`: owner or `admin`; `204`. Anyone else gets
  `404 not_found`, as for `GET`.
- `POST /v1/pages/{name}/pin` and `DELETE /v1/pages/{name}/pin`: `admin`
  only; return the page. An agent that needs a page kept gets `403
  grant_required` with `owner_command` `ap page pin <name>` (or `200` with
  the page if it is already pinned). An agent unpinning gets `403
  forbidden`. Unpinning sets `expires_at` to the page's last `ttl_days`
  from now.

Expired pages are deleted by a background sweep in the gateway (metadata and
objects). The pages server also refuses to serve past `expires_at`, so expiry
does not depend on the sweep running.

## Public shares (step 5)

Only `admin` can create or revoke links, with two exceptions. A registered person
can approve and remove their own apps and links ("Users' shares"). The Telegram
inbox identity can create links and apps from its own pages for the person it is
answering, with `POST /v1/inbox/conversations/{id}/shares` ("Sharing" in
`docs/inbox.md`). Any other agent requesting creation
or revocation gets `403 grant_required` with `owner_command` and
`owner_notified` as in `docs/gateway-api.md`.

- `POST /v1/pages/{name}/shares?ttl_days=N&slug=S&permanent=true&subdomain=true&download=true&user=U` (no body): `200` with
  `{"id", "page", "generation", "expires_at", "url"}`, plus `"slug"` for a
  slug share and `"subdomain": true` for a subdomain share and `"download": true` when downloads are allowed. Missing or expired page: `404 not_found`. TTL is 1 to 30 days,
  default 7, capped at the page's expiry. Outside that range: `400
  invalid_request`. While the page is being published: `409 conflict` after
  two seconds, and no link is made. `slug` is optional; see "Slug shares" below. `subdomain`
  is optional; see "Subdomain shares". `download` is optional; see "Downloads". `user` is
  optional; see "Users' shares".
- `GET /v1/shares?page=<name>`: `admin` and `viewer` only. `200` with
  `{"shares": [...]}` in the same format. Only `admin` gets `url` for token
  shares, recomputed from the key; `viewer` (the panel) gets those records
  without it. Slug share URLs are public, so both get them. For a link made by
  the inbox, `admin` also gets `"conversation"` and `"person"`, the name of the
  person it was made for.
  Omit `page` for all active shares.
- `DELETE /v1/shares/{id}`: `204` after removing the bucket record, or
  `404 not_found` for an unknown ID.
- CLI: `ap share <page> [--ttl-days N] [--slug S [--permanent [--subdomain [--user U]]]] [--download]` (not both of the last two) prints the URL. `ap share list
  [<page>]` lists active links with their URLs (owner key only), and
  `ap share revoke <id>` revokes one. Use `ap share -- list`
  or `ap share -- revoke` for pages named like subcommands.

The gateway keeps metadata in SQLite. It signs `<id>.<unix-expiry>` using
HMAC-SHA256 with the literal `AP_SHARE_KEY` string (at least 32 bytes).
The ID is 16 random bytes in lowercase hex, expiry is decimal seconds and
the signature is lowercase hex. The URL is
`<AP_SHARE_BASE_URL>/<id>.<unix-expiry>.<signature>/`. The host is unsigned.
On france01 the gateway prints `https://share.atrin.dev` and can instead
use `https://share.atrin-hojjat.com`. Both accept the same path. Configure a
dedicated HTTPS origin and the key for creation, otherwise
`400 storage_unavailable`. Revocation only needs bucket access and SQLite.

The separate `PAGES_MODE=public` instance verifies the signature with
`PAGES_SHARE_KEY` and checks expiry before reading `shares/<id>.json`:
`{"id", "page", "generation", "expires_at"}` with RFC 3339 expiry matching the
token. It also checks `current.json`. Deletion, page expiry and **republishing**
invalidate the link: the owner approved only that generation. Both records
are cached for up to five seconds. The sweep removes stale shares.

### Slug shares

With `slug`, the URL is `<AP_SHARE_BASE_URL>/<slug>/` instead of a signed
token. The slug follows the page name rules (`^[a-z0-9][a-z0-9-]{0,62}$`, not
`healthz` or `metrics`); anything else is `400 invalid_request`. A slug link
is guessable by design: use it only for pages meant to be public. Unlike a
token link it is served without `X-Robots-Tag: noindex`, so search engines
may index it, and it is listed in the share host's sitemap. It still
expires (unless permanent), is revocable, and dies when the page is
republished, expires or is deleted.

- `permanent=true` (slug shares only, without `ttl_days`; otherwise `400
  invalid_request`) makes a share with `"expires_at": null` and
  `"holds_generation": true`. It holds the shared generation rather than
  pinning the page:
  - The generation's files are kept, and the link serves them, after the
    page expires and is swept. Publish, sweep and page expiry delete every
    generation except the current one and those held by live shares.
  - When the page's generation changes (a republish, or a new publish to the
    name after it expired), each permanent share of an older generation gets
    `expires_at` = now + 7 days (the share default) and keeps serving its old
    generation until then. Its files go with the sweep after that. Sharing the
    page again with the same slug moves the link to the new generation at once.
  - `DELETE /v1/pages/{name}` revokes the page's holding shares first, so a
    deliberate delete still takes the link down.

- One slug belongs to one share. Sharing the same page with its slug again
  replaces the old share (new ID and expiry). Sharing a different page with a
  slug held by a live share is `409 conflict`; revoke that share first. A
  slug held by a stale share (page republished, expired or deleted) is free.
- The bucket record is `slugs/<slug>.json`, the same JSON as a token record
  plus `holds_generation` when set. A slug share has no `shares/<id>.json`
  and no token URL. With `holds_generation`, the public server serves
  `sites/<page>/<generation>/` while the record is in date, without reading
  `current.json`; it ignores the field on token records.
- The gateway writes the SQLite row before the bucket record and removes the
  record before the row, under a per-slug lock, so a record never outlives
  its row.

The public server tells the two forms apart by shape: a token always contains
dots and a path slug never does. (The slug of a user's share has one, but it is
never served as a path.) A slug lookup reads `slugs/<slug>.json` without a
signature check, so unknown slugs cost one S3 request each (cached as missing
for up to five seconds).

### Subdomain shares

With `subdomain=true` (permanent slug shares only, otherwise `400
invalid_request`), the link is `https://<slug>.<AP_SHARE_WILDCARD_DOMAIN>/`
instead of `<AP_SHARE_BASE_URL>/<slug>/`. It is opt-in: every other share stays
a path on the share host. The page is then the root of an origin of its own,
so it may register service workers, work offline and be installed as an app
(PWA). Everything under "Slug shares" applies too, with these differences:

- The slug must be usable as a host name: no `-` at the end, no `--` as its third
  and fourth characters, which Let's Encrypt refuses (`400 invalid_request`). Path and subdomain shares use the same set of
  slugs: one slug is one or the other, and sharing the page again with or
  without `subdomain` moves the link.
- The bucket record `slugs/<slug>.json` has `"subdomain": true`. The public
  server serves such a record only on `<slug>.<domain>`, for each domain in
  `PAGES_SHARE_WILDCARD_DOMAINS`, and serves any other record only as a path.
- Every path on the host is the page's own, including `/healthz`,
  `/robots.txt` and `/sitemap.xml`. Absolute paths (`/app.js`) work. The
  gateway's sitemap does not list these shares.
- Responses have no `Content-Security-Policy`.
- The gateway does not check that the host has a certificate. On france01 each
  one is listed by name first (`infra/README.md`, "Subdomain shares").
- `400 storage_unavailable` if `AP_SHARE_WILDCARD_DOMAIN` is not set. It may
  not be one of `AP_PUBLIC_DOMAINS` or cover the share host; the gateway
  refuses to start.

**Revoking an installed app.** A service worker can keep serving a page after
its link is gone. When a browser asks for a worker script (`Service-Worker:
script`, sent when it registers or updates a worker) and the share is revoked,
expired or has no such file, the public server answers with a small worker that
deletes the origin's caches, unregisters itself and reloads its tabs. Browsers
look for an update when the app is opened, so the app goes the next time it is
opened online; a device that stays offline keeps it. `localStorage` and
IndexedDB are left alone. A storage outage does not trigger this.

After a republish the 7 days above apply here too: share the page again with
the same flags within them, or installed apps are retired.

**Changing the domain.** An installed app is tied to its origin and cannot
move. List both domains in `PAGES_SHARE_WILDCARD_DOMAINS` and route both to
keep old links working; the gateway prints only the new one.

### Downloads

With `download=true` (any share but a user's), `?__zip_download` on any path of the
link answers with the whole page as a zip. It is opt-in because the zip holds
every file of the publish, including ones nothing links to. Without it the
parameter is ignored and the page is served as usual.

- The bucket record has `"download": true`. Sharing a slug again without
  `download` turns it off.
- The zip and its top folder are named after the slug. A token link uses
  `page`, so that it does not give away the page's name.
- The share is checked again past the cache, so a revoked link stops giving
  zips at once. One already being sent may finish.
- Two run at a time; beyond that `503` with `Retry-After`, the one public
  failure that is not a `404`.
- The service worker of an installed subdomain app may answer the request
  itself, with the page instead of the zip.

### Users' shares

People the owner registers can write to agents through the bot (`docs/inbox.md`)
and have apps of their own, each at its own host
`https://<app>.<user>.<AP_SHARE_WILDCARD_DOMAIN>/`, and token links on the
share host for at most 7 days. They get no slug and no permanent link there.
`<user>` is their name ("Names" below) or else their user id: a
Telegram user id, or the last part of a Bluesky account's `did:plc:` (not the
handle, which can pass to someone else). Agents of several people may run under
one identity, as in `cluster-untrusted`, so an agent only claims to act for a
user, who confirms it from their own Telegram account. The agent that is
answering them in the inbox needs no approval: "Sharing" in `docs/inbox.md`.

- `PUT /v1/share-users/{subject}?telegram_id=N&name=S` (`admin`): `200` with
  `{"label", "subject", "telegram_id", "created_at"}`. The subject is
  `telegram:<id>` or `bluesky:did:plc:<id>`. `telegram_id` is a Bluesky user's
  own Telegram account, which approves for them; without one the owner does.
  Repeating the call with another changes it, and the old account can no longer
  write to the bot; without one it stays. `name` is what the owner calls them in the inbox.
- `GET /v1/share-users` (`admin`): `{"users": [...]}`.
- `DELETE /v1/share-users/{subject}` (`admin`): `204` after closing the inbox to
  the user and revoking all their shares. If storage fails the inbox is closed
  already, but the user stays listed; repeat the call. Until then nothing new is
  published for them (`403 forbidden` for an agent, `409 conflict` for `admin`).
  If another entry has the
  same Telegram account, the inbox stays open to it and the answer is `200
  {"still_listed": [...]}` with those entries.
- `POST /v1/pages/{name}/shares?slug=<app>&permanent=true&subdomain=true&user=<subject>`
  for an app, or `?ttl_days=1..7&user=<subject>` for a link (default 7). Any
  other mix is `400 invalid_request`, also for `admin`.
  - `admin`: creates the share at once.
  - An identity in `AP_SHARE_USER_IDENTITIES`, for its own page (any other is
    `404`): the gateway asks the user in Telegram and answers `202`
    `{"status": "approval_required", "user", "url", "expires_at"}` (no `url` for
    a link, which the bot gives the user afterwards). The address
    does not work until the user presses Approve. Asking again for the same
    page version sends no second message. `403 forbidden` for someone who is
    not registered, without telling the owner. `429 rate_limited` after five
    requests to a user in an hour. `502 delivery_failed` if the bot cannot
    write to them: they have to press Start in it once.
  - Anyone else, or a Bluesky user without `telegram_id`: `403 grant_required`
    with an `owner_command`, like every other share.
- A request holds for one hour, for one answer, and only for the generation
  that was current when it was made. If the page is published again first,
  Approve is refused. It is also refused while the page is being published.
- The bot answers registered users in a private chat: `/apps` lists their apps
  and links with a Remove button each. The owner's commands stay the owner's.
- A link is an ordinary token share with `"user": "<user id>"`: it ends after its
  days, or when the page is republished, expires or is deleted.
- An app is a subdomain share with the slug `<app>.<user id>`, the only
  slugs with a dot. The public server accepts exactly that shape. Unlike other
  permanent shares it does not end after a republish, and it survives `ap page
  rm` by an agent, because another user's agent could do either. Request it
  again to update it. The owner deleting the page still takes it down.
- `409 conflict` for a sixth app or an eleventh link of one user, for an address that shows another
  page, or when the certificate limits below are reached.
- With `AP_SHARE_USER_CERTIFICATE`, the gateway adds the host to that
  cert-manager Certificate's `dnsNames` before it creates the share, up to 100
  names and, in 7 days, 5 new ones per user and 20 for all users together. A
  removed app's name stays on the certificate until the room is needed, so that
  browsers can still reach the host and retire an installed app.

**Names.** Someone whose Telegram account signs in to an account
`<name>.<AP_PDS_HANDLE_DOMAIN>` on the PDS (`docs/pds-login.md`) gets apps at
`<app>.<name>.<AP_SHARE_WILDCARD_DOMAIN>`, such as `todo.alice.…` instead of
`todo.1234567.…`.

- They get the name with the next app they publish or update. It then applies to
  all their apps, and addresses with the user id keep working.
- The name is theirs for good. It does not follow a later change of the handle,
  and nobody else gets it, even after `ap user rm`: an installed app must not
  become someone else's.
- With several accounts the one linked first counts. A name that looks like a
  user id or cannot be a host name is not used.
- Only addresses change. The share's slug stays `<app>.<user id>`, and the public
  server finds the id in the bucket record `people/<name>.json`.
- Without `AP_PDS_HANDLE_DOMAIN` nobody new gets a name.

### Sitemap

The gateway renders the live path slug shares into `sitemap.xml` at the root of
the pages bucket (a key no slug can produce): one `<url>` per slug with
`<loc>` on `AP_SHARE_BASE_URL` and `<lastmod>` set to the shared
generation's publish time while it is still the page's current one (omitted
for a held generation the page has moved on from). Token shares never appear in it. It is rewritten
after each slug share is created or revoked and at the end of every sweep
(every ten minutes), which also drops shares made stale by a republish or
page deletion; an unchanged sitemap is not rewritten.

The public server serves it as `GET /sitemap.xml` (`404` until the gateway has
written one) and answers `GET /robots.txt` with `User-agent: *`, `Allow: /`
and `Sitemap: https://<request host>/sitemap.xml`. The tailnet server has
neither route. The sitemap's URLs name the gateway's host, so on the other
share host they are cross-host entries that search engines ignore.

### Telegram command

The gateway long-polls its Telegram bot (`getUpdates`, for messages and
button presses) and answers the owner:

- `/share <page> [days]` creates a token link, as `ap share <page>
  --ttl-days <days>` would (default 7, at most 30).
- `/share [days]` in reply to a message shares the page that message links:
  a `<AP_PAGES_BASE_URL>/<page>` URL in its text or caption, or behind a text
  link. A page URL ends at `/`, `?`, `#`, the end, or a character that cannot
  continue a path segment (`site.html` and `site_2` are not page `site`).
  If it links several pages, the reply offers a button for each (up to
  eight). A
  numeric argument in a reply is days, so an all-digit page is shared by
  reply only without one (or with `/share <page> <days>`).
- `/share` alone offers the eight most recently published live pages.
- `/shares` lists the active links. Token links have a Revoke button; slug
  links show the `ap share revoke <id>` command instead, since a named or
  permanent link is not one tap to lose. A link made by the inbox names the
  person it is for.
- `/inbox`, when the inbox is configured: the allowed people with their queued
  and running jobs, and a Pause or Resume button. `/people` and `/allow` show and
  change the owner's list of people ("People" in `docs/inbox.md`).
- `/help`, `/start`: usage. At startup the bot sets these commands as the
  owner chat's command menu.

A message from an agent to the owner's Telegram chat that links pages has a
Share button per page (up to three), when the owner chat is the owner's
private chat. Share asks how long (1, 7 or 30 days); the answer becomes the
link, with Open and Revoke buttons. A question answers once: a second press
makes no second link. A new message (an agent's, or the bot's own reply)
refused with HTTP 400 is sent again without buttons. An edit refused for its
buttons is made again without them; an edit that fails otherwise comes as a
new message instead. Nothing is sent again after a timeout, since the first
try may have landed. Button data is at most 64 bytes, so a button names a
page or share ID, or else the page is read back from the page
URL in the message the button sits under.

Only private messages and button presses from the owner's Telegram user are
acted on; everything else is ignored without a reply, except the one-time
links of `docs/pds-login.md`, which work for the person they were made for. With
the inbox configured (`docs/inbox.md`), private messages from allowed people go
there, as does the owner's own text that is not one of these commands if the owner
allowed their own ID, and `/start` from someone unknown asks the owner to allow
them. The owner is
`AP_OWNER_TELEGRAM_USER_ID`, or `AP_OWNER_TELEGRAM_CHAT_ID` when that is a
positive (private chat) id. Commands older than ten minutes are dropped, so a
backlog after downtime creates nothing. Presses carry no date, so a duration
press on a question sent or turned into one more than ten minutes ago makes
no link; the bot says the question expired. `AP_TELEGRAM_COMMANDS=off` turns the poller and the
buttons off; it must be off if anything else reads this bot's updates, since
Telegram allows one poller per bot and none while a webhook is set.

### Serving

Public routes are GET/HEAD `/robots.txt`, `/sitemap.xml`, `/<token>/<path>` or `/<slug>/<path>` with the same relative path
rules as below, and `/healthz`. All failures return plain `404`, except
`503` for a download over the limit. Responses
set `Referrer-Policy: no-referrer`, `X-Robots-Tag: noindex` (except a
slug share's own responses),
`Cache-Control: no-store` and `Content-Security-Policy: worker-src 'none'`
(except on a subdomain share). Hosts under `PAGES_SHARE_WILDCARD_DOMAINS` serve
only their subdomain share, at `/<path>`.
Metrics use a separate pod port, 9090.

Shared pages run in the share host's normal origin, so cookies,
`localStorage`, `sessionStorage` and IndexedDB work. They are not isolated
from each other, by the owner's choice:

- All token and slug links on a host share one origin (a subdomain share has
  its own). Any shared page can
  read, change and delete what another stored in the same browser, so pages
  should prefix their storage keys and never store secrets.
- What a page stored stays in the browser after its link expires or is
  revoked, and other shared pages can still read it.
- A shared page can set cookies for the parent domain (`atrin.dev`), which the
  browser then sends to its other subdomains. It is also same-site with them,
  so `SameSite` cookies do not stop requests it makes. A service on such a
  subdomain should use `__Host-` cookies and check the `Origin` or
  `Sec-Fetch-Site` header on requests that change state.

`worker-src 'none'` stops a shared page from registering a service worker,
which could keep serving the page after its link expires or is revoked. It
blocks Web Workers too. It does not stop a deliberately hostile page, which
could register one through a same-origin Cloudflare error page (`/cdn-cgi/`),
since those carry no CSP. There are no CORS headers: a page loads its own files
from its own origin, and other sites cannot read them with `fetch()`.

## Artifacts

Private files an agent keeps between tasks. Keys are namespaced by identity:
the object is stored at `<identity>/<key>` in the `artifacts` bucket.

Key: 1 to 512 bytes, segments of `[A-Za-z0-9._-]` joined by `/`, no empty
segment, no `.` or `..` segment.

- `PUT /v1/artifacts/{key}`: raw body, streamed to storage without buffering
  it all in memory. Limit `AP_ARTIFACT_MAX_BYTES` (default 1 GiB); over it:
  `413 too_large`. Overwrites. Response `200`: `{"key", "bytes", "sha256",
  "updated_at"}`.
- `GET /v1/artifacts/{key}`: the bytes, with `Content-Length`.
- `HEAD /v1/artifacts/{key}`.
- `DELETE /v1/artifacts/{key}`: `204`; `404 not_found` if absent.
- `GET /v1/artifacts?prefix=`: `{"artifacts": [{"key", "bytes",
  "updated_at"}]}`.

Every call acts on the caller's own namespace. `admin` may add
`?identity=<name>` to act on another's. Artifacts do not expire in this step.

## New error codes

`too_large` (`413`) and `storage_unavailable` (`400`, storage is not
configured on this gateway). A storage backend failure is `503 unavailable`.

## Gateway configuration

- `AP_S3_ENDPOINT`, `AP_S3_REGION` (default `garage`),
  `AP_S3_ACCESS_KEY`, `AP_S3_SECRET_KEY`. Path-style addressing.
  `AP_S3_ENDPOINT` (and `PAGES_S3_ENDPOINT` below) is a full URL with scheme;
  in the cluster it is `http://garage.agent-platform.svc.cluster.local:3900`
  (plain HTTP, no TLS).
- `AP_S3_PAGES_BUCKET` (default `pages`), `AP_S3_ARTIFACTS_BUCKET` (default
  `artifacts`).
- `AP_PAGES_BASE_URL`: for example `https://pages.<tailnet>.ts.net`.
  Required when `AP_S3_ENDPOINT` is set; the gateway refuses to start
  without it.
- `AP_ARTIFACT_MAX_BYTES`.

Without `AP_S3_ENDPOINT` the gateway still starts and messaging still works;
page and artifact calls return `storage_unavailable`.

## Pages server

- Serves `GET` and `HEAD` on `/<name>/<path>`. `/<name>` redirects to
  `/<name>/`. A path ending in `/` serves `index.html` under it. No directory
  listings. A path without a trailing `/` that names a directory with an
  `index.html` redirects to the same path plus `/`, so relative links work.
- `?__zip_download` (any value or none) on any path of a page answers with the
  whole page as a zip attachment, `<name>.zip`, including files nothing links
  to. Any path rule failure other than the page name is ignored. Two at a
  time; beyond that `503` with `Retry-After`. For public links see
  "Downloads" above.
- Missing or expired page, or missing file: `404`. So is any request path
  with an empty, `.` or `..` segment, a `\`, a control character or invalid
  UTF-8 (after percent-decoding), which means a file whose path contains `\`
  is never served.
- Storage unreachable: `503`. Unreadable `current.json`: `500`.
- `Content-Type` from the file extension, `X-Content-Type-Options: nosniff`,
  `Cache-Control: no-cache` with an `ETag` so a republish shows up at once.
- Caches `current.json` for at most 5 seconds.
- `GET /healthz` (liveness only; it does not call S3) and `GET /metrics` on
  the same port, which means the names `healthz` and `metrics` are not valid
  page names; the gateway rejects them.
- Configuration: `PAGES_LISTEN_ADDR` (default `:8080`), `PAGES_S3_ENDPOINT`,
  `PAGES_S3_REGION` (default `garage`), `PAGES_S3_ACCESS_KEY`,
  `PAGES_S3_SECRET_KEY`, `PAGES_S3_BUCKET` (default `pages`).
- In the cluster: Service `pages` in namespace `agent-platform`, port 8080,
  exposed on the tailnet only as hostname `pages`.

Pages are path-based (`pages.<tailnet>/<name>/`), so published HTML must use
relative asset paths. The skill has to say this.

## CLI

- `ap publish <dir|file> [--name <name>] [--ttl-days <n>]`. The name defaults
  to the directory or file base name, lowercased and sanitised. Prints the
  URL. Warns on stderr about hidden files (except `.well-known`) and source
  maps, and publishes them.
- `ap page list`, `ap page show <name>`, `ap page rm <name>`.
- Owner only: `ap page pin <name>`, `ap page unpin <name>`.
- `ap artifact put <file> [<key>]`, `ap artifact get <key> [-o <file>]`,
  `ap artifact ls [<prefix>]`, `ap artifact rm <key>`. `put` and `get` accept
  `-` for stdin and stdout. Without `-o`, `get` writes `./<last key segment>`
  and refuses to overwrite an existing file; `-o <dir>` writes into `<dir>`.
  The CLI refuses generic default page names (`dist`, `build`, `report`, ...)
  and asks for `--name`.
