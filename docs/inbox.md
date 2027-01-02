# Telegram inbox for cluster-untrusted

Selected people message the owner's existing Telegram bot. Each message becomes
a turn in a T3 thread in `cluster-untrusted`, with one thread per person and
topic, and the answer comes back in Telegram. This file is the contract between
`gateway/`, `cli/`, `agent-env/` and `infra/`. It extends
`docs/gateway-api.md`; authentication and error shape are the same.

Status: live. "Telegram inbox" in `infra/README.md` has the setup.

Bot messages call a conversation a thread.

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
   picks the topic, among that one person's conversations only, unless the
   person has picked one.
4. **State lives in the gateway.** A recreation of the pod deletes T3 threads.
   The gateway keeps the conversation and its recent transcript, so the runner
   can continue it in a new thread.
5. **One list of people.** Whoever may write to the inbox also has apps under
   their own subdomain ("Users' shares" in `docs/pages-api.md`), and the other way
   round if they have a Telegram account.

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
  It exits 0 even if the run then fails. With `--wait` it prints the same as
  `send` below, once the run has ended, with the same exit codes.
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

- `ap user add telegram:<id> --name <name>` (or a Bluesky user with
  `--telegram <id>`), `ap user rm <user>` and `ap inbox users` are owner commands.
- The owner can do the same in their own chat with the bot, before the person has
  written to it. Like every owner command, these do nothing in a forwarded message,
  whose text may be someone else's:
  - `/allow` opens Telegram's picker for the owner's chats and contacts, up to 10
    people at once. The bot gets their IDs and names. The button works once, for
    10 minutes.
  - `/allow <Telegram ID> [name]`, or `/allow me`.
  - `/allow <Bluesky handle or DID> [Telegram ID or me] [name]`. The gateway looks
    the handle up once at `public.api.bsky.app` and stores the DID. Without a
    Telegram account they cannot write to the bot; the answer offers a picker for
    it. `/allow <own handle> me` puts the owner's two accounts together.
  - A name typed here is the owner's. A name from Telegram is used only for someone
    who has none yet.
  - `/people` lists everyone (30 at most; `ap user list` has the rest), with Remove
    buttons that ask first. Entries with the
    same Telegram account are one person there and go together, while `ap user rm`
    removes one entry.

  A bot cannot write to someone who never pressed Start. They get the welcome only
  if they did, and otherwise learn the same from `/start`.
- When someone unknown sends `/start`, the owner gets their display name and
  numeric ID with Allow and Ignore buttons. Allow does what `ap user add` does, and
  `/allow` also works for someone ignored or removed. Each person can trigger this once,
  and at most 5 people a day in total. The sender gets one line saying the
  request was sent. Anything else from unknown people is dropped, unstored and
  unanswered.
- On being allowed, a person is told that an AI agent answers and that the
  bot's owner can read the conversation.
- Display names are chosen by the sender: strip control characters, cut to 64
  characters, send as plain text.
- `ap user rm` takes the person's apps and links down and takes effect at once:
  queued messages are deleted, active jobs lose their lease and no further reply
  is sent.
- The owner may allow their own ID. Their text that is not an owner command then
  goes to the inbox instead of "Unknown command".

Commands for allowed people: `/new [text]` starts a new conversation, `/threads`
lists the 10 latest open ones with buttons to switch, `/rename <name>` renames the
pinned conversation or else the latest, `/apps` lists their apps and links with
Remove buttons, `/help`. With repositories for apps switched on
(`docs/app-source.md`), also `/git`. Commands for the owner, added to the current
ones: `/inbox` lists people with their queued and running jobs, and has Pause
and Resume buttons; `/people` and `/allow` are under "People". While paused, messages are queued and not claimed.

Version 1 is text only. A message without text gets "I can only read text for
now". Edits are ignored.

Limits per person: 30 messages an hour, 50 a day, 20 waiting. Over a limit, the
message is refused with one notice per hour.

A runner with nothing to do asks for work all the time. If it has not for 15
seconds while a job runs, a person's first waiting message is answered with "The
agent is busy", and after 2 minutes with no job running with "The agent is
offline".

## Conversations

A conversation is one person and one topic. ID: `c` plus 10 characters of
`[a-z2-7]`, random. States: open, or closed after 14 days without a message.

The gateway routes a message itself, without a model, when:

1. it replies to a bot message or to an earlier message of the same person that
   belongs to a conversation (this also reopens a closed one);
2. it starts with `/new`;
3. a conversation is *pinned*: all other messages go there;
4. the person has no open conversation: a new one, titled with the first 60
   characters.

`/new` and the buttons of `/threads` pin a conversation. "Sort by topic" there
unpins it, and so does 14 days without a message. A reply to another
conversation goes there without changing the pin.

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
conversation, picks it in `/threads` or uses `/new`.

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
another `runner`. `history` is for a new thread: up to 20 earlier entries and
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
  job is retried after 30 seconds. After 3 attempts the person is told it failed
  (and if so, that a usage limit was the reason),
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

1. Write the person's folder, `/data/inbox/<person.id>`, with a `CLAUDE.md`
   rewritten before every run (below), and make it a T3 project if it is new.
