# Gateway HTTP API, step 1

The contract between `gateway/` and `cli/`. JSON over HTTP. All paths are
under `/v1`.

## Authentication

Every request sends `Authorization: Bearer <token>`. The gateway tries, in
order:

1. API key: tokens start with `ap_`. Stored hashed. Each key maps to one
   identity (`name`, `kind`: `agent` | `admin` | `ci` | `viewer`; `viewer`
   is defined in `docs/deploy-api.md`).
2. Kubernetes ServiceAccount token: verified with the TokenReview API, audience
   `agent-platform-gateway`. Identity name is `sa:<namespace>:<serviceaccount>`,
   kind `agent`.

Failure is `401`. A valid identity lacking permission is `403`. If the
gateway cannot reach the TokenReview API it answers `503` (`unavailable`);
retry later.

The bootstrap admin from `AP_ADMIN_KEY_HASH` is the identity `admin`.

## Errors

```json
{"error": {"code": "grant_required", "message": "...", "owner_command": "ap grant ..."}}
```

`owner_command` is present when the owner can fix it by running a command. In
that case the gateway also queues a notification to the owner containing the
command, rate-limited to once per identity and command per hour.
`owner_notified` (boolean, present with `owner_command`) says whether such a
notice was queued, now or earlier in the hour. When it is `false` (no owner
channel configured, or a storage error), pass the command on yourself.

`owner_command` must be a runnable `ap` command line. For a missing grant it
is `ap grant add <identity> --channel <channel> --to <to>`, for example
`ap grant add sa:agents:builder --channel email --to email:bob@example.com`.

Other codes: `invalid_request` and `channel_unavailable` (`400`),
`unauthorized` (`401`), `forbidden` (`403`), `not_found` (`404`), `conflict`
and `idempotency_conflict` (`409`), `delivery_failed` (`422`), `unavailable`
(`503`), `internal` (`500`). `5xx` responses are worth retrying; `4xx` are not.

## POST /v1/messages

Send a message.

```json
{
  "channel": "telegram",
  "to": "owner",
  "subject": "optional, used by email",
  "body": "text, markdown allowed",
  "thread_url": "optional deep link to the T3 thread",
  "idempotency_key": "optional"
}
```

- `channel`: `telegram` | `email`. Omitted means the owner's default channel.
- `to`: `owner` (default) or a recipient the identity has a grant for
  (`telegram:<chat_id>`, `email:<address>`). Without a grant: `403
  grant_required`. Email addresses are plain ASCII and compared
  case-insensitively.
- Limits: `body` up to 32 KiB, `subject` up to 256 bytes on one line,
  `thread_url` an `http(s)` URL up to 2048 bytes. Telegram shortens text over
  its 4096-character limit but always keeps the `thread_url`. A message to
  the owner's Telegram chat that links pages (`<AP_PAGES_BASE_URL>/<page>`)
  gets a Share button for each of the first three when that chat is the
  owner's private chat, the bot answers commands, and sharing is configured
  (see "Telegram command" in `docs/pages-api.md`). If Telegram refuses the
  buttons, the message is sent without them.
- Anyone may message the owner, on any configured channel. `admin` identities
  may message anyone without a grant.
- Response `202`: `{"id": "msg_...", "status": "sent" | "queued"}`. `queued`
  means the first attempt hit a temporary error; the gateway retries in the
  background (track it with GET). If the provider rejects the message
  outright, the response is `422 delivery_failed` and the message is stored
  as `failed`; do not retry it. Delivery is at-least-once.
- A repeated `idempotency_key` from the same identity returns the original
  response. The same key with a different request is `409
  idempotency_conflict`. Requests refused before a message is created
  (`400`, `403`) are not remembered.

## GET /v1/messages/{id}

`{"id", "status": "queued" | "sent" | "failed", "error"?, "created_at"}`.
Callers see only their own messages; admin sees all.

## GET /v1/messages

`?limit=` (1 to 200, default 50). `{"messages": [{"id", "identity",
"channel", "to", "subject"?, "body", "body_truncated"?, "thread_url"?,
"status", "error"?, "created_at"}]}`, newest first, `body` cut to 512 bytes.
Callers see their own; `admin` and `viewer` see all, including the
gateway's own notices (identity `gateway`). Added for the panel
(`docs/panel-observability.md`).

## GET /v1/whoami

`{"name", "kind", "grants": [{"channel", "to"}]}`.

## Admin only

- `POST /v1/identities` `{"name", "kind"}` returns `201` `{"name", "kind",
  "created_at", "api_key"}`; the key is shown once.
- `DELETE /v1/identities/{name}` revokes (and drops its grants): `204`.
  `sa:` identities can't be revoked here (`400`): delete the ServiceAccount, or
  remove its grants with `DELETE /v1/grants`.
