# gateway

The agent-platform comms gateway: authenticates agents, enforces
default-deny messaging grants, sends outbound messages via Telegram and
email (Postmark or SMTP), takes page publishes and artifact uploads, which it
stores in S3 (Garage), and deploys agent services by committing Flux
HelmReleases to the services repository. Metadata lives in one SQLite
file. The HTTP API is specified in
[`../docs/gateway-api.md`](../docs/gateway-api.md),
[`../docs/pages-api.md`](../docs/pages-api.md) and
[`../docs/deploy-api.md`](../docs/deploy-api.md), the Telegram inbox in
[`../docs/inbox.md`](../docs/inbox.md), and PDS sign-in codes in
[`../docs/pds-login.md`](../docs/pds-login.md).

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

Pages and artifacts need S3. Without `AP_S3_ENDPOINT` those calls answer
`400 storage_unavailable` and everything else works. With a local Garage:

```sh
export AP_S3_ENDPOINT=http://127.0.0.1:3900 AP_S3_ACCESS_KEY=GK... AP_S3_SECRET_KEY=...
export AP_PAGES_BASE_URL=http://localhost:8081
tar -C ./site -czf site.tgz .
curl -H "Authorization: Bearer $AP_API_KEY" -H 'Content-Type: application/gzip' \
  -X PUT --data-binary @site.tgz localhost:8080/v1/pages/demo
curl -H "Authorization: Bearer $AP_API_KEY" -T notes.txt localhost:8080/v1/artifacts/notes.txt
```

Tests: `go test ./...`. They use fake providers, fake HTTP servers, an
in-process fake S3 (`internal/storage/s3test`, which checks SigV4
signatures), a fake GitHub (`internal/github/githubtest`), a fake
Kubernetes API and an in-memory cluster (`kube.Fake`), and a fake
Postgres connection, and never call Telegram, Postmark, GitHub, a real S3,
Kubernetes or Postgres.
`TestLiveS3` in `internal/storage` runs the S3 client against a real
server when `AP_TEST_S3_ENDPOINT`, `AP_TEST_S3_ACCESS_KEY`,
`AP_TEST_S3_SECRET_KEY` and `AP_TEST_S3_BUCKET` are set; it is skipped
otherwise.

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
| `AP_OWNER_TELEGRAM_USER_ID` | the chat id, if a private chat | the only user whose bot commands (`/share <page> [days]`) are answered |
| `AP_TELEGRAM_COMMANDS` | `on` | `off` stops polling the bot for commands (needed if anything else reads its updates) |
| `AP_TELEGRAM_API_URL` | Telegram's | a fake or local Bot API server for tests; must be a loopback IP address, since the token goes there |
| `AP_PDS_LOGIN_IDENTITY` | none | the PDS's identity, e.g. `sa:atproto:pds`; enables Telegram sign-in codes for the PDS (`docs/pds-login.md`) and needs the bot to answer commands |
| `AP_PDS_HANDLE_DOMAIN` | none | domain of the PDS's own handles, e.g. `pds.example.com`; people with an account there get apps at `<app>.<name>.<AP_SHARE_WILDCARD_DOMAIN>` ("Names" in `docs/pages-api.md`) |
| `AP_INBOX_IDENTITY` | none | identity that answers the Telegram inbox, e.g. `sa:agents-untrusted:agent`; enables the inbox and needs bot commands |
| `AP_EMAIL_PROVIDER` | `postmark` | `postmark` or `smtp` |
| `AP_EMAIL_TOKEN` | none | Postmark server token, or the SMTP password; enables the `email` channel |
| `AP_SMTP_HOST` | none | SMTP submission server, e.g. `smtp.protonmail.ch` (required with `smtp`) |
| `AP_SMTP_PORT` | `587` | `465` uses implicit TLS; every other port requires STARTTLS and refuses a server without it |
| `AP_SMTP_USERNAME` | the address in `AP_EMAIL_FROM` | SMTP user name (AUTH PLAIN) |
| `AP_EMAIL_FROM` | none | sender, e.g. `Agents <agents@example.com>` (required with a token) |
| `AP_OWNER_EMAIL` | none | owner's email address, or several separated by commas; owner emails go to all of them |
| `AP_OWNER_DEFAULT_CHANNEL` | first of telegram, email that has an owner address | channel used when a request omits `channel` |
| `AP_S3_ENDPOINT` | none | S3 base URL, e.g. `http://garage.garage.svc:3900`; enables pages and artifacts |
| `AP_S3_REGION` | `garage` | S3 region used for signing |
| `AP_S3_ACCESS_KEY` | none | S3 key id (required with an endpoint) |
| `AP_S3_SECRET_KEY` | none | S3 secret (required with an endpoint) |
| `AP_S3_PAGES_BUCKET` | `pages` | bucket the pages server reads |
| `AP_S3_ARTIFACTS_BUCKET` | `artifacts` | bucket for artifacts; must differ from the pages bucket |
| `AP_PAGES_BASE_URL` | none | page URLs are `<this>/<name>/`; required with an endpoint |
| `AP_ARTIFACT_MAX_BYTES` | `1073741824` (1 GiB) | largest artifact, in bytes |
| `AP_SERVICES_REPO` | none | `owner/name` of the services repository; enables services |
| `AP_SERVICES_REPO_BRANCH` | `main` | branch the release files are committed to |
| `AP_SERVICES_REPO_TOKEN` | none | GitHub token with contents read/write on that repository only (required with the repo) |
| `AP_FLUX_RECEIVER_URL` | none | Flux `Receiver` webhook URL, poked after each change; without it Flux syncs on its interval |
| `AP_IMAGE_ALLOW` | none | comma-separated image prefixes, e.g. `ghcr.io/<owner>/`; none means every image is refused |
| `AP_SERVICES_BASE_URL` | none | service URLs are `<this>/<name>/`, e.g. `https://svc.<tailnet>.ts.net` |
| `AP_SHARE_WILDCARD_DOMAIN` | none | parent of subdomain shares, `https://<slug>.<domain>/`; must not be in `AP_PUBLIC_DOMAINS` or cover the share host. Unset: `ap share --subdomain` is `400 storage_unavailable` |
| `AP_SHARE_USER_IDENTITIES` | none | comma-separated identities whose agents may ask a user added with `ap user add` to approve a share, e.g. `sa:agents-untrusted:agent` |
| `AP_SHARE_USER_CERTIFICATE` | none | cert-manager Certificate in namespace `agent-platform` that users' hosts are added to; none means something else provides their certificates |
| `AP_POSTGRES_ADMIN_URL` | none | `postgres://` admin URL of the shared Postgres; enables `database: true` |
| `AP_GITHUB_TOKEN` | none | read-only token for the protected-service commit check (public repos work without) |
| `AP_VIEWER_IDENTITIES` | none | comma-separated identity names that are `viewer`s, e.g. `sa:agent-platform:panel` |
| `AP_GITHUB_APP_ID` | none | numeric GitHub App id; with the key, enables `POST /v1/github/token` (`docs/github-app.md`) |
| `AP_GITHUB_APP_PRIVATE_KEY` | none | the App's private key, PEM (required with the id) |
| `AP_GITHUB_APP_REPOSITORIES` | none | JSON object `{"owner/repo": <installation id>}`; `"owner/*"` covers every repository of the owner except `AP_SERVICES_REPO`; a repository not covered is refused |

