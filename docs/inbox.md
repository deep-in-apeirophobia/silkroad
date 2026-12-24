# Telegram inbox for cluster-untrusted

Selected people message the owner's existing Telegram bot. Each message becomes
a turn in a T3 thread in `cluster-untrusted`, with one thread per person and
topic, and the answer comes back in Telegram. This file is the contract between
`gateway/`, `cli/`, `agent-env/` and `infra/`. It extends
`docs/gateway-api.md`; authentication and error shape are the same.

Status: built and tested end to end without a real model, off by default and not
deployed. "Telegram inbox" in `infra/README.md` turns it on.

## Decisions

1. **Same bot.** Telegram allows one `getUpdates` reader per bot, and the
   gateway already is that reader. It routes by sender: the owner's commands
   work as before, allowed people go to the inbox, everyone else is refused.
   The inbox needs `AP_TELEGRAM_COMMANDS=on`.
2. **A program moves messages, not an agent.** `ap inbox run`, the *runner*,
   runs in the `cluster-untrusted` pod, pulls jobs from the gateway and drives
   T3 with `t3 thread start` and `t3 thread send`. No model sees two people's
   messages in one context, and the gateway holds no T3 session.
3. **The gateway separates people; a model separates topics.** The sender's
   numeric Telegram user ID decides the person. A classifier with no tools
   picks the topic, among that one person's conversations only.
4. **State lives in the gateway.** The weekly recreation deletes T3 threads.
   The gateway keeps the conversation and its recent transcript, so the runner
   can continue it in a new thread.

```
Telegram -> gateway poller -> SQLite inbox
                                 ^ claim / complete (HTTP, ServiceAccount token)
                    ap inbox run (cluster-untrusted pod)
                                 | t3 thread start / send --wait
                    T3 project per person, thread per conversation
```

### Checked against T3 0.1.15

Run with the pinned release binary and Claude Code 2.1.337 in an offline
container, first without a model, then with a stand-in for the Anthropic API:

- `t3 project add <path>` creates a project. Adding the same path again prints
  `ProjectAlreadyExistsError` and exits 1, as every other error does. Without a
  running server it writes to the database itself, so wait for the server first.
- `t3 thread start --title T --provider P --model M --json <project-path> -`
  reads the message from stdin and prints `{"threadId", "projectId", "runId"}`.
  It exits 0 even if the run then fails.
- `t3 thread send --wait --json <thread> -` prints `{"threadId", "runId",
  "status", "reply", "error"}`. Exit 1: the run failed; 2: it waits for an
  answer.
- Thread IDs include their prefix (`mcp:<uuid>`). Without it the thread is not
  found.
- `t3 thread show --json --messages N <thread>` returns the thread and its
  messages, each with `role`, `runId` and `text`. It exits 1 for an unknown
  thread. `thread.status` is `running` during a turn, `waiting` while only
  background tasks are left (T3 then starts another run by itself),
  and `completed`, `failed`, `cancelled` or `interrupted` at the end.
  `thread.pendingRequestCount` is over 0 when it waits for an answer; later
  messages then queue behind it. Archived threads refuse messages.
- A turn that a T3 restart interrupts goes on in a new run by itself.
- A message may have 120000 UTF-16 units. A title that starts with `-` needs the
  form `--title=T`.
- `permissions.deny` in the project's `.claude/settings.json` applies in T3.
- New threads get runtime mode `full-access`, so no approval prompt blocks them.
- `$T3CODE_HOME/userdata/environment-id` identifies the T3 database. It changes
  when the volume is recreated.

Successful turns, failed ones, questions and background tasks were tested this
way. A turn with a real model was not.

## People

Only private chats count. The gateway uses `from.id`, never a username, and
requires `chat.type == "private"` and `chat.id == from.id`.

- `ap inbox allow <telegram-user-id> --name <name>`, `ap inbox deny <id>` and
  `ap inbox users` are owner commands.
- When someone unknown sends `/start`, the owner gets their display name and
  numeric ID with Allow and Ignore buttons. Each person can trigger this once,
  and at most 5 people a day in total. The sender gets one line saying the
  request was sent. Anything else from unknown people is dropped, unstored and
  unanswered.
- On being allowed, a person is told that an AI agent answers and that the
  bot's owner can read the conversation.
