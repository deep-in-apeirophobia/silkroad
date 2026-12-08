# Agent environments, step 3

The contract between the `agent-env/` image and `infra/` for build step 3:
two long-lived T3 Code servers in the cluster that the owner links to from
their laptop and phone, so cluster agents appear as T3 environments.

Parts of this are assumptions about T3 Code that step 3 has to confirm. They
are marked **assumed**. The image work confirms or corrects them here first.

## The two environments

| | `cluster-main` | `cluster-untrusted` |
|---|---|---|
| Namespace | `agents-main` | `agents-untrusted` |
| Purpose | the owner's GitHub repos | inbound email, heavy browsing |
| Memory limit | 3.5 GiB | 1.5 GiB |
| GitHub credential | fine-grained token: selected repos, push branches and open PRs, no push to default branches | none |
| Gateway identity | `sa:agents-main:agent` | `sa:agents-untrusted:agent` |
| Comms | owner only, unless granted | owner only |
| Lifetime | long-lived | pod and volume recreated on a schedule |

Both run the same image. Differences are configuration only.

## Container contract

- One image, `agent-env`, built from `agent-env/Dockerfile`, pushed to GHCR by
  the same workflow pattern as the gateway and pages images.
- Runs as non-root uid and gid 1000, read-only root filesystem, no added
  capabilities, no privilege escalation.
- Writable paths: `/data` (a persistent volume: T3 state, repositories,
  worktrees, agent home) and `/tmp` (emptyDir). `HOME=/data/home`.
- T3 server listens on `0.0.0.0:3773` (**assumed** port), configurable with
  `T3_PORT`. Only the tailnet proxy may reach it.
- `GET /healthz` on that port, or a documented equivalent, for probes
  (**assumed**).
- Contains: the T3 Code server (headless, **assumed** to exist as a mode of
  T3 Code), Claude Code, git, gh, the `ap` binary from this repo, and common
  build tools kept small. No Docker, no kubectl.
- `ap` works with no configuration: the pod mounts a projected ServiceAccount
  token, audience `agent-platform-gateway`, at
  `/var/run/secrets/agent-platform/token`.
- The `ap` skill from `skill/ap/` is installed where Claude Code finds it.

## Configuration (environment)

- `T3_ENV_LABEL`: `cluster-main` or `cluster-untrusted`, shown in T3.
- `T3_PORT`: default `3773`.
- Model credential: `ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN`, from a
  Secret. Separate from the owner's laptop login.
- `GH_TOKEN`: `cluster-main` only.
- `AP_GATEWAY_URL`: left unset; the in-cluster default applies.

## Linking

The owner links each environment from their laptop's T3. How pairing works
(a code shown by the server, a token, a URL) is **not yet known**; the image
work documents the exact steps here. Pairing material that must survive a
restart lives under `/data`. Nothing secret is printed to pod logs if it can
be avoided; if a pairing code must be read from logs, say so here.

## Network

- Each environment is exposed on the tailnet only, hostnames `t3-main` and
  `t3-untrusted`.
- `agents-main` egress: internet, cluster DNS, the gateway. Nothing else in
  the cluster.
- `agents-untrusted` egress: the same, and no ServiceAccount permissions
  beyond presenting its token to the gateway.
- Neither can reach Garage, the Kubernetes API, the node, or cloud metadata
  addresses.
- Ingress to both: the tailnet proxy only.

## Isolation and cleanup

- The T3 server wipes a task's worktree when the task completes if T3 has a
  setting for it; otherwise a documented cleanup job does.
- `cluster-untrusted` is recreated weekly: the pod and its `/data` volume are
  deleted and recreated. Whether its T3 link survives that, and how to make it
  survive, is something the image work must find out and document.
