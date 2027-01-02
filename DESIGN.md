# agent-platform design

A single-node Kubernetes platform that lets agents message the owner, publish
pages, deploy small services, and run as T3 Code environments. This file
records decisions already made. Do not reopen them; raise a question instead.

## Platform

- k3s on one cloud VPS (8 GB RAM, 8 cores, 1 TB disk). Bundled Traefik,
  Tailscale operator, Flux.
- Private things are tailnet-only; being on the tailnet is the authentication.
- Public things go through Cloudflare to `api.<domain>`, one path per service,
  rate limits at Traefik.
- This Git repo is the source of truth. Flux reconciles it. The cluster must be
  rebuildable from it.
- Storage: Garage (S3) for artifacts and pages, local-path volumes otherwise.
  No offsite backup of service data. The gateway's own state (SQLite, secrets)
  is copied nightly to an offsite bucket.
- Memory budget: ~2 GB platform, 1 GB deployed services, 3.5 GB main agent
  environment, 2 GB untrusted agent environment. Enforce with pod limits.
  zram swap on the node.

## Comms gateway (Go, SQLite)

- Outbound: Telegram and email first, Slack later. Notifications from cluster
  agents carry a deep link to their T3 thread. The owner replies in T3, not in
  chat.
- Identity: per-agent API keys outside the cluster; Kubernetes ServiceAccount
  tokens (verified with TokenReview) inside. No secrets mounted in-cluster.
- Permissions: every identity may message only the owner by default. Wider
  recipients or channels are grants that only the owner's admin key can make.
- Inbox: people the owner allows can message the bot, and an agent in
  `cluster-untrusted` answers, one T3 thread per person and topic
  ([docs/inbox.md](docs/inbox.md)). It can publish apps under their own
  subdomain without approval.
- Other inbound: for deployed services only. Each service gets
  `<service>@agents.<domain>` and optionally its own Telegram bot. The gateway
  holds provider credentials and forwards events to the service in-cluster.
  Inbound is filtered to the owner's accounts unless granted otherwise.

## `ap` CLI and skill

- One static Go binary (cgo off) with a Nix flake, plus a skill documenting it.
- Auth: `AP_API_KEY` outside the cluster, ServiceAccount token inside. Same
  commands in both places.
- Agent commands: `notify`, `publish`, `artifact`, `deploy`, `db`, `logs`,
  `status`.
- Owner-only commands: `grant`, `expose`, `secret set`, `identity add`,
  `protect`. No agent credential can run these.
- When an agent hits a permission wall, the error says to ask the owner and the
  gateway notifies the owner with the exact command to run.

## Pages

- `ap publish <dir>` returns a tailnet URL that outlives the thread. Pages
  expire after 30 days unless pinned.
- Public sharing: signed links with expiry and revoke, served from a separate
  public hostname and a separate file-server instance.

## Services

- `ap deploy` commits values for a shared `agent-service` Helm chart; Flux
  applies; the CLI waits for rollout and reports the real outcome.
- Images are built on GitHub Actions and pushed to GHCR. Prefer Go or Rust.
- Any branch's image is deployable by default. `protected` services accept only
  default-branch images. Public services start protected.
- State: stateless by default; SQLite on a volume on request; or a database in
  one shared in-cluster Postgres (plain StatefulSet) via `ap db create`.
- Secrets are set only by the owner, referenced by name, never readable by
  agents.
- PR previews: created by CI, tailnet-only, `<service>-pr-<n>`. They inherit no
  secrets or grants, get an empty database plus migrations and optional seed,
  sleep via Sablier after 15 idle minutes, and are deleted when the PR closes.
  Per-repo CI keys can deploy only that repo's services. No previews for forks.
- `--sleep` (Sablier) is available to private services. Public services stay
  always-on. No Knative or KEDA.

## Agents

- Two long-lived T3 servers in the cluster, linked to the owner's laptop:
  - `cluster-main`: GitHub repos, token can push branches and open PRs, cannot
    push to default branches.
  - `cluster-untrusted`: inbound email, the Telegram inbox and heavy browsing.
    No repo write access, no reach into the rest of the cluster
    (NetworkPolicy), comms to owner only, plus replies to inbox messages.
- Worktrees are wiped on task completion; the untrusted pod is recreated on a
  schedule (paused for a trial, see `infra/README.md`).
- Model credentials are separate from the laptop's login.

## Panel and observability

- Read-only panel: tailnet with no login, and a public hostname behind Bluesky
  OAuth allowing one account.
- VictoriaMetrics and VictoriaLogs, 14 days, scraping pod `/metrics` directly
  (never through Traefik, so scrapes do not wake sleeping services).
- Telegram alert on crash-loop; weekly digest of everything running.

## Build order

1. Cluster base, gateway with outbound messaging, `ap` CLI and skill.
2. `ap publish` and artifacts.
3. The two T3 environments.
4. `ap deploy` with chart, secrets, grants, databases.
5. Public exposure, share links, previews with Sablier, service inbound, panel,
   observability, then Slack.

Deferred: Tangled, scale-to-zero for public services,
standing staging, offsite DB backup, a second node.

## Repo layout

```
gateway/   Go module: the comms gateway
cli/       Go module: the `ap` binary
pages/     Go module: the read-only pages server
agent-env/ image for the in-cluster T3 Code environments
panel/     Go module: the read-only owner panel
skill/     the agent skill that documents `ap`
infra/     node bootstrap, Flux layout, charts and manifests
docs/      contracts shared between components, and the wiki (Home.md)
flake.nix  builds `ap` and the gateway
```

`gateway/`, `cli/` and `pages/` are separate Go modules. The contracts between
components are `docs/gateway-api.md` (step 1), `docs/pages-api.md` (step 2) and
`docs/agent-env.md` (step 3), `docs/deploy-api.md` (step 4) and
`docs/panel-observability.md` (step 5, first half); change them there first.
