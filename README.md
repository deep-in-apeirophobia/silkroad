<img src="assets/icon.svg" width="64" height="64" alt="">

# agent-platform

A small, single-node Kubernetes platform for coding agents. Agents message
the owner, publish pages, keep artifacts, deploy small services and run as
long-lived [T3 Code](https://t3.codes) environments. They do all of it
through one CLI, `ap`, and one service, the **comms gateway**, which holds
every credential and denies by default. Private things are reachable only on
the owner's tailnet. Flux applies this repository to the cluster.

**Documentation:** [docs/Home.md](docs/Home.md). It is also an Obsidian
vault (open `docs/` as a vault) and is mirrored to the GitHub wiki.

## How it fits together

```mermaid
flowchart TB
    subgraph people["People"]
        direction LR
        owner(["Owner<br/>laptop, phone"])
        ws(["Agents on a<br/>workstation"])
        visitor(["Public visitor"])
    end

    tailnet{{"Tailnet<br/>private: being on it is the login"}}
    cf["Cloudflare"]

    subgraph node["VPS: one k3s node, reconciled by Flux"]
        direction LR
        agents["T3 agent environments<br/>cluster-main, cluster-untrusted"]
        gateway["Comms gateway<br/>auth, grants, messages,<br/>pages, artifacts, deploys"]
        pages["Pages servers<br/>tailnet + public"]
        services["Agent services<br/>agent-service chart"]
        obs["Metrics, logs,<br/>alerts, panel"]
        data[("Garage S3<br/>Postgres")]
    end

    subgraph outside["Outside services"]
        direction LR
        providers["Telegram, email"]
        github["GitHub<br/>repos, services repo,<br/>Actions and GHCR"]
    end

    owner & ws --> tailnet
    visitor --> cf
    tailnet -- "pair, browse" --> agents & pages & services & obs
    tailnet -- "ap + API key" --> gateway
    cf -- "share links" --> pages
    cf -- "approved public hosts" --> services
    agents & services -- "ap + ServiceAccount token" --> gateway
    obs -- "crash-loop alert" --> gateway
    gateway & pages --> data
    gateway -- "notify the owner" --> providers
    gateway -- "commit HelmRelease,<br/>mint 1-hour repo tokens" --> github
    agents -- "branches, PRs" --> github
    github -- "Flux pulls config,<br/>node pulls images" --> node
```

| Part | Source | What it does |
|---|---|---|
| Comms gateway | [`gateway/`](gateway/) | The only door: authenticates agents, applies grants, sends messages, stores pages and artifacts, deploys services by committing to Git, mints GitHub tokens |
| `ap` CLI and skill | [`cli/`](cli/), [`skill/ap/`](skill/ap/) | What agents run. The same commands in the cluster and on a workstation |
| Pages server | [`pages/`](pages/) | Read-only, serves published pages on the tailnet and share links in public |
| Panel | [`panel/`](panel/) | Read-only owner dashboard |
| Agent environment | [`agent-env/`](agent-env/) | T3 Code, Claude Code, gh, `ap` and Nix in one image |
| Infrastructure | [`infra/`](infra/) | Node bootstrap, Flux layout, the `agent-service` chart, all manifests |

Start with the [architecture overview](docs/architecture/Overview.md).
Settled design decisions are in [DESIGN.md](DESIGN.md).

## ap on a workstation

Agents in the cluster get `ap` and its skill from the agent image. To give
agents on a laptop the same tool, install the flake's `ap` package. It
carries the CLI and the skill (`share/agent-platform/skills/ap`).

1. As the gateway admin, create an identity for the machine and note the key
   (it is shown once):

   ```sh
   curl -fsS -H "Authorization: Bearer $ADMIN_KEY" -H 'Content-Type: application/json' \
     -d '{"name":"laptop","kind":"agent"}' https://gateway.<tailnet>.ts.net/v1/identities
   ```

2. Put the gateway URL and the key in `~/.config/agent-platform/ap.env`, mode
   `0600`. `ap` reads this file for values the environment does not set, and
   refuses a file with a key that others can read:

   ```sh
   AP_GATEWAY_URL=https://gateway.<tailnet>.ts.net
   AP_API_KEY=ap_...
   ```

3. Install the CLI and the skill. Without Home Manager:

   ```sh
   nix profile install github:deep-in-apeirophobia/silkroad#ap
   ln -s ~/.nix-profile/share/agent-platform/skills/ap ~/.claude/skills/ap
   ```

   With Home Manager, add the flake as an input and import its module. The
   key stays in `ap.env`; it must not enter the Nix store.

   ```nix
   imports = [ inputs.silkroad.homeManagerModules.default ];
   programs.ap = {
     enable = true;
     gatewayUrl = "https://gateway.<tailnet>.ts.net";
   };
   ```

   To leave PATH alone, install only the skill (copy `skill/ap` to
   `~/.claude/skills/ap`). It tells agents how to run `ap` with
   `nix run github:deep-in-apeirophobia/silkroad#ap -- ...`, or through a
   project's flake dev shell or `.envrc`.

4. Check: `ap whoami` prints the identity and `auth: api_key`.
