# Telegram inbox for cluster-untrusted

Selected people message the owner's existing Telegram bot. Each message becomes
a turn in a T3 thread in `cluster-untrusted`, with one thread per person and
topic, and the answer comes back in Telegram. This file is the contract between
`gateway/`, `cli/`, `agent-env/` and `infra/`. It extends
`docs/gateway-api.md`; authentication and error shape are the same.

Status: tested end to end without a real model or real Telegram, not deployed.
"Telegram inbox" in `infra/README.md` says how to go live.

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
4. **State lives in the gateway.** The weekly recreation deletes T3 threads.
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
- When someone unknown sends `/start`, the owner gets their display name and
  numeric ID with Allow and Ignore buttons. Allow does what `ap user add` does. Each person can trigger this once,
  and at most 5 people a day in total. The sender gets one line saying the
  request was sent. Anything else from unknown people is dropped, unstored and
  unanswered.
- On being allowed, a person is told that an AI agent answers and that the
  bot's owner can read the conversation.
- Display names are chosen by the sender: strip control characters, cut to 64
  characters, send as plain text.
- `ap user rm` takes the person's apps and links down and takes effect at once:
  queued messages are deleted, active jobs lose their lease and no further reply
  is sent. Phones they paired are signed out by the runner, within a minute or two.
- The owner may allow their own ID. Their text that is not an owner command then
  goes to the inbox instead of "Unknown command".

Commands for allowed people: `/new [text]` starts a new conversation, `/threads`
lists the 10 latest open ones with buttons to switch, `/rename <name>` renames the
pinned conversation or else the latest, `/apps` lists their apps and links with
Remove buttons, `/help`. Commands for the owner, added to the current
ones: `/inbox` lists people with their queued and running jobs, and has Pause
and Resume buttons. While paused, messages are queued and not claimed.

With "T3 Code on a phone" (below) turned on there is also `/mobile`.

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
`https://<app>.<user id>.<AP_SHARE_WILDCARD_DOMAIN>/`, until they remove it. The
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

## T3 Code on a phone

Off by default. People of the inbox can use the T3 Code app on the
`cluster-untrusted` server, without the tailnet, to start threads and switch
between them. "T3 Code on phones" in `infra/README.md` turns it on.

### What each person sees

T3 has no users. A paired phone gets scopes for kinds of calls, and none of them
is limited to a project or a thread (0.1.15; the scopes are the same in 0.1.18
and in the nightly of 2026-12-31). So **everyone who pairs sees everything on that
server**:

- the name, project and every conversation of everyone the bot answers, also of
  those who only use Telegram, and the threads the owner has there;
- everyone's files, and any other file the server can read, such as the gateway
  token and T3's signing keys. The model key is in no file, but any agent there
  can print it. All of this an agent can read for a Telegram user already;
- they can write in anyone's thread, stop it, rename it or delete it.

They do not get T3's terminal, its settings or the list of paired devices. That
keeps the app simple and is not a boundary: whoever may start an agent with full
access can have it run any command. T3's `SECURITY.md` says so too. The welcome
message and `/help` tell people that others can read along.

One T3 server per person would separate them. An idle one takes 200 to 250 MiB,
and each open agent at least 115 MiB more ("What this does not protect").

### Getting in

`/mobile` makes a `pair` job. The runner makes the person's project if they have
none yet, and a one-time code valid for 15 minutes:

```
t3 auth pairing create --json --label=inbox:<person.id> --ttl=15m \
  --scope=orchestration:read --scope=orchestration:operate --scope=filesystem:read
```

The gateway sends the code and `AP_INBOX_T3_URL` to the person and stores
neither. The app has no link that fills them in: its store versions ignore the
address and code in one, on purpose. At most 10 codes a day per person.

Without `filesystem:read` the app would show no images or files, and would warn
that the pairing is from an old version.

### Getting out

`ap user rm` makes an `unpair` job for whoever ever sent `/mobile`. T3 puts a
code's label on the session it is exchanged for, whatever name the phone gives
itself, so the runner revokes the unused codes and the sessions labelled
`inbox:<person.id>`. T3 closes their connections at once. Until that is done
`ap inbox users` shows the person with 1 running. The job is repeated until it
works; after three failures the owner gets a message with the commands to do it
by hand. `/mobile` waits for it if the person is let in again.

It does not undo what they did: threads they started go on, and an agent they
asked to could have made a session with another label. If you removed someone
because you no longer trust them, recreate the environment (`infra/README.md`,
"Weekly recreation of cluster-untrusted").

### Threads in the app

- The app and the bot share the project, not the conversations. The app shows the
  bot's threads, and the person can go on in one, but what is said there is not
  sent to Telegram. The agent knows it at the next Telegram message, unless the
  thread is new by then. Threads started in the app do not appear in `/threads`.
