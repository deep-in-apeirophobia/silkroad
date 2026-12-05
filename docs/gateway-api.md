# Gateway HTTP API, step 1

The contract between `gateway/` and `cli/`. JSON over HTTP. All paths are
under `/v1`.

## Authentication

Every request sends `Authorization: Bearer <token>`. The gateway tries, in
order:

1. API key: tokens start with `ap_`. Stored hashed. Each key maps to one
   identity (`name`, `kind`: `agent` | `admin` | `ci`).
2. Kubernetes ServiceAccount token: verified with the TokenReview API, audience
   `agent-platform-gateway`. Identity name is `sa:<namespace>:<serviceaccount>`,
   kind `agent`.

Failure is `401`. A valid identity lacking permission is `403`.

## Errors

```json
{"error": {"code": "grant_required", "message": "...", "owner_command": "ap grant ..."}}
```

`owner_command` is present when the owner can fix it by running a command. In
that case the gateway also sends the owner a notification containing the
command, rate-limited to once per identity and command per hour.

`owner_command` must be a runnable `ap` command line. For a missing grant it
is `ap grant add <identity> --channel <channel> --to <to>`, for example
`ap grant add sa:agents:builder --channel email --to email:bob@example.com`.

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
  grant_required`.
- Response `202`: `{"id": "msg_...", "status": "sent" | "queued"}`.
- A repeated `idempotency_key` from the same identity returns the original
  response.

## GET /v1/messages/{id}

`{"id", "status": "queued" | "sent" | "failed", "error"?, "created_at"}`.
Callers see only their own messages; admin sees all.

## GET /v1/whoami

`{"name", "kind", "grants": [{"channel", "to"}]}`.

## Admin only

- `POST /v1/identities` `{"name", "kind"}` returns `{"name", "api_key"}`; the
  key is shown once.
- `DELETE /v1/identities/{name}` revokes.
- `GET /v1/identities` returns
  `{"identities": [{"name", "kind", "created_at"}]}`.
- `POST /v1/grants` `{"identity", "channel", "to"}`.
- `DELETE /v1/grants` same body.
- `GET /v1/grants?identity=` returns
  `{"grants": [{"identity", "channel", "to"}]}`; without `identity`, all grants.

## Health

`GET /healthz` (no auth) and `GET /metrics` (Prometheus format, no auth,
cluster-internal only).

## Configuration (gateway environment)

- `AP_DB_PATH`: SQLite file.
- `AP_ADMIN_KEY_HASH`: bootstrap admin key hash.
- `AP_OWNER_TELEGRAM_CHAT_ID`, `AP_TELEGRAM_BOT_TOKEN`.
- `AP_OWNER_EMAIL`, `AP_EMAIL_FROM`, `AP_EMAIL_PROVIDER` (`postmark`),
  `AP_EMAIL_TOKEN`.
- `AP_OWNER_DEFAULT_CHANNEL`: `telegram` | `email`.

Channel providers sit behind an interface so Slack and other email providers
can be added without touching handlers.
