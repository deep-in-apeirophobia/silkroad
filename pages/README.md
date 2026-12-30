# pages

The agent-platform pages server: serves pages that agents published with
`ap publish`, read-only, straight from the `pages` bucket in Garage. It never
talks to the gateway, so a gateway outage does not take pages down. The
bucket layout and serving rules are specified in
[`../docs/pages-api.md`](../docs/pages-api.md) ("Pages bucket layout" and
"Pages server").

## Run locally

Against any S3 endpoint holding a bucket in the layout from the contract:

```sh
cd pages
export PAGES_S3_ENDPOINT=http://127.0.0.1:3900
export PAGES_S3_ACCESS_KEY=GK...  PAGES_S3_SECRET_KEY=...
go run ./cmd/pages
curl -i localhost:8080/<name>/
```

Tests: `go test ./...`. They use an in-memory bucket and in-process HTTP
fakes of S3, never a real endpoint or credentials.

## Environment

| Variable | Default | Meaning |
|---|---|---|
| `PAGES_LISTEN_ADDR` | `:8080` | HTTP listen address |
| `PAGES_MODE` | `tailnet` | `public` accepts signed links only, plus `/healthz` |
| `PAGES_PUBLIC_LISTEN_ADDR` | `:8081` | public mode HTTP address instead of `PAGES_LISTEN_ADDR` |
| `PAGES_SHARE_KEY` | required in public mode | same value as gateway `AP_SHARE_KEY`, at least 32 bytes |
| `PAGES_SHARE_WILDCARD_DOMAINS` | none | comma-separated parents of subdomain shares, served at `<slug>.<domain>`; include the gateway's `AP_SHARE_WILDCARD_DOMAIN` |
| `PAGES_S3_ENDPOINT` | none (required) | S3 base URL, e.g. `http://garage.garage.svc:3900`; path-style addressing |
| `PAGES_S3_REGION` | `garage` | SigV4 region |
| `PAGES_S3_ACCESS_KEY` | none (required) | key with read access to the bucket; it needs nothing else |
| `PAGES_S3_SECRET_KEY` | none (required) | its secret |
| `PAGES_S3_BUCKET` | `pages` | bucket name |

Startup fails if a required variable is missing or the endpoint is not an
http(s) URL. It does not contact S3 at startup.

## Public mode