Startup fails on invalid values: a malformed hash, an unknown provider, a
default channel with no owner address, `AP_INBOX_IDENTITY` while bot commands
are off, an S3 endpoint without keys or
`AP_PAGES_BASE_URL`, a non-numeric artifact limit, a services repository
without its token, a GitHub App id without its key (or the reverse), an
unreadable App key or repository map, `AP_PDS_LOGIN_IDENTITY` without
the bot answering commands, `AP_SERVICES_REPO` in that map, an
image prefix without a path (`ghcr.io` alone would
also match `ghcr.io.evil.example`), or a malformed URL or viewer name.

## In the cluster

- ServiceAccount tokens are checked with TokenReview, audience
  `agent-platform-gateway`. The gateway's own ServiceAccount needs `create`
  on `tokenreviews` (`authentication.k8s.io`) and nothing else; infra grants
  exactly that in `infra/apps/gateway/rbac.yaml`.
- Agents mount a projected token with that audience and send it as the
  bearer token. Their identity is `sa:<namespace>:<serviceaccount>`.
- The image runs as uid 65532. Mount a writable volume at `/data` (for
  example with `fsGroup: 65532`). Use one replica: SQLite is single-writer.
- `/healthz` checks the database (not S3: an S3 outage should not restart
  the gateway, and messaging keeps working). `/metrics` is Prometheus text
  format, with metrics prefixed `ap_gateway_`. Neither needs auth, so keep
  `/metrics` off public routes.
- The gateway's S3 key needs read and write on both buckets. S3 is reached
  with path-style URLs and SigV4; streamed bodies are sent as
  `UNSIGNED-PAYLOAD`, so keep the endpoint in-cluster.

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
  `owner_command`, at most once per identity and command per hour. An
  agent asking to pin a page gets one too (`ap page pin <name>`).

## Pages and artifacts

- A publish streams the gzipped tar straight into S3 under a new
  generation (`sites/<name>/<generation>/...`), then overwrites
  `sites/<name>/current.json`, which is the switch the pages server reads,
  then deletes the other generations. Nothing touches the local disk.
