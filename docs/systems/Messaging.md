# Messaging

[Home](../Home.md) › Systems › Messaging

Agents tell the owner when they are **blocked**, when they **finish**
something the owner is waiting on, or when they need a **decision**. The
owner answers in the T3 thread, not in chat: every message from a cluster
agent carries a deep link to its thread.

Contract: [gateway-api](../gateway-api.md). CLI: `ap notify`.

## Flow

```mermaid
sequenceDiagram
    autonumber
    participant a as Agent (ap notify)
    participant gw as gateway
    participant db as SQLite
    participant p as Telegram or email provider
    actor o as Owner

    a->>gw: POST /v1/messages {to: owner, body, thread_url, idempotency_key}
    gw->>gw: authenticate, check grant for "to"
    gw->>db: idempotency key seen for this identity?
    alt same key, same request
        gw-->>a: original response
    else new
        gw->>db: insert message
        gw->>p: send, labelled with the sender, "Thread: url" appended
        alt accepted
            gw->>db: status sent
            gw-->>a: 202 sent
        else temporary error
            gw->>db: status queued
            gw-->>a: 202 queued
            Note over gw,p: background sender retries:<br/>30 s doubling to 30 min, 6 attempts
        else permanent rejection
            gw->>db: status failed
            gw-->>a: 422 delivery_failed, do not retry
        end
    end
    p->>o: notification with thread link
    o->>o: opens the T3 thread and replies there
```

## Message lifecycle

```mermaid
stateDiagram-v2
    [*] --> sent: first attempt accepted
    [*] --> queued: temporary provider error
    [*] --> failed: permanent rejection (422)
    queued --> sent: retry accepted
    queued --> queued: retry, backoff doubles
    queued --> failed: 6 attempts used, or permanent error
    sent --> [*]
    failed --> [*]
```

Delivery is **at least once**: if the gateway crashes between the provider
accepting a message and recording it, the message is sent again. On
shutdown the sender finishes the send in progress. Anything it claimed but
did not send is retried after a 2-minute lease.

## Who may message whom

```mermaid
flowchart TD
    req["POST /v1/messages"] --> to{"to"}
    to -- "owner (default)" --> ok["allowed for every identity"]
    to -- "telegram:id or email:addr" --> admin{"caller is admin?"}
    admin -- yes --> ok
    admin -- no --> grant{"grant exists for<br/>identity, channel, to?"}
    grant -- yes --> ok
    grant -- no --> deny["403 grant_required<br/>+ owner_command,<br/>owner notified"]
```

Grants are exact: one identity, one channel, one address. Email addresses are
plain ASCII and compared without case. Anything a shell could expand is
refused, because the address appears in an `owner_command` that the owner
pastes into a shell.

## Channels

| Channel | Provider | Notes |
|---|---|---|
| `telegram` | Bot API | Sent without `parse_mode`, so Markdown shows as written. Text over 4096 characters is cut, but the thread link is kept. |
| `email` | Postmark or SMTP (STARTTLS, or implicit TLS on port 465) | `AP_OWNER_EMAIL` may list several addresses. The current deployment uses Proton SMTP. |
| `slack` | – | planned; a new `provider.Provider`, no handler changes |

The owner's default channel is `AP_OWNER_DEFAULT_CHANNEL`, or the first of
Telegram and email that has an owner address.

## Telegram commands and buttons

The gateway also long-polls its bot, for messages and button presses. It
acts only on the owner's own private chat; everything else is ignored
without a reply, and commands older than ten minutes are dropped.

| Command | Does |
|---|---|
| `/share <page> [days]` | a public token link, as `ap share <page> --ttl-days <days>` (default 7, at most 30) |
| `/share [days]` in reply to a message | shares the page that message links; a button per page if it links several |
| `/share` | buttons for the eight most recently published pages |
| `/shares` | active links; token links get a Revoke button |
| `/help`, `/start` | usage |

```mermaid
sequenceDiagram
    autonumber
    participant a as Agent
    participant gw as gateway
    participant tg as Telegram
    actor o as Owner

    a->>gw: ap notify "Report ready: pages.../report/"
    gw->>tg: message with a Share button per linked page (up to 3)
    o->>tg: tap Share
    tg->>gw: button press (getUpdates)
    gw->>tg: edit: how long? 1, 7 or 30 days
    o->>tg: tap 7
    gw->>gw: create the share (once per question)
    gw->>tg: edit: the link, with Open and Revoke
```

If Telegram refuses the buttons, the message is sent again without them.
See [Public sharing](Public-Sharing.md) and the contract,
[pages-api, "Telegram command"](../pages-api.md#telegram-command).

## Gateway notices

The gateway sends its own messages, as identity `gateway`:

- **owner commands**: an agent hit a `grant_required` wall. The notice
  contains the command to run. At most one per identity and command per hour.
- **crash-loop alerts** come from `sa:observability:crashloop-alerter`, one per
  incident. See [Observability and panel](Observability-and-Panel.md).

## Limits

| Field | Limit |
|---|---|
| `body` | 32 KiB |
| `subject` | 256 bytes, one line |
| `thread_url` | `http(s)` URL, 2048 bytes |
| `GET /v1/messages` | 1 to 200, bodies cut to 512 bytes; own messages, or all for `admin` and `viewer` |

## Example

```sh
ap notify --json --thread-url "https://<T3 thread link>" \
  --idempotency-key "deploy-blocked-1234" \
  "Blocked: tests need a Postgres URL. Reply in the thread with where to get one."
ap message status msg_...
```
