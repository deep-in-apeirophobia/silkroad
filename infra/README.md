# infra

Cluster configuration for the agent platform. Step 1: one k3s node, Flux,
the Tailscale operator, and the comms gateway reachable on the tailnet only.
Step 2: Garage (S3) for pages and artifacts, the read-only pages server on the
tailnet, NetworkPolicies for namespace `agent-platform`, and image builds on
GitHub Actions (`../.github/workflows`). Step 3: the two T3 Code environments
`cluster-main` and `cluster-untrusted` on the tailnet, fenced by
NetworkPolicies, with `cluster-untrusted` recreated weekly (paused). Decisions come from
[../DESIGN.md](../DESIGN.md), [../docs/gateway-api.md](../docs/gateway-api.md),
[../docs/pages-api.md](../docs/pages-api.md) and
[../docs/agent-env.md](../docs/agent-env.md).

## Layout

```
infra/
  .sops.yaml                         SOPS rules: *.enc.yaml, age recipient (placeholder)
  bootstrap/                         run once on the VPS
    node-bootstrap.sh                zram, sysctls, k3s config, pinned k3s install
    k3s-config.yaml                  -> /etc/rancher/k3s/config.yaml
    kubelet-config.yaml              -> /etc/rancher/k3s/kubelet-config.yaml (swap)
    zram-generator.conf              -> /etc/systemd/zram-generator.conf
    zram-generator-legacy.conf       the same for systemd-zram-generator < 1.0 (Ubuntu 22.04)
    99-zram.conf                     -> /etc/sysctl.d/99-zram.conf
  clusters/main/                     Flux path for this cluster
    infrastructure.yaml              Kustomizations infra-controllers, infra-configs
    apps.yaml                        Kustomization apps (depends on infra-configs)
    agents.yaml                      Kustomization agents (depends on apps)
    user-apps.yaml                   Kustomization user-apps (after apps; nothing depends on it)
    portfolio.yaml                   Kustomization portfolio (atrin.dev, depends on nothing)
    flux-system/                     created by `flux bootstrap`, not hand-written
  infrastructure/
    controllers/tailscale-operator/  namespace, HelmRepository, HelmRelease, secret template
    configs/                         ProxyClasses "default", "agent-env" and "observability" (tailnet proxies)
  apps/namespace/                    namespace agent-platform, NetworkPolicies
  apps/gateway/                      SA, RBAC, PVC, Deployment, Service,
                                     tailnet Ingress, secret template
  apps/garage/                       garage.toml, PVCs, Deployment, Service,
                                     garage-init Job + script, secret template
  apps/pages/                        tailnet pages and public share servers
  agents/base/                       step 3, shared: namespace, SA "agent", StatefulSet t3,
                                     Service, tailnet Ingress, NetworkPolicies,
                                     t3-runtime.yaml (port and probes: how the image runs T3)
  agents/cluster-main/               namespace agents-main, environment.yaml, secret templates
  agents/cluster-untrusted/          namespace agents-untrusted, environment.yaml, secret template
  agents/untrusted-recycle/          weekly recreation (paused): CronJob, minimal Role, recycle.sh
  agents/main-keepalive/             CronJob, exec Role, keepalive.sh (usage windows)
  user-apps/                         the certificate of users' apps, which the gateway edits
  portfolio/                         atrin.dev: OCIRepository, HelmRelease, failed-deploy alert
  examples/gateway-client-pod.yaml   projected-token pod spec for gateway callers
  scripts/validate.sh                offline render + schema checks
  scripts/garage-credentials.sh      prints fresh Garage credentials for sops

../.github/workflows/
  build-image.yml                    reusable: build (and push) <component>/Dockerfile
  image-gateway.yml, image-pages.yml build on PRs, push to GHCR on main
  go.yml                             go vet + go test for every Go module on PRs
```

Flux applies in this order: `infra-controllers` (operator and its CRDs), then
`infra-configs` (objects of those CRDs), then `apps`, then `agents`. `agents`
is its own Kustomization so that a problem there never holds back the
platform.

## What runs where

| Object | Namespace | Notes |
|---|---|---|
| Tailscale operator | `tailscale` | HelmRelease, chart `tailscale-operator` |
| Tailnet proxy for the gateway | `tailscale` | created by the operator for Ingress `gateway-tailnet` |
| `gateway` Deployment, 1 replica, `Recreate` | `agent-platform` | SQLite at `/data/gateway.db` on PVC `gateway-data` (local-path) |
| `gateway` Service, ClusterIP :8080 | `agent-platform` | `http://gateway.agent-platform.svc.cluster.local:8080`, the `ap` default |
| Ingress `gateway-tailnet` (class `tailscale`) | `agent-platform` | `https://gateway.<tailnet>.ts.net`, routes `/v1` and `/healthz` only; `/metrics` stays in-cluster |
| `garage` Deployment, 1 replica, `Recreate` | `agent-platform` | Garage v2.6.0, single node, SQLite metadata on PVC `garage-meta`, blocks on PVC `garage-data` (both local-path) |
| `garage` Service, ClusterIP :3900 (S3), :3903 (admin) | `agent-platform` | `http://garage.agent-platform.svc.cluster.local:3900`; not exposed outside the cluster |
| `garage-init` Job | `agent-platform` | idempotent: layout, buckets `pages` and `artifacts`, the two access keys and their permissions |
| `pages` Deployment, 1 replica | `agent-platform` | stateless, reads bucket `pages` with a read-only key |
| `pages` Service, ClusterIP :8080 | `agent-platform` | `http://pages.agent-platform.svc.cluster.local:8080` |
| Ingress `pages-tailnet` (class `tailscale`) | `agent-platform` | `https://pages.<tailnet>.ts.net`, every path (page names are the first segment) |
| Tailnet proxy for the pages server | `tailscale` | created by the operator for Ingress `pages-tailnet` |
| `t3` StatefulSet, 1 replica | `agents-main` | T3 Code server `cluster-main`; `/data` on PVC `data-t3-0` (local-path, kept) |
| `t3` StatefulSet, 1 replica | `agents-untrusted` | T3 Code server `cluster-untrusted`; `/data` on PVC `data-t3-0` (local-path, deleted on scale-down) |
| Ingress `t3-tailnet` (class `tailscale`) in each | `agents-*` | `https://t3-main.<tailnet>.ts.net`, `https://t3-untrusted.<tailnet>.ts.net` |
| Tailnet proxies for the two T3 servers | `tailscale` | ProxyClass `agent-env`, which labels them `agent-platform/tailnet-proxy=agent-env` |
| `untrusted-recycle` CronJob | `agent-platform` | Paused. Mondays 04:00 UTC: scale `agents-untrusted/t3` to 0 and back, which wipes `/data` |
| `main-keepalive` CronJob | `agent-platform` | every 10 minutes: `kubectl exec` into `agents-main/t3-0`, ping Claude (haiku) and Codex (gpt-6-luna) when their 5-hour window has ended |

Only `pages-public` serves public page links. Its Traefik route uses
`websecure` on port 443. See the OWNER steps under "This deployment: france01".

### Garage

Single node, `replication_factor = 1`, SQLite for metadata (LMDB can corrupt
on an unclean shutdown, and with one node there is no peer to repair from).
No redundancy and no offsite copy: DESIGN.md accepts that for service data.

`garage-init` (`apps/garage/garage-init.sh`, run by a Job through Garage's
admin API) makes the cluster match the Secret `garage-credentials` on every
run:

- gives the node a role in the layout if it has none (zone `dc1`, capacity
  200 GB, in line with the `garage-data` PVC);
- creates buckets `pages` and `artifacts` if missing;
- imports the gateway and pages access keys from the Secret, and deletes keys
  named `gateway` or `pages` that the Secret no longer lists (rotation);
- sets permissions exactly: the gateway key reads and writes both buckets;
  the pages key reads `pages` and nothing else.

Keys are imported rather than generated by Garage, so the Secret in Git is the
only copy needed to rebuild. Garage never accepts a key id twice (not even
after deletion), so rotating a key means a new id as well as a new secret.
The script was tested against a local Garage v2.6.0 binary: fresh run,
re-run, rotation, reuse of a deleted id (refused with a clear error), and
S3 access with each key (the pages key cannot write `pages` or read
`artifacts`; a superseded key is refused).

### NetworkPolicies

`apps/namespace/network-policies.yaml`, enforced by k3s's embedded
kube-router controller:

| Policy | Selects | Allows in |
|---|---|---|
| `default-deny-ingress` | every pod in `agent-platform` | nothing |
| `gateway-ingress` | gateway | TCP 8080 from anywhere (agents in any namespace, tailnet proxy) |
| `pages-ingress` | pages | TCP 8080 from anywhere (tailnet proxy, in-cluster readers) |
| `pages-public-ingress` | pages-public | TCP 8081 from Traefik in kube-system, TCP 9090 from VictoriaMetrics in observability |
| `garage-ingress` | garage | TCP 3900 (S3) from gateway and pages pods; TCP 3903 (admin) from the `garage-init` Job only. Same-namespace selectors: nothing in `agents-*` matches |

Egress is not restricted in `agent-platform`. Any new workload in this
namespace needs its own allow policy. `gateway-ingress` already admits the
agent namespaces (callers authenticate per request); step 3 changed only its
comments and `garage-ingress`'s. The agent namespaces' own policies are in
"Step 3: agent environments" below. kube-router accepts traffic from the pod's own node, so kubelet
probes still work; the metrics scraper in step 5 will need a rule.

### Gateway identity and RBAC

ServiceAccount `agent-platform/gateway` is bound to a ClusterRole that allows
only `create` on `tokenreviews.authentication.k8s.io`. Callers in the cluster
mount a projected ServiceAccount token with audience `agent-platform-gateway`
at `/var/run/secrets/agent-platform/token`; see
[examples/gateway-client-pod.yaml](examples/gateway-client-pod.yaml). The
gateway reports such a caller as `sa:<namespace>:<serviceaccount>`.

### Assumptions about the gateway image

The `gateway/` agent should confirm these, or this directory changes to match:

- listens on `:8080` (the contract has no listen-address variable);
- serves `GET /healthz` (used for readiness and liveness);
- runs as uid/gid 65532 and needs to write only `/data` and `/tmp` (root
  filesystem is read-only);
- defines how `AP_ADMIN_KEY_HASH` is produced from an admin key.

Step 2: `/tmp` is a 512Mi disk-backed `emptyDir` in case the gateway spools
uploads, and the memory limit is 192Mi for S3 upload buffers.

### Assumptions about the pages image

Same as the gateway's, for `pages/` to confirm: `pages/Dockerfile` builds
with `pages/` as context, listens on `:8080` (`PAGES_LISTEN_ADDR`), serves
`GET /healthz`, runs as uid/gid 65532 with a read-only root filesystem (a
16Mi `/tmp` is mounted), and fits in 64Mi by streaming files from Garage.

### Step 3: agent environments

`agents/` implements [../docs/agent-env.md](../docs/agent-env.md). One base,
two overlays; the overlays differ only in namespace, `T3_ENV_LABEL`, memory,
`/tmp` size, Secrets and tailnet hostname, plus three untrusted-only lines
(volume retention `Delete`, `hostUsers: false`, smaller volume).

**Pod.** StatefulSet `t3`, one replica, pod `t3-0`, PVC `data-t3-0`
(local-path) at `/data`, disk-backed `/tmp`. The image fixes `HOME=/data/home`
and `T3CODE_HOME=/data/t3`; the manifests do not set them (validate.sh checks).
uid/gid 1000, non-root, read-only root filesystem, all capabilities dropped,
no privilege escalation, seccomp and AppArmor `RuntimeDefault`, namespace
enforcing Pod Security `restricted`. No CPU limit, as for the platform pods.

**`/data` ownership.** The image needs `/data` writable by uid 1000, and
`fsGroup` does not help: local-path volumes are host directories whose
ownership the kubelet does not change. They are writable anyway, because
k3s's local-path provisioner creates each volume directory with mode `0777`
(its setup script in ConfigMap `kube-system/local-path-config`:
`mkdir -m 0777 -p "${VOL_DIR}"`, with the parent at `0700` so other node users
cannot reach it). So there is no init container. A `chown` init container
could not run here anyway: it needs uid 0 or `CAP_CHOWN`, and Pod Security
`restricted` forbids both, so it would mean lowering the namespace to
`baseline` for a root container in the very namespace that holds hostile
content. If the provisioner's script is ever changed and `/data` is not
writable, the pod exits with `agent-env: /data is not writable by uid 1000`;
fix it on the node (step 13, item 7), not with a privileged pod.

**Identity.** ServiceAccount `agent` with `automountServiceAccountToken: false`
and no RBAC binding (validate.sh fails if any binding in the repo names an
`agents-*` ServiceAccount). The only token in the pod is the projected one for
audience `agent-platform-gateway` at `/var/run/secrets/agent-platform/token`,
which the Kubernetes API rejects. The gateway sees `sa:agents-main:agent` and
`sa:agents-untrusted:agent`, created on first use and allowed to message only
the owner. No gateway-side setup is needed.

**T3 runtime values** (verified by the image work for T3 Code 0.1.18,
docs/agent-env.md) are in `agents/base/t3-runtime.yaml` and nowhere else: port
3773 (as `containerPort` and `T3_PORT`) and the three probes on
`GET /.well-known/t3/environment`, which answers JSON without login. There is
no `/healthz`: T3 answers every unknown path with `200` and the web app's
HTML, so only that path proves the server is up (validate.sh checks). The
image's entrypoint starts `t3 serve`; no command or args are set. Pairing
needs no configuration. The Service, Ingress and NetworkPolicy refer to the
port by name (`http`). Clients use HTTP and WebSocket on one origin, through
the Tailscale Ingress at `https://t3-main.<tailnet>.ts.net` and
`https://t3-untrusted.<tailnet>.ts.net` (`agents/base/tailnet-ingress.yaml`,
which also has the raw-TCP fallback if WebSockets fail through it). Startup
probe: 2 minutes (the server is up in about 5 s on a new volume); image pull
time is not counted. Worktree cleanup is a T3 setting the image seeds, so
there is no cleanup job.

**Network** (`agents/base/network-policies.yaml`, the same for both):

| Policy | Allows |
|---|---|
| `default-deny` | nothing, ingress and egress, every pod in the namespace |
| `t3-ingress` | TCP `http` from pods labelled `agent-platform/tailnet-proxy=agent-env` in namespace `tailscale` (the two T3 tailnet proxies, via ProxyClass `agent-env`) |
| `egress-dns` | UDP/TCP 53 to CoreDNS (`kube-system`, `k8s-app=kube-dns`) |
| `egress-gateway` | TCP 8080 to the gateway pod in `agent-platform` |
| `egress-internet` | `0.0.0.0/0` except the ranges below; no IPv6 |

Excluded from the internet rule (assumed CIDRs; change them in that one file):
`10.0.0.0/8` (k3s pod `10.42.0.0/16` and service `10.43.0.0/16` defaults,
cni0/flannel, provider private networks), `172.16.0.0/12`, `192.168.0.0/16`,
`100.64.0.0/10` (tailnet, Alibaba metadata), `169.254.0.0/16` (cloud metadata
`169.254.169.254`), `192.0.0.0/24` (OCI metadata), `127.0.0.0/8`,
`0.0.0.0/8`, `224.0.0.0/4`, `240.0.0.0/4`, and **the node's public IP**
(placeholder `REPLACE_ME_NODE_PUBLIC_IP/32`; the Kubernetes API, kubelet, sshd
and Traefik listen there). The placeholder is not a valid CIDR, so the API
server rejects the policy and Flux applies nothing in `agents` until it is
set: the environments cannot start without the fence.

**Weekly recreation of cluster-untrusted.** `agents/untrusted-recycle/`.
**Paused** since the end of 2026 for a trial: see "While it is paused" below.
The untrusted StatefulSet has `persistentVolumeClaimRetentionPolicy.whenScaled:
Delete`: scaling it to 0 makes the StatefulSet controller delete `data-t3-0`
once `t3-0` is gone, and scaling to 1 starts a new pod on a new, empty volume.
So recreation is two scale calls. A CronJob in `agent-platform` (Mondays 04:00
UTC) runs `recycle.sh` with ServiceAccount `untrusted-recycler`, whose only
permissions are a Role in `agents-untrusted`: `get`/`patch` on
`statefulsets/scale` for `t3`, and `get` on pod `t3-0` and PVC `data-t3-0`, all
by name. Why this mechanism:

- the scale subresource changes only the replica count, so the recycler
  cannot change the image, command, volumes or security context, and cannot
  delete anything itself; deleting pods and PVCs, or patching the StatefulSet,
  would be broader, and a node-side timer would hold cluster-admin;
- the account lives outside the hostile namespace, so no pod there can run
  with its token, and `agents-untrusted` needs no egress to the API;
- it reuses the pinned curl image and the ConfigMap-script pattern of
  `garage-init`.

If the volume does not go away within 10 minutes, the script scales back to 1
anyway (the old volume stays) and the Job fails. It does not retry. Flux may
set replicas back to 1 if it reconciles in the seconds between the two calls;
the script tolerates that, but see "Recover" in step 13.

**Every recreation unpairs every device from `cluster-untrusted`.** T3 keeps
device sessions in its SQLite database under `/data/t3`, signed with keys in
the same directory, so a new volume means a new server with a new
environment ID that knows no device. There is no way to keep the pairing
without keeping the database, and the database holds the threads and state
the recreation exists to delete. So this is the intended trade: **after each
run, the owner re-pairs the laptop and the phone** (step 13, item 8,
with `-n agents-untrusted`), and removes the old `cluster-untrusted` entry on
each device. `cluster-main` is never recreated. Without a recreation, each device
stays paired while it uses the environment at least once every 30 days.

**While it is paused** (`suspend: true` in `agents/untrusted-recycle/cronjob.yaml`),
nothing else does what the recreation did:

- *Planted changes last.* An agent misled by something it read can change
  Claude Code's settings, hooks and skills in `/data/home`, the provider programs
  in `/data/provider-cache`, T3's database, or make itself a T3 session. That
  affected everyone for a week at most; now it lasts until the next recreation.
- *People's data stays.* The gateway deletes a conversation after 30 days without
  activity. The person's folder in `/data/inbox` and their T3 threads stay in the
  pod, also after `ap user rm`, and any other person's agent can read them.
- *Disk fills slowly.* A new volume is about 840 MB; a web app with its
  `node_modules` adds about 70 MB, a Nix toolchain 100 MB or more, a thread under
  1 MB. The node has 870 GB free (2026-12-31), and the volume has no enforced limit.
  T3's worktree cleanup goes on, but inbox folders are not worktrees.
- `/tmp` is emptied only when the pod is replaced. At 2Gi the kubelet evicts the
  pod, which then starts again with the same `/data`.
- `agent-env/settings.json` reaches a new volume only.

The model credential, network rules and spend limit protect as before; the
recreation never replaced that credential.

**Look once a week**, about a minute:

```sh
kubectl -n agents-untrusted exec t3-0 -- sh -c '
  du -xsh /data /data/inbox /data/nix /tmp
  t3 auth session list
  ls -la /data/home /data/home/.claude /data/home/.claude/skills
  cat /data/home/.claude/settings.json /data/home/.claude/CLAUDE.md'
```

`No such file` for the last two is the normal state: nothing here creates them.
`/data/inbox` is missing until the first message.
The skills are `ap` and `nix`. A clean result does not prove that nothing was
planted, since an agent can change what these commands print.

**Recreate by hand at once** when you see a session, setting, hook or skill you
did not make, an answer that mentions another person's affairs, or pages or
messages nobody asked for (then replace the model credential too), and after
`ap user rm` if that person's data has to go.

**Turn the schedule back on** after any such planted change or leak, when people
you do not know well get access, when `/data` passes 50 GB, or on 2027-02-01
unless you decide otherwise.

**Recreate by hand.** It works while the schedule is paused, takes about a minute
and deletes everything on the volume, so copy what exists nowhere else first:

```sh
ap inbox pause     # messages wait; let running answers finish (/inbox in the bot)
kubectl -n agents-untrusted exec t3-0 -- sh -c \
  'cd /data && tar cz --exclude=node_modules $(ls -d inbox repos 2>/dev/null)' > untrusted-files.tgz
kubectl -n agent-platform create job --from=cronjob/untrusted-recycle untrusted-recycle-manual
kubectl -n agent-platform logs -f job/untrusted-recycle-manual   # ends "done: agents-untrusted recreated"
kubectl -n agent-platform delete job untrusted-recycle-manual
ap inbox resume
```

Then pair your devices again (step 13, item 8). Conversations go on in new threads
with their recent history. T3 threads you started there yourself are gone.

**Resume the schedule:** set `suspend: false`, commit and push. The next run is the
following Monday at 04:00 UTC; between 04:00 and 05:00 on a Monday it starts at
once. Do not suspend or resume with `kubectl`: Flux puts back what is in Git.

**Keepalive of cluster-main's usage windows.** `agents/main-keepalive/`.
Claude and Codex subscriptions meter use in 5-hour windows that start at the
first request. A CronJob in `agent-platform` fires every 10 minutes and streams
`keepalive.sh` into `agents-main/t3-0` over `kubectl exec`; the script sends
"respond with one word" to Claude (`--model haiku`) and Codex
(`-m gpt-6-luna`) once that provider's current window has ended. The end is the
reset time the provider reports, kept under
`/data/home/.local/state/keepalive`: Claude sends it with every reply, Codex's
app-server gives it without a prompt. If real use opened the window first,
the script picks up that window's reset time. A failed ping (network, login) is
retried on the next run; after a usage limit it waits for the reported reset,
at most 5 hours at a time. The CLIs run in t3-0 because that
is where the logins are: Codex rotates the refresh token in
`/data/home/.codex/auth.json`, so a second copy would break one of them. The
cost is that ServiceAccount `main-keepalive` may `create` `pods/exec` on
`t3-0` (and `get` it), which is full control of cluster-main; it lives in
`agent-platform` so no agent pod can use it. **Stop it** with `suspend: true`
in `agents/main-keepalive/cronjob.yaml`.

**What NetworkPolicy and this pod spec do not close** (review against the
threat of hostile content in `cluster-untrusted`):

- *Shared kernel.* A kernel exploit from the container reaches the node and
  everything on it. Mitigations: seccomp/AppArmor defaults, no capabilities,
  and `hostUsers: false` for the untrusted pod (a user namespace; if the pod
  cannot start with it, removing it is the fallback, and on france01 it is
  removed: see "This deployment: france01"). There is no gVisor or
  Kata runtime; that would be the next step.
- *kube-router accepts all traffic from the node to local pods* (it is how
  probes pass the default deny). Any process on the node, and any
  `hostNetwork` pod (Traefik's svclb, for example), can reach the T3 ports.
  Policies cannot restrict it.
- *Node IP coverage depends on the owner's value.* If the node gets another
  public IPv4 address and it is not added, the API (6443), kubelet (10250) and
  sshd are reachable from the agent pods at that address (all still need
  credentials). kube-router hooks traffic from pods to the node's own
  addresses in its INPUT chain; this was not tested on a live cluster: run
  the checks in step 13.
- *DNS.* The pods use cluster DNS, so they can resolve Service names in other
  namespaces (names and ClusterIPs leak, connections do not), and DNS is a
  channel to the internet (moot, since the internet is open).
- *The gateway's port 8080 serves `/metrics`* to any in-cluster caller,
  including the agent pods.
- *Internet on every port.* The contract says "internet", so SMTP, SSH and
  everything else are open. Restricting `cluster-untrusted` to TCP 80/443 and
  UDP 443 would reduce abuse (spam, scanning) if the provider complains.
- *The model credential is readable by the agent* (it is an env var). A prompt
  injection can leak it. Use a separate, spend-limited key for
  `cluster-untrusted`.
- *Disk.* local-path does not enforce the 10Gi request; a runaway agent can
  fill the node's disk until the next recreation. `/tmp` is capped by the
  kubelet. Processes are capped at 4096 per pod (`podPidsLimit` in
  `bootstrap/kubelet-config.yaml`).
- *The tailnet.* Anyone on the tailnet can reach both T3 servers, but T3
  requires a paired session for everything except its metadata endpoint
  (`/.well-known/t3/environment`, the environment descriptor) and the web
  app's static files. The proxy pods are tagged `tag:k8s`; give that tag no
  outbound grants in the tailnet policy, so the proxies cannot be used to
  reach your devices.
- *Who can take over an environment.* A paired device controls its
  environment completely (threads, terminals, settings, every file under
  `/data`). These can get a session:
  - anyone who can `kubectl exec` into `t3-0`, by running `t3 pair`. That is
    the pairing path, so exec is the key to each environment. Only the
    owner's cluster-admin credential has it; validate.sh fails if any Role or
    ClusterRole in this repo grants `pods/exec`, `pods/attach` or
    `pods/portforward`, and the recycler's Role is limited to the scale
    subresource and two `get`s. Keep the kubeconfig as safe as the
    environments;
  - anyone who reads the one-time admin pairing token `t3 serve` prints at
    every start, within its 5 minutes. The entrypoint strips it from the pod
    log, so `kubectl logs` and a future log shipper (VictoriaLogs) never see
    it. The redaction matches T3 0.1.18's output (`Token:`, `Pairing URL:`,
    `App link:` lines and the QR code); after a T3 upgrade, check the first
    `kubectl logs` for a token before pairing anything;
  - anyone with root on the node (the database and signing keys are under
    `/var/lib/rancher/k3s/storage`);
  - **any process inside the pod.** Agents run as the same uid as the server,
    so an agent can read the database and signing keys, run `t3 pair` itself,
    and use the server on `127.0.0.1:3773` (loopback is not subject to
    NetworkPolicy). In `cluster-untrusted` a prompt injection therefore owns
    the T3 server as well as the agent, but only that one: its session cannot
    reach `cluster-main` (no route: the internet rule excludes the tailnet and
    pod ranges, and `t3-ingress` admits only the proxy), and a pairing code it
    leaks is useless without tailnet access. A recreation replaces
    the signing keys, so anything minted there lasts until the next one. In
    `cluster-main`, anything an agent changes in T3 persists.
- *The owner's devices render a hostile environment's output.* Pairing gives
  the device access to the server, not the reverse, but the laptop and phone
  apps display what `cluster-untrusted` sends. A client bug is the path from
  there to the owner's devices. Never set up T3's server-to-server "Linked
  environments" (Labs) with `cluster-untrusted`.
- *NetworkPolicy enforcement is only as good as kube-router.* If k3s is ever
  started with `--disable-network-policy` or a CNI that ignores policies,
  `cluster-untrusted` silently reaches the whole cluster. Step 13's checks are
  the only proof; re-run them after k3s upgrades.

## Memory budget

DESIGN.md allows about 2 GB for the platform. Kubelet settings (from
`bootstrap/k3s-config.yaml`):

| Reserved | Memory |
|---|---|
| kube-reserved (k3s server, containerd) | 640Mi |
| system-reserved (sshd, journald, etc.) | 256Mi |
| hard eviction threshold | 256Mi |
| **Pod allocatable on 8 GiB** | **about 6.8 GiB** |

Platform pods (limits set here; the rest are upstream defaults):

| Component | Request | Limit |
|---|---|---|
| gateway | 64Mi | 192Mi |
| Garage | 64Mi | 128Mi (measured: 21 MB idle, 32 MB peak during a 50 MB upload) |
| pages server | 24Mi | 64Mi |
| public share server | 24Mi | 64Mi |
| garage-init Job (runs to completion) | 16Mi | 32Mi |
| tailscale operator | 64Mi | 192Mi |
| tailnet proxies, gateway and pages (ProxyClass `default`) | 2 × 32Mi | 2 × 128Mi |
| Flux (source, kustomize, helm, notification) | 4 × 64Mi | 4 × 1Gi (upstream default) |
| Traefik, CoreDNS, metrics-server, local-path | k3s defaults | CoreDNS 170Mi, others unset |

| ProxyClass `agent-env` proxies, t3-main and t3-untrusted (step 3) | 2 × 32Mi | 2 × 128Mi |
| ProxyClass `observability` proxy, the metrics and logs UIs | 32Mi | 128Mi |
| untrusted-recycle Job (a minute per recreation) | 16Mi | 32Mi |
| main-keepalive Job (every 10 minutes, seconds; the CLIs run inside t3-0) | 32Mi | 64Mi |

This was estimated at 1.4–1.8 GiB at rest, k3s included. The node uses far more:
see "Measured on france01" below.

The whole node, with step 3 (DESIGN.md budget in the last column):

| Share | Request | Limit | DESIGN.md |
|---|---|---|---|
| k3s server, system, eviction threshold (reserved, not pods) | 1152Mi | — | ~2 GB platform, together with the row below |
| platform pods (table above, incl. 4 tailnet proxies) | ~0.8 GiB | ~1.3 GiB without Flux's 4 × 1Gi | |
| deployed services (step 4) | — | 1 GiB | 1 GB |
| observability (step 5, see "Step 5: observability") | 184Mi | 400Mi | ~300–400 MiB, agreed with the owner |
| `cluster-main` (`agents-main/t3`) | 2Gi | 3584Mi (3.5 GiB) | 3.5 GB |
| `cluster-untrusted` (`agents-untrusted/t3`) | 768Mi | 2Gi | 2 GB |

Measured for the agent-env image (under Docker, docs/agent-env.md): the T3
server idles at about 210 MiB. Each running Claude Code session adds its own
memory on top; the requests (2Gi, 768Mi) are sized for work, not for idle. What
the node really uses is under "Measured on france01" below.

The image is about 1.13 GB on disk (about 490 MB compressed); both environments
run the same tag, so the node stores it once. It counts against the image
filesystem eviction threshold (`imagefs.available<10%`); keep at most one old tag
around when upgrading.

Limits add up to more than the 6.8 GiB allocatable once Flux's upstream 1Gi
limits are counted; limits are ceilings, not reservations, and requests (about
3.6 GiB) fit. Under memory pressure the kubelet first evicts pods that are above
their request, those with the lowest priority before the others. That is
`cluster-untrusted` by design: PriorityClass `agents-untrusted` puts it below
every other pod. While it is under its 768Mi, a pod over its own request goes
first, usually `cluster-main`. An evicted pod starts again on the same volume.
With `LimitedSwap` each agent pod may swap in proportion to its request, on top
of its limit: 378Mi for `cluster-untrusted`. Agent memory limits are set in
`agents/cluster-*/environment.yaml`.
Lowering Flux's 1Gi limits is optional: after bootstrap, add a patch to
`clusters/main/flux-system/kustomization.yaml`.

**Measured on france01** (VictoriaMetrics, 14 days to 2026-12-31, working set;
the node has 8326 MiB):

| | Median | 99.9% | Peak |
|---|---|---|---|
| node | 5455 MiB | 6026 MiB | 6368 MiB |
| node without `cluster-untrusted` | 5047 MiB | 5727 MiB | 6009 MiB |
| outside pods: k3s, containerd, system, their file cache | 2817 MiB | 3974 MiB | 4366 MiB |
| `cluster-main` | 1207 MiB | 2812 MiB | 3115 MiB |
| `cluster-untrusted`, before the Telegram inbox | 410 MiB | 478 MiB | 806 MiB (start on a new volume) |

The part outside pods is three times the 896Mi reserved for it, so requests that
fit on paper do not prove that there is room. The PDS and knot in `atproto` came
later and add about 120 MiB (limits: 2 GiB).

`cluster-untrusted` with the inbox, on a laptop with the image's T3 and Claude
Code, the real runner and a stand-in for the model that makes real tool calls
(2026-12-31, working set):

| Work | One agent | Two agents |
|---|---|---|
| a chat | 600 MiB | 838 MiB |
| a page, ten tool calls | 792 MiB | 1122 MiB |
| a web app: `npm install` and build through Nix | 1248 MiB | |
| four pages, then two web apps, without a pause | 1585 MiB | 2161 MiB |

T3 takes about 300 MiB, a working agent 150 and the `t3` command waiting for it
100. An agent's process stays for 2 minutes after its answer, so messages in
quick succession add up; the rows below the chats include such processes. The first `nix shell` on a new volume takes 610 MiB once,
which would bring one agent's worst case to about 1.8 GiB (added up, not
measured together).

