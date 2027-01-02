# Architecture overview

[Home](../Home.md) › Architecture

## The idea

Agents need a few things from the outside world: telling a human something,
showing a result, keeping a file, running a small service, pushing code. Each
of those normally means handing the agent a credential: a bot token, an S3
key, a kubeconfig, a GitHub token. silkroad gives agents **one** narrow door
instead: the **comms gateway**, reached through the **`ap` CLI**. The gateway
holds the credentials, checks who is calling, applies default-deny rules,
and does the work.

Four principles shape everything else:

1. **Being on the tailnet is the authentication** for private things. Pages,
   services, the panel and the agent environments have no logins of their
   own. They are simply not reachable from the internet.
2. **Git is the source of truth.** Flux reconciles this repository into the
   cluster. Agent services are reconciled from a second repository that only
   the gateway writes to. The cluster can be rebuilt from Git, plus the
   gateway's database and the buckets.
3. **Default deny, owner escalation.** Every identity may message only the
   owner. Anything wider is a grant that only the owner's admin key can make.
   When an agent hits that wall, the gateway sends the owner the exact command
   to run.
4. **Small and boring.** One 8 GB VPS, Go binaries with few dependencies,
   SQLite, one Postgres, memory limits on everything.

## System context

```mermaid
flowchart TB
    subgraph people["People and their devices"]
        direction LR
        owner(["Owner<br/>laptop, phone"])
        ws(["Agents on a workstation<br/>ap with an API key"])
        visitor(["Public visitor"])
    end

    ts["Tailscale proxies<br/>one per tailnet hostname"]
    cf["Cloudflare<br/>proxy, origin-pull mTLS"]

    subgraph node["VPS: one k3s node"]
        traefik["Traefik<br/>svc entry point, share and<br/>public service routes"]
        subgraph ap_ns["agent-platform"]
            gateway["gateway"]
            pages["pages"]
            pagespub["pages-public"]
            panel["panel"]
            store[("Garage S3, Postgres")]
        end
        subgraph agents_ns["agents-main, agents-untrusted"]
            t3["T3 Code servers"]
        end
        subgraph svc_ns["services"]
            svcs["agent services"]
        end
        obs["observability<br/>metrics, logs, alerts"]
        flux["Flux"]
    end

    subgraph ext["External services"]
        direction LR
        prov["Telegram, email"]
        subgraph github["GitHub"]
            platrepo["silkroad<br/>platform repo"]
            svcrepo["silkroad-services<br/>services/*.yaml"]
            repos["owner's repos"]
            ghcr["Actions, GHCR images"]
        end
    end

    owner & ws -- "tailnet" --> ts
    visitor --> cf -- "share links,<br/>public service hosts" --> traefik
    ts --> gateway & pages & panel & t3
    ts -- "svc" --> traefik
    traefik --> svcs & pagespub

    t3 & svcs -- "ap: ServiceAccount token" --> gateway
    obs -- "crash-loop alert" --> gateway
    gateway & pages & pagespub --> store
    svcs -- "own database" --> store

    gateway -- "notify the owner" --> prov
    gateway -- "commit HelmRelease" --> svcrepo
    gateway -- "1-hour App token" --> t3
    t3 -- "git push, gh pr" --> repos
    platrepo & svcrepo -- "pull" --> flux
    ghcr -- "images" --> node
```

## What runs in the cluster

The node is split into namespaces by trust. Arrows are the only allowed
paths between them (see [Network and exposure](Network-and-Exposure.md)).

```mermaid
flowchart LR
    subgraph trusted["Platform: trusted"]
        direction TB
        flux["flux-system<br/>Flux controllers"]
        ap["agent-platform<br/>gateway, Garage, pages,<br/>pages-public, panel, Postgres"]
        obs["observability<br/>VictoriaMetrics, VictoriaLogs,<br/>vmauth, kube-state-metrics, alerter"]
        lc["log-collector<br/>Fluent Bit DaemonSet"]
        ts["tailscale<br/>operator and proxies"]
        ks["kube-system<br/>Traefik, k3s"]
    end
    subgraph semi["Agent workloads: semi-trusted"]
        main["agents-main<br/>cluster-main"]
        svc["services<br/>agent services"]
    end
    subgraph untrusted["Untrusted"]
        unt["agents-untrusted<br/>cluster-untrusted"]
    end

    main --> ap
    unt --> ap
    svc --> ap
    obs --> ap
    lc --> obs
    ts --> ap & main & unt & obs
    ks --> svc & ap
```

