# Components

[Home](../Home.md) › [Architecture](Overview.md) › Components

Every deployable piece, what it is for, and where it lives. Images built
from this repository are pushed to `ghcr.io/deep-in-apeirophobia/silkroad-<component>`
and pinned by full commit SHA in the matching kustomization.

## Built in this repository

| Component | Source | Namespace | Reached at | Memory limit | State |
|---|---|---|---|---|---|
| **gateway** | `gateway/` (Go) | `agent-platform` | in-cluster `gateway.agent-platform:8080`, tailnet `gateway` | 192Mi | SQLite on PVC `gateway-data` |
| **ap** CLI | `cli/` (Go, static) | in the agent image and on workstations | runs locally | – | config in `~/.config/agent-platform/ap.env` |
| **pages** | `pages/` (Go) | `agent-platform` | tailnet `pages` | 64Mi | none, reads bucket `pages` |
| **pages-public** | same image, `PAGES_MODE=public` | `agent-platform` | `share.<domain>` through Cloudflare and Traefik | 64Mi | none |
| **panel** | `panel/` (Go) | `agent-platform` | tailnet `panel` | 64Mi | none |
| **agent-env** | `agent-env/` (image: T3 Code, Claude Code, gh, ap) | `agents-main`, `agents-untrusted` | tailnet `t3-main`, `t3-untrusted` | 3584Mi, 1536Mi | `/data` volume |
| **ap and nix skills** | `skill/ap/`, `skill/nix/` | copied into agent homes (Claude Code and Codex) | – | – | – |
| **agent-service** chart | `infra/charts/agent-service` | `services` (one release per service) | tailnet `svc/<name>/` | 64Mi small, 256Mi medium | optional PVC, optional database |
| **crashloop-alerter** | `infra/observability/crashloop-alerter` (shell) | `observability` | – | 16Mi | open incidents in an emptyDir |

## Third-party pieces

| Component | Role | Namespace | Memory limit |
|---|---|---|---|
| k3s v1.36 | Kubernetes distribution, with embedded NetworkPolicy controller | node | – |
| Flux v2.10 | GitOps: applies this repo and the services repo | `flux-system` | – |
| Tailscale operator | creates one tailnet proxy per tailnet Ingress | `tailscale` | – |
| Traefik (bundled with k3s) | `svc` routing on a tailnet-only entry point; share and public service routes on 443 | `kube-system` | – |
| Garage v2.6 | single-node S3: buckets `pages` and `artifacts` | `agent-platform` | 128Mi |
| PostgreSQL 19 | one shared instance, one database per service | `agent-platform` | 256Mi |
| VictoriaMetrics | metrics store and scraper, 14 days | `observability` | 128Mi |
| VictoriaLogs | logs store, 14 days, 20 GiB cap | `observability` | 128Mi |
| vmauth (`query-gateway`) | read-only front for both stores, tailnet `monitoring` | `observability` | 32Mi |
| kube-state-metrics | pod restarts and waiting reasons | `observability` | 48Mi |
| Fluent Bit | log collector DaemonSet, no parsing | `log-collector` | 48Mi |
| cert-manager | certificate for the public share hosts | node (pre-existing) | – |

## Component relationships

```mermaid
flowchart LR
    cli["ap CLI"] -->|HTTPS JSON /v1| gw["gateway"]
    panel["panel"] -->|GET as viewer| gw
    alert["crashloop-alerter"] -->|POST /v1/messages| gw

    gw -->|S3 read/write| garage[("Garage")]
    pages["pages"] -->|S3 read pages| garage
    pub["pages-public"] -->|S3 read pages| garage

    gw -->|create role and db| pg[("Postgres")]
    gw -->|Contents API| svcrepo["services repo"]
    gw -->|Receiver webhook| flux["Flux"]
    gw -->|read status, write svc-* Secrets| kube["Kubernetes API<br/>namespace services"]
    gw -->|TokenReview| kubeauth["Kubernetes API<br/>authentication"]
    gw -->|App installation tokens,<br/>commit checks| gh["GitHub API"]
    gw -->|send| prov["Telegram, email"]

    panel -->|PromQL, LogsQL| vmauth["vmauth"]
    gw -->|log fallback| vmauth
    alert -->|PromQL| vmauth
    vmauth --> vm[("VictoriaMetrics")] & vl[("VictoriaLogs")]
```

Two dependencies are deliberately missing:

- **pages never talks to the gateway.** A gateway outage leaves pages up.
- **The panel never talks to the Kubernetes API.** It reads only the gateway
  (as a `viewer`) and the stores.

## The gateway inside

The gateway is the only component with real logic. Its Go packages:

```mermaid
flowchart TB
    main["cmd/gateway<br/>env config, hash-key"]
    server["internal/server<br/>handlers, grant rule, idempotency,<br/>retry sender, sweep, tarball reader"]
    auth["internal/auth<br/>API keys, TokenReview"]
    store["internal/store<br/>SQLite"]
    provider["internal/provider<br/>Telegram, Postmark, SMTP"]
    storage["internal/storage<br/>S3 client, SigV4, multipart"]
    service["internal/service<br/>spec, validation,<br/>HelmRelease rendering, status"]
    repo["internal/servicerepo<br/>GitHub Contents, Flux receiver"]
    kube["internal/kube<br/>minimal client, namespace services"]
    pgdb["internal/pgdb<br/>per-service databases"]
    github["internal/github<br/>Contents API, compare,<br/>App tokens"]
    metrics["internal/metrics"]

    main --> server
    server --> auth & store & provider & storage & service & repo & kube & pgdb & github & metrics
    repo --> github
```

Interfaces sit at each boundary (`provider.Provider`, `storage.Bucket`,
`servicerepo.Repo`), so Slack, another object store or another Git host can
be added without touching the handlers. Tests use in-process fakes for all of
them. Details: [gateway README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/gateway/README.md).

## Runtime facts that matter

- **The gateway runs one replica, `Recreate`.** SQLite has one writer, and
  page publishes are serialised by an in-process lock.
- **Every pod is Pod Security `restricted`**, with a read-only root
  filesystem, except the Fluent Bit DaemonSet, which needs `hostPath`.
- **No pod mounts a Kubernetes API token by default.** Callers of the gateway
  mount a *projected* token with audience `agent-platform-gateway` at
  `/var/run/secrets/agent-platform/token`, which is useless against the
  Kubernetes API.
- **Health checks:** the gateway's `/healthz` checks SQLite, not S3, so a
  storage outage does not restart it. T3 is probed at
  `/.well-known/t3/environment`, because every other path returns `200`.
