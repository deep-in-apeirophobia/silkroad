# gateway

The agent-platform comms gateway: authenticates agents, enforces
default-deny messaging grants, and sends outbound messages via Telegram and
email (Postmark). State lives in one SQLite file. The HTTP API is specified in
[`../docs/gateway-api.md`](../docs/gateway-api.md).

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

Tests: `go test ./...`. They use fake providers and fake HTTP servers and
never call Telegram or Postmark.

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

Startup fails on invalid values: a malformed hash, an unknown provider, or a
default channel with no owner address.

## In the cluster

- ServiceAccount tokens are checked with TokenReview, audience
  `agent-platform-gateway`. The gateway's own ServiceAccount needs `create`
  on `tokenreviews` (`authentication.k8s.io`) and nothing else; infra grants
  exactly that in `infra/apps/gateway/rbac.yaml`.
- Agents mount a projected token with that audience and send it as the
  bearer token. Their identity is `sa:<namespace>:<serviceaccount>`.
- The image runs as uid 65532. Mount a writable volume at `/data` (for
  example with `fsGroup: 65532`). Use one replica: SQLite is single-writer.
- `/healthz` checks the database. `/metrics` is Prometheus text format, with
  metrics prefixed `ap_gateway_`. Neither needs auth, so keep `/metrics` off
  public routes.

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
  `owner_command`, at most once per identity and command per hour.

## Layout

```
cmd/gateway         main, env config, `hash-key`
internal/auth       API keys, TokenReview client, Authenticator
internal/provider   Provider interface, Telegram, Postmark
internal/server     HTTP handlers, grant rule, idempotency, retry sender
internal/store      SQLite schema and queries
internal/metrics    minimal Prometheus registry
```

Adding a channel (Slack) means implementing `provider.Provider` and
registering it in `cmd/gateway`. Handlers don't change.