So 2 GiB holds one agent, and 1.5 GiB would not. Eviction starts when 7814 MiB
are in use for 90 seconds. With `cluster-untrusted` at its full 2 GiB and today's
`atproto`, the node would have passed that for 0.2% of those 14 days (about 20
minutes); at 2.5 GiB, for 38%.

Two agents at once need 3 GiB, and that needs a node with 16 GB: 5.0 GiB for
everything but the two agent pods at its 99.9% level, 3.5 for `cluster-main`, 3
for this pod, 0.5 for the threshold, and room for `atproto` to grow.

To see whether the limit was reached since the pod started (`oom_kill`):
`kubectl -n agents-untrusted exec t3-0 -- cat /sys/fs/cgroup/memory.events`.

zram swap is capped at min(RAM/2, 4 GiB) with zstd. The kubelet uses
`LimitedSwap`: only Burstable pods can swap, in proportion to their memory
request. Pod memory limits still cap each pod.

## Step 5: observability (metrics, logs, crash-loop alert)

`observability/` implements [../docs/panel-observability.md](../docs/panel-observability.md):
VictoriaMetrics and VictoriaLogs (single node each, 14 days), log collection,
and the crash-loop alert. Flux applies it with two Kustomizations in
`clusters/main/observability.yaml`: `observability` (after `apps`) and
`observability-services` (the scrape access in namespace `services`; it
fails and retries until step 4 has created that namespace, without holding
anything else back).

```
observability/
  namespace/           namespaces observability (Pod Security restricted) and
                       log-collector (privileged, for hostPath); NetworkPolicies
  victoria-metrics/    Deployment, PVC 5Gi, Service victoria-metrics-store,
                       scrape.yaml (it scrapes by itself, no vmagent), RBAC
  victoria-logs/       Deployment, PVC 25Gi, Service victoria-logs-store
  query-gateway/       vmauth: Services victoria-metrics:8428 and
                       victoria-logs:9428 (the contract's addresses), read-only;
                       tailnet Ingress monitoring-tailnet (the stores' web UIs)
  kube-state-metrics/  pods only, in the five namespaces
  log-collector/       Fluent Bit DaemonSet, fluent-bit.yaml, shape.lua
  crashloop-alerter/   shell loop in the pinned curl image, crashloop-alerter.sh
  services/            Role and NetworkPolicy in namespace services
                       (Flux Kustomization observability-services)
```

```
panel, gateway ──► query-gateway (vmauth, query paths only) ──► victoria-metrics-store ◄── scrapes: kubelet,
crashloop-alerter ─┘          │                                                            kube-state-metrics, gateway,
        │                     └──────────────────────────────► victoria-logs-store          pages, Garage, services pods
        └──► gateway POST /v1/messages                                  ▲
                                         log-collector (Fluent Bit) ────┘ /insert/jsonline
```

### Components and memory

The owner agreed to about 300–400 MiB for all of observability. Limits add
up to exactly 400Mi; `scripts/validate.sh` fails above that.

| Component | Why this one | Request | Limit | Measured (Docker, this config) |
|---|---|---|---|---|
| VictoriaMetrics `v1.157.0` | Single binary that also scrapes (Kubernetes pod discovery, relabelling, per-target limits), so no vmagent | 64Mi | 128Mi | 33 MiB resident on 8 CPUs with all jobs scraping |
| VictoriaLogs `v1.55.0` | The contract's log store; disk capped with `-retention.maxDiskSpaceUsageBytes=20GiB` | 48Mi | 128Mi | 28 MiB peak during a 3000-line burst |
| vmauth `v1.157.0` (`query-gateway`) | The only way to make the stores read-only for the panel and gateway: one port serves reads and writes, and a NetworkPolicy cannot tell them apart | 16Mi | 32Mi | 9 MiB peak |
| Fluent Bit `5.2.1` (`log-collector`) | Small (C), no Kubernetes API needed, and it parses nothing unless told to (see below) | 24Mi | 48Mi | 11 MiB peak during the burst |
| kube-state-metrics `v2.20.0` | Restart counts and `CrashLoopBackOff`, which the kubelet does not expose; `--resources=pods`, five namespaces, nine metrics | 24Mi | 48Mi | 12 MiB on the test cluster |
| `crashloop-alerter` (curl `8.23.0` + sh) | One query and one POST a minute need no rule engine | 8Mi | 16Mi | 6 MiB peak |
| **Total** | | **184Mi** | **400Mi** | **about 100 MiB** |

VictoriaMetrics sizes buffers by CPU count, and `GOMAXPROCS=2` keeps that
independent of the node. Without it the store averaged 108 MiB on the node's 8
CPUs, far above the 33 MiB of the first short test, and kept being OOM-killed
at its 128Mi limit (16 restarts by 2026-12-29; every one whose cause was
checked was an OOM kill). In a Docker test with 2600 series scraped every
second and dashboard-like queries, its anonymous memory peaked at 93 MiB with
8 and 55 MiB with 2.