- The archive is untrusted. Only regular files and directories are
  accepted; links, devices, absolute paths, `..` segments (a name such as
  `app..min.js` is fine), backslashes and control
  characters are refused. Limits: 100 MiB unpacked and 5000 files (from
  the tar headers, checked before the data is read), 128 MiB compressed,
  and 128 MiB decompressed tar stream, which stops gzip bombs. A failed
  publish deletes its partial generation and leaves the live page alone.
- Writes to one page name are serialised by an in-process lock, which is
  why the gateway must run as one replica.
- A sweep runs at startup and every 10 minutes: it deletes expired pages
  (current.json, then metadata, then files) and any files no page
  references (leftovers from a failed publish or delete).
- Artifacts are stored at `<identity>/<key>` and have no SQLite metadata;
  listing reads the bucket. Uploads stream: with a `Content-Length` the
  body goes to S3 in one PUT, and a chunked body goes up as a multipart
  upload in 8 MiB parts, so memory per upload stays at one part. A failed
  or oversized upload leaves the previous object in place. The `sha256` in
  the response is computed while streaming.
- Uploads and downloads get a one-hour read/write deadline instead of the
  server's 30 s/60 s defaults.
- Metrics: `ap_gateway_page_publishes_total{result}`,
  `ap_gateway_page_published_bytes_total`,
  `ap_gateway_pages_removed_total{reason}`,
  `ap_gateway_page_sweep_errors_total`, `ap_gateway_pages`,
  `ap_gateway_artifact_requests_total{op,result}`,
  `ap_gateway_artifact_bytes_total{direction}` and
  `ap_gateway_storage_errors_total{op}`.
- `ap_gateway_telegram_polls_total{result}` (`ok`, `error`) shows whether the
  bot's polling works: about six `ok` a minute when nobody writes.

## Services

- `PUT /v1/services/{name}` validates the spec field by field (strict JSON,
  image allow-list, port, size, env and secret names, volume, health
  path), checks ownership, protection, that every named secret is set,
  and creates the database if asked, then commits `services/<name>.yaml`
  and pokes Flux. The answer is `202` with `status: pending`.
- The release file is rendered from typed Go structs with a YAML encoder
  (`internal/service/release.go`). Namespace, chart, chart source and the
  installing ServiceAccount are constants; request data only reaches
  `spec.values`, and the tests feed it YAML document markers, anchors,
  tags, Helm template syntax and indentation tricks.
- Git holds which services exist and their spec; SQLite holds only the
  owner, the protected flag and the repository. Ownership survives a
  delete without `purge` so another identity cannot inherit the volume,
  database and secrets.
- Status is read live: the HelmRelease (and whether it already carries
  the values last committed; if not, `pending`), the Deployment, its pods
  and the namespace's events. Image pull errors, crash loops (with the
  last exit and event), container config errors and quota refusals are
  `failed` with that reason in `message`.
- Secrets live only in Secret `svc-<name>` in namespace `services`. The
  gateway logs key names, never values, and scrubs a value from an error
  before logging it. A change restarts the Deployment.
- `database: true` creates role and database `svc_<name>` with a random
  password (`internal/pgdb`, pure-Go `lib/pq`), revokes `CONNECT` from
  `PUBLIC` on it and on `postgres` and `template1`, and stores
  `DATABASE_URL` in the Secret. Later deploys keep the password; if the
  URL is gone from the Secret a new password is set. The password is sent
  inside `CREATE ROLE`/`ALTER ROLE`, so keep Postgres `log_statement`
  below `ddl`.
- Protected services: the image tag must be a full commit SHA, and
  GitHub's compare API must report it `behind` or `identical` to the
  repository's default branch.
- The services repository sits behind `servicerepo.Repo`; the GitHub
  Contents API implementation serialises its writes and caches file
  contents by blob SHA, so listing costs one call plus one per changed
  file.
- In the cluster the gateway needs, in namespace `services`: `get`/`list`
  on helmreleases, deployments, pods, pods/log and events; `get`,
  `create`, `patch` and `delete` on secrets (it only ever names
  `svc-<service>`); `patch` on deployments; `delete` on
  persistentvolumeclaims.
- Metrics: `ap_gateway_service_deploys_total{result}`,
  `ap_gateway_service_deletes_total{purge}`,
  `ap_gateway_services_repo_errors_total{op}`,
  `ap_gateway_service_secret_changes_total{op}`,
  `ap_gateway_service_database_ops_total{op,result}`,
  `ap_gateway_flux_receiver_pokes_total{result}`,
  `ap_gateway_kube_errors_total{op}`,
  `ap_gateway_commit_checks_total{result}` and `ap_gateway_services`.

