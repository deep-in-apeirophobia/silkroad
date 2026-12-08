# infra

Cluster configuration for the agent platform. Step 1: one k3s node, Flux,
the Tailscale operator, and the comms gateway reachable on the tailnet only.
Step 2: Garage (S3) for pages and artifacts, the read-only pages server on the
tailnet, NetworkPolicies for namespace `agent-platform`, and image builds on
GitHub Actions (`../.github/workflows`). Step 3: the two T3 Code environments
`cluster-main` and `cluster-untrusted` on the tailnet, fenced by
NetworkPolicies, with `cluster-untrusted` recreated weekly. Decisions come from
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
    99-zram.conf                     -> /etc/sysctl.d/99-zram.conf
  clusters/main/                     Flux path for this cluster
    infrastructure.yaml              Kustomizations infra-controllers, infra-configs
    apps.yaml                        Kustomization apps (depends on infra-configs)
    agents.yaml                      Kustomization agents (depends on apps)
    flux-system/                     created by `flux bootstrap`, not hand-written
  infrastructure/
    controllers/tailscale-operator/  namespace, HelmRepository, HelmRelease, secret template
    configs/                         ProxyClasses "default" and "agent-env" (tailnet proxies)
  apps/namespace/                    namespace agent-platform, NetworkPolicies
  apps/gateway/                      SA, RBAC, PVC, Deployment, Service,
                                     tailnet Ingress, secret template
  apps/garage/                       garage.toml, PVCs, Deployment, Service,
                                     garage-init Job + script, secret template
  apps/pages/                        Deployment, Service, tailnet Ingress
  agents/base/                       step 3, shared: namespace, SA "agent", StatefulSet t3,
                                     Service, tailnet Ingress, NetworkPolicies,
                                     t3-runtime.yaml (every ASSUMED value about T3 Code)
  agents/cluster-main/               namespace agents-main, environment.yaml, secret templates
  agents/cluster-untrusted/          namespace agents-untrusted, environment.yaml, secret template
  agents/untrusted-recycle/          weekly recreation: CronJob, minimal Role, recycle.sh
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
| `untrusted-recycle` CronJob | `agent-platform` | Mondays 04:00 UTC: scale `agents-untrusted/t3` to 0 and back, which wipes `/data` |

Nothing is published on the node's public IP. Traefik is installed (bundled
with k3s) but has no routes yet.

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
(local-path) at `/data`, `HOME=/data/home`, disk-backed `/tmp`. uid/gid 1000,
non-root, read-only root filesystem, all capabilities dropped, no privilege
escalation, seccomp and AppArmor `RuntimeDefault`, namespace enforcing Pod
Security `restricted`. No CPU limit, as for the platform pods.

**Identity.** ServiceAccount `agent` with `automountServiceAccountToken: false`
and no RBAC binding (validate.sh fails if any binding in the repo names an
`agents-*` ServiceAccount). The only token in the pod is the projected one for
audience `agent-platform-gateway` at `/var/run/secrets/agent-platform/token`,
which the Kubernetes API rejects. The gateway sees `sa:agents-main:agent` and
`sa:agents-untrusted:agent`, created on first use and allowed to message only
the owner. No gateway-side setup is needed.

**Assumed values.** Everything docs/agent-env.md marks **assumed** is in
`agents/base/t3-runtime.yaml` and nowhere else: port 3773 (as `containerPort`
and `T3_PORT`), `GET /healthz` for the three probes, the image's entrypoint
starting the server, nothing configured for linking. The Service, Ingress and
NetworkPolicy refer to the port by name (`http`). One assumption is outside
that file: the T3 client reaches the server over HTTPS/WebSocket through the
Tailscale Ingress (`agents/base/tailnet-ingress.yaml`, which says what to do
if it needs raw TCP).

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

**Disable it** by setting `suspend: true` in
`agents/untrusted-recycle/cronjob.yaml` (or removing `- untrusted-recycle` from
`agents/kustomization.yaml`). Whether the T3 link survives a recreation is
not known yet (docs/agent-env.md); until the image work says so, expect to
re-link `cluster-untrusted` after each run, and suspend the schedule if that
is a nuisance.

