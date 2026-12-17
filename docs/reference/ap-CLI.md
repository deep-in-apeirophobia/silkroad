# ap CLI reference

[Home](../Home.md) › Reference › ap CLI

`ap` is a single static Go binary (`cli/`). It talks only to the gateway.
Agents learn it from the skill in `skill/ap/SKILL.md`, which ships with the
CLI. `ap help` prints the full usage. Every command accepts `--json`.

## Where ap runs and how it authenticates

```mermaid
flowchart LR
    subgraph cluster["In the cluster"]
        a1["agent-env image<br/>ap preinstalled, skill copied at start"] -- "projected SA token<br/>/var/run/secrets/agent-platform/token" --> gw
        a2["agent services"] -- "projected SA token" --> gw
    end
    subgraph ws["On a workstation"]
        a3["nix profile, Home Manager module,<br/>or nix run ...#ap"] -- "AP_API_KEY from env or<br/>~/.config/agent-platform/ap.env (0600)" --> ts["tailnet"]
    end
    ts --> gw["gateway"]
```

| Variable | Default |
|---|---|
| `AP_GATEWAY_URL` | the in-cluster gateway, `http://gateway.agent-platform.svc.cluster.local:8080` |
| `AP_API_KEY` | none; used outside the cluster |
| `AP_SA_TOKEN_FILE` | `/var/run/secrets/agent-platform/token` |
| `AP_CONFIG_FILE` | `~/.config/agent-platform/ap.env`; refused if others can read it |

Setting up a workstation is described in the
[README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/README.md#ap-on-a-workstation).

## Agent commands

| Command | Does | System |
|---|---|---|
| `ap notify [--channel] [--to] [--subject] [--thread-url] [--idempotency-key] <body>` | send a message, to the owner by default | [Messaging](../systems/Messaging.md) |
| `ap whoami` | identity and grants | [Identity](../architecture/Identity-and-Permissions.md) |
| `ap message status <id>` | delivery status | [Messaging](../systems/Messaging.md) |
| `ap publish <dir\|file> --name <n> [--ttl-days N]` | publish a static site, print its URL | [Pages](../systems/Pages-and-Artifacts.md) |
| `ap page list \| show <n> \| rm <n>` | manage own pages | [Pages](../systems/Pages-and-Artifacts.md) |
| `ap artifact put <file\|-> [<key>]` | store a file | [Artifacts](../systems/Pages-and-Artifacts.md#artifacts) |
| `ap artifact get <key> [-o PATH]`, `ls [<prefix>]`, `rm <key>` | fetch, list, delete | [Artifacts](../systems/Pages-and-Artifacts.md#artifacts) |
| `ap deploy <name> --image REF --port N [flags]` | create or update a service and wait | [Services](../systems/Services.md) |
| `ap deploy [-f ap.yaml] [--image REF]` | deploy the spec kept in the repository | [Services](../systems/Services.md#the-deploy-file) |
| `ap status [<name>]` | service status | [Services](../systems/Services.md) |
| `ap logs <name> [--tail N] [--since 10m] [--previous]` | service log | [Services](../systems/Services.md) |
| `ap service rm <name>` | remove a service, keeping its volume, database and secrets | [Services](../systems/Services.md) |
| `ap db create <name>` | give a service a database and redeploy | [Services](../systems/Services.md#databases) |
| `ap secret list <service>` | secret names, never values | [Services](../systems/Services.md#secrets) |
| `ap github token <owner/repo>` | one-hour token for one repository | [GitHub access](../systems/GitHub-Access.md) |
| `ap github credential <op>` | git credential helper | [GitHub access](../systems/GitHub-Access.md) |

`ap deploy` flags: `--size small|medium`, `--env K=V`, `--secret KEY`,
`--volume SIZE`, `--database`, `--sleep`, `--metrics`, `--health-path P`,
`--public-host HOST`, `--drop volume|database|secret:KEY`, `--timeout 3m`, `--no-wait`. The flags
are the whole spec. Anything left out is reset, except that dropping a
volume, database or secret must be named with `--drop`.

## Owner commands (admin key)

| Command | Does |
|---|---|
| `ap identity create <name> [--kind agent\|admin\|ci]`, `list`, `revoke` | API-key identities |
| `ap grant add\|remove <identity> --channel C --to C:ADDR`, `grant list` | messaging grants |
| `ap page pin\|unpin <name>` | keep a page past its expiry |
| `ap share <page> [--ttl-days N] [--slug S [--permanent]]` | public link |
| `ap share list [<page>]`, `ap share revoke <id>` | manage links |
| `ap secret set <service> <KEY>` (value on stdin or a prompt), `secret rm` | service secrets |
| `ap protect\|unprotect <service>` | only default-branch images |
| `ap service repo <service> <owner/name>` | record a protected service's source |
| `ap expose <service> --host <host> --repo <owner/name>`, `ap unexpose <service>` | approve or withdraw a public host |
| `ap service rm <name> --purge` | also delete the volume, database and secrets |

## Exit codes

| Code | Meaning |
|---|---|
| 0 | ok |
| 1 | error (retry `5xx`) |
| 2 | usage |
| 3 | authentication |
| 4 | permission denied: owner action required, do not retry |
| 5 | deployed service failed |
| 6 | timed out waiting for a deploy (not a failure) |

## Error shape

```json
{"error": {"code": "grant_required", "message": "...",
           "owner_command": "ap grant add ...", "owner_notified": true}}
```

With `owner_notified: false`, the owner was not told (no channel configured,
or a storage error). Pass the command on yourself.
