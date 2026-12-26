# Public sharing

[Home](../Home.md) › Systems › Public sharing

Pages live on the tailnet. To show one to someone outside it, the **owner**
creates a share link. The link serves exactly the generation the owner
approved, from a separate server, on a separate public hostname.

Contract: [pages-api, "Public shares"](../pages-api.md#public-shares-step-5).

## Two kinds of link

| | Token link | Slug link |
|---|---|---|
| URL | `https://share.<domain>/<id>.<expiry>.<hmac>/` | `https://share.<domain>/<slug>/` |
| Guessable | no (HMAC-SHA256 with `AP_SHARE_KEY`) | yes, by design |
| Search engines | `X-Robots-Tag: noindex` | indexable, listed in `sitemap.xml` |
| Expiry | 1 to 30 days, default 7, capped at the page's expiry | the same, or `--permanent` |
| Who sees the URL afterwards | `admin` only (recomputed from the key) | `admin` and `viewer` (the panel) |
| Bucket record | `shares/<id>.json` | `slugs/<slug>.json` |

The public server tells them apart by shape: a token always contains dots,
and a slug never does.

## Creating a link

```mermaid
sequenceDiagram
    autonumber
    actor o as Owner
    participant a as Agent
    participant gw as gateway
    participant s3 as bucket pages

    a->>gw: POST /v1/pages/report/shares
    gw-->>a: 403 grant_required, owner_command "ap share report"
    gw->>o: notice with the command
    alt from a terminal
        o->>gw: ap share report --ttl-days 7 (admin key)
    else from Telegram
        o->>gw: /share report 7, or Share button (owner's private chat)
    end
    gw->>gw: SQLite row first
    gw->>s3: shares/id.json {page, generation, expires_at}
    gw-->>o: https://share.domain/id.expiry.sig/
```

## Serving a link

```mermaid
flowchart TD
    req["GET /token-or-slug/path"] --> shape{"contains a dot?"}
    shape -- "yes: token" --> sig{"HMAC valid,<br/>not expired?"}
    sig -- no --> nf["404"]
    sig -- yes --> rec1["read shares/id.json"]
    shape -- "no: slug" --> rec2["read slugs/slug.json"]
    rec1 --> match{"record matches token,<br/>in date?"}
    rec2 --> held{"holds_generation?"}
    held -- yes --> serve
    held -- no --> match
    match -- no --> nf
    match -- yes --> cur{"current.json generation<br/>== shared generation?"}
    cur -- "no: republished,<br/>expired or deleted" --> nf
    cur -- yes --> serve["serve sites/page/generation/path<br/>no service workers, no-store, no-referrer"]
```

**Republishing invalidates a link.** The owner approved one generation, not
the page name. Deleting the page, the page expiring, or revoking the share
does the same. Records are cached for at most five seconds.

### Permanent slug shares

`ap share <page> --slug <slug> --permanent` makes a link that never expires
and **holds** its generation:

- The generation's files are kept, and served, even after the page expires.
- When the page moves to a new generation, the permanent share gets seven
  more days on the old one, then its files go with the sweep.
- Sharing again with the same slug moves the link to the new generation at
  once.
- `ap page rm` revokes holding shares first, so a deliberate delete still
  takes the link down.

## One shared origin

Every response carries:

```
Content-Security-Policy: worker-src 'none'
Referrer-Policy: no-referrer
Cache-Control: no-store
```

A shared page runs in the share host's normal origin, so cookies,
`localStorage`, `sessionStorage` and IndexedDB work. **Shared pages are not
isolated from each other**, by the owner's choice:

- Any shared page can read, change and delete what another stored in the same
  browser, even after that page's link has expired or been revoked. Prefix
  storage keys with the page name, and never store secrets.
- A shared page can set cookies for the parent domain and is same-site with
  its other subdomains. A [public service](Services.md#public-services) there
  should use `__Host-` cookies and check `Origin` or `Sec-Fetch-Site` on
  requests that change state.

`worker-src 'none'` stops a page from registering a service worker, which
could keep serving it after its link ends. It blocks Web Workers too. It does
not stop a deliberately hostile page: see the contract.

## Path to the public server

```mermaid
flowchart LR
    v(["Visitor"]) --> cf["Cloudflare<br/>proxied share record,<br/>Full strict TLS"]
    cf -- "origin-pull client cert" --> tr["Traefik websecure :443<br/>TLSOption requires Cloudflare's cert,<br/>30 rps per CF-Connecting-IP, burst 60,<br/>no access log"]
    tr --> pp["pages-public :8081<br/>PAGES_MODE=public"]
    pp --> s3[("bucket pages")]
    vm["VictoriaMetrics"] -- ":9090 metrics" --> pp
```

A direct connection to the node's IP with a `share` SNI fails the TLS
handshake. The certificate comes from cert-manager. The public routes are
only `/<token or slug>/...`, `/robots.txt`, `/sitemap.xml` and `/healthz`.
Every failure is a plain `404`.

## Managing links

```sh
ap share report                        # token link, 7 days
ap share report --ttl-days 30
ap share report --slug q3 --permanent  # https://share.<domain>/q3/
ap share list [report]
ap share revoke <id>
```

The panel lists active links. It shows slug URLs, but never token URLs.