2. With `thread_id`: `t3 thread send --wait`. Without one, or if T3 does not know
   it, `t3 thread start --wait`, titled `<name>: <title>`, with the history first.
   The same if the thread is archived or waits for an answer. Record a new thread when the command
   ends, also after a failed turn.
3. The prompt begins with `[inbox <job id>]` and the conversation ID, then the
   messages in a block marked as text from the person.
4. Heartbeat every 30 seconds until the turn ends or 30 minutes pass. Waiting for
   an answer counts as a failure.
5. `complete` with the final reply.

One command per answer, which waits, because every `t3` command costs CPU: about
1.4 seconds on a laptop, and about 17 were seen on france01. So an answer starts
that much later, and the waiting process holds about 150 MB. If the agent leaves a
background task behind, what it says after that task is not sent.

If the job was claimed before (`attempt` over 1), the runner first looks for
`[inbox <job id>]` in `t3 thread show`, and in the 5 last created threads of the
person's project if there is no `thread_id` or that thread cannot be used. If the message is there, it waits for that turn
instead of sending it again, looking every 15 to 60 seconds, since no `t3` command
waits for a turn that is already running. Background tasks may then hold a
finished reply back for up to 10 minutes. If that turn failed, it sends the
message again.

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

## Sharing

An agent answers with a page or an app like this. Nobody is asked first.

```
ap publish ./out --name <conversation-id>-<slug>
ap share <conversation-id>-<slug> --conversation <conversation-id>
ap share <conversation-id>-<slug> --conversation <conversation-id> --app <app>
```

The second line prints a public link, valid for 7 days (`--ttl-days 1..7`). The
third puts the page at the person's own address,
`https://<app>.<user>.<AP_SHARE_WILDCARD_DOMAIN>/`, until they remove it. `<user>`
is their name on the PDS, or their user id if they have no account there. The
agent puts the address in its reply.

`POST /v1/inbox/conversations/{id}/shares` with `{"page", "ttl_days"}` or
`{"page", "app", "replace"}` returns
the same body as `POST /v1/pages/{name}/shares`. Allowed when all of these hold,
else `403 forbidden`:

- the caller is `AP_INBOX_IDENTITY` and owns the page;
- the page name starts with `<conversation id>-`, so a page made for one person
  is not shared with another by mistake;
- the conversation's person is allowed;
- for a link: fewer than 20 inbox links were made in the last 24 hours;
- for an app: a `run` job of that conversation is active.

**Links** are token links only: no slug and no permanent link. The existing rules
hold: a link ends with its page, and republishing the page ends it, so share
again after publishing again.

**Apps** follow "Users' shares" in `docs/pages-api.md`, with its limits (`409
conflict`): 5 apps and 5 new addresses a week per person. The bot tells the
person the address, with a Remove button. Sharing the same page again updates the
app. If the address shows another page, which is always the same person's, the
answer is `409 conflict` unless `replace` is true. Someone on the list with both a
Telegram and a Bluesky entry gets the Telegram address.

The person sees and removes both with `/apps`. The conversation is stored with
the share: `/shares` and `ap share list` show it with the person's name, and the
owner can revoke it there. Sharing any other page still needs the owner, or with
`--user` that person's approval.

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

`GET /v1/inbox/people`, `PUT` and `DELETE /v1/inbox/pause`. Admin only, not
`viewer`. People are added and removed with `/v1/share-users` ("Users' shares" in
`docs/pages-api.md`).

- `GET` returns `{"paused": false, "people": [{"id", "telegram_id", "name",
  "status", "queued", "running", "created_at"}]}`. `telegram_id` is a number,
  `status` is `requested`, `ignored`, `allowed` or `denied`, `queued` counts
  messages and `running` counts jobs.
- The other two return `204`.

## Configuration

| Where | Variable | Default |
|---|---|---|
| gateway | `AP_INBOX_IDENTITY` | none: inbox off. `sa:agents-untrusted:agent` here |
| pod | `AP_INBOX` | off; `1` makes the entrypoint start the runner and restart it if it exits |
| pod | `AP_INBOX_CONCURRENCY` | `1`, for the pod's 2 GiB |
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
  subscription token. Since 2 January 2027 it does use a token of the owner's
  subscription, because the API credits ran out. Go back to a key before you
  allow other people.
- Shared pages and apps are written by an agent acting on outside input and appear
  on the owner's domains without anyone's approval. The limits, `/shares` and
  `/apps` limit that risk; they do not remove it. An agent misled by something it
  reads could publish for the person it is answering, and one that finds another
  person's conversation ID could publish for them while they are being answered.
- `ap user rm` stops the replies, not a turn that is already running: the `t3` command
  cannot interrupt one. It runs to its end in T3 and nobody is sent the result.
- Delivery is at-least-once. A crash between sending to T3 and Telegram's answer
  can repeat a reply.
- A recreation of the pod interrupts running jobs. They restart in a new thread
  with their history; files in `/data/inbox` are gone, published pages remain.
- While the weekly recreation is paused, only a recreation by hand deletes what the
  pod holds of a person: folder, T3 threads and Claude Code's transcripts. It stays after
  `ap user rm` and after the gateway's 30 days, and other people's agents can
  read it.