- `GET /v1/identities` (also `viewer`) returns `{"identities": [{"name", "kind",
  "created_at"}]}`.
- `POST /v1/grants` `{"identity", "channel", "to"}` returns `201` with the
  grant. `to` is `<channel>:<address>` (a bare address is accepted and
  prefixed); `channel` may be omitted when `to` is prefixed. `identity` may be
  `sa:<namespace>:<serviceaccount>`.
- `DELETE /v1/grants` same body: `204`.
- `GET /v1/grants?identity=` (also `viewer`) returns `{"grants": [{"identity", "channel",
  "to"}]}`; without `identity`, all grants.

## Health

`GET /healthz` (no auth) and `GET /metrics` (Prometheus format, no auth,
cluster-internal only).

## Configuration (gateway environment)

- `AP_DB_PATH`: SQLite file.
- `AP_LISTEN_ADDR`: default `:8080`.
- `AP_ADMIN_KEY_HASH`: bootstrap admin key hash: lowercase hex SHA-256 of the
  full key string (`gateway hash-key` prints one).
- `AP_SA_AUTH`: `auto` (default: on when running in a pod) | `on` | `off`.
- `AP_OWNER_TELEGRAM_CHAT_ID`, `AP_TELEGRAM_BOT_TOKEN`.
- `AP_OWNER_TELEGRAM_USER_ID`: the only Telegram user whose bot commands and
  button presses are answered (default: `AP_OWNER_TELEGRAM_CHAT_ID` when it is a
  private chat).
  `AP_TELEGRAM_COMMANDS`: `on` (default) | `off`. See "Telegram command" in
  `docs/pages-api.md`.
- `AP_OWNER_EMAIL` (one address, or several separated by commas: an owner
  email goes to all of them), `AP_EMAIL_FROM`, `AP_EMAIL_PROVIDER` (`postmark` |
  `smtp`), `AP_EMAIL_TOKEN` (Postmark server token or SMTP password).
- With `smtp`: `AP_SMTP_HOST`, `AP_SMTP_PORT` (default `587`),
  `AP_SMTP_USERNAME` (default: the address in `AP_EMAIL_FROM`).
- `AP_OWNER_DEFAULT_CHANNEL`: `telegram` | `email`.

Channel providers sit behind an interface so Slack and other email providers
can be added without touching handlers.

## Chat

People added with `ap user add` can write to agents through the Telegram bot, in
a private chat. Bot commands: `/new [message]`, `/threads` (switch with buttons),
`/rename <name>`, `/apps`, `/help`. Any other text goes to the person's current
thread, or starts one. Threads answer independently of each other; messages in
one thread are answered in order. An answer from another thread than the current
one starts with its name in brackets. The owner can chat too if they are added.

Limits per person: 50 messages in 24 hours, 5 unanswered. An answer is cut after
about 19,000 characters. Only text is read. Messages written while the gateway was
down are answered later.

The gateway queues messages in SQLite and never connects to T3. The bridge of
`AP_CHAT_IDENTITY` fetches them (`docs/agent-env.md`, "Chat"); other identities
get `403`:

- `POST /v1/chat/next` `{"instance": "<32 hex digits>"}`: waits up to 20 seconds.
  `200` `{"id", "telegram_id", "chat", "title", "thread", "intro", "text", "key"}`, or
  `204`. An empty `thread` asks for a new T3 thread that begins with `intro` and
  `text`. A new `instance` ends the runs of the last one, whose people are asked to
  write again, as does a run older than 35 minutes.
- `POST /v1/chat/{id}/done` `{"text", "thread": "<T3 thread id>"}`: records the
  thread for the next message and delivers the answer, `204`. `502
  delivery_failed` if Telegram did not take all of it; repeat the same call, which
  goes on after the last part that was delivered.

The text of a message is deleted once it has been answered. Titles, which are the
start of a thread's first message, stay until the user is removed. T3 keeps the
whole conversation until the weekly recreation.

**Publishing without approval.** While an agent is answering a person, `ap share
--user` with that person's `key` in the header `X-AP-Chat-Key` publishes an app under their own subdomain at
once, and the bot tells them, with a Remove button. The page name must start with
`telegram-<id>-` (else `400`), because page names are shared by everyone in the
environment, and only the generation that is current at the request is published.
Anything else still needs their approval: links on the share host, another person's subdomain, no key or
another person's, or nobody being answered. `ap` finds the key when it runs in the
person's project. All agents in the environment run as one Unix user, so this
stops mistakes and most injected instructions, not a process that goes looking for
another person's key. A Bluesky user's `telegram_id` counts as the same person, so
their Bluesky address is covered too.