**What NetworkPolicy and this pod spec do not close** (review against the
threat of hostile content in `cluster-untrusted`):

- *Shared kernel.* A kernel exploit from the container reaches the node and
  everything on it. Mitigations: seccomp/AppArmor defaults, no capabilities,
  and `hostUsers: false` for the untrusted pod (a user namespace; if the pod
  cannot start with it, removing it is the fallback). There is no gVisor or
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
  fill the node's disk until the next weekly wipe. `/tmp` is capped by the
  kubelet. Processes are capped at 4096 per pod (`podPidsLimit` in
  `bootstrap/kubelet-config.yaml`).
- *The tailnet.* Anyone on the tailnet can drive `t3-untrusted` (being on the
  tailnet is the authentication). The proxy pods are tagged `tag:k8s`; give
  that tag no outbound grants in the tailnet policy, so the proxies cannot be
  used to reach your devices.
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
| garage-init Job (runs to completion) | 16Mi | 32Mi |
| tailscale operator | 64Mi | 192Mi |
| tailnet proxies, gateway and pages (ProxyClass `default`) | 2 × 32Mi | 2 × 128Mi |
| Flux (source, kustomize, helm, notification) | 4 × 64Mi | 4 × 1Gi (upstream default) |
| Traefik, CoreDNS, metrics-server, local-path | k3s defaults | CoreDNS 170Mi, others unset |

| ProxyClass `agent-env` proxies, t3-main and t3-untrusted (step 3) | 2 × 32Mi | 2 × 128Mi |
| untrusted-recycle Job (weekly, a minute) | 16Mi | 32Mi |

Expected use at rest is around 1.4–1.8 GiB including the k3s server itself.

The whole node, with step 3 (DESIGN.md budget in the last column):

| Share | Request | Limit | DESIGN.md |
|---|---|---|---|
| k3s server, system, eviction threshold (reserved, not pods) | 1152Mi | — | ~2 GB platform, together with the row below |
| platform pods (table above, incl. 4 tailnet proxies) | ~0.8 GiB | ~1.3 GiB without Flux's 4 × 1Gi | |
| deployed services (step 4) | — | 1 GiB | 1 GB |
| observability (step 5, see "Step 5: observability") | 184Mi | 400Mi | ~300–400 MiB, agreed with the owner |
| `cluster-main` (`agents-main/t3`) | 2Gi | 3584Mi (3.5 GiB) | 3.5 GB |
| `cluster-untrusted` (`agents-untrusted/t3`) | 768Mi | 1536Mi (1.5 GiB) | 1.5 GB |