Run a separate instance with `PAGES_MODE=public`. Only Traefik reaches the
public listener. It selects the host, so the same signed path works on either
hostname. Scrape `/metrics` directly on pod port 9090. A token request must
pass the signature and expiry checks before the server looks up a share in
Garage; a slug (`/<slug>/`, page-name shaped) is looked up directly in
`slugs/<slug>.json`, and its responses drop `X-Robots-Tag: noindex`. A slug
record with `holds_generation` (a permanent share) serves its generation
without consulting `current.json`.
A record with `subdomain` is served only at the root of `<slug>.<domain>` for a
domain in `PAGES_SHARE_WILDCARD_DOMAINS`, without the CSP below, so it can be an
installable app ([subdomain shares](../docs/pages-api.md#subdomain-shares)).
`/sitemap.xml` serves the gateway's `sitemap.xml` from the bucket and
`/robots.txt` points crawlers at it.
The share and `current.json` must agree on the generation. The server caches
each record for up to five seconds, omits request paths from access logs,
sets `Cache-Control: no-store`, blocks service workers and Web Workers (CSP
`worker-src 'none'`) and returns plain `404` for all errors. Pages run in the
host's normal origin, so browser storage works and is shared between all
share links on that host. See
[the share contract](../docs/pages-api.md#public-shares-step-5).

## Tailnet serving

- `GET` and `HEAD` on `/<name>/<path>`. `/<name>` and `/<name>/<dir>` (when
  `<dir>/index.html` exists) redirect with `301` to the same path plus `/`; a
  trailing `/` serves `index.html`. No directory listings.
- `current.json` is cached per name for 5 seconds, including "no such
  page". Concurrent lookups for one name share a single S3 request. The cache
  holds at most 4096 names; stale entries are swept when it fills.
- `?__zip_download` on any path of a page downloads the whole page as
  `<name>.zip`, with the files in a folder `<name>/`. It is built while it is
  sent, never held in memory or on disk. If a file cannot be read the
  connection is cut, so a zip that downloads completely has every file. At
  most 4 downloads run at once (2 in public mode); more get `503`. Public
  mode ignores the parameter unless the share record has `download`.
- Expiry is checked on every request against the cached `expires_at`, so a
  page stops being served at its expiry even if the gateway's sweep has not
  run.
- If a file is missing and `current.json` came from the cache, the server
  re-reads `current.json` once before answering `404`. The gateway deletes
  old generations right after a republish, so without this a page could 404
  for up to 5 seconds after being republished.
- Responses carry `Content-Type` from a fixed extension table (not the host's
  `/etc/mime.types`), `X-Content-Type-Options: nosniff`, `Cache-Control:
  no-cache`, `ETag` (S3's, which is a content hash) and `Last-Modified`. A
  client's `If-None-Match` is forwarded to S3, so revalidation of an
  unchanged file is a bodyless `304` from Garage, and checked again locally.
- Bodies are streamed from S3 with `io.Copy`; nothing buffers a whole file.
- Errors: `404` for anything missing, expired or not a valid path; `503` if
  S3 is unreachable or erroring; `500` if `current.json` is unreadable.
  Error bodies are plain text.

### Path rules

The request path is attacker-influenced, since published HTML can link
anywhere. The server does not use `http.ServeMux` for page paths, so nothing
depends on the mux's cleaning. After percent-decoding:

- the first segment must be a valid page name (`^[a-z0-9][a-z0-9-]{0,62}$`,
  not `healthz` or `metrics`);
- every later segment must be non-empty and not `.` or `..`;
- no `\`, control characters or invalid UTF-8 anywhere;
- the generation from `current.json` must pass the same segment rule.

Anything else is `404` before any S3 call for a file. The object key is then
`sites/<name>/<generation>/<path>`, and with those rules it cannot leave
that prefix even on a backend or proxy that resolves `..`. The S3 client
percent-encodes keys and never resolves dot segments itself. Tests cover
encoded and double-encoded traversal, double slashes, backslashes, NUL and
CRLF, invalid names and a malicious `generation`, both through the handler
and as raw request lines over TCP.

## S3 client

`internal/s3` is a small read-only client (GetObject, HeadObject and
ListObjectsV2 with SigV4, about 350 lines of standard library). An SDK such as aws-sdk-go-v2 or
minio-go would add several MB to the binary and a few MB of heap for three
calls; this server needs neither multipart nor writes. The signer
is tested against the GET Object example in the AWS SigV4 documentation.

## In the cluster

- The image is distroless static, runs as uid 65532 and needs no volume.
- Give it a Garage key with read on `pages` only.
- `/healthz` is liveness only and does not call S3: a Garage outage should
  show as `503` on pages, not as restarts of this pod. `/metrics` is
  Prometheus text format with metrics prefixed `ap_pages_`; scrape the pod
  directly.
- Memory: idle RSS is about 9 MB; about 37 MB was the peak while streaming
  20 files of 20 MB concurrently alongside 500 small requests. A limit of
  64 MiB with `GOMEMLIMIT=48MiB` leaves headroom.

## Metrics

| Metric | Labels | Meaning |
|---|---|---|
| `ap_pages_http_requests_total` | `route` (`page`, `healthz`, `metrics`), `code` | requests |
| `ap_pages_response_bytes_total` | | page body bytes sent |
| `ap_pages_s3_requests_total` | `op` (`get`, `head`, `list`), `result` (`ok`, `not_found`, `not_modified`, `canceled`, `error`) | S3 calls |
| `ap_pages_current_lookups_total` | `result` (`hit`, `miss`, `wait`) | `current.json` cache |
| `ap_pages_go_memory_bytes`, `ap_pages_go_heap_objects_bytes`, `ap_pages_go_goroutines` | | Go runtime |

Page names are never metric labels: they come from requests.

## Layout

```
cmd/pages          main, env config
internal/server    routing, path rules, current.json cache, responses
internal/s3        read-only S3 client with SigV4
internal/metrics   minimal Prometheus registry (copy of the gateway's)
```
