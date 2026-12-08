# gateway

The agent-platform comms gateway: authenticates agents, enforces
default-deny messaging grants, sends outbound messages via Telegram and
email (Postmark), and takes page publishes and artifact uploads, which it
stores in S3 (Garage). Metadata lives in one SQLite file. The HTTP API is
specified in [`../docs/gateway-api.md`](../docs/gateway-api.md) and
[`../docs/pages-api.md`](../docs/pages-api.md).

## Run locally

```sh
cd gateway
go run ./cmd/gateway hash-key          # prints a fresh admin key and its hash
export AP_ADMIN_KEY_HASH=<hash from above>
export AP_DB_PATH=./gateway.db
export AP_TELEGRAM_BOT_TOKEN=123456:ABC...  AP_OWNER_TELEGRAM_CHAT_ID=123456789
go run ./cmd/gateway
```

Then, with `AP_API_KEY` set to the admin key:

```sh
curl -H "Authorization: Bearer $AP_API_KEY" localhost:8080/v1/whoami
curl -H "Authorization: Bearer $AP_API_KEY" -d '{"name":"laptop-agent","kind":"agent"}' localhost:8080/v1/identities
curl -H "Authorization: Bearer $AP_API_KEY" -d '{"body":"hello"}' localhost:8080/v1/messages
```

Outside a cluster, ServiceAccount auth is off and only `ap_` keys work.

Pages and artifacts need S3. Without `AP_S3_ENDPOINT` those calls answer
`400 storage_unavailable` and everything else works. With a local Garage:

```sh
export AP_S3_ENDPOINT=http://127.0.0.1:3900 AP_S3_ACCESS_KEY=GK... AP_S3_SECRET_KEY=...
export AP_PAGES_BASE_URL=http://localhost:8081
tar -C ./site -czf site.tgz .
curl -H "Authorization: Bearer $AP_API_KEY" -H 'Content-Type: application/gzip' \
  -X PUT --data-binary @site.tgz localhost:8080/v1/pages/demo
curl -H "Authorization: Bearer $AP_API_KEY" -T notes.txt localhost:8080/v1/artifacts/notes.txt
```

Tests: `go test ./...`. They use fake providers, fake HTTP servers and an
in-process fake S3 (`internal/storage/s3test`, which checks SigV4
signatures), and never call Telegram, Postmark or a real S3.
`TestLiveS3` in `internal/storage` runs the S3 client against a real
server when `AP_TEST_S3_ENDPOINT`, `AP_TEST_S3_ACCESS_KEY`,
`AP_TEST_S3_SECRET_KEY` and `AP_TEST_S3_BUCKET` are set; it is skipped
otherwise.

## Bootstrap admin key

`AP_ADMIN_KEY_HASH` is the lowercase hex SHA-256 of the full key string,
including the `ap_` prefix. The key behind it is the identity `admin`.

```sh
gateway hash-key            # new random key + hash
gateway hash-key ap_...     # hash an existing key
printf %s "$KEY" | sha256sum   # same hash without the binary
```

Keep the key on the owner's laptop. Put only the hash in the cluster. To
rotate it, change the env var and restart. Keys created through
`POST /v1/identities` are stored the same way, hashed.

## Environment

| Variable | Default | Meaning |
|---|---|---|
| `AP_LISTEN_ADDR` | `:8080` | HTTP listen address |
| `AP_DB_PATH` | `gateway.db` (`/data/gateway.db` in the image) | SQLite file |
| `AP_ADMIN_KEY_HASH` | none | bootstrap admin key hash (see above) |
| `AP_SA_AUTH` | `auto` | ServiceAccount auth: `auto` (on when in a pod), `on`, `off` |
| `AP_TELEGRAM_BOT_TOKEN` | none | enables the `telegram` channel |
| `AP_OWNER_TELEGRAM_CHAT_ID` | none | owner's Telegram chat id |
| `AP_EMAIL_PROVIDER` | `postmark` | only `postmark` is implemented |
| `AP_EMAIL_TOKEN` | none | Postmark server token; enables the `email` channel |
| `AP_EMAIL_FROM` | none | sender, e.g. `Agents <agents@example.com>` (required with a token) |
| `AP_OWNER_EMAIL` | none | owner's email address |
| `AP_OWNER_DEFAULT_CHANNEL` | first of telegram, email that has an owner address | channel used when a request omits `channel` |
| `AP_S3_ENDPOINT` | none | S3 base URL, e.g. `http://garage.garage.svc:3900`; enables pages and artifacts |
| `AP_S3_REGION` | `garage` | S3 region used for signing |
| `AP_S3_ACCESS_KEY` | none | S3 key id (required with an endpoint) |
| `AP_S3_SECRET_KEY` | none | S3 secret (required with an endpoint) |
| `AP_S3_PAGES_BUCKET` | `pages` | bucket the pages server reads |
| `AP_S3_ARTIFACTS_BUCKET` | `artifacts` | bucket for artifacts; must differ from the pages bucket |
| `AP_PAGES_BASE_URL` | none | page URLs are `<this>/<name>/`; required with an endpoint |
| `AP_ARTIFACT_MAX_BYTES` | `1073741824` (1 GiB) | largest artifact, in bytes |

