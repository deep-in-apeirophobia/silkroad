# Agent environments, step 3

The contract between the `agent-env/` image and `infra/` for build step 3:
two long-lived T3 Code servers in the cluster that the owner pairs with from
their laptop and phone, so cluster agents appear as T3 environments.

The first draft of this file assumed several things about T3 Code. They were
checked against T3 Code v0.1.15 (the version the image pins) and are recorded
below as facts with their sources. Sources are files in
<https://github.com/pingdotgg/t3code> at tag `v0.1.15` unless marked as an
experiment; experiments ran the v0.1.15 Linux release binary with a
throwaway state directory, and the image itself under Docker.

## Changes from the first draft

For `infra/` to reconcile against:

1. **Health check**: there is no `/healthz`. Probe `GET /.well-known/t3/environment`
   on port 3773 (unauthenticated, returns JSON). Every unknown path, `/healthz`
   included, returns `200` with the web app's HTML, so it proves nothing.
2. **"Linking" is pairing.** The owner adds each cluster server to their
   apps as an environment with an address and a one-time pairing code made by
   `t3 pair` inside the pod. T3's separate "Linked environments" feature
   (server to server, for agent delegation) is not what this step needs.
   Exact steps under [Linking](#linking).
3. **Pairing survives restarts but not a new `/data`.** Sessions live in the
   SQLite database under `/data/t3`. `cluster-untrusted` must be re-paired
   after each weekly recreate. There is no way to keep the pairing without
   keeping the database, which holds the threads the recreate is meant to
   destroy.
4. **No secrets in logs, by redaction.** `t3 serve` prints a one-time admin
   pairing token at every start. The entrypoint strips those lines before they
   reach the pod log.
5. **Worktree cleanup is built into T3** (`storageCleanup` server setting).
   The image seeds it on first start. No cleanup job is needed.
6. **Image build context is the repository root**, not `agent-env/`, because
   the image builds `ap` from `cli/` and copies `skill/ap/`. Its workflow is
   therefore standalone rather than a call to `build-image.yml`.
7. **Volume ownership**: `/data` must be writable by uid 1000. The entrypoint
   exits with a clear message if it is not. `fsGroup: 1000` does not apply to
   k3s `local-path` volumes, which are host directories, but k3s's
   provisioner creates them with mode `0777`, so no init container is needed;
   see [Container contract](#container-contract).
8. New optional variable `T3_HOST` (default `0.0.0.0`). `T3_ENV_LABEL` and
   `T3_PORT` work as planned.
9. Image size: about 1.13 GB on disk, about 490 MB compressed. Idle memory:
   about 210 MiB.

## The two environments

| | `cluster-main` | `cluster-untrusted` |
|---|---|---|
| Namespace | `agents-main` | `agents-untrusted` |
| Purpose | the owner's GitHub repos | inbound email, heavy browsing |
| Memory limit | 3.5 GiB | 1.5 GiB |
| GitHub credential | GitHub App tokens through the gateway: listed repos, one hour each ([github-app.md](github-app.md)). SSH key (`agent-github-ssh`): every repo the owner can push to | none |
| Gateway identity | `sa:agents-main:agent` | `sa:agents-untrusted:agent` |
| Comms | owner only, unless granted | owner only |
| Lifetime | long-lived | pod and volume recreated on a schedule |
| Pairing | once; lasts while used at least every 30 days | again after every recreate |

Both run the same image. Differences are configuration only.

## Container contract

- One image, `agent-env`, built from `agent-env/Dockerfile` with the
  repository root as build context, pushed to `ghcr.io/<owner>/<repo>-agent-env`
  by `.github/workflows/image-agent-env.yml` (build on pull requests, push
  `<sha>` and `latest` on main), the same pattern as the gateway and pages
  images.
- Runs as non-root uid and gid 1000, read-only root filesystem, no added
  capabilities, no privilege escalation. Verified under Docker with
  `--read-only --cap-drop ALL --security-opt no-new-privileges`. T3's own docs
  say never to run the server as root (`docs/user/remote-access.md`).
- PID 1 is `tini`, which forwards SIGTERM to the server and reaps processes
  agents leave behind. On SIGTERM the server stops in about 2 seconds with
  exit code 130 (experiment); the default 30 s grace period is enough.
- Writable paths: `/data` (a persistent volume) and `/tmp` (emptyDir, must
  allow exec, which emptyDir does by default). Layout of `/data`:

  | Path | Contents |
  |---|---|
  | `/data/t3` | T3 state (`T3CODE_HOME`): `userdata/statev2.sqlite` (threads, sessions, pairing), `userdata/secrets/` (signing keys), `userdata/environment-id`, `userdata/settings.json`, `worktrees/`, `caches/`, logs |
  | `/data/home` | `HOME`: Claude Code config (`.claude/`), git and gh config |
  | `/data/repos` | repositories agents clone; the server's working directory |

  T3 keeps all its state under its base directory, set with `--base-dir` or
  `T3CODE_HOME` (`t3 serve --help`; experiment: nothing was written elsewhere
  except caches under `HOME`).
- `/data` must be writable by uid 1000. A Docker named volume inherits the
  image's ownership. A k3s `local-path` volume is a host directory and
  ignores `fsGroup`, but k3s's provisioner creates each volume directory with
  mode `0777` (setup script in ConfigMap `kube-system/local-path-config`), so
  uid 1000 can write it. The manifests therefore have no init container; a
  root `chown` init container would also be rejected by the namespaces' Pod
  Security `restricted` level. If the directory is ever not writable, fix it
  on the node (infra/README.md, step 13). Not tested on k3s.
- T3 server listens on `0.0.0.0:3773`. 3773 is T3's default port
  (`apps/server/src/config.ts`, `DEFAULT_PORT`); the image passes it
  explicitly because T3 picks another port when the default is taken
  (`apps/server/src/cli/config.ts`). Configurable with `T3_PORT`. Only the
  tailnet proxy may reach it. The proxy must pass WebSockets: clients use
  HTTP and WebSocket on the same origin (`docs/internals/05_remote.md`). In
  the cluster the proxy is a Tailscale Ingress that terminates HTTPS on 443
  and forwards to port 3773, so clients use
  `https://t3-main.<tailnet>.ts.net` (no port).
- Health: `GET /.well-known/t3/environment` returns `200` with the
  environment descriptor as JSON, with no authentication
  (`packages/contracts/src/environmentHttp.ts`, `EnvironmentMetadataHttpApi`).
  Use it for readiness and liveness. The server answers within about 5 seconds
  of start on a new volume (migrations included) and 2 seconds on a used one
  in image tests. The cluster allows ten minutes for a cold start, including
  installation of the additional provider CLIs.
- Contains: T3 Code 0.1.15 (the standalone Linux server, `t3`), Claude Code
  2.1.337 (native binary), git, gh 2.106.0, the `ap` binary from this repo,
  and small tools (curl, jq, make, unzip, xz, python3, openssh-client, less,
  procps), and Nix for everything else (below). No compilers, no Node.js, no
  Docker, no kubectl.
- `ap` works with no configuration: the pod mounts a projected ServiceAccount
  token, audience `agent-platform-gateway`, at
  `/var/run/secrets/agent-platform/token`. Unchanged.
- The `ap` and `nix` skills from `skill/` are copied at every start to
  `$HOME/.claude/skills/` (`/data/home/.claude/skills/`), where Claude
  Code and T3 load user skills (`docs/user/providers-claude.md`: "Loaded from
  `<CLAUDE_CONFIG_DIR>/skills`"), and to `$HOME/.agents/skills/`, where
  Codex loads them. They are copied rather than baked in because
  `HOME` is on the volume; copying at every start keeps them in step with the
  image. With `AGENT_GITHUB_APP=1` (cluster-main) the `github` skill is
  copied too: pull requests, comments and their errors through the App
  (`docs/github-app.md`). Elsewhere it is removed.

## Nix

Agents get compilers, runtimes and test databases from Nix: `nix develop -c`
in a repository with a flake, `nix shell nixpkgs#... -c` elsewhere. The skill
`skill/nix/` tells them how.

- `/nix` is the directory `nix` of the environment's own volume (`subPath` in
  `base/statefulset.yaml`). It survives restarts on `cluster-main` and goes
  with the volume in the weekly recreation of `cluster-untrusted`. The two
  environments never share a store.
- The image carries the official Nix release in `/opt/nix-seed`. The
  entrypoint copies it to the volume when that version is missing, so a new
  volume needs no network for it. If the copy fails, T3 starts without Nix.
- Single-user, no daemon, uid 1000, with no change to the pod's security
  settings. The pod may not create namespaces, so `sandbox = false`: a build
  can read and change whatever the agent can, including its credentials.
  `nix develop` is a way to get tools, not a boundary.
- `nixpkgs` is pinned to one commit in `agent-env/nix/registry.json`, so that
  an unpinned `nix shell` gives the same versions each time. To update it, set
  `rev` to a newer commit of the current NixOS release branch.
- `max-jobs = 1` and `cores = 2` limit builds Nix does itself, not what a
  project's own build tool starts. The pod's memory limit applies to both, and
  reaching it kills every process in the pod, T3 included
  (`memory.oom.group`).
- Nothing cleans the store up. In the pod, `nix store gc` removes everything
  that is not in use by a profile or a `result` link; Nix itself is kept.

## Configuration (environment)

- `T3_ENV_LABEL`: `cluster-main` or `cluster-untrusted`, shown in T3. The
  entrypoint passes it as `T3CODE_ENVIRONMENT_LABEL`, which overrides the
  hostname T3 would otherwise show
  (`apps/server/src/environment/ServerEnvironmentLabel.ts`). A name set later
  in T3's settings takes over from it.
- `T3_PORT`: default `3773`.
- `T3_HOST`: bind address, default `0.0.0.0`.
- The cluster mounts `infra/agents/base/providers.sh` and runs it before the
  image entrypoint. It installs pinned native Codex and OpenCode packages
  from npm on a fresh volume, checks their SHA-512 digests and reuses
  `/data/provider-cache` across restarts. The weekly untrusted recycle
  clears this cache along with T3's database. The script adds missing T3
  provider instances and preserves explicit settings.
- Each namespace has its own optional `agent-model` Secret. Use separate
  spend-limited credentials in `agents-untrusted`. OpenCode uses
  `OPENROUTER_API_KEY` and is restricted to OpenRouter by default.
  Startup passes `OPENAI_API_KEY` on stdin to `codex login --with-api-key`.
  Restart the affected StatefulSet after rotating the Secret.
- With `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`, new environments
  default to Claude Max with Sonnet 5.5. Generate a different token for
  each environment. Both tokens draw on the same subscription. Code in
  the untrusted pod can read its token, even after a volume reset.
- Only on main, `CLAUDE_API_FALLBACK_KEY` enables the separate Claude API
  instance. Its launcher clears the subscription token and sets
  `ANTHROPIC_API_KEY` for that process. The subscription instance gets
  usage access for quota detection. T3 can select the fallback for a new
  thread if the subscription reports an exhausted quota window and no
  explicit selection overrides it. Select Claude API manually in an
  existing thread or if the token supplies no quota data. API billing
  follows the Console organization's credit balance and spending controls.
- For API-only Claude, set `ANTHROPIC_API_KEY` and no `CLAUDE_CODE_OAUTH_TOKEN`
  (empty counts as unset); a token wins over the key. `cluster-untrusted` uses a
  key of its own. New environments default to Sonnet 5.5 with either.
- `AGENT_GITHUB_APP=1`: `cluster-main` only. `git` over HTTPS and `gh` get
  GitHub App tokens from the gateway (`docs/github-app.md`).
- `AGENT_GITHUB_OWNER`: `cluster-main` only, with `AGENT_GITHUB_APP=1`. The
  owner whose repositories T3 Code's own pull request views and actions
  reach (`docs/github-app.md`).
- Secret `agent-github-ssh`: `cluster-main` only. An SSH key mounted read-only
  for git with `git@github.com:` remotes; the client configuration and
  GitHub's host key are in `infra/agents/cluster-main/`. It acts as the
  owner's account, so only rules on GitHub keep it off default branches.
- `AP_GATEWAY_URL`: left unset; the in-cluster default applies.

Fixed by the image, not for the manifests to set: `HOME=/data/home`,
`T3CODE_HOME=/data/t3`, `T3CODE_ENVIRONMENT_MACHINE_KIND=server`,
`DISABLE_AUTOUPDATER=1` (Claude Code cannot update itself on a read-only
root; update by bumping the image).

## Chat

With `AGENT_CHAT=1` (`cluster-untrusted` only) the entrypoint also runs `ap
chat-bridge`. It fetches what registered users write to the Telegram bot from the
gateway (`docs/gateway-api.md`, "Chat") and answers with the `t3` CLI:

- Each person has a T3 project, `/data/repos/telegram-<id>`. Each of their chat
  threads is a T3 thread in it, titled `Telegram #<n>: ...`, which the owner can open
  in T3 like any other.
- A message becomes one `t3 thread start` or `t3 thread send` with `--wait
  --json`, which prints the run's status and reply when it has ended. The bridge
  does not poll: one `t3` call against the server took about 17 seconds of CPU on
  france01, so each answer also starts that much later. New threads need a default model in T3's settings, which
  `providers.sh` sets when there is a Claude credential.
- After the weekly recreation T3 knows none of the threads. The next message
  starts a new one, and the person is told that the agent's memory was cleared.
- Nothing connects into the pod: the bridge only calls the gateway and T3 on
  loopback.
- One message is answered at a time (`AGENT_CHAT_WORKERS`), for at most 30
  minutes. After that the person is told so and the agent goes on, beside the next
  answer; what it publishes then needs approval again.
- The bridge takes messages only while T3 is up, and delivers an answer until the
  gateway accepts it or has given up on the message.
- The person's key, which lets their agents publish without approval, is in
  `$HOME/.local/state/ap-chat/telegram-<id>`. `ap share --user` sends it when it
  runs inside that person's project. It is not in the project, because agents
  publish whole folders.

The output of `t3 thread --wait --json` was checked with T3 0.1.15 for failed runs
only, since the test server had no model login. Check it again after a T3 upgrade.

## Linking

What the owner does is **pairing**: their desktop and phone apps each become
a client of the cluster server, like any remote T3 host. The source for all
of this is `docs/user/remote-access.md` ("Pair over a LAN or private
network"), checked by experiment.

1. In the pod, mint a one-time pairing code:

   ```sh
   kubectl -n agents-main exec t3-0 -- t3 pair --label laptop
   ```

   (`t3-0` is the one pod of StatefulSet `t3`; use `-n agents-untrusted` for
   `cluster-untrusted`.)

   It prints `Token: <code>` (and a pairing URL and QR code). The code is
   valid for 5 minutes (`--ttl` to change) and works once: a second use is
   refused (experiment). `t3 pair` finds the running server through
   `T3CODE_HOME`, which the image sets.
2. On the laptop, in T3: **Settings → Environments → Add environment**, enter
   **Address** = the tailnet address of the environment,
   `https://t3-main.<tailnet>.ts.net` or `https://t3-untrusted.<tailnet>.ts.net`
   (the Tailscale Ingress, HTTPS on 443, no port), and **Pairing code** = the
   code. The client accepts
   either an address with a code or a full pairing URL
   (`resolveRemotePairingTarget` in `packages/shared/src/remote.ts`). The
   field names are from the v0.1.15 web client; the owner's 0.1.10 desktop
   app was not walked through.
3. Repeat step 1 for the phone and enter the same address and the new code in
   the mobile app. Each device is a separate session.

Do not use the pairing URL or QR code `t3 pair` prints as is: they contain the
pod's own address (pod IP and port), which the owner's devices cannot reach.
Rewrite the host, or use address and code as above.

Plain HTTP over the tailnet is accepted by the desktop and mobile apps; the
hosted web app at `app.t3.codes` needs HTTPS (`docs/user/remote-access.md`).
The cluster's Tailscale Ingress serves HTTPS, so all three work.

What persists, and where:

- A paired device holds a session token valid for 30 days and renewed while
  used; "sessions unused for 30 days must re-pair"
  (`docs/user/remote-access.md`). Experiment: the token exchange returned
  `expires_in` of 30 days.
- The server keeps sessions in `/data/t3/userdata/statev2.sqlite`, signed
  with keys in `/data/t3/userdata/secrets/`, and its identity in
  `/data/t3/userdata/environment-id`. Experiment: after a server restart and
  after a new container on the same volume, the existing session still
  authenticated and the environment ID was unchanged.
- With the database deleted but `secrets/` and `environment-id` kept, the
  environment ID stayed the same but the session was rejected (experiment).
  So nothing short of keeping the database keeps a pairing. For
  `cluster-untrusted`, re-pair after each recreate (steps 1 to 3); the laptop
  will show it as a new environment.
- Sessions can be listed and revoked with `t3 auth session list` /
  `t3 auth session revoke <id>` in the pod, or in Settings → Sharing & access.

Logs: `t3 serve` prints a one-time pairing token with full admin scope at
every start (`apps/server/src/startupAccess.ts`; it prints only the address
when run by T3's own service launcher, which does not apply in a container).
The entrypoint removes the token, URL and QR code lines and prints a pointer
to `t3 pair` instead. The token itself still exists for its 5 minutes and
cannot be read from the logs. `t3 pair` prints its code to the `kubectl exec`
terminal only.

Not used, and why:

- **Linked environments** (`t3 environment link`, Settings → Labs) let agents
  on one T3 server launch and steer threads on another (peer links, OAuth to
  `/mcp`; `docs/internals/05_remote.md`). The owner may later link the
  laptop's server to `cluster-main` so laptop agents can delegate to it; that
  is optional, needs the Labs setting on both sides, and is separate from
  being able to watch and steer the cluster from the laptop.
- **T3 Connect** (T3's relay, `t3 up --connect`) reaches hosts through T3's
  cloud and a Cloudflare tunnel with a T3 account. It would bypass the
  tailnet-only design and was not tried.

## Network

- Each environment is exposed on the tailnet only, as
  `https://t3-main.<tailnet>.ts.net` and `https://t3-untrusted.<tailnet>.ts.net`
  (Tailscale Ingress, HTTPS on 443, HTTP and WebSocket), forwarding to port
  3773 in the pod.
- `agents-main` egress: internet, cluster DNS, the gateway. Nothing else in
  the cluster.
- `agents-untrusted` egress: the same, and no ServiceAccount permissions
  beyond presenting its token to the gateway.
- Neither can reach Garage, the Kubernetes API, the node, or cloud metadata
  addresses.
- Ingress to both: the tailnet proxy only.
- T3 makes its own outbound calls at startup (model catalog, provider
  checks, T3 Connect status; seen in logs). These go to the internet and are
  covered by the egress rule above.

## Isolation and cleanup

- Worktree cleanup is a T3 server setting, `storageCleanup`, off by default,
  that runs "on startup, on change, and hourly"
  (`docs/user/project-settings.md`, "Storage cleanup";
  `packages/contracts/src/settings.ts`, `StorageCleanupSettings`). On first
  start the entrypoint seeds `/data/t3/userdata/settings.json` from
  `agent-env/settings.json`:
  - remove a worktree at the next run after its thread is settled
    (`worktreeSettledAfterDays: 0`), when its PR is merged, when its thread is
    deleted, or when a settled thread has no commits beyond the default
    branch;
  - remove worktrees inactive for 14 days;
  - but keep any worktree with uncommitted changes (`worktreeKeepWhen:
    uncommitted-changes`, T3's default safety rule; ignored files such as
    `.env` and build output do not count). Active sessions are never touched.

  So "wiped on task completion" means within an hour of the thread being
  settled, and not while uncommitted work would be lost. The owner can change
  this in Settings → Worktrees → Cleanup; later changes are kept because the
  seed is written only when the file is missing. Experiment: an invalid value
  in that file logs `failed to parse settings.json, using defaults`; the
  seeded file loads without the warning. That the rules then remove a real
  worktree was not tested.
- The seed also sets `linkedEnvironmentsEnabled: true` (T3's Labs setting,
  off by default), so the owner's T3 can link either environment. Without it
  T3 refuses with "Linked environments is off on that machine". It is in the
  seed because `cluster-untrusted` loses a hand-made change at every weekly
  recreation. Checked on T3 0.1.15 in both environments: with the key set by
  hand the settings file loads without a parse warning. Whether a link lets
  the linked side start work on the owner's machine is not documented and
  was not tested; unlink `cluster-untrusted` if that matters to you.
- `cluster-untrusted` is recreated weekly: the pod and its `/data` volume are
  deleted and recreated. Its pairing does not survive (see
  [Linking](#linking)); the owner re-pairs after each recreate. Its
  environment ID changes too.
- Upgrading T3 means a new image. A foreground `t3 serve` never updates
  itself (`docs/internals/07_server-updates.md`). Do not roll back to an older
  T3 on an existing volume: the database is migrated forward on start
  (v0.1.15 is at migration 133) and older servers cannot read it.

## Not verified

- An agent turn end to end: there are no model credentials for the
  container in testing.
- Pairing from the real desktop or phone app; the HTTP exchange a client
  performs was reproduced with curl instead.
- Behaviour on k3s: volume ownership, probes, NetworkPolicy, the tailnet
  proxy and WebSockets through it.
- Whether T3's headless browser (for agent browser tabs) works in this image;
  it downloads Chromium at first use and needs libraries the image does not
  include.