- Display names are chosen by the sender: strip control characters, cut to 64
  characters, send as plain text.
- `deny` takes effect at once: queued messages are deleted, active jobs lose
  their lease, no further reply is sent and the person's share links are
  revoked.
- The owner may allow their own ID. Their text that is not an owner command then
  goes to the inbox instead of "Unknown command".

Commands for allowed people: `/new [text]` starts a new conversation, `/topics`
lists their open ones, `/help`. Commands for the owner, added to the current
ones: `/inbox` lists people with their queued and running jobs, and has Pause
and Resume buttons. While paused, messages are queued and not claimed.

Version 1 is text only. A message without text gets "I can only read text for
now". Edits are ignored.

Limits per person: 30 messages an hour, 100 a day, 20 waiting. Over a limit, the
message is refused with one notice per hour.

## Conversations

A conversation is one person and one topic. ID: `c` plus 10 characters of
`[a-z2-7]`, random. States: open, or closed after 14 days without a message.

The gateway routes a message itself, without a model, when:

1. it replies to a bot message or to an earlier message of the same person that
   belongs to a conversation (this also reopens a closed one);
2. it starts with `/new`;
3. the person has no open conversation: a new one, titled with the first 60
   characters.

`/new` wins over a reply. `/new` without text makes the person's next message
start the new conversation, unless that message is a reply.

Otherwise it hands the runner a *route* job. The runner calls:

```
claude -p --model <AP_INBOX_ROUTER_MODEL> --tools "" --strict-mcp-config \
  --setting-sources "" --no-session-persistence --system-prompt <prompt> \
  --json-schema <schema>
```

with, on stdin, the message and that person's 10 latest open conversations (ID, title, last
message and last reply, 300 characters each). The answer is an existing ID or a
new title. The runner accepts only an ID that was in the list. If the call
fails, times out after 60 seconds or gives anything else, it picks the
conversation used within the last 6 hours, or else a new one.

Each reply starts with the conversation title on its own line, so a wrong guess
is visible. The gateway adds that line; the runner sends only the answer. To correct it, the person replies to a message in the right
conversation or uses `/new`.

## Jobs

`route` jobs run one at a time per person, in arrival order. `run` jobs run one
at a time per conversation and take every message waiting in it. One person's
topics can therefore run side by side.

Only the identity in `AP_INBOX_IDENTITY` may call these. Others get `403
forbidden`, including `admin`. If the inbox is not configured, every inbox
endpoint answers `400 inbox_unavailable`.

### POST /v1/inbox/claim

Body `{"runner": "<T3 environment id>"}`, query `?wait=0..25` seconds. `204`
when there is nothing. Otherwise `200` with one job, leased for 2 minutes:

```json
{"job": {"id": "job_...", "kind": "route", "attempt": 1, "lease_expires_at": "..."},
 "person": {"id": "p_...", "name": "Sara"},
 "message": {"id": "in_...", "text": "...", "sent_at": "..."},
 "candidates": [{"id": "c...", "title": "...", "last_message": "...",
                 "last_reply": "...", "active_at": "..."}]}
```

```json
{"job": {"id": "job_...", "kind": "run", "attempt": 1, "lease_expires_at": "..."},
 "person": {"id": "p_...", "name": "Sara"},
 "conversation": {"id": "c...", "title": "...", "thread_id": "mcp:..." },
 "messages": [{"id": "in_...", "text": "...", "sent_at": "..."}],
 "history": [{"role": "user", "text": "...", "at": "..."}]}
```

`thread_id` is `null` when there is none yet or when the stored one belongs to
another `runner`. `history` is present only then: up to 20 earlier entries and
32 KiB, oldest first. `person.id` is random; the runner never sees the Telegram
ID.

A job whose lease ran out can be claimed again with the same ID and messages,
and `attempt` one higher. Messages that arrive meanwhile wait for the next job.

### Other job calls

All return `409 lease_lost` if the job is finished, was claimed again (send
`"attempt"` in every body), or the person was denied. An unknown job is `404
not_found`; a call for the other kind of job is `400 invalid_request`. A lease
that ran out still counts until the job is claimed again.

- `POST /v1/inbox/jobs/{id}/heartbeat`: `200 {"lease_expires_at"}`, 2 more
  minutes. The gateway also shows "typing" in the chat, as it does when a `run`
  job is claimed.
