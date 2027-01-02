# agent-env

The image for the in-cluster T3 Code environments (`cluster-main`,
`cluster-untrusted`): T3 Code 0.1.18 running headless with `t3 serve`, Claude
Code, git, gh, the `ap` CLI and its skill. The contract with `infra/`, and the
facts about T3 Code behind it, are in [docs/agent-env.md](../docs/agent-env.md).

Size: about 1.13 GB on disk, about 520 MB compressed. T3 Code (a Node
single-executable, its web client and native modules) and Claude Code (a single
native binary) are most of it; Debian, Nix, git, gh and the small tools are the
rest. Idle memory is about 230 MiB.

## Files

| File | Purpose |
|---|---|
| `Dockerfile` | Multi-stage build. Downloads are pinned by version and checksum. |
| `Dockerfile.dockerignore` | Limits the root build context to what the image uses. |
| `entrypoint.sh` | Prepares `/data`, installs the skill, starts the inbox runner if asked to and `t3 serve` with pairing secrets removed from its output. |
| `settings.json` | T3 server settings seeded on first start: worktree cleanup, linked environments on. |

## Build

The build context is the repository root, because the image builds `ap` from
`cli/` and copies `skill/ap/`:

```sh
docker build -f agent-env/Dockerfile -t agent-env .
```

If Docker Hub is unreachable, point the base images at a mirror:

```sh
docker build -f agent-env/Dockerfile -t agent-env \
  --build-arg GO_IMAGE=public.ecr.aws/docker/library/golang:1.27-alpine \
  --build-arg BASE_IMAGE=public.ecr.aws/docker/library/debian:trixie-slim .
```

