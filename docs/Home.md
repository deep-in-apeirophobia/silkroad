# silkroad: agent platform wiki

silkroad is a small, single-node Kubernetes platform for coding agents. It lets
agents **message the owner**, **publish pages**, **keep artifacts**, **deploy
small services** and **run as long-lived T3 Code environments**, without any
agent holding a provider credential. Everything private stays on the owner's
tailnet. A few public parts sit behind Cloudflare.

This folder is both the project's documentation and an
[Obsidian](https://obsidian.md) vault. Open `docs/` as a vault, or read it on
GitHub. Every diagram is [Mermaid](https://mermaid.js.org), which GitHub,
the GitHub wiki and Obsidian all render. See
[Working on these docs](reference/Working-on-the-Docs.md).

```mermaid
flowchart LR
    owner(["Owner"])
    agents["Agents<br/>T3 environments, workstations"]
    gateway["Comms gateway"]
    out["Telegram, email"]
    pages["Pages"]
    svc["Services"]
    gh["GitHub"]

    agents -- "ap CLI" --> gateway
    gateway -- "notify" --> out --> owner
    gateway -- "publish" --> pages
    gateway -- "deploy (GitOps)" --> svc
    gateway -- "1-hour repo tokens" --> agents
    agents -- "branches, PRs" --> gh
    owner -- "tailnet" --> pages
    owner -- "tailnet" --> svc
    owner -- "pair, steer" --> agents
```

## Start here

| If you want to... | Read |
|---|---|
| Understand the whole system in ten minutes | [Architecture overview](architecture/Overview.md) |
| Know what each running piece is and where it lives | [Components](architecture/Components.md) |
| Know who can do what, and why an agent got exit code 4 | [Identity and permissions](architecture/Identity-and-Permissions.md) |
| Know what is reachable from where | [Network and exposure](architecture/Network-and-Exposure.md) |
| Know how a change gets from Git to the cluster | [GitOps and delivery](architecture/GitOps-and-Delivery.md) |
| Use the `ap` CLI | [ap CLI reference](reference/ap-CLI.md) |
| Find a file in the repository | [Repository map](reference/Repository-Map.md) |
| Look up a term (generation, grant, owner command...) | [Glossary](reference/Glossary.md) |
| Operate the cluster | [Operations](reference/Operations.md) |

## How each system works

| System | What it does |
|---|---|
| [Messaging](systems/Messaging.md) | `ap notify`: Telegram and email to the owner, grants for anyone else, retries |
| [Pages and artifacts](systems/Pages-and-Artifacts.md) | `ap publish` to a tailnet URL, generations, expiry; private artifact storage |
| [Public sharing](systems/Public-Sharing.md) | Signed and slug share links through Cloudflare to a sandboxed public server |
| [Services](systems/Services.md) | `ap deploy`: gateway to services repository to Flux to namespace `services` |
| [Agent environments](systems/Agent-Environments.md) | `cluster-main` and `cluster-untrusted`: T3 Code servers in the cluster |
| [GitHub access](systems/GitHub-Access.md) | GitHub App tokens, one repository and one hour at a time |
| [Observability and panel](systems/Observability-and-Panel.md) | VictoriaMetrics, VictoriaLogs, crash-loop alerts, the read-only panel |

## Contracts

These pages are the exact interface between components. Code follows them.
Change a contract here first, then the code.

| Contract | Between |
|---|---|
| [gateway-api](gateway-api.md) | `gateway/` and `cli/`: auth, errors, messages, identities, grants |
| [pages-api](pages-api.md) | gateway, CLI, `pages/`, `infra/`: pages, shares, artifacts |
| [agent-env](agent-env.md) | `agent-env/` image and `infra/`: the T3 environments |
| [deploy-api](deploy-api.md) | gateway, CLI, `infra/`, the `agent-service` chart: services |
| [panel-observability](panel-observability.md) | `infra/` stores and `panel/` |
| [github-app](github-app.md) | gateway, `agent-env/`: GitHub App tokens |

The decisions behind all of this are recorded in
[DESIGN.md](https://github.com/deep-in-apeirophobia/silkroad/blob/main/DESIGN.md).
They are settled. Raise a question rather than reopening one.

## Build status

The platform was built in five steps (DESIGN.md, "Build order").

| Step | Scope | State |
|---|---|---|
| 1 | Cluster base, gateway, outbound messaging, `ap` and its skill | done |
| 2 | `ap publish`, artifacts, pages server, Garage | done |
| 3 | The two T3 environments | done |
| 4 | `ap deploy`, chart, secrets, grants, databases | done |
| 5 | Public share links, observability, panel (tailnet) | done |
| 5 | Public service hosts, Telegram share buttons | done |
| 5 | Sablier sleep, PR previews, service inbound mail and bots, public panel, Slack | planned |
