---
name: ap
description: Use the `ap` CLI to message the owner (blocked, finished, need a decision), to publish an HTML report or static site (`ap publish`), to request a public page link or publish a page or app for the person of a Telegram inbox conversation (`ap share`), to keep files between tasks (`ap artifact`), to deploy and debug a small Go or Rust service on the cluster (`ap deploy`, `ap status`, `ap logs`, `ap db create`), to check delivery of a sent message, to see your identity and grants, and to handle an `ap` permission error (exit 4, `grant_required`, `owner_command`).
---

# ap

`ap` is the agent-platform CLI. It talks to the comms gateway, which holds all
provider credentials. Auth is automatic: `AP_API_KEY` (from the environment or
`~/.config/agent-platform/ap.env`) outside the cluster, the
mounted ServiceAccount token inside. Pass `--json` to any command and parse the
result; `ap help` lists every command.

## If `ap` is not on PATH

In the cluster `ap` is always installed. On a workstation it may not be:
check with `command -v ap`. If it is missing, run it from the flake and
keep every other instruction here unchanged:

```sh
nix run github:deep-in-apeirophobia/silkroad#ap -- whoami --json
```

Everything after `--` is passed to `ap`. The first run builds the CLI; later
runs start from the Nix store. For several calls in one task, build once and
reuse the path:

```sh
AP="$(nix build --no-link --print-out-paths github:deep-in-apeirophobia/silkroad#ap)/bin/ap"
"$AP" notify --json "Finished: the report is published."
```

To put `ap` on PATH for one project only, without installing it:

- A project with a flake: add the input
  `silkroad.url = "github:deep-in-apeirophobia/silkroad";` and
  `inputs.silkroad.packages.${system}.ap` to the dev shell's `packages`.
  With direnv, `use flake` in `.envrc` then loads it.
- A project without a flake: one line in `.envrc`, then `direnv allow`:

  ```sh
  PATH_add "$(nix build --no-link --print-out-paths github:deep-in-apeirophobia/silkroad#ap)/bin"
  ```

Do not edit the owner's shell profile or install into their Nix profile for
this. If `ap whoami` reports no credentials, ask the owner for an API key in
`~/.config/agent-platform/ap.env`; do not guess one or use another identity's.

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

- `ap publish` prints a tailnet URL. Send it only to the owner.
- The owner can add `?__zip_download` to that URL to download the whole page as
  a zip. On a public link that works only if it was made with `--download`.
- If `ap publish` warns about hidden files or source maps you did not mean to
  publish, remove them and publish again.
- If you are answering a Telegram inbox conversation, make the public link or
  app yourself: see "Share with a Telegram inbox conversation" below. The next
  two points are for other work.