- The limits per person count Telegram messages only. In the app nothing limits
  how much someone sends, how many agents run at once or which model they use.
  What does: the API key's spend limit, and the pod's memory, which kills every
  agent in the pod when it runs out.
- `ap share --conversation` needs a conversation, and an app also a running job
  for it. A thread from the app has neither, so its agent cannot publish; the
  `CLAUDE.md` has it send the person to Telegram.
- No push notifications: T3 sends them through T3 Connect only, to the account
  the server is linked to.
- The weekly recreation deletes the threads started in the app, and signs every
  phone out. People then add the environment again with a new code. Bot
  conversations go on as before.

### Jobs

`pair` and `unpair` jobs have a queue of their own, so that they never wait for an
agent's turn and pausing the inbox does not hold up a removal. The runner takes
them if `AP_INBOX_MOBILE=1`, one at a time.

- `POST /v1/inbox/access/claim`: like `/v1/inbox/claim`. The job has only
  `person` besides `job`.
- `POST /v1/inbox/jobs/{id}/access` finishes either: `204`. A `pair` job with
  `{"code", "expires_at"}`, which sends the code, an `unpair` job without.
- `heartbeat` and `fail` work as for the others, except that an `unpair` job does
  not need an allowed person and is never given up.

### Checked against T3 0.1.15

With the release binary behind Traefik 3.7.16, TLS, the route rule of
`infra/agents/untrusted-mobile` and a script that follows the app's own exchange
(`packages/client-runtime/src/authorization/remote.ts`):

- Pairing, reading, starting a thread and writing in another person's all work
  over HTTPS and WebSocket; the terminal and the device list are refused. A code
  works once.
- Traefik sends `X-Forwarded-Proto: wss` with a WebSocket. T3 only knows `https`
  there and refuses the app's signed request (`request_mismatch`), so the route
  sets the header.
- Revoking a session closed its open WebSocket at once; the next request got 401.
- `t3 auth session list` prints `connected: false` for every session, because it
  is another process than the server.
- T3 sends something on every WebSocket every 20 seconds, so a proxy does not
  take it for idle.

Not checked: the real app on a phone, Cloudflare in front, and a real model.

### Why not another way

| | |
|---|---|
| T3 Connect (T3's relay) | Everyone would have to sign in to the owner's T3 account, and would see every server on it. The only one with notifications |
| T3 guest links | One thread, in a browser, for 24 hours, each message approved by the owner. Needs T3 Connect |
| Tailscale | Decided against: no tailnet access |
| A proxy that hides other people's threads | It would have to understand T3's whole WebSocket protocol, about 200 calls that change with each release, and an agent could still read everything |
| One T3 server per person | Real separation, for 200 to 250 MiB each and a hostname, volume, identity and runner per person |

## Storage

One migration adds people, conversations, inbox messages and jobs, a
conversation reference on `messages` and on `page_shares`, and the paused flag.
Another adds to people whether they ever asked for a pairing code.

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
| pod | `AP_INBOX_CONCURRENCY` | `1`, for the pod's 1.5 GiB |
| pod | `AP_INBOX_PROVIDER`, `AP_INBOX_MODEL` | `claudeAgent`, `claude-sonnet-5-5` |
| pod | `AP_INBOX_ROUTER_MODEL` | `haiku` |
| gateway | `AP_INBOX_T3_URL` | none: no `/mobile`. The T3 server's public HTTPS address |
| pod | `AP_INBOX_MOBILE` | off; `1` makes the runner take `pair` and `unpair` jobs |

Setting `AP_INBOX_IDENTITY` with bot commands off is a startup error. No
NetworkPolicy change is needed: the pod already reaches the gateway.

## What this does not protect

**People are separated in context, not by a security boundary.** Every agent in
the pod runs as the same user with the same gateway token. A person who gets
their agent to misbehave could make it read other people's folders and T3
threads, or call the inbox API as the runner. Allow only people whom you would
trust with each other's messages. A hard boundary needs a pod and identity per
person; the API would not have to change for that. With "T3 Code on a phone" on,
reading each other's messages takes no misbehaving agent: the app shows them.

- An agent can read the pod's model credential and has internet access. Use a
  key with a spend limit that is used for nothing else, not the Claude
  subscription token.
- Shared pages and apps are written by an agent acting on outside input and appear
  on the owner's domains without anyone's approval. The limits, `/shares` and
  `/apps` limit that risk; they do not remove it. An agent misled by something it
  reads could publish for the person it is answering, and one that finds another
  person's conversation ID could publish for them while they are being answered.
- `ap user rm` stops the replies, not a turn that is already running: the `t3` command
  cannot interrupt one. It runs to its end in T3 and nobody is sent the result.
- Delivery is at-least-once. A crash between sending to T3 and Telegram's answer
  can repeat a reply.
- The weekly recreation interrupts running jobs. They restart in a new thread
  with their history; files in `/data/inbox` are gone, published pages remain.