## Telegram inbox

- The bot's poller commits an inbox message before it moves its offset past the
  update. If the write fails, it stops there and polls again from that update
  with backoff, so a broken database delays messages but does not lose them.
  Redelivered updates are recognised by chat and Telegram message ID.
- Jobs are not queued anywhere: a claim makes one from the oldest waiting
  message whose conversation (or person, for routing) has no open job. Leases
  and retries live in `inbox_jobs.due_at` and are looked at by claims only, so
  without a runner nothing expires.
- A waiting claim (`?wait=`) holds no transaction. New messages, finished jobs
  and Resume wake it, it looks again every 2 seconds for leases that ran out, and
  shutdown ends it.
- Every job call checks the lease and the person in the transaction that does
  the work. Outbound inbox messages are checked again right before sending, so
  after a denial only a send already in progress can still arrive.
- A long reply is stored as up to 4 messages, each waiting for the one before to
  leave the queue.
- The people of the inbox and the owner's list (`share_users`) are one list, kept
  in step in the same transaction: Allow adds to both, and removing someone takes
  apps and links down, after closing the inbox. If the bucket is down the
  person stays listed; repeat the command. `ap user add`, `ap user rm` and the
  bot's `/allow` and `/people` share `saveShareUser` and `removeShareUser`.
- Open pickers of `/allow` are in memory: after a restart the button says that it
  has expired.
- The sweep also deletes conversations, with their messages, jobs and replies,
  30 days after the last activity. It runs without S3 too. People stay on
  record, since their status keeps a refused person from asking again.
- Metrics: `ap_gateway_inbox_messages_total{result}`,
  `ap_gateway_inbox_jobs_total{kind,result}` and `ap_gateway_inbox_queued`.

### End-to-end test of the inbox

`internal/inboxe2e/run.sh` runs the gateway, the pages server, `agent-env`'s
entrypoint with `ap inbox run`, and the pinned T3 Code release in one container
without a network. Telegram, S3, the Kubernetes TokenReview and `claude` are
fakes; `claude` has no model and answers with the `#tags` it was ever shown,
which is how the test sees what each person's agent knows. It covers people and
threads side by side, replies, `/new`, pinned threads, access requests, links,
apps, pause, removal,
killed processes and the weekly recreation, and takes about nine minutes because
the 2-minute leases are real.

```sh
docker build -f agent-env/Dockerfile -t agent-env:dev .   # once, needs a network
gateway/internal/inboxe2e/run.sh                          # AGENT_ENV_IMAGE names another image
```

Any `agent-env` image with the pinned T3 release will do: `ap` and the
entrypoint come from the checkout. `go test ./...` skips this test, so CI does
not run it. Run it after changes to the inbox and before a T3 or Claude Code
update: the stand-in speaks the protocol T3 0.1.15 uses with Claude Code.

## Viewers

A `viewer` (an API key created with `kind: viewer`, or a name in
`AP_VIEWER_IDENTITIES`) may call every `GET` and `HEAD` endpoint and sees
what admin sees, including other identities' artifacts and service logs,
and secret names but never values. The exceptions are the inbox: who uses it
(`GET /v1/inbox/people` and `/v1/share-users`) and the text of its messages are the owner's only. Every other method is refused in the
authentication middleware before any handler runs. Routes declare their
access level in `server.routes()`; `viewer_test.go` fails when a route is
added without a viewer test sample.

## Layout

```
cmd/gateway         main, env config, `hash-key`
internal/auth       API keys, TokenReview client, Authenticator
internal/provider   Provider interface, Telegram, Postmark, SMTP
internal/server     HTTP handlers, grant rule, idempotency, retry sender,
                    page publish (tarball.go is the archive reader), sweep,
                    artifacts, services and secrets, Telegram commands and
                    inbox, PDS sign-in codes
internal/service    service spec, validation, HelmRelease rendering, status
internal/servicerepo  services repository: interface, GitHub, in-memory,
                    Flux receiver
internal/kube       minimal Kubernetes client for namespace services, fake
internal/pgdb       per-service Postgres databases
internal/github     GitHub REST: Contents API, commit reachability, GitHub App
                    installation tokens
internal/github/githubtest  in-memory fake GitHub for tests
internal/store      SQLite schema and queries
internal/storage    Bucket interface, minimal S3 client (SigV4, multipart)
internal/storage/s3test  in-memory fake S3 for tests
internal/metrics    minimal Prometheus registry
```

Adding a channel (Slack) means implementing `provider.Provider` and
registering it in `cmd/gateway`. Handlers don't change. Handlers use only
`storage.Bucket`, so another object store means another implementation of
that interface.