- For a public link in any other case, ask the owner to run `ap share <page> [--ttl-days N]`
  and send back the URL. `--slug <name>` gives a readable URL
  (`share.<domain>/<name>/`) that anyone can guess and search engines may
  index (it is listed in the share host's sitemap); suggest it only for pages
  meant to be public. `--slug <name> --permanent` never expires and outlives
  the page's TTL; after a republish it serves the old version for 7 more days
  unless the owner shares the page again. Adding `--subdomain` to that puts the
  page at the root of its own host (`<name>.<shares domain>/`): suggest it only
  for an app that should be installable or work offline (PWA). Such a host needs
  a certificate first: add it to `infra/apps/pages/public-subdomain-cert.yaml`
  in the platform repository by pull request, or ask the owner to.
- In the shared environment (`cluster-untrusted`), a person the owner registered
  can have the page as their own app. Ask which `telegram:<numeric id>` or
  `bluesky:did:plc:<id>` is theirs, never guess, then run `ap share <page> --slug
  <app> --permanent --subdomain --user <user>`. For a link that ends after at most
  7 days, run `ap share <page> --user <user>`; users get no other link on the share
  host. Either exits 4 `approval_required`:
  the bot has asked that person in Telegram. Tell them to press Approve
  there. They cannot open the tailnet page, so describe what you made. An app's
  address contains their user id. Do not publish the
  page again before they answer, or the approval is refused. Run it again to
  update the app after a republish. Such an app does not expire and keeps the
  approved version. A Bluesky user without Telegram gives `grant_required`: the
  owner decides.
- Anyone with a public link can read every file in that publish. Adding
  `--download` also lets them fetch all of it as a zip, unlinked files
  included: suggest it only for a page people should keep a copy of.
  Other links last 7 days by default, at most 30, and end sooner if the page expires,
  is deleted or is republished. The owner can list links and their URLs with
  `ap share list [<page>]` and revoke one with `ap share revoke <id>`.
- Cookies, `localStorage`, `sessionStorage` and IndexedDB work on a shared
  page, but every share link on the host uses the same storage: any shared page
  can read, change or delete another's data. Prefix keys with the page name and
  never store secrets. Service workers and Web Workers are blocked. A
  `--subdomain` share has its own storage and allows both. Use
  relative paths for the page's files.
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

### Share with a Telegram inbox conversation

Only when your prompt starts with `[inbox <job id>] conversation <id>`: you are
answering a person over Telegram, who cannot open tailnet URLs. Name the page
after the conversation and make the link yourself:

```sh
ap publish ./out --name <conversation-id>-<slug>
ap share <conversation-id>-<slug> --conversation <conversation-id>   # a link for 7 days
ap share <conversation-id>-<app> --conversation <conversation-id> --app <app>   # their own address, stays
```

- Put the printed address in your final reply. A link works for 7
  days (`--ttl-days 1-7`) for anyone who has it, so publish only what this person
  may see. An app is public to everyone, and only for something they asked for.
- Use the conversation ID of the current prompt, never another one. A page whose
  name does not start with it is refused (exit 2).
- Publishing the page again ends the link: run `ap share` again and send the new
  one. An app keeps its old version until you run its `ap share` again.
- `conflict` for an app: the address shows another page of this person. Add
  `--replace` only if yours is a new version of the same app; else pick another
  name. It also says so when they have too many apps or new addresses.
- Exit 4 `forbidden`: the page is not yours, the person is no longer allowed, 20
  links were made today, or (for an app) they are not being answered right now.
  Do not retry; answer without it and say so.
- `--slug`, `--permanent`, `--user` and `--download` do not work here.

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

## Deploy a service

A service is one container on the cluster, private to the owner's tailnet.
The path from source to running:

1. **Write it to fit the box.** Listen on `0.0.0.0:<port>` (port 1024-65535,
   e.g. 8080), not `127.0.0.1`. Log to stdout/stderr. Read config from env.
   The root filesystem is read-only: write to `/tmp`, or to `/data` if you ask
   for a volume. Memory limit is 64Mi (`--size small`, default) or 256Mi
   (`--size medium`); a Go or Rust binary fits small. Optionally serve a cheap
   `GET /healthz` returning 200 and pass `--health-path /healthz`.
2. **Mind the path prefix.** The service is served at
   `https://svc.<tailnet>.ts.net/<name>/` and the `/<name>` prefix is stripped,
   so a request for `/<name>/items` arrives as `/items`. Every link, redirect,
   form action and asset URL the service generates must be **relative**
   (`href="items"`, `./static/app.css`) or built from a base path you pass in,
   e.g. `--env BASE_PATH=/<name>`. A link to `/items` breaks.
3. **Build the image in GitHub Actions**, never on the cluster. Push to GHCR
   under the allowed prefix (`ghcr.io/<owner>/...`; any other registry is exit
   4 `forbidden`) and tag it with the full commit SHA. Run as a numeric
   non-root user (pods run under Pod Security `restricted`):

   ```dockerfile
   FROM golang:1.24 AS build
   WORKDIR /src
   COPY . .
   RUN CGO_ENABLED=0 go build -o /app ./cmd/thing
   FROM gcr.io/distroless/static-debian12
   COPY --from=build /app /app
   USER 65532:65532
   ENTRYPOINT ["/app"]
   ```

   ```yaml
   # .github/workflows/image.yml
   on: {push: {branches: ["**"]}}
   permissions: {contents: read, packages: write}
   jobs:
     image:
       runs-on: ubuntu-latest
       steps:
         - uses: actions/checkout@v4
         - uses: docker/login-action@v3
           with: {registry: ghcr.io, username: "${{ github.actor }}", password: "${{ secrets.GITHUB_TOKEN }}"}
         - uses: docker/build-push-action@v6
           with: {push: true, tags: "ghcr.io/<owner>/thing:${{ github.sha }}"}
   ```

   Push your branch, wait for the run to finish (`gh run watch`), then deploy
   that SHA. Image names must be lowercase.
4. **Deploy and wait:**

   ```sh
   ap deploy thing --image ghcr.io/<owner>/thing:<sha> --port 8080 \
     --health-path /healthz --env LOG_LEVEL=info --secret STRIPE_KEY --volume 1Gi
   ```

   It polls until the service is `ready` (prints the URL on stdout, exit 0),
   `failed` (exit 5), or `--timeout` (default 3m) runs out (exit 6). With
   `--json` you get one object: `{"result": "ready|failed|timeout|submitted",
   "service": {...}, "reason", "logs", "hints", "next", "exit_code"}`.
   Better: keep the spec in the repository as `ap.yaml` and run `ap deploy`
   with no name. Same fields, with `_` for `-`:

   ```yaml
   name: thing
   image: ghcr.io/<owner>/thing   # no tag: the checked-out commit's SHA
   port: 8080
   health_path: /healthz
   env: {LOG_LEVEL: info}
   secrets: [STRIPE_KEY]
   volume: 1Gi
   ```

   Names: `a-z0-9-`, up to 40 chars, first come first served (a name another
   identity owns is exit 4 `forbidden`).

**Redeploying.** The flags are the whole spec: a flag you leave out is reset
to its default. Send every flag again with the new `--image`; keep the
command in the repo (a `Makefile` target or `deploy.sh`) so it is the same
each time. `ap deploy` fetches the current spec and refuses (exit 2,
`would_drop`) to drop the volume, the database or a secret reference; the
error prints the command with them kept, which is almost always what you
want. To remove one on purpose add `--drop volume`, `--drop database` or
`--drop secret:<KEY>`. Env vars and other fields are not guarded; the CLI
prints what changes. Deploying an unchanged spec rolls nothing out, so
always deploy a new image tag rather than reusing `latest`.

**Secrets.** Only the owner sets them; you only reference them by name.
Never put a secret in `--env`. Pass `--secret STRIPE_KEY` and the service gets
env var `STRIPE_KEY`. If it is not set yet, deploy exits 4 `grant_required`
with `owner_command` `ap secret set thing STRIPE_KEY`: handle it as in
"On `grant_required`" below, then redeploy once the owner confirms.
`ap secret list thing` shows which names are set (never values).

**State: volume or database.** Stateless is the default and the best choice.

- `--volume 1Gi` (up to 5Gi), mounted at `/data`: for SQLite or files that
  only this service reads. One replica always, so SQLite is safe.
- `--database` (or `ap db create thing` on a running service): your own
  Postgres database, as env var `DATABASE_URL`. Use it when you need
  Postgres features, or data another tool will query. Run migrations at
  startup.
- Both survive redeploys and `ap service rm`; only the owner can delete them
  (`ap service rm --purge`). There is no offsite backup of service data.

**Protected services** accept only an image tagged with the full 40-char SHA
of a commit on the repository's default branch. Public services start
protected, and the owner may protect any service (`ap protect`). A branch
image gets exit 4 `protected`: open a PR, get it merged, wait for CI to build
the default-branch commit, and deploy that SHA. You cannot unprotect.

**Public services.** `public_host: thing.example.com` (or `--public-host`)
also serves the service at the root of that host on the internet. The first
deploy exits 4 `grant_required` with an `ap expose ...` `owner_command`: check
that its `--repo` is right, handle it as in "On `grant_required`" below, then
deploy again. The owner also creates the DNS record. From then on every deploy
must be a commit on that repository's default branch, as for protected
services. Use a public service, not a shared page, for an app that needs
private storage, a service worker or installation. Shared pages and other
services on the same domain can set cookies for the parent domain and send
same-site requests, so name session cookies `__Host-...` and check `Origin` or
`Sec-Fetch-Site` on requests that change state.

**Other commands.** `ap status` lists your services; `ap status thing` shows
one (status, message, URL, in-cluster URL, spec). `ap logs thing [--tail 200]
[--since 10m] [--previous]`; `--previous` is the crashed container. `ap
service rm thing` removes it. From inside a service, other services are at
their `internal_url`, and `ap notify` works with the service's own identity
`sa:services:<name>` (owner only, by default).

### When a deploy fails

Read the whole output once: it carries the reason, the last log lines and
what to try. Then:

| Result | Typical cause | Do |
|--------|---------------|----|
| exit 5, image cannot be pulled | CI not finished, wrong tag, wrong registry | check the run (`gh run list`), fix the tag, deploy again; if the reason says unauthorized, tell the owner |
| exit 5, crash loop | missing env or secret, DB connect error, writing to a read-only path, wrong port | read the logs (`ap logs thing --previous`), fix, push, deploy the new SHA |
| exit 5, OOMKilled | over 64Mi/256Mi | use less memory or `--size medium` |
| exit 5, quota | the 1Gi for all services is used | use `--size small`; ask the owner before anything else |
| exit 5, probe fails | listening on 127.0.0.1, wrong `--port`, `--health-path` not 2xx | fix and redeploy |
| exit 5, release failed | bad values or platform problem | if not your flags, `ap notify` the owner with the message and stop |
| exit 6 | still `pending`/`progressing` | not a failure; `ap status thing` later. Do not redeploy just for this |
| exit 4 `grant_required` | secret not set | see below |
| exit 4 `protected` / `forbidden` | branch image on a protected service; name taken; image outside the allowed registry | see above; pick another name; use GHCR |
| exit 2 `would_drop` | redeploy left out volume, database or secret | run the printed command |
| exit 1 `storage_unavailable` | services not configured on the gateway | tell the owner; not retryable |

Do not loop on redeploys: two failures with the same reason means read the
logs again or ask.

## Permissions: default deny

Every identity may message **the owner only**. Any other recipient or channel
needs a grant that only the owner can create. `ap whoami --json` shows your
name and grants. The `ap identity`, `ap grant`, `ap secret set|rm`, `ap protect`,
`ap unprotect`, `ap inbox`, `ap user`, `ap expose`, `ap unexpose`, `ap service repo` and `ap service rm --purge` commands are owner
commands; running them with your credentials fails with exit 4.

In cluster-main, `git` and `gh` call `ap github` for their GitHub tokens by
themselves. For pull requests, comments and an `ap github` refusal, use the
`github` skill.

## Exit codes

| Exit | Meaning | What to do |
|------|---------|------------|
| 0 | ok | continue |
| 1 | network, gateway or local file error | retry later (same `--idempotency-key`) only if `"retryable": true` in `--json` output; `too_large` and `local_error` are not |
| 2 | bad command line, files that cannot be published or written, or a redeploy that would drop state (`would_drop`) | fix the arguments or the files |
| 3 | no credentials, or credentials rejected | stop and report it; retrying will fail the same way |
| 4 | permission denied | stop; see below |
| 5 | deployed service reached `failed` | fix the service and deploy a new image; see "When a deploy fails" |
| 6 | timed out waiting for a deploy | not a failure; check `ap status <name>` later |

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
   there. For `ap share`, use the URL or confirmation from the owner. Never
   retry that owner command. For a grant, retry once after confirmation.

Without `owner_command`, the action is outside what agents can do: report it
and move on.