Limits add up to more than the 6.8 GiB allocatable once Flux's upstream 1Gi
limits are counted; limits are ceilings, not reservations, and requests (about
3.6 GiB) fit. Under memory pressure the kubelet evicts the pod furthest above
its request first, which is `cluster-untrusted` by design (lowest request
relative to its limit). With `LimitedSwap` each agent pod may swap in
proportion to its request. Agent memory limits are set in
`agents/cluster-*/environment.yaml`.
Lowering Flux's 1Gi limits is optional: after bootstrap, add a patch to
`clusters/main/flux-system/kustomization.yaml`.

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
                       victoria-logs:9428 (the contract's addresses), read-only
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
| kube-state-metrics `v2.20.0` | Restart counts and `CrashLoopBackOff`, which the kubelet does not expose; `--resources=pods`, five namespaces, nine metrics | 24Mi | 48Mi | not measured (registry.k8s.io unreachable from here) |
| `crashloop-alerter` (curl `8.23.0` + sh) | One query and one POST a minute need no rule engine | 8Mi | 16Mi | 6 MiB peak |
| **Total** | | **184Mi** | **400Mi** | **about 90 MiB, plus kube-state-metrics** |

VictoriaMetrics sizes buffers by CPU count: the same container used 92 MiB on
a 16-CPU machine and 33 MiB pinned to 8 CPUs (the node's). If it ever nears
its limit, set `GOMAXPROCS=2` on it (27 MiB in the same test).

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

vmauth forwards only the query paths listed in the contract and answers 400
to everything else. Tested: `/api/v1/import/prometheus`, `/api/v1/write`,
`/api/v1/admin/tsdb/delete_series`, `/api/v1/export`, `/insert/jsonline`,
`/delete/*`, the UIs and `..` path tricks are all refused, and nothing was
written.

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
per container, pod and node), kubelet `/metrics/cadvisor` (machine memory and
the root filesystem only), kube-state-metrics, the gateway and pages on port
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
to 10 lines/s averaged over a minute.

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
`max_over_time(kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff",
namespace=~"agent-platform|services"}[10m])`. A container that appears is an
incident: one `POST /v1/messages` to the owner, with an `idempotency_key` of
the incident, so a retry after a 5xx never sends twice. It stays open
without further messages while it keeps appearing, and closes after 10
crash-free minutes (longer than the kubelet's 5-minute maximum back-off).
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
- Untested here: everything that needs a cluster. kube-router enforcing these
  policies (including the named port `http` in `services`), the kubelet
  accepting the ServiceAccount token for `nodes/metrics` and its TLS,
  kube-state-metrics (image not pulled), Pod Security admission of the
  collector, `/var/log/pods` permissions on k3s, the gateway's TokenReview of
  the alerter's token. The runbook step below checks each.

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
| `agents/cluster-main/agent-model.enc.yaml` | `agents-main/agent-model` (`ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN`) | `cluster-main` (`envFrom`) |
| `agents/cluster-main/agent-github.enc.yaml` | `agents-main/agent-github` (`GH_TOKEN`) | `cluster-main` only |
| `agents/cluster-untrusted/agent-model.enc.yaml` | `agents-untrusted/agent-model` (one of the same two keys) | `cluster-untrusted` (`envFrom`) |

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
| agent-env image | `ghcr.io/deep-in-apeirophobia/silkroad-agent-env:REPLACE_ME_COMMIT_SHA` | name **assumed** to follow the same pattern; tag placeholder (`agents/base/kustomization.yaml`) |
| GitHub Actions | `actions/checkout` v7.0.1, `actions/setup-go` v7.1.0, `docker/setup-buildx-action` v4.4.1, `docker/login-action` v4.8.0, `docker/metadata-action` v6.2.0, `docker/build-push-action` v7.4.0 | latest releases on 2026-12-08, pinned by commit SHA (resolved with the GitHub API) |
| VictoriaMetrics, vmauth | `docker.io/victoriametrics/victoria-metrics:v1.157.0@sha256:322a7a92…`, `docker.io/victoriametrics/vmauth:v1.157.0@sha256:f2691155…` | step 5; latest release two weeks old on 2026-12-08 (v1.158.0 is a day old; not used yet). Flags and scrape config checked against the v1.157.0 docs and tested with this image |
| VictoriaLogs | `docker.io/victoriametrics/victoria-logs:v1.55.0@sha256:7bec543b…` | step 5; latest release on 2026-12-08; tested with this image |
| Fluent Bit | `docker.io/fluent/fluent-bit:5.2.1@sha256:8db4e4fc…` | step 5; latest release on 2026-12-08 (5.1.4+ needed: earlier versions did not cap the `cri` multiline buffer); tested with this image |
| kube-state-metrics | `registry.k8s.io/kube-state-metrics/kube-state-metrics:v2.20.0` | step 5; latest release on 2026-12-08. **needs digest**: registry.k8s.io was unreachable; see the observability runbook step |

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
  Postmark server token with a verified sender for `AP_EMAIL_FROM`.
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

- `swapon --show` lists `/dev/zram0`;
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

1. **OWNER** Reconcile with the image work: when `agent-env/` and
   docs/agent-env.md are final, update `agents/base/t3-runtime.yaml` (port,
   health check, start command, linking) and, if needed,
   `agents/base/tailnet-ingress.yaml`. Merge so that CI pushes
   `ghcr.io/deep-in-apeirophobia/silkroad-agent-env`, make the package public
   (as in step 2) and set `newTag` in `agents/base/kustomization.yaml` to the
   full commit SHA.
2. **OWNER** The node's public IPv4 address: in
   `agents/base/network-policies.yaml`, replace
   `REPLACE_ME_NODE_PUBLIC_IP/32` with it, as /32 (`ip -4 addr` on the node;
   list every public address the node has). If the cluster does not use the
   k3s default CIDRs (10.42.0.0/16, 10.43.0.0/16), check that the `except`
   list still covers them.
3. **OWNER** Tailnet policy: if it is not allow-all, grant your devices
   `tag:k8s` on `tcp:443` (as for the gateway), and give `tag:k8s` no other
   access.
4. **OWNER** Model credentials, one per environment, separate from your
   laptop login and from each other (a spend-limited API key for
   `cluster-untrusted`). GitHub: a fine-grained token for `cluster-main` as
   described in `agents/cluster-main/agent-github.example.yaml`, and
   protection on each repo's default branch.

   ```sh
   cd infra/agents/cluster-main
   sops edit agent-model.enc.yaml      # paste agent-model.example.yaml, keep one key, fill it
   sops edit agent-github.enc.yaml     # paste agent-github.example.yaml, fill GH_TOKEN
   cd ../cluster-untrusted
   sops edit agent-model.enc.yaml
   cd -
   ```

   Uncomment the matching lines in `agents/cluster-main/kustomization.yaml`
   and `agents/cluster-untrusted/kustomization.yaml`.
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
   kubectl -n agent-platform get cronjob untrusted-recycle
   ```

   If `agents-untrusted/t3-0` fails to start with an idmap or mount error,
   remove `hostUsers: false` from `agents/cluster-untrusted/environment.yaml`
   and note it under "What NetworkPolicy and this pod spec do not close".
8. **OWNER** Link both environments from the laptop's T3:
   `https://t3-main.<tailnet>.ts.net` and `https://t3-untrusted.<tailnet>.ts.net`,
   following the linking steps in docs/agent-env.md.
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

10. Check the recreation once, by hand, while you can re-link:

    ```sh
    kubectl -n agents-untrusted get pvc data-t3-0 -o jsonpath='{.metadata.uid}{"\n"}'
    kubectl -n agent-platform create job --from=cronjob/untrusted-recycle untrusted-recycle-manual
    kubectl -n agent-platform logs -f job/untrusted-recycle-manual   # ends "done: agents-untrusted recreated"
    kubectl -n agents-untrusted get pvc data-t3-0 -o jsonpath='{.metadata.uid}{"\n"}'   # a new uid
    kubectl -n agent-platform delete job untrusted-recycle-manual
    ```

    Then see whether the T3 link survived. If not, either re-link after each
    Monday run, or set `suspend: true` in
    `agents/untrusted-recycle/cronjob.yaml` until the image work documents how
    to keep the link.

**Recover** a recreation that left `t3-0` Pending on a terminating volume
(Flux scaled up in the middle of a run):
`kubectl -n agents-untrusted delete pod t3-0`; the StatefulSet recreates it
on a new volume.

### Step 5 (first half): observability

Needs steps 1–12 (the gateway answers). The `observability` Flux
Kustomization is in `clusters/main/`; `observability-services` stays not
Ready until step 4 has created namespace `services`, and nothing else waits
on it.

1. **OWNER** Pin kube-state-metrics by digest (registry.k8s.io could not be
   reached when this was written). On the laptop:

   ```sh
   nix shell nixpkgs#skopeo -c skopeo inspect --format '{{.Digest}}' \
     docker://registry.k8s.io/kube-state-metrics/kube-state-metrics:v2.20.0
   ```

   and append `@<digest>` to the image in
   `observability/kube-state-metrics/deployment.yaml`. Check the other pins
   in "Pinned versions" are still current.
2. When step 4 is merged, add its Flux Kustomization (the one that creates
   namespace `services`) to `dependsOn` of `observability-services` in
   `clusters/main/observability.yaml`. The panel's pods must be labelled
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
`GH_TOKEN` in `agents-main` only, default deny and the exact ingress/egress
rules in both agent namespaces, Garage closed to other namespaces, the
recycler's Role limited to scaling `t3`), renders the pinned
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
