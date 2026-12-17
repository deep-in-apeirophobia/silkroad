# Agent environments

[Home](../Home.md) › Systems › Agent environments

Two long-lived [T3 Code](https://t3.codes) servers run in the cluster. The
owner pairs their laptop and phone with them, so cluster agents show up as T3
environments next to local ones. Both run the same `agent-env` image and
differ only in configuration.

Contract: [agent-env](../agent-env.md). Image:
[agent-env README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/agent-env/README.md).

## The two environments

| | `cluster-main` | `cluster-untrusted` |
|---|---|---|
| Purpose | the owner's GitHub repositories | inbound email, heavy browsing |
| Namespace | `agents-main` | `agents-untrusted` |
| Tailnet address | `https://t3-main.<tailnet>.ts.net` | `https://t3-untrusted.<tailnet>.ts.net` |
| Memory | request 2Gi, limit 3.5Gi | request 768Mi, limit 1.5Gi |
| Gateway identity | `sa:agents-main:agent` | `sa:agents-untrusted:agent` |
| GitHub | App tokens through the gateway, plus an optional SSH key | none |
| Comms | owner only, unless granted | owner only |
| Lifetime | long-lived | pod and volume recreated every Monday at 04:00 UTC |
| Pairing | once; lasts while used at least every 30 days | again after every recreate |
| Logs | 32 KiB lines, about 50 lines a second | 4 KiB lines, about 10 lines a second, treated as hostile text |

## Inside the pod

```mermaid
flowchart TB
    subgraph pod["StatefulSet t3, pod t3-0 (uid 1000, read-only root, no capabilities)"]
        tini["tini (PID 1)"] --> ep["entrypoint.sh<br/>seed settings, copy ap and nix skills,<br/>seed Nix on the volume,<br/>git credential helper,<br/>redact pairing token from logs"]
        ep --> t3["t3 serve :3773"]
        t3 --> cc["Claude Code"]
        t3 --> other["Codex, OpenCode<br/>(installed by providers.sh)"]
        cc --> tools["git, gh wrapper, ap,<br/>curl, jq, python3, nix"]
    end
    subgraph vol["/data (PVC data-t3-0)"]
        d1["/data/t3: threads, sessions,<br/>pairing, worktrees"]
        d2["/data/home: HOME, .claude, .agents,<br/>skills ap and nix"]
        d3["/data/repos: clones"]
        d4["/nix (subPath nix):<br/>this environment's Nix store"]
    end
    tok["projected token<br/>/var/run/secrets/agent-platform/token"] --> tools
    model["Secret agent-model (optional)<br/>CLAUDE_CODE_OAUTH_TOKEN,<br/>API keys"] --> t3
    t3 --- vol
```

What the image contains: T3 Code (pinned), Claude Code (native binary), git,
gh, `ap`, small tools, and Nix. There are no compilers, Node.js, Docker or
kubectl. Upgrading T3 means a new image. Never roll an existing volume back
to an older T3: its database migrates forward only.

The `ap` and `nix` skills from `skill/` are copied at every start into
`~/.claude/skills/` for Claude Code and `~/.agents/skills/` for Codex.

### Nix

Agents get compilers, runtimes and test databases from Nix:
`nix develop -c ...` in a repository with a flake, `nix shell nixpkgs#... -c ...`
elsewhere.

- The store is `/nix` on the environment's own volume, so it survives
  restarts on `cluster-main` and goes with the volume when `cluster-untrusted`
  is recreated. The two environments never share a store.
- The image carries a Nix release in `/opt/nix-seed` and copies it to the
  volume when missing, so a new volume needs no network for it.
- Single-user, no daemon, and `sandbox = false`, because the pod may not
  create namespaces. A build can do whatever the agent can, so
  `nix develop` is a way to get tools, not a boundary.
- `nixpkgs` is pinned to one commit in `agent-env/nix/registry.json`.
- `max-jobs = 1`, `cores = 2`. The pod's memory limit covers builds too, and
  reaching it kills every process in the pod, T3 included.
- Nothing cleans the store up; run `nix store gc` in the pod.

## Pairing a device

"Linking" a cluster environment to the owner's apps is T3 **pairing**: each
device becomes a client of the server.

```mermaid
sequenceDiagram
    autonumber
    actor o as Owner
    participant k as kubectl
    participant t3 as t3-0 pod
    participant app as T3 app (laptop or phone)

    o->>k: kubectl -n agents-main exec t3-0 -- t3 pair --label laptop
    k->>t3: t3 pair
    t3-->>o: Token: code (one use, 5 minutes)
    o->>app: Settings, Environments, Add environment:<br/>address https://t3-main.tailnet.ts.net + code
    app->>t3: exchange code over the tailnet (HTTPS, WebSocket)
    t3-->>app: session token, 30 days, renewed while used
    Note over o,app: repeat for each device. Do not use the URL or QR code<br/>t3 pair prints: they hold the pod's own address
```

T3 prints a one-time admin pairing token at every start. The entrypoint
strips it from the pod log, and only `t3 pair` output in your own terminal
carries a code.

## Fences

```mermaid
flowchart LR
    proxy["tailnet proxy<br/>ProxyClass agent-env"] -- "only ingress" --> t3["T3 pod"]
    t3 --> dns["CoreDNS"]
    t3 --> gw["gateway pod :8080"]
    t3 --> inet(["public IPv4, any port"])
    t3 -.-x api["Kubernetes API"]
    t3 -.-x node["node, cloud metadata"]
    t3 -.-x garage["Garage, Postgres,<br/>other namespaces"]
```

- **No Kubernetes rights.** The ServiceAccount `agent` has no RBAC and no API
  token mounted. Its projected token is only good for the gateway.
- **Pod Security `restricted`**, non-root, a read-only root filesystem and
  no init containers. No Role or ClusterRole in this repository grants
  `pods/exec`, `pods/attach` or `pods/portforward` (`validate.sh` checks).
- **Kubelet PID limit** 4096.
- `cluster-untrusted` would also run in a user namespace (`hostUsers:
  false`), but the current node's kernel (5.15) cannot. See the infra README,
  "This deployment".

## Cleanup

- **Worktrees**: T3's own `storageCleanup` setting, seeded on first start.
  A worktree is removed within an hour of its thread being settled, its PR
  merged or its thread deleted, and after 14 days without activity. A
  worktree with uncommitted changes is never removed.
- **cluster-untrusted**: CronJob `untrusted-recycle` in `agent-platform`
  scales StatefulSet `t3` to 0 and back every Monday at 04:00 UTC. The volume
  is deleted on scale-down, so threads, pairings, provider caches and the
  environment ID all go. Re-pair afterwards.

```mermaid
sequenceDiagram
    participant cj as untrusted-recycle CronJob
    participant k as Kubernetes API
    participant ss as StatefulSet agents-untrusted/t3
    cj->>k: scale t3 to 0 (its Role allows only this)
    k->>ss: delete pod t3-0 and PVC data-t3-0
    cj->>k: scale t3 to 1
    k->>ss: new pod, new empty volume
    Note over ss: new environment ID, owner re-pairs
```

## Model credentials

Each namespace has its own optional Secret `agent-model`, separate from the
laptop's login:

| Key | Effect |
|---|---|
| `CLAUDE_CODE_OAUTH_TOKEN` | Claude subscription (from `claude setup-token`). Use one token per environment. |
| `CLAUDE_API_FALLBACK_KEY` | `cluster-main` only: a separate "Claude API" instance T3 can fall back to when the subscription quota runs out |
| `ANTHROPIC_API_KEY` | API-only Claude |
| `OPENAI_API_KEY` | Codex |
| `OPENROUTER_API_KEY` | OpenCode, restricted to OpenRouter |

Use separate, spend-limited credentials in `agents-untrusted`. Code running
there can read them.

Codex on a ChatGPT subscription (`cluster-main` only) is not a Secret: the
owner signs in once in the pod (T3 **Settings → Providers → Codex → Sign
in**, or `codex login --device-auth`), and the login lives on the volume. Never
sign in on `cluster-untrusted`.

## Linked environments

The seed also turns on T3's Labs setting **linked environments**, so the
owner's own T3 server can link to either cluster server and delegate work to
it. That is separate from pairing, and optional.