Startup fails on invalid values: a malformed hash, an unknown provider, a
default channel with no owner address, an S3 endpoint without keys or
`AP_PAGES_BASE_URL`, or a non-numeric artifact limit.

## In the cluster

- ServiceAccount tokens are checked with TokenReview, audience
  `agent-platform-gateway`. The gateway's own ServiceAccount needs `create`
  on `tokenreviews` (`authentication.k8s.io`) and nothing else; infra grants
  exactly that in `infra/apps/gateway/rbac.yaml`.
- Agents mount a projected token with that audience and send it as the
  bearer token. Their identity is `sa:<namespace>:<serviceaccount>`.
- The image runs as uid 65532. Mount a writable volume at `/data` (for
  example with `fsGroup: 65532`). Use one replica: SQLite is single-writer.
- `/healthz` checks the database (not S3: an S3 outage should not restart
  the gateway, and messaging keeps working). `/metrics` is Prometheus text
  format, with metrics prefixed `ap_gateway_`. Neither needs auth, so keep
  `/metrics` off public routes.
- The gateway's S3 key needs read and write on both buckets. S3 is reached
  with path-style URLs and SigV4; streamed bodies are sent as
  `UNSIGNED-PAYLOAD`, so keep the endpoint in-cluster.

## Behaviour notes

- Messages to the owner are sent at once. A temporary provider error leaves
  the message `queued`, and a background sender retries it with backoff
  (30 s doubling to 30 min, 6 attempts in total). A permanent error, such as
  an unknown chat or a blocked bot, marks it `failed` and returns `422`,
  so clients don't retry it. Delivery is at-least-once: a crash between the
  provider accepting a message and the gateway recording it means a resend.
- On shutdown the sender finishes the send in progress and stops; anything
  it had claimed but not sent is retried after its 2-minute lease.
- Messages to the owner are labelled with the sending identity. Providers
  append the `thread_url` as `Thread: <url>`.
- Telegram text is sent without `parse_mode`. Markdown shows as written,
  which avoids Telegram rejecting messages it cannot parse. Text longer than
  Telegram's 4096-character limit is truncated, keeping the thread link.
- Email addresses must be plain ASCII and are stored lowercased. They appear
  in `owner_command`, which the owner pastes into a shell, so anything a
  shell could expand is rejected.
- A `grant_required` refusal queues a notice to the owner containing the
  `owner_command`, at most once per identity and command per hour. An
  agent asking to pin a page gets one too (`ap page pin <name>`).

## Pages and artifacts

- A publish streams the gzipped tar straight into S3 under a new
  generation (`sites/<name>/<generation>/...`), then overwrites
  `sites/<name>/current.json`, which is the switch the pages server reads,
  then deletes the other generations. Nothing touches the local disk.
- The archive is untrusted. Only regular files and directories are
  accepted; links, devices, absolute paths, `..`, backslashes and control
  characters are refused. Limits: 100 MiB unpacked and 5000 files (from
  the tar headers, checked before the data is read), 128 MiB compressed,
  and 128 MiB decompressed tar stream, which stops gzip bombs. A failed
  publish deletes its partial generation and leaves the live page alone.
- Writes to one page name are serialised by an in-process lock, which is
  why the gateway must run as one replica.
- A sweep runs at startup and every 10 minutes: it deletes expired pages
  (current.json, then metadata, then files) and any files no page
  references (leftovers from a failed publish or delete).
- Artifacts are stored at `<identity>/<key>` and have no SQLite metadata;
  listing reads the bucket. Uploads stream: with a `Content-Length` the
  body goes to S3 in one PUT, and a chunked body goes up as a multipart
  upload in 8 MiB parts, so memory per upload stays at one part. A failed
  or oversized upload leaves the previous object in place. The `sha256` in
  the response is computed while streaming.
- Uploads and downloads get a one-hour read/write deadline instead of the
  server's 30 s/60 s defaults.
- Metrics: `ap_gateway_page_publishes_total{result}`,
  `ap_gateway_page_published_bytes_total`,
  `ap_gateway_pages_removed_total{reason}`,
  `ap_gateway_page_sweep_errors_total`, `ap_gateway_pages`,
  `ap_gateway_artifact_requests_total{op,result}`,
  `ap_gateway_artifact_bytes_total{direction}` and
  `ap_gateway_storage_errors_total{op}`.

## Layout

```
cmd/gateway         main, env config, `hash-key`
internal/auth       API keys, TokenReview client, Authenticator
internal/provider   Provider interface, Telegram, Postmark
internal/server     HTTP handlers, grant rule, idempotency, retry sender,
                    page publish (tarball.go is the archive reader), sweep,
                    artifacts
internal/store      SQLite schema and queries
internal/storage    Bucket interface, minimal S3 client (SigV4, multipart)
internal/storage/s3test  in-memory fake S3 for tests
internal/metrics    minimal Prometheus registry
```

Adding a channel (Slack) means implementing `provider.Provider` and
registering it in `cmd/gateway`. Handlers don't change. Handlers use only
`storage.Bucket`, so another object store means another implementation of
that interface.