- `POST /v1/inbox/jobs/{id}/route` with `{"conversation_id"}` or `{"title"}`:
  `200 {"id", "title"}`, the conversation. An ID of another person is `404
  not_found`. A title is cut to 60 characters.
- `POST /v1/inbox/jobs/{id}/thread` with `{"thread_id", "runner"}`: `204`.
  Records the thread.
- `POST /v1/inbox/jobs/{id}/complete` with `{"reply"}` (up to 32 KiB): `202
  {"id", "status": "queued"}`, the ID of the first Telegram message. Repeating it for the same attempt returns the first answer and sends nothing.
- `POST /v1/inbox/jobs/{id}/fail` with `{"error", "thread_url"?}`: `204`. The
  job is retried after 30 seconds. After 3 attempts the person is told it failed,
  and the owner gets the error with the thread ID, and the link if `thread_url`
  was sent. An attempt whose lease ran out counts too.

Replies go through the existing `messages` table and its retries, addressed to
the conversation's own chat, which the caller cannot choose. That is the only
messaging right the inbox gives: `sa:agents-untrusted:agent` still needs `ap
grant` to write to anyone by itself. A reply over Telegram's limit is split at
line breaks into at most 4 messages. `GET /v1/messages` shows inbox replies to
`viewer` identities without their body.

## The runner

`ap inbox run` needs `T3CODE_HOME` and the `t3` binary (`--t3`, default
`/opt/t3/t3`). It takes up to `AP_INBOX_CONCURRENCY` jobs at once.

For a `run` job:

1. Make sure the person's project exists: `/data/inbox/<person.id>`, with a
   `CLAUDE.md` rewritten before every run (below).
2. Without `thread_id`, or if `t3 thread show` does not find it: `t3 thread
   start` titled `<name>: <title>`, with the history first. The same if the thread
   is archived or waits for an answer; the runner then takes the history from
   that thread. Otherwise `t3 thread send`. Record the thread at once.
3. The prompt begins with `[inbox <job id>]` and the conversation ID, then the
   messages in a block marked as text from the person. If the job was claimed
   before (`attempt` over 1), look for `[inbox <job id>]` in `t3 thread show`
   first and wait for that run instead of sending it again. Without `thread_id`,
   look in the 5 newest threads of the person's project. If that run failed, send
   the message again.
4. Heartbeat every 30 seconds until the run ends or 30 minutes pass. The runner
   polls `t3 thread show` rather than keep a `--wait` process of 150 MB for each
   job. Waiting for an answer counts as a failure. Background tasks may hold a
   finished reply back for up to 10 minutes.
5. `complete` with the final reply.

A failed gateway call is retried with backoff. On SIGTERM the runner stops
claiming and exits; the leases run out and the jobs are claimed again.

The `CLAUDE.md` tells the agent that it is talking to the named person over
Telegram and not to the owner, that the final reply is sent as plain text and
should be short, that questions belong in that reply rather than in a question
tool, that it must not look at other people's folders or threads, and how to
publish and share a page. A `.claude/settings.json` next to it denies the question
and plan mode tools, which would hang the turn, and T3's own tools, which reach
every thread in the pod.

Message text reaches T3 and the classifier on stdin only. The exception is a
conversation title made from a message's first 60 characters: T3 takes titles as
an argument (no shell is involved).

## Share links

An agent answers with a page like this:

```
ap publish ./out --name <conversation-id>-<slug>
ap share <conversation-id>-<slug> --conversation <conversation-id>
```

The second prints a public link, valid for 7 days (`--ttl-days 1..30`), which
the agent puts in its reply.

`POST /v1/inbox/conversations/{id}/shares` with `{"page", "ttl_days"}` returns
the same body as `POST /v1/pages/{name}/shares`. Allowed when all of these hold,
else `403 forbidden`:

- the caller is `AP_INBOX_IDENTITY` and owns the page;
- the page name starts with `<conversation id>-`, so a page made for one person
  is not shared with another by mistake;
- the conversation's person is allowed;
- fewer than 20 inbox links were made in the last 24 hours.