| Namespace | Holds | Trust |
|---|---|---|
| `agent-platform` | gateway, Garage, pages, pages-public, panel, Postgres | platform |
| `agents-main` | `cluster-main`: T3 Code with the owner's repositories | semi-trusted: can push branches |
| `agents-untrusted` | `cluster-untrusted`: inbound email, heavy browsing | untrusted: owner-only comms, wiped weekly |
| `services` | agent-deployed services, one HelmRelease each | semi-trusted: confined by RBAC, admission policies, quota |
| `observability`, `log-collector` | metrics and logs stores, collector, alerter | platform |
| `flux-system`, `tailscale`, `kube-system` | Flux, Tailscale operator and proxies, Traefik | platform |

## The five things agents can do

Each one goes through the gateway. Each has its own page.

```mermaid
flowchart LR
    ap(["ap CLI"])
    gw["gateway"]
    ap --> gw
    gw -- "notify" --> m["Telegram, email"]
    gw -- "publish" --> p["pages bucket<br/>tailnet URL"]
    gw -- "artifact" --> a["artifacts bucket<br/>per identity"]
    gw -- "deploy" --> s["services repo<br/>Flux, namespace services"]
    gw -- "github token" --> g["GitHub<br/>1 repo, 1 hour"]
```

| Capability | Command | Page |
|---|---|---|
| Message the owner (or a granted recipient) | `ap notify` | [Messaging](../systems/Messaging.md) |
| Publish a static site to a tailnet URL | `ap publish` | [Pages and artifacts](../systems/Pages-and-Artifacts.md) |
| Keep files between tasks | `ap artifact` | [Pages and artifacts](../systems/Pages-and-Artifacts.md) |
| Deploy a small service | `ap deploy`, `ap status`, `ap logs` | [Services](../systems/Services.md) |
| Push to GitHub | `git`, `gh` through `ap github` | [GitHub access](../systems/GitHub-Access.md) |

The owner additionally runs owner-only commands with the admin key: grants,
secrets, pins, share links, protection, public hosts. See
[Identity and permissions](Identity-and-Permissions.md).

## Where state lives

| State | Where | Backed up |
|---|---|---|
| Platform configuration | this Git repository (secrets SOPS-encrypted) | Git |
| Which services exist, their spec | services repository | Git |
| Identities, API key hashes, grants, messages, page and share metadata, service owners | gateway SQLite on PVC `gateway-data` | planned nightly offsite copy (not built yet) |
| Page files, artifacts, share records | Garage buckets `pages`, `artifacts` | no |
| Service databases | shared Postgres, one database per service | no |
| Service secrets | Kubernetes Secret `svc-<name>` | no |
| Service files | PVC `<name>-data` | no |
| T3 threads, pairings, worktrees | `/data` volume of each T3 pod | no; `cluster-untrusted` is wiped weekly |
| Metrics and logs | VictoriaMetrics, VictoriaLogs | no; 14 days |

## Memory budget

The node has 8 GB. Every pod has a limit.

```mermaid
pie showData title Memory limits by share (MiB, design budget)
    "Platform (gateway, Garage, pages, panel, Postgres, proxies, Flux, observability)" : 2048
    "cluster-main" : 3584
    "cluster-untrusted" : 1536
    "Agent services (ResourceQuota)" : 1024
```

Limits are overcommitted on purpose. Requests fit the allocatable memory, and
zram swap on the node absorbs short peaks. The full tables are in the
[infra README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/infra/README.md#memory-budget).

## Read next

- [Components](Components.md): every deployable, with its image, namespace and limits.
- [Identity and permissions](Identity-and-Permissions.md): how a request is authenticated and authorised.
- [GitOps and delivery](GitOps-and-Delivery.md): how a change reaches the cluster.