To upgrade a component, change its version and checksum build args together
(`T3_VERSION`/`T3_SHA256` from the release's `SHA256SUMS`,
`CLAUDE_CODE_VERSION`/`CLAUDE_CODE_INTEGRITY` from
`npm view @anthropic-ai/claude-code-linux-x64@<v> dist.integrity`,
`GH_VERSION`/`GH_SHA256` from the release's checksums file). Before you deploy a
new T3, copy its database, and never move T3 back on the same one: see
"Upgrading T3 Code" in [docs/agent-env.md](../docs/agent-env.md).

CI: `.github/workflows/image-agent-env.yml` builds on pull requests and pushes
`ghcr.io/<owner>/<repo>-agent-env:<sha>` and `:latest` on main.

## Run locally

```sh
docker volume create agent-env-data
docker run -d --name agent-env \
  --read-only --tmpfs /tmp:rw,exec,mode=1777 \
  --cap-drop ALL --security-opt no-new-privileges \
  -v agent-env-data:/data \
  -e T3_ENV_LABEL=local-test \
  -e ANTHROPIC_API_KEY \
  -p 127.0.0.1:3773:3773 \
  agent-env

curl -s http://127.0.0.1:3773/.well-known/t3/environment   # health check
docker logs agent-env
```

The container runs as uid 1000 and needs `/data` writable by that uid. A
Docker named volume takes the image's ownership on first use; a bind mount
must be owned by 1000 already. Without a model credential the server still
runs; Claude threads fail until one is set.

Then pair with it as below, using `http://127.0.0.1:3773` as the address.

## Environment variables

| Variable | Default | Meaning |
|---|---|---|
| `T3_ENV_LABEL` | the container's hostname | Name shown for this environment in T3 (`cluster-main`, `cluster-untrusted`). Passed to T3 as `T3CODE_ENVIRONMENT_LABEL`; also used for the default git identity. |
| `T3_PORT` | `3773` | Port the T3 server listens on. |
| `T3_HOST` | `0.0.0.0` | Address the T3 server binds. |
| `ANTHROPIC_API_KEY` | unset | Claude Code credential (Anthropic Console API key). Set this or the next one, from a Secret. |
| `CLAUDE_CODE_OAUTH_TOKEN` | unset | Claude Code credential (subscription token from `claude setup-token`). |
| `AGENT_GITHUB_APP` | unset | `1` makes `git` (over HTTPS) and `gh` use GitHub App tokens from the gateway ([docs/github-app.md](../docs/github-app.md)). `cluster-main` only. |
| `AGENT_GITHUB_OWNER` | unset | With `AGENT_GITHUB_APP=1`: `gh auth token` and `gh auth status` get a token for every repository of this owner, so that T3 Code's own GitHub features work for them. Needs an `owner/*` entry on the gateway. |
| `AP_INBOX` | unset | `1` also runs `ap inbox run`, the runner of the Telegram inbox ([docs/inbox.md](../docs/inbox.md)). `cluster-untrusted` only. |
| `AP_INBOX_CONCURRENCY` | `1` | Inbox jobs at once. Each needs a Claude Code process of over 200 MB and a waiting `t3` of about 150 MB. |
| `AP_INBOX_PROVIDER`, `AP_INBOX_MODEL` | `claudeAgent`, `claude-sonnet-5-5` | T3 provider instance and model of new inbox threads. |
| `AP_INBOX_ROUTER_MODEL` | `haiku` | Claude model that sorts a message into a conversation. |
| `AP_GATEWAY_URL` | `http://gateway.agent-platform.svc.cluster.local:8080` | Gateway for `ap`. Leave unset in the cluster. |
| `AP_SA_TOKEN_FILE` | `/var/run/secrets/agent-platform/token` | ServiceAccount token `ap` presents. Leave unset in the cluster. |
| `AP_API_KEY` | unset | API key for `ap` outside the cluster (local testing). |

Set by the image; do not override:

| Variable | Value | Why |
|---|---|---|
| `HOME` | `/data/home` | Claude Code, git and gh config live on the volume. |
| `T3CODE_HOME` | `/data/t3` | T3's state directory; also how `t3 pair` finds the running server. |
| `T3CODE_ENVIRONMENT_MACHINE_KIND` | `server` | Otherwise T3 guesses from the host's DMI data. |
| `DISABLE_AUTOUPDATER` | `1` | Claude Code cannot update itself on a read-only root; update the image. |
| `TMPDIR` | `/tmp` | The writable emptyDir. |

## What the entrypoint does

On every start:

1. Checks that `/data` is writable, and exits with a message if not.
2. Creates `/data/home`, `/data/t3/userdata` and `/data/repos`.
3. On first start only, copies `settings.json` to
   `/data/t3/userdata/settings.json` (worktree cleanup rules). Changes made
   later in T3 are kept.
4. Copies the `ap` and `nix` skills to `$HOME/.claude/skills/` (Claude Code)
   and `$HOME/.agents/skills/` (Codex), replacing older copies. With
   `AGENT_GITHUB_APP=1` it copies the `github` skill as well, and removes it
   otherwise.
5. Copies the Nix release from the image to `/nix` if that version is not
   there yet. Without a writable volume at `/nix` it says so and goes on.
6. Sets a git identity (`<label> agent`, `agent@<label>.invalid`) if none is
   configured. Change it with `git config --global` in the pod; the change is
   kept on the volume. With `AGENT_GITHUB_APP=1`, also points git at
   `ap github credential` for `https://github.com`, again on every start.
7. With `AP_INBOX=1`, starts `ap inbox run` in the background and starts it
   again 15 seconds after it exits. It waits for T3 by itself and cannot stop it.
   Its log lines begin with `ap inbox:` and hold IDs, no message text.
8. Runs `t3 serve --host $T3_HOST --port $T3_PORT --base-dir /data/t3
   --no-browser` in `/data/repos`, with its output passed through a filter
   that removes the startup pairing token, URL and QR code.

## Link an environment to your laptop and phone

T3 calls this pairing. Each device pairs separately with a one-time code made
inside the pod. In the cluster the pod is `t3-0` (StatefulSet `t3`) in
namespace `agents-main` or `agents-untrusted`.

1. Make a code (valid 5 minutes, works once):

   ```sh
   kubectl -n agents-main exec t3-0 -- t3 pair --label laptop
   ```

   Copy the value on the `Token:` line. Ignore the printed URL and QR code:
   they use the pod's internal address.
2. On the laptop, open T3 → **Settings → Environments → Add environment**.
   Enter **Address** `https://t3-main.<tailnet>.ts.net` (the environment's
   Tailscale Ingress: HTTPS on 443, no port) and **Pairing code** = the token.
   The environment appears as `cluster-main`.
3. For the phone, repeat step 1 with `--label phone`, then add the
   environment in the mobile app with the same address and the new code. The
   phone must be on the tailnet.
4. For `cluster-untrusted`, do the same with `-n agents-untrusted` and
   address `https://t3-untrusted.<tailnet>.ts.net`.

A paired device stays signed in while it is used at least once every 30 days.
Pairing survives pod restarts. It does not survive losing `/data`, so after
each weekly recreate of `cluster-untrusted`, remove the old entry on each
device and pair again from step 1.

To see or revoke devices:

```sh
kubectl -n agents-main exec t3-0 -- t3 auth session list
kubectl -n agents-main exec t3-0 -- t3 auth session revoke <id>
```

## Using it

- Clone repositories into `/data/repos` and add them as projects in T3, or
  in the pod with `t3 project add /data/repos/<name>`. Worktrees go to
  `/data/t3/worktrees`.
- `ap` needs no setup in the cluster. Outside it, set `AP_API_KEY`, or see
  "ap on a workstation" in the top-level README.
- Logs: `kubectl logs`. T3's own detailed logs are under
  `/data/t3/userdata/logs/`.
