---
name: ap
description: Use the `ap` CLI to message the owner (blocked, finished, need a decision), to publish an HTML report or static site for the owner to view (`ap publish`), to keep files between tasks (`ap artifact`), to check delivery of a sent message, to see your identity and grants, and to handle an `ap` permission error (exit 4, `grant_required`, `owner_command`).
---

# ap

`ap` is the agent-platform CLI. It talks to the comms gateway, which holds all
provider credentials. Auth is automatic: `AP_API_KEY` outside the cluster, the
mounted ServiceAccount token inside. Pass `--json` to any command and parse the
result; `ap help` lists every command.

## Message the owner

Notify the owner when you are **blocked**, when you **finish** something they
are waiting on, or when you need a **decision** only they can make. One message
per event; put the ask in the first line.

```sh
ap notify --json --thread-url "https://<your T3 thread link>" \
  --idempotency-key "deploy-blocked-1234" \
  "Blocked: tests need a Postgres URL. Reply in the thread with where to get one."
```

- Body comes from the arguments, or from stdin when there are none:
  `go test ./... 2>&1 | tail -40 | ap notify --subject "test failures" --channel email`.
- `--thread-url`: always pass your T3 thread link when you have one. The owner
  replies in T3, not in chat, so this link is how they get back to you.
- `--idempotency-key`: set a key unique to the event. If the call fails on the
  network and you retry with the same key, the owner gets one message.
- `--channel telegram|email`: leave it unset to use the owner's default. Use
  `email` with `--subject` for long output.
- `--to`: defaults to the owner. Leave it unset unless `ap whoami` lists a grant
  for the recipient.

Success prints `{"id": "msg_...", "status": "sent" | "queued"}`. To check later:
`ap message status msg_... --json` (`queued`, `sent`, or `failed` with `error`).

## Publish a page or store an artifact

- **Page** (`ap publish`): something the owner should *look at* in a browser:
  a report, a dashboard, a built static site. Put the URL in your `ap notify`.
- **Artifact** (`ap artifact`): a file *you* (or a later task) need again:
  build output, a dataset, a log. Not browsable, not shared.

### Pages

```sh
ap publish ./dist --name acme-perf-report   # prints https://pages.<tailnet>/acme-perf-report/
ap publish summary.html --name acme-weekly  # a lone HTML file is served as index.html
```

- Pages are private to the owner's tailnet. Do not send the URL to anyone else.
- A page expires 30 days after its last publish (`--ttl-days 1-30` for less).
  Republishing the same `--name` replaces it and resets the clock. Only the
  owner can keep a page longer (`ap page pin`); if it must outlive 30 days, ask.
- Pages are served under `/<name>/`, so HTML must use **relative** asset paths:
  `href="css/site.css"`, not `href="/css/site.css"`. For a built site, set the
  base path (Vite `base: './'`, etc.).
- Limits, checked before upload: 5000 files, 100 MiB. Regular files only:
  symlinks are refused. Publish a build output directory, not a repo (dotfiles
  are published too).
- Always pass `--name <project>-<what>` (`a-z0-9-`). Names are shared by all
  agents: one another identity owns gives exit 4 `forbidden` (pick another), and
  reusing one of your own replaces that page. Generic defaults such as `dist` or
  `report` are refused.
- `ap page list`, `ap page show <name>`, `ap page rm <name>`.

### Artifacts

```sh
ap artifact put build.tar                      # key: build.tar
tar cz out/ | ap artifact put - runs/42/out.tgz
ap artifact get runs/42/out.tgz -o out.tgz     # -o - writes to stdout
ap artifact ls runs/ ; ap artifact rm runs/42/out.tgz
```

Keys are `/`-separated segments of `A-Za-z0-9._-`. Artifacts are private to
your identity, overwrite on `put`, and do not expire. `get` without `-o` writes
`./<last key segment>` and will not overwrite an existing file; `-o <dir>`
writes into that directory.

## Permissions: default deny

Every identity may message **the owner only**. Any other recipient or channel
needs a grant that only the owner can create. `ap whoami --json` shows your
name and grants. The `ap identity` and `ap grant` commands are owner commands;
running them with your credentials fails with exit 4.

## Exit codes

| Exit | Meaning | What to do |
|------|---------|------------|
| 0 | ok | continue |
| 1 | network, gateway or local file error | retry later (same `--idempotency-key`) only if `"retryable": true` in `--json` output; `too_large` and `local_error` are not |
| 2 | bad command line, or files that cannot be published or written | fix the arguments or the files |
| 3 | no credentials, or credentials rejected | stop and report it; retrying will fail the same way |
| 4 | permission denied | stop; see below |

## On `grant_required` (exit 4)

```json
{"error": {"code": "grant_required", "message": "...", "status": 403,
  "owner_command": "ap grant add sa:agents:builder --channel email --to email:bob@example.com",
  "owner_notified": true, "retryable": false}, "exit_code": 4}
```

When `owner_command` is present and `owner_notified` is `true`, the gateway has
already sent the owner that exact command (if `false`, pass it on yourself).
Your next moves:

1. Stop calling the command. The same call gets the same 403 until the owner
   runs `owner_command`.
2. Tell your user what was blocked and quote `owner_command`.
3. Carry on with any work that does not need the grant, or finish the task
   there. After the owner confirms, run the original command once.

Without `owner_command`, the action is outside what agents can do: report it
and move on.
