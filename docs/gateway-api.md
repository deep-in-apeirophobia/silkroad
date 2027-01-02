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

Messages of the Telegram inbox (`docs/inbox.md`) are listed too, with `to` set
to `inbox:<conversation or person id>` instead of a Telegram ID. Replies carry
the inbox identity, notices the identity `gateway`. `viewer` gets inbox
messages with an empty `body` and no `subject`.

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

## Telegram inbox

`/v1/inbox/...` is specified in `docs/inbox.md`. The job and share calls are
for the identity in `AP_INBOX_IDENTITY` only, the rest for `admin` only.
`viewer` cannot read any of it. Its error codes are `lease_lost` (`409`) and
`inbox_unavailable` (`400`, no inbox configured).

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
- `AP_PDS_LOGIN_IDENTITY`: enables Telegram sign-in codes for the PDS and names
  the only identity that may use them. See `docs/pds-login.md`.
- `AP_INBOX_IDENTITY`: the identity that answers the Telegram inbox
  (`docs/inbox.md`), for example `sa:agents-untrusted:agent`. Not set: no inbox.
  Needs the bot commands above to be on; the gateway refuses to start otherwise.
- `AP_APP_SOURCE_KNOT_URL`, `AP_APP_SOURCE_PDS_URL`, `AP_APP_SOURCE_ACCOUNT`,
  `AP_APP_SOURCE_PASSWORD`, `AP_APP_SOURCE_SSH_URL`: private Git repositories for
  the source of inbox people's apps (`docs/app-source.md`). All or none.
- `AP_OWNER_EMAIL` (one address, or several separated by commas: an owner
  email goes to all of them), `AP_EMAIL_FROM`, `AP_EMAIL_PROVIDER` (`postmark` |
  `smtp`), `AP_EMAIL_TOKEN` (Postmark server token or SMTP password).
- With `smtp`: `AP_SMTP_HOST`, `AP_SMTP_PORT` (default `587`),
  `AP_SMTP_USERNAME` (default: the address in `AP_EMAIL_FROM`).
- `AP_OWNER_DEFAULT_CHANNEL`: `telegram` | `email`.

Channel providers sit behind an interface so Slack and other email providers
can be added without touching handlers.