These are token links only: no slug and no permanent link. The existing rules
hold: a link ends with its page, and republishing the page ends it, so share
again after publishing again. The conversation is stored with the link.
`/shares` and `ap share list` show it with the person's name, and the owner can
revoke it there. Sharing any other page still needs the owner.

## Storage

One migration adds people, conversations, inbox messages and jobs, a
conversation reference on `messages` and on `page_shares`, and the paused flag.

- An inbox message is committed before the poller moves its offset past the
  update, and is unique by chat and Telegram message ID, so a restart neither
  loses nor repeats one. If the write fails, the poller retries that update.
- The ten-minute age limit for owner commands does not apply to inbox messages.
- Replies are matched to conversations through `messages.provider_id`, the
  Telegram message ID, together with the chat.
- The sweep deletes messages and conversations 30 days after the conversation's
  last activity.
- Logs hold IDs only, never message text or names. New metrics:
  `ap_gateway_inbox_messages_total{result}`,
  `ap_gateway_inbox_jobs_total{kind,result}` and `ap_gateway_inbox_queued`.

## Admin endpoints

`GET /v1/inbox/people`, `PUT /v1/inbox/people/{telegram_id}` with `{"name"}`,
`DELETE /v1/inbox/people/{telegram_id}`, `PUT` and `DELETE /v1/inbox/pause`.
Admin only, not `viewer`.

- `GET` returns `{"paused": false, "people": [{"id", "telegram_id", "name",
  "status", "queued", "running", "created_at"}]}`. `telegram_id` is a number,
  `status` is `requested`, `ignored`, `allowed` or `denied`, `queued` counts
  messages and `running` counts jobs.
- `PUT` of a person allows them, or renames someone already allowed, and returns
  `200` with that person in the same format.
- The other three return `204`. `DELETE` of someone never seen is `404`. If their
  share links cannot be removed it is `503`: they are denied already, and the
  gateway retries the links; repeating the call is safe.

## Configuration

| Where | Variable | Default |
|---|---|---|
| gateway | `AP_INBOX_IDENTITY` | none: inbox off. `sa:agents-untrusted:agent` here |
| pod | `AP_INBOX` | off; `1` makes the entrypoint start the runner and restart it if it exits |
| pod | `AP_INBOX_CONCURRENCY` | `2`, for the pod's 1.5 GiB |
| pod | `AP_INBOX_PROVIDER`, `AP_INBOX_MODEL` | `claudeAgent`, `claude-sonnet-5-5` |
| pod | `AP_INBOX_ROUTER_MODEL` | `haiku` |

Setting `AP_INBOX_IDENTITY` with bot commands off is a startup error. No
NetworkPolicy change is needed: the pod already reaches the gateway.

## What this does not protect

**People are separated in context, not by a security boundary.** Every agent in
the pod runs as the same user with the same gateway token. A person who gets
their agent to misbehave could make it read other people's folders and T3
threads, or call the inbox API as the runner. Allow only people whom you would
trust with each other's messages. A hard boundary needs a pod and identity per
person; the API would not have to change for that.

- An agent can read the pod's model credential and has internet access. Use a
  key with a spend limit that is used for nothing else, not the Claude
  subscription token.
- Shared pages are written by an agent acting on outside input and appear on the
  owner's share domain. The sandbox, the daily limit and `/shares` limit that
  risk; they do not remove it.
- `deny` stops the replies, not a turn that is already running: the `t3` command
  cannot interrupt one. It runs to its end in T3 and nobody is sent the result.
- Delivery is at-least-once. A crash between sending to T3 and Telegram's answer
  can repeat a reply.
- The weekly recreation interrupts running jobs. They restart in a new thread
  with their history; files in `/data/inbox` are gone, published pages remain.

## Build order

1. **Gateway:** migration, routing in the poller, endpoints, shares, owner
   buttons.
2. **Runner:** `ap inbox` commands, `ap share --conversation`, entrypoint,
   infra settings, `ap` skill. Written against this file and a fake gateway.
3. **End to end:** both together with a fake Telegram, a real T3 0.1.15 and a
   stand-in `claude`, plus a review of 1 and 2. The test stays in
   `gateway/internal/inboxe2e` (see `gateway/README.md`).

Turning it on is the owner's step: set the model credential, deploy, set
`AP_INBOX_IDENTITY` and `AP_INBOX=1`, then allow the first person.