Not used, and why:
- **vlagent** (VictoriaLogs' own collector, lighter still): its Kubernetes mode
  parses every line that looks like JSON or klog into fields and adds them
  next to the metadata, so a line from `agents-untrusted` such as
  `{"kubernetes.pod_namespace":"agent-platform"}` would add a forged
  namespace field and stream tag (read in its v1.55.0 source,
  `app/vlagent/kubernetescollector/processor.go`). There is no flag to turn
  that off.
- **vmalert + Alertmanager**: two more processes (about 50–80 MiB) and still an
  adapter, since the gateway takes `POST /v1/messages`, not Alertmanager's
  webhook body.
- **node-exporter**: the kubelet's cAdvisor already gives node memory and the
  root filesystem.

### Who can reach what

| To | From | Port |
|---|---|---|
| `query-gateway` (Services `victoria-metrics`, `victoria-logs`) | panel and gateway pods in `agent-platform`, `crashloop-alerter` | 8428, 9428 |
| `query-gateway` | the tailnet proxy of Ingress `monitoring-tailnet` (namespace `tailscale`, label `agent-platform/tailnet-proxy=observability` from ProxyClass `observability`) | 8428 |
| `victoria-metrics-store` | `query-gateway` | 8428 |
| `victoria-logs-store` | `query-gateway`; `log-collector` (writes) | 9428 |
| `kube-state-metrics` | VictoriaMetrics | 8080 |
| Garage admin port (`agent-platform`) | VictoriaMetrics, added to `garage-ingress` | 3903 |
| pods labelled `agent-platform/scrape=true` in `services` | VictoriaMetrics (`services/network-policy.yaml`) | `http` |

Both namespaces deny ingress and egress by default. Egress: `log-collector`
reaches only DNS and `victoria-logs-store:9428`; `query-gateway` only the two
stores; the alerter only `query-gateway` and the gateway; kube-state-metrics
only TCP 6443 (the API server); VictoriaLogs nothing but DNS. VictoriaMetrics'
egress is open: it must reach the API server and the kubelet at the node IP,
which differs per cluster, and service pods on any port from 1024 up.

vmauth forwards only the query paths listed in the contract, plus the
read-only paths the stores' web UIs need (below), and answers 400 to
everything else. Tested: `/api/v1/import/prometheus`, `/api/v1/write`,
`/api/v1/admin/tsdb/delete_series`, `/api/v1/export`, `/insert/jsonline`,
`/delete/*` and `..` path tricks are all refused, and nothing was written.

### The web UIs on the tailnet

The stores' own web UIs are on the tailnet for the owner, at
`https://monitoring.<tailnet>.ts.net`, through vmauth like everything else:

- `/vmui/`: VictoriaMetrics (MetricsQL queries and graphs, the cardinality
  explorer, top and active queries).
- `/select/vmui/`: VictoriaLogs (LogsQL search, hits graph, live tail).

Open **Dashboards** in `/vmui/` for Platform health, Agents and services,
and Gateway and Pages. These replace VMUI's built-in dashboard. Edit the JSON
in `observability/victoria-metrics/dashboards/` and list new files in the
parent `kustomization.yaml`. After Flux reconciles and Kubernetes updates
the mounted ConfigMap, reload VMUI. Dashboard edits need no store restart.

Both UIs take their server URL from the page's origin, so one hostname
serves both. `/` itself answers 400. Ingress `monitoring-tailnet`
(`query-gateway/tailnet-ingress.yaml`) is a Tailscale operator proxy like the
panel's: nothing on the public IP, no Traefik, and being on the tailnet is
the authentication. The proxy pod gets its own ProxyClass, `observability`,
whose label is the only thing `query-gateway-ingress` admits from namespace
`tailscale`. HTTPS with the tailnet certificate also keeps DNS rebinding out:
a page in the owner's browser cannot pose as this hostname.

VMUI loads `/prometheus/vmui/custom-dashboards` and uses `/prometheus`
as the base for its metrics queries. vmauth accepts the same read-only
metrics API paths with or without that prefix.

The other vmauth routes (`query-gateway/auth.yaml`) are the UIs' static
files (`/vmui/...`, `/select/vmui/...`), `/api/v1/status/{tsdb,top_queries,
active_queries,metric_names_stats}`, `/prettify-query`, `/expand-with-exprs`,
`/select/{buildinfo,tenant_ids}` and `/select/logsql/query_time_range`. All
read. `/api/v1/export` stays refused, so the metrics UI's "raw query" tab
does not work. The panel and the gateway can reach these paths too, which
changes nothing for them: still read-only. A second vmauth just for the UIs
would keep the contract's front narrower, but observability already uses its
whole 400Mi of limits.

**The agent namespaces are unchanged.** Their egress already allows only DNS,
the gateway pod and public addresses, so they have no route to the stores or
the API; no policy in `observability` admits them; no object of this step is
in `agents-*`. Logs and memory of the agent pods are read on the node (log
files, kubelet), not from the pods.

**RBAC**, all of it:

| ServiceAccount | May |
|---|---|
| `observability/victoria-metrics` | `get nodes/metrics` (the kubelet's `/metrics/resource` and `/metrics/cadvisor`; not `nodes/proxy`); `list`/`watch` pods in `agent-platform` and `services` (Roles) |
| `observability/kube-state-metrics` | `list`/`watch` pods (ClusterRole; `--namespaces` limits it to the five). Roles per namespace would put RBAC into `agents-*` and tie this Kustomization to `agents` and to step 4 |
| `observability/crashloop-alerter` | nothing in Kubernetes; projected gateway token only (`sa:observability:crashloop-alerter`, may message the owner) |
| `log-collector/log-collector`, VictoriaLogs, vmauth | nothing; no token mounted |

The kubelet is a static target at `status.hostIP` (one node), so no `list
nodes` is needed.

### Metrics

`victoria-metrics/scrape.yaml`: kubelet `/metrics/resource` (memory and CPU
per container, pod and node), kubelet `/metrics/cadvisor` (machine memory,
the root filesystem, the root cgroup's memory in use and each container's
memory limit), kube-state-metrics, the gateway and pages on port
`http` and Garage on `admin` (pod discovery in `agent-platform`), and pods in
`services` labelled `agent-platform/scrape=true` on the port named `http`.
Every target is a pod address or the kubelet; nothing goes through a Service
or Traefik, so a sleeping service is not woken.

Service pods are untrusted targets: `honor_labels: false` (a series claiming
`namespace="agent-platform"` is stored as `exported_namespace`, tested),
`sample_limit` and `series_limit` 2000 (a target exposing more is refused
whole, tested), `label_limit` 30, 2 MiB per scrape.

### Logs, and hostile content

Fluent Bit tails `/var/log/containers/*_<ns>_*.log` for the five namespaces,
joins the runtime's 16 KiB partial lines (`multiline.parser: cri`, capped at
256 KiB), and `shape.lua` builds each record from scratch: `log` (the line,
copied as one string), `namespace`/`pod`/`container` from the file name (the
kubelet names it; `_` cannot occur in Kubernetes names), `stream` from the
runtime's prefix, `service` from the pod name in `services`, and
`truncated`. No parser, Kubernetes filter or `Merge_Log` touches the content,
and `validate.sh` fails if one is added. Lines are cut at 32 KiB (4 KiB in
`agents-untrusted`) on a UTF-8 boundary; `agents-untrusted` is also throttled
to 10 lines/s averaged over a minute, and `services` and `agents-main` to 50
lines/s each for the whole namespace.

Tested with Fluent Bit 5.2.1 and VictoriaLogs v1.55.0 in Docker, on CRI log
files containing, from "agents-untrusted": a JSON line with forged
`namespace`, `pod`, `container`, `service`, `_stream`, `_msg`, `_time` and
`date`; a klog line with `namespace="agent-platform"`; a fake CRI prefix; a
logfmt line; invalid UTF-8, NUL, ANSI escapes and CR; quotes, backslashes and
`<script>`; a query-string lookalike; a 4-byte character across the cut; a
300 KiB split line; a 100 KB unsplit line. Every one was stored in
`{namespace="agents-untrusted", pod="t3-0", container="t3"}` with the text as
`_msg` and no extra field (invalid UTF-8 bytes are dropped); `_time` was the
runtime's timestamp, not the forged one; the oversize lines were truncated or
skipped and the next line still arrived; `kube-system` was not collected. A
3000-line burst from each of two namespaces: all 3000 platform lines stored,
588 from `agents-untrusted`.

### Crash-loop alert

`crashloop-alerter.sh`, once a minute: if kube-state-metrics is up, query
for containers in `agent-platform` and `services` that, in the last 20
minutes, restarted at least twice
(`increase(kube_pod_container_status_restarts_total[20m]) >= 2`) or were seen
waiting in `CrashLoopBackOff`. The restart count is the term that matters:
on k3s v1.36 a container in back-off reports `terminated` (reason `Error`)
almost all of the time and `waiting`/`CrashLoopBackOff` only briefly, so a
scrape rarely sees the waiting reason. With the waiting reason alone, the
test cluster never raised the alert. A container that appears is an
incident: one `POST /v1/messages` to the owner, with an `idempotency_key` of
the incident, so a retry after a 5xx never sends twice. It stays open
without further messages while it keeps appearing, and closes when it no
longer does. The window is four times the kubelet's 5-minute maximum
back-off, so a container at the longest back-off still restarts twice
inside it.
Open incidents live in an `emptyDir`, so a crash of the alerter does not
repeat messages.

Tested against VictoriaMetrics, vmauth and a fake gateway and
kube-state-metrics: two incidents gave two messages and no more over
several minutes; `agents-main` and `ContainerCreating` were ignored; a new
incident during a gateway 503 was retried with the same key and delivered
once; a kube-state-metrics outage skipped rounds without closing anything;
an incident that stopped closed after the window and a recurrence sent one
new message; a container restart sent nothing again.

### What validate.sh checks for this step

Its "observability" block (self-contained, after the agent-environment
block) renders `observability/` and `observability/services/` and fails if:
either namespace lacks its default deny; a store, vmauth or
kube-state-metrics admits any peer other than those in the table above (or a
rule without `from`, an IP block, or a selector broader than one namespace
and one app); anything admits `agents-*`, `services` or `previews`; the
collector's egress goes anywhere but DNS and VictoriaLogs; open egress
appears on anything but VictoriaMetrics and kube-state-metrics (6443); the
`services` policy admits more than VictoriaMetrics on `http`; an object lands
in `agents-*`, or an Ingress or non-ClusterIP Service appears; the contract's
two Services stop pointing at vmauth; RBAC or bindings differ from the table
above; a pod loses its hardening, gains a token or host access it should not
have, or has no memory limit; limits exceed 400Mi; the alerter's token
changes audience or path; `fluent-bit.yaml` gains a parser, Kubernetes
filter or `Merge_Log`, or collects other namespaces; vmauth gains a write,
admin or other path or upstream; the scrape config discovers other
namespaces, adds static targets, or trusts service labels. The step 3 Garage
check now allows exactly the one VictoriaMetrics rule. Each of these was
checked by breaking it on a copy of the repo and seeing validate.sh fail.

### Known gaps

- If the alerter **pod** is replaced (config change, node reboot) while an
  incident is open, that incident is reported once more.
- If the **gateway** itself crash-loops, the alert cannot be delivered until
  it recovers (the alerter retries); it is the only channel.
- `service` on log lines comes from the pod name and assumes the chart's
  Deployment is named after the service (docs/deploy-api.md says so);
  `service` on metrics comes from the pod label.
- The collector runs as root (no capabilities) with read-only access to every
  pod's log files on the node, not only the five namespaces'. A Fluent Bit
  exploit through log content would get that, plus its offset file, and could
  reach only DNS and VictoriaLogs' insert port. It has no token.
- `agents-untrusted` can still fill its share of the 20 GiB with up to about
  3.5 GB a day, pushing out the oldest days of everyone's logs sooner.
- The Garage admin port is open to VictoriaMetrics for `/metrics`; the admin
  API still requires the admin token.
- kube-state-metrics' token can list pods in every namespace (see RBAC).
- A second node would need node discovery (and `list nodes`) instead of the
  static kubelet target.
- The alerter's first round after its pod starts can fail to connect
  (seen three times on the test cluster, before the pod's NetworkPolicy
  rules were in place). It logs the failure and the next round works, so an
  alert can be a minute late.
- vmauth answers its own `/metrics` and `/-/reload` to the panel and the
  gateway. Reload only re-reads the mounted config.
- `services` and `agents-main` share one log throttle per namespace, so one
  noisy service can cause another's lines to be dropped. A service that
  writes 32 KiB lines on purpose can still fill the 20 GiB cap within hours.
- Changed after the cluster test and not run on a cluster: the cAdvisor
  series for container memory limits and node memory, the dropped metric
  name prefixes for services, and the `services` and `agents-main` log
  throttles.
- Not tested on a cluster: the Flux Kustomizations themselves (the manifests
  were applied with `kubectl apply -k`), the Garage scrape, real Telegram
  delivery, and the alerter's behaviour when its own container restarts.

### Tested on a cluster

On 2026-12-09, on a temporary 8 GB Ubuntu 24.04 node bootstrapped with
`bootstrap/node-bootstrap.sh` (k3s v1.36.7), with Flux v2.10.1 installed and
`apps/namespace`, `services`, `agents`, `observability` and
`observability/services` applied with `kubectl apply -k`:

- All six pods ran with no restarts, and again after a node reboot. Memory
  after 15 minutes: VictoriaMetrics 48 MiB, VictoriaLogs 19 MiB,
  kube-state-metrics 12 MiB, Fluent Bit 8 MiB, vmauth 5 MiB, alerter under
  1 MiB.
- Scraping: the kubelet jobs (ServiceAccount token, TLS), kube-state-metrics,
  the gateway and a pod in `services` (named port `http`) were all `up`.
  Labels `namespace`, `pod` and `service` forged by the pod arrived as
  `exported_*`. The memory-by-service join returned the service.
- Fences: a pod labelled `panel` in `agent-platform` reached the query front
  and nothing else. Write, admin and target paths returned 400. Pods in
  `services` and `agents-untrusted`, and an unlabelled pod in
  `agent-platform`, reached neither the front, the stores nor
  kube-state-metrics.
- Logs: lines from `services`, `observability` and `agents-untrusted`
  arrived with the right `namespace`, `pod`, `service` and `stream`. Forged
  JSON and CRI-prefix lines stayed text in `_msg`. Of a 5000-line burst,
  `services` stored all 5000 (before its throttle was added) and
`agents-untrusted` 541. A 100 kB line was
  stored truncated.
- Alert: a crash-looping pod in `services` produced one message, which the
  real gateway accepted from `sa:observability:crashloop-alerter` (the
  Telegram host was pointed at localhost). No second message followed in
  later rounds or after the reboot.

## Secrets: SOPS with age

**Recommendation:** commit Secrets to this repo encrypted with
[SOPS](https://github.com/getsops/sops) and [age](https://github.com/FiloSottile/age),
and let Flux's kustomize-controller decrypt them when it applies them. This
keeps the repo enough to rebuild the cluster (DESIGN.md). Only one key lives
outside Git: the owner's age private key, kept in a password manager with a
copy in the cluster as Secret `flux-system/sops-age`. It needs no extra
controller, which suits one node.

How it works here:

- `infra/.sops.yaml` encrypts files named `*.enc.yaml`, only their
  `data`/`stringData` values, for one age recipient (a placeholder until the
  owner sets it).
- Every Flux Kustomization in `clusters/main/` has
  `decryption: {provider: sops, secretRef: {name: sops-age}}`.
- Each Secret has a plaintext template, `*.example.yaml`, that no
  kustomization references. The owner creates the real `*.enc.yaml` with
  `sops edit`, so the plaintext is never written into the repo.
- `scripts/validate.sh` fails if a `*.enc.yaml` file is not encrypted, or if a
  `kind: Secret` manifest appears in any other file except a template.

There are three platform Secrets, and three for step 3:

| File (owner creates) | Secret | Used by |
|---|---|---|
| `infrastructure/controllers/tailscale-operator/operator-oauth.enc.yaml` | `tailscale/operator-oauth` (`client_id`, `client_secret`) | Tailscale operator |
| `apps/gateway/gateway-env.enc.yaml` | `agent-platform/gateway-env` (gateway env vars) | gateway (`envFrom`) |
| `apps/garage/garage-credentials.enc.yaml` | `agent-platform/garage-credentials` (RPC secret, admin token, two S3 key pairs) | Garage, `garage-init`, gateway and pages (each reads only its keys) |
| `agents/cluster-main/agent-model.enc.yaml` | `agents-main/agent-model` (`CLAUDE_CODE_OAUTH_TOKEN`, optional `CLAUDE_API_FALLBACK_KEY`, `OPENAI_API_KEY`, `OPENROUTER_API_KEY`) | `cluster-main` (`envFrom`) |
| `apps/gateway/gateway-github.enc.yaml` | `agent-platform/gateway-github` (GitHub App ID, private key, repository list) | gateway (`envFrom`) |
| `apps/gateway/gateway-app-source.enc.yaml` (not made yet) | `agent-platform/gateway-app-source` (platform account of `docs/app-source.md`) | gateway (`envFrom`) |
| `agents/cluster-main/agent-github-ssh.enc.yaml` | `agents-main/agent-github-ssh` (`id_ed25519`, git over SSH to github.com) | `cluster-main` only |
| `agents/cluster-untrusted/agent-model.enc.yaml` | `agents-untrusted/agent-model` (separate credentials, no fallback key) | `cluster-untrusted` (`envFrom`) |

`scripts/validate.sh` also checks that every `secretKeyRef` and `secretRef`
in `apps/` and `agents/` names a Secret and key that exist in a template for
the same namespace.

Until each file exists and its line in the matching `kustomization.yaml` is
uncommented, that kustomization does not include it. The operator and the
gateway won't start without them.

## Pinned versions

| Component | Pin | Status |
|---|---|---|
| Ubuntu | 24.04 LTS | assumed distro |
| k3s | `v1.36.7+k3s1` (in `bootstrap/node-bootstrap.sh`) | **needs check**: the release exists (GitHub, 2026-12-05), but I couldn't fetch the stable channel. Use the latest patch of the `stable` minor from https://update.k3s.io/v1-release/channels |
| Flux | `v2.10.1` (bootstrap `--version`) | latest GitHub release on 2026-12-05; check again before bootstrap |
| tailscale-operator chart | `1.106.4` | latest in https://pkgs.tailscale.com/helmcharts on 2026-12-05; check again before apply |
| Flux APIs | Kustomization `kustomize.toolkit.fluxcd.io/v1`, HelmRelease `helm.toolkit.fluxcd.io/v2`, HelmRepository `source.toolkit.fluxcd.io/v1` | validated against published schemas |
| Garage | `docker.io/dxflrs/garage:v2.6.0@sha256:4b5a318f…` (in `apps/garage/deployment.yaml`) | latest stable release on 2026-12-08 (v3.0.0-beta1 exists; not used). Config and admin API v2 checked against the v2.6.0 source and tested locally with the v2.6.0 binary |
| curl image (garage-init) | `docker.io/curlimages/curl:8.23.0@sha256:3fb7e13e…` | latest tag on Docker Hub on 2026-12-08; uid 100 / gid 101 checked in the image |
| gateway image | `ghcr.io/deep-in-apeirophobia/silkroad-gateway:REPLACE_ME_COMMIT_SHA` | name final; tag **placeholder** until CI has pushed from `main` (`apps/gateway/kustomization.yaml`) |
| pages image | `ghcr.io/deep-in-apeirophobia/silkroad-pages:REPLACE_ME_COMMIT_SHA` | same (`apps/pages/kustomization.yaml`) |
| agent-env image | `ghcr.io/deep-in-apeirophobia/silkroad-agent-env:REPLACE_ME_COMMIT_SHA` | name final: what `.github/workflows/image-agent-env.yml` pushes (`ghcr.io/${GITHUB_REPOSITORY,,}-agent-env`, full-SHA and `latest` tags, on main). Tag **placeholder** until CI has pushed (`agents/base/kustomization.yaml`) |
| T3 Code, Claude Code, gh (inside agent-env) | `0.1.18`, `2.1.358`, `2.106.0` | pinned with checksums in `agent-env/Dockerfile`. Never move T3 back on an existing volume: its database migrates forward only |
| GitHub Actions | `actions/checkout` v7.0.1, `actions/setup-go` v7.1.0, `docker/setup-buildx-action` v4.4.1, `docker/login-action` v4.8.0, `docker/metadata-action` v6.2.0, `docker/build-push-action` v7.4.0 | latest releases on 2026-12-08, pinned by commit SHA (resolved with the GitHub API) |
| VictoriaMetrics, vmauth | `docker.io/victoriametrics/victoria-metrics:v1.157.0@sha256:322a7a92…`, `docker.io/victoriametrics/vmauth:v1.157.0@sha256:f2691155…` | step 5; latest release two weeks old on 2026-12-08 (v1.158.0 is a day old; not used yet). Flags and scrape config checked against the v1.157.0 docs and tested with this image |
| VictoriaLogs | `docker.io/victoriametrics/victoria-logs:v1.55.0@sha256:7bec543b…` | step 5; latest release on 2026-12-08; tested with this image |
| Fluent Bit | `docker.io/fluent/fluent-bit:5.2.1@sha256:8db4e4fc…` | step 5; latest release on 2026-12-08 (5.1.4+ needed: earlier versions did not cap the `cri` multiline buffer); tested with this image |
| kube-state-metrics | `registry.k8s.io/kube-state-metrics/kube-state-metrics:v2.20.0@sha256:42cfe3723a5f058171c627537fb57a3ea0f26e4380fa18555a95cb1a1b4cfc5b` | step 5; latest release on 2026-12-08; digest as pulled by the test cluster on 2026-12-09 |

## This deployment: france01

The cluster in `clusters/main` is the owner's server `france01`
(185.216.26.125), and it is not the empty Ubuntu 24.04 VPS the runbook
assumes. It runs Ubuntu 22.04 (kernel 5.15) and a k3s cluster that is two
years old, with Traefik on public 80/443, cert-manager, `portfolio`
(atrin.dev) and `default/hello-world-nginx`. Outside k3s it runs `danted`,
`dnstt-server` and the nftables table `inet host_guard`
(`/etc/host-guard.nft`). The platform was installed next to all of that on
2026-12-09. What differs from the runbook:

| Runbook | On france01 | Why |
|---|---|---|
| Step 5, a new VPS with only TCP 22 open | The existing server. `host_guard` accepts TCP 22, 80, 443 and 6443 from anywhere and was not changed | The owner's firewall and public sites stay as they are. 6443 is open to the internet, against step 5's advice |
| Step 6 on an empty Ubuntu 24.04 | `node-bootstrap.sh` extended: Ubuntu 22.04, `linux-modules-extra` before `systemd-zram-generator`, `zram-generator-legacy.conf`, apt retries, no service restarts by needrestart | 22.04 ships zram-generator 0.3.2, which has no `zram-size`, and its install script fails without the zram module |
| Step 6, one k3s start | Upgrade v1.36.5 to v1.36.7 and two k3s restarts. The script backs up the datastore first and follows the k3s procedure for secrets encryption on an existing cluster (`secrets-encrypt enable`, restart, `rotate-keys`, restart) | The cluster had 37 unencrypted Secrets. Pods kept running; Traefik was replaced once by the chart upgrade |
| k3s from the `stable` channel | `v1.36.7+k3s1`, the newest v1.36 patch. `stable` is v1.37.3 | This repo was validated and tested on 1.36 |
| Step 9, `flux bootstrap github` with a personal access token | `clusters/main/flux-system/` is committed by pull request (`flux install --version=v2.10.1 --export`, plus a GitRepository over HTTPS without a Secret) and applied with `kubectl apply -k` | The repository is public, so Flux needs no credential, and nothing pushes to `main` directly |
| `hostUsers: false` on `cluster-untrusted` | Removed | Kernel 5.15 has no idmapped mounts for overlayfs; the pod cannot start with it. See below |
| The `tailnet` Traefik entry point comes from `services/traefik-tailnet.yaml` | It is in the node's `traefik-config.yaml`; `services/traefik-node-config.yaml` is a copy for `validate.sh` | k3s already owns HelmChartConfig `kube-system/traefik` on this server (image pin, ports). Two owners would overwrite each other. |
| Flux reads the services repository over HTTPS with a token | SSH with a read-only deploy key (`services-repo-auth`: `identity`, `identity.pub`, `known_hosts`) | A deploy key is limited to one repository and can be created with `gh`. Fine-grained tokens can only be created in the browser. |
| The panel waits for owner values | `panel-env` sets `PANEL_PUBLIC_ADDR: ""`, so only the tailnet listener runs | Without the Secret the panel pod cannot start, `apps` (`wait: true`) never becomes Ready, and `agents` and `observability` wait on `apps` |
| Step 13, agent Secrets exist before the environments start | `agent-model` and `agent-github-ssh` are referenced with `optional: true`; `cluster-main`'s `agent-model` is created by hand and not in Git | The environments start and can be paired without them. Add the Secrets later, or sign the provider in from T3 on `cluster-main` |
| Email through Postmark | Proton SMTP: `AP_EMAIL_PROVIDER: smtp`, `smtp.protonmail.ch:587`, token in `gateway-env` | The owner's mail for `atrin.dev` is on Proton. `hello-world-nginx` was removed on 2026-12-10 at the owner's request |

**User namespace.** Without `hostUsers: false`, uid 1000 in the
`cluster-untrusted` container is uid 1000 on the node. A container escape
then lands as that uid, not as an unmapped one. The other fences are
unchanged. To get it back, boot a kernel 5.19 or newer (on 22.04:
`apt install linux-generic-hwe-22.04` and a reboot; the zram module then
comes with the kernel's own `linux-modules-extra`), run a test pod with
`hostUsers: false`, and restore the line in
`agents/cluster-untrusted/environment.yaml`.

**Traefik.** k3s applies `/var/lib/rancher/k3s/server/manifests/traefik-config.yaml`
on the node as HelmChartConfig `kube-system/traefik`. It pins the Traefik
image to 3.7.16 and sets the `web` and `websecure` ports. Step 4's
`services/traefik-tailnet.yaml` defines the same object with only the
`tailnet` port. Applied by Flux, it would remove the pin, and k3s would
write its own version back at every start. So the `tailnet` port is in the
file on the node, the HelmChartConfig is gone from
`services/traefik-tailnet.yaml`, and `services/traefik-node-config.yaml`
keeps a copy of the node file for `validate.sh`. Change the two together.

### Public share links on france01

The two hostnames `share.atrin-hojjat.com` (testing) and `share.atrin.dev`
(public) use one `pages-public` route. Traefik limits each client
(`CF-Connecting-IP`, set by Cloudflare) to 30 requests per second with a burst
of 60 across both hosts. Only Cloudflare can connect: both zones have
Authenticated Origin Pulls on (zone setting `tls_client_auth`), and the route's
TLSOption `cloudflare-origin-pull` requires Cloudflare's origin-pull client
certificate (`apps/pages/public-origin-pull.yaml`). A direct connection to the
node's IP with a `share` SNI fails the TLS handshake. Turning Authenticated
Origin Pulls off in either zone takes that zone's share host down. Traefik access logs are off for this route
because the path contains the bearer token. VictoriaMetrics scrapes the pod
directly on 9090. The Service exposes only 8081.

1. **OWNER** Generate a key with `openssl rand -hex 32`. Use `sops edit
   infra/apps/gateway/gateway-env.enc.yaml` to add it as `AP_SHARE_KEY`, as
   shown in `gateway-env.example.yaml`. Keep plaintext out of Git. The gateway
   and `pages-public` read the same value. The latter gets just that field as
   `PAGES_SHARE_KEY`. Restart both after a change. Rotation invalidates old
   signatures. Create new links after rotation.
2. **OWNER** Pin gateway and pages images built with share support in the
   respective app kustomizations before rollout. The old pages image listens
   on 8080 and will fail the public pod's readiness check on 8081. Only then
   uncomment `public.yaml` and `public-ingress.yaml` in
   `infra/apps/pages/kustomization.yaml` (do this after step 3 too, so the
   route starts with its certificate). The gateway
   Deployment sets `AP_SHARE_BASE_URL=https://share.atrin.dev`. Set it to
   `https://share.atrin-hojjat.com` to print testing URLs instead. Changing
   the host leaves tokens valid on both.
**Current state (2026-12-14):** steps 1 to 4 are done. The certificate is
`apps/pages/public-cert.yaml` (Certificate `pages-public-tls` from the node's
ClusterIssuer `letsencrypt`, HTTP-01, plus a NetworkPolicy letting Traefik
reach the solver pods). Each zone has a Cloudflare Configuration Rule for its
`share` host that sets SSL to Full (strict) once the certificate is issued.

3. **OWNER** Use cert-manager with an issuer that covers both zones to issue
   a certificate with **both** DNS names above into Secret `pages-public-tls`
   in `agent-platform`. Confirm renewal works for both names.
4. **OWNER** In each Cloudflare zone, create a proxied `share` A record for
   `185.216.26.125`. Enable HTTPS and Full (strict) origin TLS, preserve the
   host and path, bypass caching for both hosts and keep token paths out of
   request logs. Check edge certificate coverage for both hosts.
5. **OWNER** On each host check `/healthz` returns 200, and `/metrics` and a
   plain page name return 404. Share a disposable page, open the same path on
   both hosts, then run `ap share revoke <id>`. Both must return 404 after
   five seconds.

### Subdomain shares

`ap share <page> --slug <name> --permanent --subdomain` publishes a page at
`https://<name>.tinyapps.atrin.dev/`, an origin of its own, so it can be an
installable, offline app (`docs/pages-api.md`, "Subdomain shares"). The route
is `apps/pages/public-subdomain-ingress.yaml`, to the same `pages-public` pods.

To add an app:

1. Add `<name>.tinyapps.atrin.dev` to `apps/pages/public-subdomain-cert.yaml`,
   merge, and wait until `kubectl -n agent-platform get certificate
   pages-public-subdomain-tls` is `Ready` again. Until then browsers refuse the
   host. Names appear in public certificate logs.
2. **OWNER** Run the `ap share` command above.

The hosts are not proxied by Cloudflare, unlike `share.atrin.dev`. Its free
certificate covers one level below the zone, and `<name>.tinyapps.atrin.dev` is
two. So `*.tinyapps` is a **DNS only** A record for `185.216.26.125`, the node's
address is public, there is no DDoS protection, and rate limits are per app and
in total, not per visitor. A wildcard certificate would need a DNS token, which
Cloudflare can only limit to the whole zone.

A domain used only for shares (`<name>.example.page`) could be proxied with the
free certificate, and its pages could not set cookies for `atrin.dev`. To
change the domain, edit `apps/gateway/deployment.yaml`
(`AP_SHARE_WILDCARD_DOMAIN`), `apps/pages/public.yaml`
(`PAGES_SHARE_WILDCARD_DOMAINS`), `apps/pages/public-subdomain-*.yaml` and
`apps/panel/deployment.yaml` (`PANEL_SHARE_WILDCARD_DOMAINS`). Installed apps
cannot move to another domain. If the new hosts are proxied, also restore the
`cloudflare-origin-pull` TLS option and the `CF-Connecting-IP` limit in the
route, as in `apps/pages/public-ingress.yaml`.

### Users' apps

People on your list can write to agents through the Telegram bot ("Telegram
inbox" below) and publish through `cluster-untrusted`: each app at its own
host `https://<app>.<user>.tinyapps.atrin.dev/`, and links on
`share.atrin.dev` for at most 7 days (`docs/pages-api.md`, "Users' shares").
They only need Telegram, not the tailnet or T3. `<user>` is their Telegram id, or
`alice` for someone with an account `alice.pds.atrin.dev`. To let someone in:

- They send `/start` to the bot, and you press Allow. Or
- you send the bot `/allow` and pick them, or `/allow <Telegram ID or Bluesky
  handle>`. `/people` lists everyone and removes them. Or
- **OWNER** `ap user add telegram:<numeric user id> --name <name>`, or `ap user add
  bluesky:did:plc:<id> --telegram <numeric user id>`. The Telegram account must be
  that person's own: it writes, approves and publishes for them. Without
  `--telegram` they cannot write to the bot, and you approve their apps yourself.
  They have to open the bot once and press Start.

The agent that answers them publishes without asking. Other agents there can run
`ap share <page> --slug <app> --permanent --subdomain
--user telegram:<id>`, or `ap share <page> --user telegram:<id>` for a link, and
the bot asks that person first. `ap share list` shows the result,
`ap share revoke <id>` takes one app down, and `ap user rm <user>` takes down
all of a person's apps and links and closes the bot to them.

The route is `apps/pages/public-user-ingress.yaml`. The certificate,
`user-apps/certificate.yaml`, is the one object of this repository that
the gateway edits; a Role and an admission policy
(`apps/pages/public-user-cert.yaml`) limit it to adding and
removing such hosts. It is a Flux Kustomization of its own that nothing waits
for, so that a failed Let's Encrypt order does not hold back other updates. If the object is ever deleted, Flux creates it with no
users' hosts, and the next approval puts them all back.

What this leaves open:

- These are other people's pages under `atrin.dev`, accepted because the owner
  trusts them. A page that browsers flag as phishing can get the whole domain
  flagged, the portfolio included. Moving to a domain used for nothing else
  means the places listed under "Subdomain shares", the two `public-user-*`
  files and the pattern in the admission policy.
- They can set cookies for `atrin.dev` and are same-site with everything on it.
- Users of `cluster-untrusted` share one identity, so one user's agent can use up
  another's five questions an hour, or republish their page so that the approval
  is refused. An agent that goes looking for another person's conversation ID
  could publish under their subdomain while they are being answered; they would
  see the bot's message.
- The approval proves who agreed, not that the page is harmless.
- One name that Let's Encrypt cannot validate blocks every new address, and in
  the end the renewal of all of them. Watch the Certificate's `Ready` condition.

### Public services

Agent services are on the tailnet only unless one has its own public hostname
(`docs/deploy-api.md`, "Public services"). The app's repository asks for the
host in `ap.yaml`; nothing about the app is configured here.

Once per **domain** (the policy and the gateway allow `atrin.dev` and
`atrin-hojjat.com`):

1. **OWNER** Turn on Authenticated Origin Pulls in the Cloudflare zone, as for
   the share hosts, and set the zone's SSL mode to Full. Without a certificate
   for the host, Traefik serves its default one, which Full accepts and Full
   (strict) does not. To use strict, put a Cloudflare Origin CA certificate for
   `*.<domain>` in a TLS Secret that an IngressRoute or TLSStore refers to;
   Traefik picks it by hostname.
2. Add the domain to `AP_PUBLIC_DOMAINS` in `apps/gateway/deployment.yaml` and
   to the `public_host` rule in `services/admission-policies.yaml`.

Once per **host**:

1. **OWNER** In Cloudflare, create a proxied A record for the host to
   `185.216.26.125`.
2. **OWNER** `ap expose <service> --host <host> --repo <owner/name>`.
3. Deploy the app with `public_host: <host>` in its `ap.yaml`.

To take one down: `ap unexpose <service>`, then delete the DNS record.

### The portfolio

`portfolio/` deploys the owner's website, atrin.dev, from the repository
`deep-in-apeirophobia/portfolio`. A push to its `production` branch builds the
image and publishes the Helm chart `ghcr.io/deep-in-apeirophobia/charts/portfolio`
as version `0.2.<run number>`, with the image tag built in. Flux checks for a
newer version every minute and upgrades the release `portfolio/atrin-portfolio`.
Nothing outside the cluster holds a credential for it, and nothing is committed
here per deploy.

- **Failed rollout:** Flux waits up to 10 minutes for the new pod, then rolls
  back to the last version it deployed itself. (The first deploy by Flux has
  no such version. The old pod keeps serving, because the new one never
  becomes ready.) It does not retry that version.
- **Alert:** `deploy-alerter` reads the status of the two Flux objects once a
  minute and messages the owner through the gateway
  (`sa:portfolio:deploy-alerter`) when either has failed for 5 minutes: once
  per version, and again each day until it is fixed.
- **Retry the same version:** `flux -n portfolio reconcile helmrelease atrin-portfolio --force`.
- **Go back:** revert on `production`, or pin `tag: 0.2.<n>` in
  `portfolio/release.yaml`.
- **Rights:** the chart comes from another repository, so helm-controller
  installs it as `portfolio-installer`, which manages only the chart's kinds in
  this namespace, and the namespace enforces Pod Security `baseline`.

### Other france01 settings

**Services (step 14).** Repository `deep-in-apeirophobia/silkroad-services`
(private). Allowed image prefixes: `ghcr.io/deep-in-apeirophobia/` and
`ghcr.io/hookgrab/`. Without `platform.ghcr-pull` only public images under
those prefixes can be pulled, and without `AP_GITHUB_TOKEN` only public
repositories pass the protected-image check.

**Memory.** Allocatable after the reserves is 7.0 GiB (7346492Ki). The
existing pods use about 310 MiB (portfolio 170 MiB, cert-manager 55 MiB,
Traefik 26 MiB, the rest small) and request 140 MiB. Requests with the
platform, both agent environments and observability come to about 3.9 GiB
without step 4, so it fits. Limits are overcommitted, as the budget above
already says. One thing is new here: `portfolio`, `hello-world-nginx`,
cert-manager and Traefik set no requests, so they are BestEffort pods. Under
node memory pressure the kubelet evicts BestEffort pods before
`cluster-untrusted`, and they cannot use the zram swap. Give them memory
requests (in the portfolio chart and in `traefik-config.yaml`) if the agent
environments are going to run near their limits.

**After a kernel update.** The node installs kernels unattended through
`linux-image-virtual`, which does not pull in `linux-modules-extra`. After
a reboot into a new kernel the zram module is missing and the node runs
without swap (the kubelet still starts: `failSwapOn: false`). Install
`linux-modules-extra-$(uname -r)` and
`systemctl restart systemd-zram-setup@zram0 && systemctl start dev-zram0.swap`,
or install `linux-image-generic` once so the package follows the kernel.

**Roll back the node changes.** Backups are on the node in
`/root/agent-platform-backup-2026-12-09` (online copy of the datastore,
token, credentials, unit file, the v1.36.5 binary, every resource as YAML,
taken before any change) and `/root/agent-platform-backup-2026-12-09T163516Z`
(cold copy of `/var/lib/rancher/k3s/server` taken by the script after
`secrets-encrypt enable`, before the upgrade). To go back to the state before
the bootstrap:

```sh
systemctl stop k3s
B=/root/agent-platform-backup-2026-12-09
cp $B/host/k3s-v1.36.5+k3s1 /usr/local/bin/k3s
rm /etc/rancher/k3s/config.yaml /etc/rancher/k3s/kubelet-config.yaml
rm -rf /var/lib/rancher/k3s/server/db /var/lib/rancher/k3s/server/cred/encryption-*
mkdir -p /var/lib/rancher/k3s/server/db && cp $B/datastore/state.db /var/lib/rancher/k3s/server/db/
systemctl start k3s
# zram and sysctls, independent of k3s:
swapoff /dev/zram0; rm /etc/systemd/zram-generator.conf /etc/sysctl.d/99-zram.conf
sysctl -w vm.swappiness=60 vm.page-cluster=3
```

That datastore is from before Flux and the platform existed, so their
objects disappear with it; delete their volumes under
`/var/lib/rancher/k3s/storage` by hand.

## Runbook: empty VPS to gateway, pages and agent environments on the tailnet

Lines marked **OWNER** are manual steps that only the owner can do: accounts,
credentials, or decisions. All other commands can be copied as written.

### 0. Tools on the laptop

kubectl, flux `v2.10.1`, sops (3.9 or newer, for `--filename-override`), age,
openssl, kubeconform, helm, shellcheck, actionlint. With Nix:

```sh
nix shell nixpkgs#kubectl nixpkgs#fluxcd nixpkgs#sops nixpkgs#age \
  nixpkgs#kubeconform nixpkgs#kubernetes-helm nixpkgs#shellcheck nixpkgs#yq-go \
  nixpkgs#jq nixpkgs#actionlint
flux version --client   # confirm the version you intend to pin
```

### 1. Tailnet preparation (OWNER, Tailscale admin console)

Check these against the current Tailscale Kubernetes operator docs before you
start; the scope names have changed in the past.

1. **OWNER** Under DNS, enable MagicDNS and HTTPS certificates. The gateway
   and pages Ingresses need HTTPS. Note your tailnet DNS name (for example
   `tail1234.ts.net`): it goes into `AP_PAGES_BASE_URL` in step 4.
2. **OWNER** In the tailnet policy file, add the tags the operator uses:
   ```json
   "tagOwners": {
     "tag:k8s-operator": [],
     "tag:k8s": ["tag:k8s-operator"]
   }
   ```
   If the policy is not allow-all, also grant your own devices access to
   `tag:k8s` on `tcp:443`.
3. **OWNER** Create an OAuth client (Settings → OAuth clients /
   Trust credentials) with write scopes for **Devices Core**, **Auth Keys**
   and **Services**, tagged `tag:k8s-operator`. Keep the client ID and
   secret for step 4.

### 2. Images (OWNER)

The repository is `github.com/deep-in-apeirophobia/silkroad`. On every push to
`main` that touches `gateway/` or `pages/`, GitHub Actions builds that image
and pushes it to `ghcr.io/deep-in-apeirophobia/silkroad-gateway` or
`ghcr.io/deep-in-apeirophobia/silkroad-pages`, tagged with the full commit SHA
and `latest`. Pull requests build without pushing.

1. **OWNER** Merge the step 2 branches into `main`. If an image workflow did
   not run (no change under its directory), start it from the Actions tab
   ("gateway image" / "pages image", Run workflow, branch `main`).
2. **OWNER** Make both GHCR packages public (GitHub → Packages → package →
   Package settings → Change visibility): they hold no secrets, and the
   cluster then needs no pull credential. If you keep them private, create a
   `ghcr-pull` docker-registry Secret as a `*.enc.yaml` in each app directory
   and add `imagePullSecrets: [{name: ghcr-pull}]` to the Deployments.
3. **OWNER** Pin the tags: in `infra/apps/gateway/kustomization.yaml` and
   `infra/apps/pages/kustomization.yaml`, replace `REPLACE_ME_COMMIT_SHA` with
   the full SHA of the `main` commit whose build succeeded (the workflow run
   page shows it), or pin a `digest:`. Avoid `latest`: Flux would not notice
   a new image behind the same tag.

### 3. age key (OWNER)

```sh
mkdir -p ~/.config/sops/age
age-keygen -o ~/.config/sops/age/keys.txt     # prints "Public key: age1..."
```

- **OWNER** Store the private key (the `AGE-SECRET-KEY-...` line) in your
  password manager. You cannot decrypt the repo's secrets without it.
- **OWNER** In `infra/.sops.yaml`, replace
  `REPLACE_ME_WITH_OWNER_AGE_PUBLIC_KEY` with the `age1...` public key.

### 4. Create the encrypted secrets (OWNER)

sops reads `.sops.yaml` by walking up from the **current directory**, so `cd`
first. `sops edit` on a new file opens your editor, and the file is encrypted
when you save it.

```sh
cd infra/infrastructure/controllers/tailscale-operator
sops edit operator-oauth.enc.yaml
#   paste operator-oauth.example.yaml, fill client_id / client_secret, save
cd -

cd infra/apps/gateway
sops edit gateway-env.enc.yaml
#   paste gateway-env.example.yaml, fill every REPLACE_ME, save
#   (AP_PAGES_BASE_URL: https://pages.<your tailnet DNS name>)
cd -

# Garage credentials: all random, generated and encrypted in one pipe so the
# plaintext never touches the disk.
cd infra/apps/garage
../../scripts/garage-credentials.sh \
  | sops encrypt --filename-override garage-credentials.enc.yaml \
      --input-type yaml --output-type yaml /dev/stdin \
  > garage-credentials.enc.yaml
cd -
```

- **OWNER** Produce `AP_ADMIN_KEY_HASH` as described in `gateway/`'s docs.
  Store the admin key in your password manager; it is never stored anywhere
  else.
- **OWNER** Get the Telegram bot token from @BotFather and your chat ID, and a
  Postmark server token with a verified sender for `AP_EMAIL_FROM`, or an
  SMTP submission password (`AP_EMAIL_PROVIDER: smtp`, `AP_SMTP_HOST`).
- Uncomment `- operator-oauth.enc.yaml` in
  `infrastructure/controllers/tailscale-operator/kustomization.yaml`,
  `- gateway-env.enc.yaml` in `apps/gateway/kustomization.yaml` and
  `- garage-credentials.enc.yaml` in `apps/garage/kustomization.yaml`.

Validate, then commit and push:

```sh
infra/scripts/validate.sh          # must end with ALL CHECKS PASSED
git add infra && git commit -m "infra: owner secrets and image" && git push
```

### 5. Provision the VPS (OWNER)

1. **OWNER** Create the VPS: Ubuntu Server 24.04 LTS, 8 GB RAM, 8 vCPU,
   1 TB disk, SSH key login.
2. **OWNER** In the provider firewall, allow inbound TCP 22 only. Tailscale
   connects outbound and needs no inbound ports. Do not open 6443. Ports 80
   and 443 are opened in a later step for Cloudflare.

### 6. Bootstrap the node

```sh
# <user> is the image's sudo user (often "ubuntu"; root if your provider uses that)
scp -r infra/bootstrap <user>@<vps-ip>:bootstrap
ssh -t <user>@<vps-ip> sudo ./bootstrap/node-bootstrap.sh
```

The script prints the node, the effective kubelet swap settings, and the
allocatable resources. Check:

- `swapon --show` lists `/dev/zram0` (the script installs
  `linux-modules-extra-$(uname -r)` when the image lacks the zram module, as
  cloud images do);
- `"failSwapOn":false` and `"swapBehavior":"LimitedSwap"` are printed (if
  not, the kubelet ignored the config file; see the note on k3s versions
  below);
- `k3s kubectl -n kube-system get pods` shows coredns, traefik,
  local-path-provisioner and metrics-server Running.

### 7. Cluster access from the laptop

```sh
ssh <user>@<vps-ip> sudo cat /etc/rancher/k3s/k3s.yaml > ~/.kube/agent-platform.yaml
chmod 600 ~/.kube/agent-platform.yaml
export KUBECONFIG=~/.kube/agent-platform.yaml
ssh -N -L 6443:127.0.0.1:6443 <user>@<vps-ip> &     # the kubeconfig points at 127.0.0.1:6443
kubectl get nodes
```

### 8. Give Flux the age key (OWNER)

Create the key Secret before bootstrap so the first reconcile can decrypt:

```sh
kubectl create namespace flux-system
kubectl -n flux-system create secret generic sops-age \
  --from-file=age.agekey="$HOME/.config/sops/age/keys.txt"
```

### 9. Bootstrap Flux (OWNER: needs a Git credential)

The repository is `deep-in-apeirophobia/silkroad` on GitHub, owned by a user
account (hence `--personal`). Use a personal access token that can administer
the repository: bootstrap adds a read-only deploy key and commits
`flux-system/` to `main`. If branch protection blocks direct pushes to
`main`, allow it for this one push or bootstrap from a branch and merge.

```sh
export GITHUB_TOKEN=...            # OWNER: do not commit, do not echo
flux bootstrap github \
  --owner=deep-in-apeirophobia \
  --repository=silkroad \
  --branch=main \
  --path=infra/clusters/main \
  --personal \
  --version=v2.10.1
```

The repository already exists, so bootstrap does not change its visibility.
Then `git pull`: bootstrap pushed `infra/clusters/main/flux-system/`.

### 10. Watch it reconcile

```sh
flux get kustomizations --watch     # flux-system, infra-controllers, infra-configs, apps -> Ready
flux get helmreleases -n tailscale
kubectl -n tailscale get pods
kubectl -n agent-platform get pods,pvc,svc,ingress,jobs,networkpolicies
kubectl -n agent-platform logs job/garage-init   # ends with "garage-init: done: ..."
```

If `infra-controllers` fails with a decryption error, check the `sops-age`
Secret from step 8 and the recipient in `.sops.yaml`.

If `apps` stays not Ready, look at the `garage-init` Job first. Its log names
the failing call. After fixing the cause, re-run it:
`kubectl -n agent-platform delete job garage-init && flux reconcile kustomization apps --with-source`.

### 11. Verify the gateway

From a laptop on the tailnet:

```sh
curl -fsS https://gateway.<tailnet>.ts.net/healthz
curl -fsS -H "Authorization: Bearer $ADMIN_KEY" https://gateway.<tailnet>.ts.net/v1/whoami
```

- The Tailscale admin console shows the `tailscale-operator` device and a
  `gateway` device, both tagged.
- Not reachable publicly: `curl -m 5 http://<vps-ip>:8080/healthz` and
  `https://<vps-ip>/v1/whoami` both fail.
- `/metrics` is not served on the tailnet: `curl https://gateway.<tailnet>.ts.net/metrics`
  returns 404.

From inside the cluster, the CLI's default address works:

```sh
kubectl run curl --rm -it --restart=Never --image=curlimages/curl -- \
  curl -fsS http://gateway.agent-platform.svc.cluster.local:8080/healthz
```

### 12. Verify pages and storage

From a laptop on the tailnet, with `ap` configured with an agent or admin key:

```sh
curl -fsS https://pages.<tailnet>.ts.net/healthz
mkdir -p /tmp/hello && echo '<h1>hello</h1>' > /tmp/hello/index.html
ap publish /tmp/hello            # prints https://pages.<tailnet>.ts.net/hello/
curl -fsS https://pages.<tailnet>.ts.net/hello/
echo test | ap artifact put - smoke/test.txt && ap artifact get smoke/test.txt
ap page rm hello && ap artifact rm smoke/test.txt
```

- The Tailscale admin console shows a `pages` device, tagged `tag:k8s`.
- Garage is not reachable from elsewhere in the cluster (NetworkPolicy):

  ```sh
  kubectl run nettest --rm -it --restart=Never --image=curlimages/curl -- \
    curl -m 5 http://garage.agent-platform.svc.cluster.local:3900/
  # times out; from the gateway or pages pod the same URL answers (403 without a signature)
  ```

### 13. Step 3: the agent environments

Needs steps 1–12 done (the gateway answers on the tailnet). The `agents`
Flux Kustomization is already in `clusters/main/`; until the items below are
in place it stays not Ready, and nothing else is affected.

1. **OWNER** The image: merge to `main` so that
   `.github/workflows/image-agent-env.yml` pushes
   `ghcr.io/deep-in-apeirophobia/silkroad-agent-env:<full SHA>`, make the
   package public (as in step 2), and set `newTag` in
   `agents/base/kustomization.yaml` to that full commit SHA. The workflow runs
   only for commits that touch `agent-env/`, `cli/` or `skill/` (or by hand:
   `gh workflow run image-agent-env.yml`), so use the SHA of a run that
   succeeded, not simply the latest commit.
2. **OWNER** The node's public IPv4 address: in
   `agents/base/network-policies.yaml`, replace
   `REPLACE_ME_NODE_PUBLIC_IP/32` with it, as /32 (`ip -4 addr` on the node;
   list every public address the node has). If the cluster does not use the
   k3s default CIDRs (10.42.0.0/16, 10.43.0.0/16), check that the `except`
   list still covers them.
3. **OWNER** Tailnet policy: if it is not allow-all, grant your devices
   `tag:k8s` on `tcp:443` (as for the gateway), and give `tag:k8s` no other
   access.
4. **OWNER** Model credentials, one set per environment, separate from your
   laptop login and from each other (spend-limited API keys for
   `cluster-untrusted`). GitHub access for `cluster-main`: a GitHub
   App (`docs/github-app.md`), optionally the SSH key in
   `agents/cluster-main/agent-github-ssh.example.yaml`, and protection on
   each repo's default branch.

   ```sh
   cd infra/agents/cluster-main
   sops edit agent-model.enc.yaml      # paste agent-model.example.yaml, fill the keys in use
   cd ../cluster-untrusted
   sops edit agent-model.enc.yaml
   cd -
   ```

   Uncomment the matching lines in `agents/cluster-main/kustomization.yaml`
   and `agents/cluster-untrusted/kustomization.yaml`.

   After rotating keys, restart the affected StatefulSet so it reads the
   updated Secret. Codex stores a login under `/data/home/.codex`. When
   removing its key, revoke it at the provider and run `codex logout` in
   the pod as well.

   **Codex on a ChatGPT subscription** (`cluster-main`) is a sign-in made in
   the pod, not a Secret. Leave `OPENAI_API_KEY` out: it bills the API. Turn
   on device code sign-in in ChatGPT's security settings once. After the pod
   runs (item 7), open the existing Codex entry under **Settings →
   Providers** in T3 on `cluster-main` and choose **Sign in** (**Add
   provider** would create a second Codex entry), or:

   ```sh
   kubectl -n agents-main exec -it t3-0 -- \
     /data/provider-cache/installed/bin/codex login --device-auth
   kubectl -n agents-main exec t3-0 -- \
     /data/provider-cache/installed/bin/codex login status
   ```

   The login is on the volume, so it survives restarts and image updates. Do
   not copy `auth.json` from another machine: its refresh token rotates, so
   the two copies can sign each other out. Do not sign in on
   `cluster-untrusted`: code in that pod can read the login. If Codex is
   needed there, use a separate, spend-limited `OPENAI_API_KEY`.
5. Gateway-side state: none. The identities `sa:agents-main:agent` and
   `sa:agents-untrusted:agent` are created on their first call and may message
   only the owner. Grant `cluster-main` more later with `ap grant` if needed;
   never grant `cluster-untrusted` anything.
6. Validate, commit, push:

   ```sh
   infra/scripts/validate.sh
   git add infra && git commit -m "infra: agent environments, owner values" && git push
   ```

7. Watch it reconcile:

   ```sh
   flux get kustomizations agents --watch
   kubectl -n agents-main get pods,pvc,svc,ingress,networkpolicies
   kubectl -n agents-untrusted get pods,pvc,svc,ingress,networkpolicies
   kubectl -n agent-platform get cronjob untrusted-recycle main-keepalive
   ```

   Both `t3-0` pods should be `Running` and `1/1` Ready. Then check the
   health endpoint, the pod log, and that no pairing token reached the log:

   ```sh
   for ns in agents-main agents-untrusted; do
     kubectl -n $ns exec t3-0 -- curl -fsS http://127.0.0.1:3773/.well-known/t3/environment; echo
     kubectl -n $ns logs t3-0 | grep -E 'startup pairing details hidden|not writable'
     kubectl -n $ns logs t3-0 | grep -Ec '^(Token|Pairing URL|App link): '   # must print 0
   done
   ```

   - If `agents-untrusted/t3-0` fails to start with an idmap or mount error,
     remove `hostUsers: false` from `agents/cluster-untrusted/environment.yaml`
     and note it under "What NetworkPolicy and this pod spec do not close".
   - If the log says `agent-env: /data is not writable by uid 1000`, the
     local-path provisioner no longer creates volume directories with mode
     `0777` (see "`/data` ownership" above). Fix the one directory on the
     node, as root:
     `sudo chown 1000:1000 /var/lib/rancher/k3s/storage/<pvc dir>` (find it
     with `kubectl get pv <volume> -o jsonpath='{.spec.hostPath.path}'`),
     then `kubectl -n <ns> delete pod t3-0`. For `cluster-untrusted` this
     would recur after every recreation; restore the provisioner's `0777`
     setup instead.
8. **OWNER** Pair the laptop and the phone with each environment. T3 calls
   this pairing; each device pairs separately with a one-time code made
   inside the pod. For `cluster-main`:

   ```sh
   kubectl -n agents-main exec t3-0 -- t3 pair --label laptop
   ```

   Copy the value on the `Token:` line; it is valid for 5 minutes and works
   once. Ignore the printed pairing URL and QR code: they carry the pod's
   internal address, which your devices cannot reach. In T3 on the laptop:
   **Settings → Environments → Add environment**, **Address**
   `https://t3-main.<tailnet>.ts.net` (no port), **Pairing code** = the token.
   It appears as `cluster-main`. Then run the same command with
   `--label phone` and add the environment in the mobile app with the same
   address and the new code (the phone must be on the tailnet).

   For `cluster-untrusted`, the same with `-n agents-untrusted` and
   `https://t3-untrusted.<tailnet>.ts.net`. **Repeat this for
   `cluster-untrusted` after every recreation**:
   the recreation deletes its database, so every device is unpaired and the
   environment comes back with a new ID; remove the old entry on each device
   and pair again. `cluster-main` stays paired while each device uses it at
   least once every 30 days.

   If the environment connects but threads never update, WebSockets are not
   getting through the tailnet proxy; see `agents/base/tailnet-ingress.yaml`
   for the fallback. See or revoke paired devices with
   `kubectl -n <ns> exec t3-0 -- t3 auth session list` and
   `... t3 auth session revoke <id>`.
9. Check the fence from inside `cluster-untrusted` (and the same for
   `agents-main`). The image has curl and git; adjust if not:

   ```sh
   x() { kubectl -n agents-untrusted exec t3-0 -- sh -c "$1"; }
   x 'ap notify "hello from cluster-untrusted"'                        # arrives
   x 'curl -fsS -m 5 https://example.com >/dev/null && echo internet ok'
   x 'curl -m 5 http://garage.agent-platform.svc.cluster.local:3900/'   # times out
   x 'curl -m 5 http://pages.agent-platform.svc.cluster.local:8080/healthz'  # times out
   x 'curl -m 5 -k https://kubernetes.default.svc/version'              # times out
   x 'curl -m 5 -k https://<node public IP>:6443/version'               # times out
   x 'curl -m 5 -k https://<node public IP>:10250/healthz'              # times out
   x 'curl -m 5 http://169.254.169.254/'                                # times out
   x 'ls /var/run/secrets/kubernetes.io 2>&1'                           # no such file
   ```

   A pod elsewhere cannot reach T3 (only the tailnet proxy can):

   ```sh
   kubectl run nettest --rm -it --restart=Never --image=curlimages/curl -- \
     curl -m 5 http://t3.agents-untrusted.svc.cluster.local/   # times out
   ```

10. Check the recreation once, by hand:

    ```sh
    kubectl -n agents-untrusted get pvc data-t3-0 -o jsonpath='{.metadata.uid}{"\n"}'
    kubectl -n agent-platform create job --from=cronjob/untrusted-recycle untrusted-recycle-manual
    kubectl -n agent-platform logs -f job/untrusted-recycle-manual   # ends "done: agents-untrusted recreated"
    kubectl -n agents-untrusted get pvc data-t3-0 -o jsonpath='{.metadata.uid}{"\n"}'   # a new uid
    kubectl -n agent-platform delete job untrusted-recycle-manual
    ```

    The laptop and phone now show `cluster-untrusted` as unreachable or
    unauthorized: that is expected. Re-pair as in item 8 and confirm the old
    threads are gone.

**Recover** a recreation that left `t3-0` Pending on a terminating volume
(Flux scaled up in the middle of a run):
`kubectl -n agents-untrusted delete pod t3-0`; the StatefulSet recreates it
on a new volume.

### Telegram inbox

People on the owner's list write to the Telegram bot, an agent in
`cluster-untrusted` answers, and it can publish apps under their own subdomain
("Users' apps" above). Read "What this does not protect" in
[../docs/inbox.md](../docs/inbox.md) first: people are separated by context, not
by a security boundary, and an agent can leak the pod's model credential.

The settings are in place: `AP_INBOX_IDENTITY` in `apps/gateway/deployment.yaml`,
`AP_INBOX` in `agents/cluster-untrusted/environment.yaml` and the model credential in
`agents/cluster-untrusted/agent-model.enc.yaml`. They do nothing until the images
have the inbox:

1. **OWNER** Use an API key with a spend limit there, and for nothing else. For now
   it is a token of your Claude subscription: replace it before you allow other
   people.
2. **OWNER** Wait for the image builds of the merge commit and set `newTag` to it
   in `apps/pages/kustomization.yaml`, `apps/gateway/kustomization.yaml`,
   `apps/panel/kustomization.yaml` and `agents/base/kustomization.yaml`. The last
   one restarts both T3 servers, which interrupts running threads.
3. Check the certificate of the users' apps. Flux does not report it, and until it
   is Ready browsers refuse new addresses:

   ```sh
   kubectl -n agent-platform get certificate pages-public-user-tls
   ```

   Then check that the runner has started:

   ```sh
   kubectl -n agents-untrusted logs t3-0 | grep 'ap inbox'
   # ap inbox: waiting for T3 in /data/t3
   # ap inbox: started, runner <T3 environment ID>, 1 jobs at once
   ```

   `claim failed ... inbox_unavailable` means that the gateway has no
   `AP_INBOX_IDENTITY`; `forbidden` means that it is another identity.
4. **OWNER** Let yourself in first and try it: send `/allow me` to the bot, then
   write to it. The turn appears in T3 on
   `cluster-untrusted`, in a project with that name. No real model or real
   Telegram was part of the tests.
5. Others: send `/allow` and pick them, or let them send `/start` and press Allow.

**Pause:** `ap inbox pause` keeps messages queued, `ap inbox resume` goes on.
**Stop one person:** `/people` in the bot, or `ap user rm telegram:<id>`. Both also
take their apps and links down. **Turn it off:** remove both settings and push. After a
recreation nothing has to be done: threads go on with their recent history.

### Step 5 (first half): observability

Needs steps 1–12 (the gateway answers). The `observability` Flux
Kustomization is in `clusters/main/`; `observability-services` waits for step 4's
`services-platform`, which creates namespace `services`; nothing else waits
on it.

1. Check the pins in "Pinned versions" are still current. Every image,
   kube-state-metrics included, is pinned by digest.
2. `observability-services` depends on step 4's `services-platform`, which
   creates namespace `services`. The panel's pods must be labelled
   `app.kubernetes.io/name: panel` (docs/panel-observability.md), or the
   stores refuse them.
3. Validate, commit, push:

   ```sh
   infra/scripts/validate.sh
   git add infra && git commit -m "infra: observability, owner values" && git push
   ```

4. Watch it reconcile:

   ```sh
   flux get kustomizations observability observability-services --watch
   kubectl -n observability get pods,pvc,svc,networkpolicies
   kubectl -n log-collector get pods
   kubectl -n observability logs deploy/crashloop-alerter   # "checking every 60s ..."
   ```

   If `log-collector` pods log `cannot open` or `permission denied` for
   `/var/log/pods`, check the file modes on the node (`sudo ls -l
   /var/log/pods/*/*`): the collector reads as uid 0 without capabilities, so
   the files must be owned by root or world-readable.
5. Metrics. A port-forward reaches the pod through the node, which the
   policies allow:

   ```sh
   kubectl -n observability port-forward svc/victoria-metrics 8428 &
   curl -s localhost:8428/api/v1/query --data-urlencode 'query=up' | jq -c '.data.result[] | [.metric.job, .metric.pod, .value[1]]'
   ```

   Expect `1` for `kubelet-resource`, `kubelet-cadvisor`,
   `kube-state-metrics`, `gateway`, `pages` and `garage`. If the kubelet jobs
   are `0`, look at `kubectl -n observability logs deploy/victoria-metrics`:
   401/403 is RBAC (`kubectl auth can-i get nodes/metrics
   --as=system:serviceaccount:observability:victoria-metrics` must say yes,
   and `get nodes/proxy` no), a TLS error means the kubelet serves something
   unexpected. Writes are refused:
   `curl -s -o /dev/null -w '%{http_code}\n' -X POST localhost:8428/api/v1/import/prometheus -d 'x 1'`
   prints `400`.
6. Logs:

   ```sh
   kubectl -n observability port-forward svc/victoria-logs 9428 &
   curl -s localhost:9428/select/logsql/query --data-urlencode 'query={namespace="agent-platform"} | limit 5'
   curl -s localhost:9428/select/logsql/query --data-urlencode 'query=* | stats by (namespace) count() n'
   ```

   Only the five namespaces appear. From `cluster-untrusted`, a forged line
   stays in its own stream:

   ```sh
   kubectl -n agents-untrusted exec t3-0 -- sh -c \
     'echo "{\"namespace\":\"agent-platform\",\"msg\":\"forged\"}" > /proc/1/fd/1'
   curl -s localhost:9428/select/logsql/query --data-urlencode 'query=forged | fields namespace, pod, _msg'
   # namespace is agents-untrusted
   ```

   (If writing to PID 1's stdout is not possible in the image, any command
   the T3 server logs will do.)
7. Fence, from inside `cluster-untrusted` and from a pod elsewhere (all time
   out):

   ```sh
   x() { kubectl -n agents-untrusted exec t3-0 -- sh -c "$1"; }
   x 'curl -m 5 http://victoria-metrics.observability.svc.cluster.local:8428/api/v1/query?query=up'
   x 'curl -m 5 http://victoria-logs.observability.svc.cluster.local:9428/select/logsql/query?query=*'
   x 'curl -m 5 http://victoria-logs-store.observability.svc.cluster.local:9428/health'
   x 'curl -m 5 http://victoria-metrics-store.observability.svc.cluster.local:8428/health'
   kubectl run nettest --rm -it --restart=Never --image=curlimages/curl -- \
     curl -m 5 http://victoria-metrics.observability.svc.cluster.local:8428/api/v1/query?query=up
   ```

8. The alert, once. A crash-looping pod in `agent-platform` (Pod Security
   `restricted`, hence the overrides):

   ```sh
   kubectl -n agent-platform run crashtest --restart=Always \
     --image=docker.io/curlimages/curl:8.23.0 --overrides='{"spec":{"securityContext":{"runAsNonRoot":true,"runAsUser":100,"seccompProfile":{"type":"RuntimeDefault"}},"containers":[{"name":"crashtest","image":"docker.io/curlimages/curl:8.23.0","command":["sh","-c","echo crashing; exit 1"],"securityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}}]}}'
   kubectl -n observability logs -f deploy/crashloop-alerter   # "sent: agent-platform/crashtest/crashtest" within a few minutes
   kubectl -n agent-platform delete pod crashtest
   ```

   Exactly one message arrives on your default channel. If the log says
   `gateway refused ... HTTP 401`, the gateway did not accept the projected
   token (check `AP_SA_AUTH` and the TokenReview RBAC).

**Change** retention or the disk cap in
`observability/victoria-{metrics,logs}/deployment.yaml`, the untrusted
throttle and line caps in `observability/log-collector/fluent-bit.yaml` and
`shape.lua`, the alert window or namespaces in
`observability/crashloop-alerter/deployment.yaml`. **Silence** the alert by
setting `replicas: 0` there (in Git; Flux reverts a `kubectl scale`).
**Previews** (step 5, second half): add `previews` to the `services` job in
`scrape.yaml`, copy `observability/services/` for namespace `previews`, add
the path glob in `fluent-bit.yaml`, and add `previews` to the namespace lists
in kube-state-metrics, the alerter and `validate.sh`.
## Step 4: agent services

<!-- Step 4 block: self-contained; other steps' sections are unchanged. -->

Implements [../docs/deploy-api.md](../docs/deploy-api.md): `ap deploy` makes
the gateway commit `services/<name>.yaml` (a HelmRelease of the
`agent-service` chart) to a separate **services repository**; Flux applies it
into namespace `services`.

### Layout

```
infra/
  charts/agent-service/              the chart; values.schema.json is the gateway contract
    test-values/{valid,invalid}/     value sets validate.sh renders or must see refused
  services/                          applied by Flux Kustomization services-platform
    namespace.yaml                   namespace services (Pod Security restricted)
    quota.yaml                       ResourceQuota (1Gi limits) and LimitRange
    network-policies.yaml            default deny, DNS, internet minus internal ranges
    rbac.yaml                        reconciler, release installer, gateway: Roles in services
    admission-policies.yaml          ValidatingAdmissionPolicies: HelmRelease shape, Secret writes
    flux.yaml                        HelmChart agent-service, GitRepository + Kustomization
                                     "services", Receiver
    traefik-tailnet.yaml             Traefik entry point "tailnet", Service, Ingress "svc"
    postgres/                        Postgres StatefulSet, Service, NetworkPolicy (agent-platform)
    *.example.yaml                   templates: services-repo-auth, services-receiver-token, ghcr-pull
  clusters/main/services.yaml        Kustomization services-platform (depends on infra-configs)
  apps/gateway/                      + step 4 env, gateway-services.example.yaml
  scripts/test-confinement.sh        RBAC and admission tests against a throwaway API server
```

### What runs where

| Object | Namespace | Notes |
|---|---|---|
| Kustomization `services-platform` | `flux-system` | applies `infra/services` from this repository; health check: Postgres |
| HelmChart `agent-service` | `flux-system` | builds `infra/charts/agent-service` from this repository (`ChartVersion`: bump the chart version to roll out a change) |
| GitRepository, Kustomization, Receiver `services` | `flux-system` | the services repository, only `services/*.yaml`, applied as `services-reconciler` |
| one HelmRelease per service | `services` | installed as `platform.agent-service-installer` |
| per service: SA, Deployment, Service, NetworkPolicy, IngressRoute, Middleware, optional PVC `<name>-data` | `services` | from the chart |
| Secrets `svc-<name>` | `services` | written by the gateway only |
| `postgres` StatefulSet, Service :5432 | `agent-platform` | PostgreSQL 19, PVC `data-postgres-0` (local-path, 10Gi) |
| Ingress `svc-tailnet`, Service `traefik-tailnet` | `kube-system` | `https://svc.<tailnet>.ts.net` → Traefik entry point `tailnet` (:8100) |
| Tailnet proxy for `svc` | `tailscale` | ProxyClass `default` |

### The chart

`values.schema.json` is the spec of the contract plus `name`, with
`additionalProperties: false` everywhere: an unknown key, a camelCase
spelling, a wrong type or an out-of-range value fails the install with a
message naming the field. `sleep` is accepted and stored, and does nothing
until Sablier arrives in step 5.

Per service it renders: ServiceAccount `<name>` (no RBAC, no API token),
Deployment (one replica; uid 65532, read-only root, no capabilities, seccomp,
64Mi `/tmp`, projected gateway token; memory limit 64Mi `small` / 256Mi
`medium`; `Recreate` with a volume, otherwise a rolling update that needs
room for one more pod under the quota), Service (ClusterIP, port = `port`),
optional PVC (kept on removal, size fixed at creation), IngressRoute on the
`tailnet` entry point for `/<name>` and `/<name>/...` with the prefix
stripped, and a NetworkPolicy (ingress from Traefik and other services, and
from namespace `observability` with `metrics`; egress to other services, the
gateway, and Postgres with `database`). Secrets are injected only from
`svc-<name>`, only the keys the spec lists (`DATABASE_URL` too with
`database`). The pod template carries a hash of those keys, so a secret change
restarts the pod when the gateway forces an upgrade (contract, "Secrets").

Every value enters a manifest quoted (`toJson`/`quote`) or after a regex
check, and the chart refuses a release whose name differs from `values.name`
or that is not in namespace `services`.

### Confinement: how a hostile services repository is contained

Threat: anyone who can write the services repository (a compromised gateway,
or its leaked token) writes arbitrary files there. Each escape and what
closes it (all tested by `scripts/test-confinement.sh` against a real API
server; the structure is also checked offline by `validate.sh`):

| Escape attempt | Closed by |
|---|---|
| A non-HelmRelease object (Deployment, ConfigMap, Secret, Role, Kustomization, GitRepository, HelmRepository) | RBAC: `services-reconciler` may manage only `helmreleases` in `services` |
| Any object in another namespace, or cluster-scoped (Namespace, ClusterRoleBinding) | RBAC, and `targetNamespace: services` on the Kustomization |
| A `kustomization.yaml`, generators, remote bases | the GitRepository's `ignore` keeps only `services/*.yaml` in the artifact |
| SOPS decryption or variable substitution | not configured on Kustomization `services` (validate.sh fails if added) |
| HelmRelease with another chart (`spec.chart`, another HelmRepository, OCIRepository, another HelmChart, another namespace) | admission policy: `chartRef` must be HelmChart `flux-system/agent-service`, built from this repository |
| No or another `serviceAccountName` (helm-controller would act as cluster-admin) | admission policy: must be `platform.agent-service-installer` |
| `targetNamespace`, `storageNamespace`, `releaseName`, `kubeConfig` | admission policy forbids them |
| `valuesFrom` another service's `svc-<name>` or `platform.ghcr-pull` | admission policy forbids `valuesFrom` |
| `postRenderers`, `commonMetadata` (patch in objects, add the `agent-platform/database` label) | admission policy forbids them |
| `disableSchemaValidation` (smuggle values past the schema) | admission policy forbids it; the templates repeat the name/port/size checks |
| Taking over platform objects in `services` (Helm 4 takes ownership by default) | admission policy requires `disableTakeOwnership: true`; platform objects are named `platform.<x>`, which no release can render |
| `values.name` of another service (its ServiceAccount, its Secret) | admission policy: `values.name == metadata.name`; the chart: release name == `values.name` |
| An image from anywhere | admission policy: image under the allowed prefixes (same list as `AP_IMAGE_ALLOW`) |
| `public_host` of the share hosts, a zone apex or a foreign domain | admission policy: one unreserved name under an allowed domain; the chart's public route has the lowest priority |
| A chart object of another kind, namespace, or cluster-scoped | RBAC of `platform.agent-service-installer`: only the chart's kinds, in `services` |
| The installer writing Secrets other than Helm's records | admission policy `agent-platform-installer-secrets` |
| Host access, privileged pods | Pod Security `restricted` on `services` |
| NodePort/LoadBalancer, more than 1Gi, more than 5Gi per volume | ResourceQuota (`services.nodeports: 0`, `services.loadbalancers: 0`), LimitRange |
| Reaching the platform from a service pod | namespace default deny; egress only to other services, DNS, the gateway, Postgres (with `database`) and the internet minus internal ranges and the node |
| A new HelmRelease field in a Flux upgrade | validate.sh compares the pinned Flux CRD's fields with the list the policy reviewed |

The gateway's own rights in `services`: read HelmReleases, Deployments,
Pods, logs and Events; get, create, update, patch, delete Secrets; get and
delete PVCs. RBAC cannot match Secret names by prefix, so the admission policy
`agent-platform-gateway-secrets` refuses any gateway write to a Secret not
named `svc-<name>` or not of type `Opaque` (a `service-account-token` Secret
would mint a token for any account in `services`).

**Not closed** (accepted, or for later):

- *The gateway can read every Secret in `services` by name* (admission does
  not see reads): `platform.ghcr-pull` (read-only registry token) and Helm's
  release records (the values, which hold no secrets). It has no list/watch.
- *Inside `services`, the repository is trusted.* A hostile file can change or
  delete any service, run any image under the allowed prefixes (tags are
  mutable; contract "known limit"), set any `env`, use up the 1Gi quota, and
  turn on `database` for a service (which still gets only its own
  credentials). That is what writing the repository means.
- *Services trust each other's network.* Any service can call any other on
  its port, and the gateway (including its `/metrics`). Services authenticate
  callers themselves.
- *Internet on every port* from services, as for the agent environments.
- *One Postgres for all.* A service can use up its 40 connections or its
  memory; isolation between databases depends on the gateway revoking
  `CONNECT` from `PUBLIC` on each new database (`pg_hba` allows every role to
  try every database).
- *helm-controller and kustomize-controller are cluster-admin* and parse
  untrusted YAML; a parser bug in them is outside these rules. The admission
  policy needs the API server's built-in ValidatingAdmissionPolicy (GA since
  1.30; k3s 1.36 has it on).
- *Traefik's `tailnet` entry point* is reachable from any pod that may open
  connections to the Traefik pod (platform pods and services; the agent
  environments' egress refuses it). Anyone on the tailnet reaches every
  service: being on the tailnet is the authentication.
- *Generic Receiver*: anyone in the cluster who learns the webhook URL can
  trigger a sync. Harmless.
- *Tested on Kubernetes 1.37.2 (nixpkgs), not on k3s 1.36*; Helm's release
  Secret type was checked with Helm 4.3.1, helm-controller v1.7.2 uses Helm
  4 too. Spot checks for the cluster are in step 14.

### Private access and the public interface

`https://svc.<tailnet>.ts.net/<name>/` reaches Traefik through one tailnet
proxy (Ingress `svc-tailnet` in `kube-system`, backend Service
`traefik-tailnet`), then the service's IngressRoute. The entry point
`tailnet` (container port 8100) is added with a k3s `HelmChartConfig`: not
on the LoadBalancer Service, no hostPort, so it never appears on the node's
public IP. Traefik's `web`/`websecure` (ports 80/443 via ServiceLB) stay as
k3s ships them, closed by the provider firewall; no service route is bound
to them, so services stay private even after step 5 opens 80/443 for
Cloudflare. validate.sh renders the pinned Traefik chart with these values
and fails if the entry point is exposed or the Service selector misses the
pod.

### Memory budget (step 4)

| Component | Request | Limit |
|---|---|---|
| Postgres | 128Mi | 256Mi (`shared_buffers` 32MB, 40 connections) |
| tailnet proxy `svc` (ProxyClass `default`) | 32Mi | 128Mi |
| agent services (sum, ResourceQuota) | up to 1Gi | 1Gi |
| Traefik | k3s default | unset (unchanged) |

The whole node with step 4 (replaces the step 3 table above):

| Share | Request | Limit | DESIGN.md |
|---|---|---|---|
| k3s server, system, eviction threshold (reserved) | 1152Mi | — | ~2 GB platform, together with the row below |
| platform pods, incl. 5 tailnet proxies and Postgres | ~1.0 GiB | ~1.7 GiB without Flux's 4 × 1Gi | |
| deployed services | ≤ 1Gi | 1Gi (quota) | 1 GB |
| `cluster-main` | 2Gi | 3584Mi | 3.5 GB |
| `cluster-untrusted` | 768Mi | 2Gi | 2 GB |

The platform's share is now above the ~2 GB line when limits are counted
(about 2.8 GiB with the reserved memory) and close to it by requests (about
2.1 GiB). Requests still fit the 6.8 GiB allocatable (about 4.7 GiB with 1Gi
of services). If memory is tight, lower Flux's 1Gi limits first (Day-2
notes) before Postgres's.

### Pinned versions (step 4)

| Component | Pin | Status |
|---|---|---|
| PostgreSQL | `docker.io/library/postgres:19.0-alpine3.25@sha256:ccbaa9d3…` | 19 is the current major (Docker Hub, 2026-12-08); index digest from Docker Hub; uid 70 and `PGDATA` checked in the image's Dockerfile. **Not run**: the image could not be pulled here, so the read-only root filesystem, uid 70 and the memory settings are untested; check `kubectl -n agent-platform logs postgres-0` on first start |
| Flux HelmRelease/HelmChart/Receiver APIs | `helm.toolkit.fluxcd.io/v2`, `source.toolkit.fluxcd.io/v1`, `notification.toolkit.fluxcd.io/v1` | checked against the Flux v2.10.1 install manifest (helm-controller v1.7.2) |
| Traefik chart | 40.1.0 (k3s v1.36.7+k3s1 ships `traefik-40.1.8+up40.1.0`, Traefik 3.7) | checked against k3s's `manifests/traefik.yaml` at that tag; rendered upstream 40.1.0 |
| Helm | chart `apiVersion: v2`, schema draft-07 | rendered with Helm 4.3.1 |

### 14. Runbook: agent services

Needs steps 1–12 (the gateway answers on the tailnet). Until the items below
are done, `services-platform` stays not Ready and nothing else is affected.

1. **OWNER** Create the services repository on GitHub, for example
   `<owner>/silkroad-services`, default branch `main`, with one file
   `services/.gitkeep`. Private or public: it holds images and plain env
   values, never secrets. Give nobody else write access. Branch protection
   that requires pull requests would block the gateway (it commits to `main`
   directly).
2. **OWNER** Tokens (GitHub → Settings → Developer settings), each with an
   expiry you will notice:
   - *Gateway write token*: fine-grained, resource owner `<owner>`,
     "Only select repositories" = the services repository, permission
     **Contents: Read and write** (Metadata read is added automatically). →
     `AP_SERVICES_REPO_TOKEN`.
   - *Flux read token*: fine-grained, same single repository, **Contents:
     Read-only**. → `services-repo-auth` (skip if the repository is public,
     and remove `secretRef` from `services/flux.yaml`).
   - *GitHub read token for protected services*: fine-grained, the
     repositories whose images may be protected (or all of `<owner>`'s),
     **Contents: Read-only**. → `AP_GITHUB_TOKEN`.
   - *Registry read token*, only if service images are private: a classic
     token with only `read:packages` (GHCR does not take fine-grained tokens
     for pulls; check GitHub's current docs), ideally from a machine account.
     → `platform.ghcr-pull`.
3. **OWNER** Placeholders:
   - `services/flux.yaml`: the services repository URL.
   - `services/admission-policies.yaml`: the allowed image prefixes, e.g.
     `'ghcr.io/<owner>/'`, the same as `AP_IMAGE_ALLOW`. Until then every
     deploy is refused.
   - `services/network-policies.yaml`: the node's public IPv4 address, as in
     step 13.
4. **OWNER** Secrets. From `infra/services` (sops finds `.sops.yaml` from the
   current directory):

   ```sh
   cd infra/services
   sops edit services-repo-auth.enc.yaml     # paste the template, password = Flux read token
   # Receiver token and the gateway's webhook URL, without writing the token to disk:
   token="$(openssl rand -hex 32)"
   printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: services-receiver-token\n  namespace: flux-system\ntype: Opaque\nstringData:\n  token: "%s"\n' "$token" \
     | sops encrypt --filename-override services-receiver-token.enc.yaml \
         --input-type yaml --output-type yaml /dev/stdin > services-receiver-token.enc.yaml
   echo "http://webhook-receiver.flux-system.svc.cluster.local/hook/$(printf '%s' "${token}servicesflux-system" | sha256sum | cut -d' ' -f1)"
   unset token                                # the line above is AP_FLUX_RECEIVER_URL
   # Registry pull secret (private images only): the command in ghcr-pull.example.yaml.
   cd postgres
   # Postgres password and admin URL: the command in postgres-admin.example.yaml.
   cd ../../apps/gateway
   sops edit gateway-services.enc.yaml       # paste gateway-services.example.yaml, fill every value
   cd -
   ```

   `AP_SERVICES_BASE_URL` is `https://svc.<tailnet DNS name>`. Uncomment the
   matching lines in `services/kustomization.yaml`,
   `services/postgres/kustomization.yaml` and `apps/gateway/kustomization.yaml`.
5. Validate, commit, push:

   ```sh
   nix shell nixpkgs#kubeconform nixpkgs#shellcheck nixpkgs#kustomize nixpkgs#actionlint \
     nixpkgs#kubernetes nixpkgs#etcd --command bash infra/scripts/validate.sh
   git add infra && git commit -m "infra: services, owner values" && git push
   ```

6. Watch it reconcile, and restart the gateway so it reads `gateway-services`:

   ```sh
   flux get kustomizations services-platform services --watch
   flux get sources git services && flux get sources chart -n flux-system agent-service
   kubectl -n agent-platform get statefulset,pod,pvc -l app.kubernetes.io/name=postgres
   kubectl -n agent-platform logs postgres-0 | tail     # "database system is ready to accept connections"
   kubectl -n kube-system get ingress svc-tailnet
   kubectl -n agent-platform rollout restart deploy/gateway
   ```

   The Receiver's path must match the URL you put into the gateway:
   `kubectl -n flux-system get receiver services -o jsonpath='{.status.webhookPath}'`.
7. Check that Traefik picked up the entry point and did not publish it:

   ```sh
   kubectl -n kube-system get deploy traefik -o jsonpath='{.spec.template.spec.containers[0].args}' | tr ',' '\n' | grep tailnet
   kubectl -n kube-system get svc traefik -o jsonpath='{.spec.ports[*].port}'   # 80 443 only
   ```

8. Deploy something and check the boundaries (with an image of yours that
   serves HTTP on 8080):

   ```sh
   ap deploy hello --image ghcr.io/<owner>/<repo>:<sha> --port 8080
   curl -fsS https://svc.<tailnet>.ts.net/hello/                    # answers, from the tailnet
   curl -m 5 -H 'Host: svc.<tailnet>.ts.net' http://<vps-ip>/hello/ # fails (firewall), and 404 from Traefik if 80 is ever opened
   kubectl run nettest --rm -it --restart=Never --image=curlimages/curl -- \
     curl -m 5 http://hello.services.svc.cluster.local:8080/        # times out (default namespace is not a service)
   kubectl --as system:serviceaccount:flux-system:services-reconciler create configmap x -n services   # forbidden
   kubectl --as system:serviceaccount:agent-platform:gateway create secret generic x -n services       # denied by policy
   ap db create hello && ap status hello                            # ready, DATABASE_URL injected
   ap service rm hello
   ```

### Day-2 (step 4)

- **Change the chart:** edit, bump `version` in `charts/agent-service/Chart.yaml`,
  validate, push. Every release upgrades on its next interval.
- **Rotate the Postgres password:** `ALTER ROLE postgres PASSWORD '...'`
  (`kubectl -n agent-platform exec -it postgres-0 -- psql -U postgres`), then
  regenerate `postgres-admin.enc.yaml` with the same password and restart the
  gateway. The variable alone does nothing on an initialised volume.
- **Postgres major upgrade:** dump and restore (`pg_dumpall`) into a new
  StatefulSet or volume; do not change the major in the image tag alone.
- **A service is stuck on "exceeded quota":** the sum of limits in
  `services` is at 1Gi; `kubectl -n services describe resourcequota`. A
  rolling update needs one more pod's limit of room.
- **Flux upgrade:** if validate.sh reports unreviewed HelmRelease fields,
  decide for each whether the policy must forbid or constrain it, then add it
  to the annotation in `services/admission-policies.yaml`.

### Offline validation (step 4)

`validate.sh` lints the chart, renders it with every file in
`test-values/valid` (kubeconform, then jq invariants: object kinds and names,
security context, secrets only from `svc-<name>`, routes only on `tailnet`,
network rules matching `database`/`metrics`), and requires every file in
`test-values/invalid` (unknown keys, YAML injection in `name` and `image`,
wrong types, out-of-range ports and volumes, reserved names, objects where
strings belong) to be refused. It checks the confinement rules in
`infra/services` (RBAC exactly as above, the Kustomization's fields, the
GitRepository filter, the policies and bindings, Postgres's image pin, limit
and NetworkPolicy, the internet rule identical to the agents'), compares the
pinned Flux CRD's HelmRelease fields with the policy's reviewed list, renders
the pinned Traefik chart with the HelmChartConfig, and, when `kube-apiserver`
and `etcd` are on the PATH, runs `scripts/test-confinement.sh`.

## Day-2 notes

- **Change a secret:** `cd` into its directory, `sops edit <file>.enc.yaml`,
  commit, push. Flux applies the change. The gateway reads env vars at start,
  so restart it: `kubectl -n agent-platform rollout restart deploy/gateway`.
- **Rebuild from scratch:** steps 5–10 with the same repo and age key. The
  gateway's SQLite file and Garage's data are on the node's disk. The nightly
  offsite copy (DESIGN.md) is not built yet, so a new node starts with an
  empty gateway database and empty buckets; `garage-init` recreates the
  buckets and keys from `garage-credentials.enc.yaml`.
- **Rotate the Garage credentials:** regenerate the whole file with
  `scripts/garage-credentials.sh` as in step 4 (new access key ids are
  required: Garage refuses a reused id). Commit and push, restart the pods
  that read it, then re-run `garage-init` (see step 10), which imports the new
  keys and deletes the old ones:
  `kubectl -n agent-platform rollout restart deploy/garage deploy/gateway deploy/pages`.
  Tested locally: a new RPC secret and admin token on an existing Garage keep
  the layout and buckets.
- **k3s kubelet config:** if a future k3s release stops honouring
  `kubelet-arg: config=...`, move `bootstrap/kubelet-config.yaml` into k3s's
  kubelet drop-in directory (`/var/lib/rancher/k3s/agent/etc/kubelet.conf.d/`).
  Re-check with the `configz` command the bootstrap script prints.
- **Network policy:** k3s's embedded NetworkPolicy controller is left on
  (nothing in `k3s-config.yaml` disables it). Namespace `agent-platform`
  denies ingress by default (see NetworkPolicies above); the agent
  namespaces deny ingress and egress by default and depend on this
  controller. Re-run the checks in step 13 after every k3s upgrade.
- **Kubelet PID limit (step 3):** `podPidsLimit: 4096` in
  `bootstrap/kubelet-config.yaml`. On a node bootstrapped before step 3, copy
  the file to `/etc/rancher/k3s/kubelet-config.yaml` and
  `sudo systemctl restart k3s`.
- **Upgrade T3 Code or Claude Code:** bump the version and checksum in
  `agent-env/Dockerfile`, merge, copy the databases
  ([../docs/agent-env.md](../docs/agent-env.md), "Upgrading T3 Code"), and set
  the new full SHA as `newTag` in `agents/base/kustomization.yaml`. Never set
  an older T3 than the volume has run: its database migrates forward only. After the pods restart, re-run the
  checks in step 13, item 7 (health endpoint and no token in the log), since
  both the probe path and the log redaction depend on T3's behaviour.

## Offline validation

```sh
infra/scripts/validate.sh
```

It runs ShellCheck on every `*.sh` (including `garage-init.sh`) and builds
every kustomization (including `agents/` and its base). It checks the output,
the Flux entry points, the templates and the example with kubeconform (strict,
Kubernetes 1.36 schemas, Flux and Tailscale CRD schemas from
datreeio/CRDs-catalog). It checks that every Secret key the apps and agents
reference exists in a template for the same namespace, checks the step 3
isolation invariants with jq (no RBAC for `agents-*` ServiceAccounts, no API
token or host access in the agent pods, memory limits as in the contract,
GitHub access in `agents-main` only, the Telegram inbox in `agents-untrusted`
only, default deny and the exact ingress/egress
rules in both agent namespaces, Garage closed to other namespaces, the
recycler's Role limited to scaling `t3`, no Role or ClusterRole granting
`pods/exec`, `pods/attach` or `pods/portforward`, no init containers and no
root container in the agent pods, the T3 probes on
`/.well-known/t3/environment`, and no override of the variables the image
fixes), renders the pinned
tailscale-operator chart with the HelmRelease values, checks that every
`*.enc.yaml` is encrypted, and runs actionlint on `.github/workflows` when
actionlint is installed. The first run downloads schemas and the chart, so it
needs network access.

```sh
nix shell nixpkgs#kubeconform nixpkgs#shellcheck nixpkgs#kustomize nixpkgs#actionlint \
  --command bash infra/scripts/validate.sh
```

It also needs helm, yq and jq on the PATH (add `nixpkgs#kubernetes-helm
nixpkgs#yq-go nixpkgs#jq` if they are not installed).
