# infra

Cluster base for the agent platform, build step 1: one k3s node, Flux,
the Tailscale operator, and the comms gateway reachable on the tailnet only.
Decisions come from [../DESIGN.md](../DESIGN.md) and
[../docs/gateway-api.md](../docs/gateway-api.md).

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
    flux-system/                     created by `flux bootstrap`, not hand-written
  infrastructure/
    controllers/tailscale-operator/  namespace, HelmRepository, HelmRelease, secret template
    configs/                         ProxyClass "default" (limits for tailnet proxies)
  apps/gateway/                      namespace agent-platform, SA, RBAC, PVC,
                                     Deployment, Service, tailnet Ingress, secret template
  examples/gateway-client-pod.yaml   projected-token pod spec for gateway callers
  scripts/validate.sh                offline render + schema checks
```

Flux applies in this order: `infra-controllers` (operator and its CRDs), then
`infra-configs` (objects of those CRDs), then `apps`.

## What runs where

| Object | Namespace | Notes |
|---|---|---|
| Tailscale operator | `tailscale` | HelmRelease, chart `tailscale-operator` |
| Tailnet proxy for the gateway | `tailscale` | created by the operator for Ingress `gateway-tailnet` |
| `gateway` Deployment, 1 replica, `Recreate` | `agent-platform` | SQLite at `/data/gateway.db` on PVC `gateway-data` (local-path) |
| `gateway` Service, ClusterIP :8080 | `agent-platform` | `http://gateway.agent-platform.svc.cluster.local:8080`, the `ap` default |
| Ingress `gateway-tailnet` (class `tailscale`) | `agent-platform` | `https://gateway.<tailnet>.ts.net`, routes `/v1` and `/healthz` only; `/metrics` stays in-cluster |

Nothing is published on the node's public IP in step 1. Traefik is installed
(bundled with k3s) but has no routes yet.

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

## Memory budget

DESIGN.md allows about 2 GB for the platform. Kubelet settings (from
`bootstrap/k3s-config.yaml`):

| Reserved | Memory |
|---|---|
| kube-reserved (k3s server, containerd) | 640Mi |
| system-reserved (sshd, journald, etc.) | 256Mi |
| hard eviction threshold | 256Mi |
| **Pod allocatable on 8 GiB** | **about 6.8 GiB** |

Platform pods in step 1 (limits set here; the rest are upstream defaults):

| Component | Request | Limit |
|---|---|---|
| gateway | 48Mi | 128Mi |
| tailscale operator | 64Mi | 192Mi |
| tailnet proxy (ProxyClass `default`) | 32Mi | 128Mi |
| Flux (source, kustomize, helm, notification) | 4 × 64Mi | 4 × 1Gi (upstream default) |
| Traefik, CoreDNS, metrics-server, local-path | k3s defaults | CoreDNS 170Mi, others unset |

Expected use at rest is around 1.3–1.6 GiB including the k3s server itself.
Lowering Flux's 1Gi limits is optional: after bootstrap, add a patch to
`clusters/main/flux-system/kustomization.yaml`.

zram swap is capped at min(RAM/2, 4 GiB) with zstd. The kubelet uses
`LimitedSwap`: only Burstable pods can swap, in proportion to their memory
request. Pod memory limits still cap each pod.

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

Step 1 has two Secrets:

| File (owner creates) | Secret | Used by |
|---|---|---|
| `infrastructure/controllers/tailscale-operator/operator-oauth.enc.yaml` | `tailscale/operator-oauth` (`client_id`, `client_secret`) | Tailscale operator |
| `apps/gateway/gateway-env.enc.yaml` | `agent-platform/gateway-env` (gateway env vars) | gateway (`envFrom`) |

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
| gateway image | `ghcr.io/REPLACE_ME_OWNER/agent-platform-gateway:REPLACE_ME_TAG` | **placeholder**, in `apps/gateway/kustomization.yaml` |

## Runbook: empty VPS to gateway on the tailnet

Lines marked **OWNER** are manual steps that only the owner can do: accounts,
credentials, or decisions. All other commands can be copied as written.

### 0. Tools on the laptop

kubectl, flux `v2.10.1`, sops, age, kubeconform, helm, shellcheck. With Nix:

```sh
nix shell nixpkgs#kubectl nixpkgs#fluxcd nixpkgs#sops nixpkgs#age \
  nixpkgs#kubeconform nixpkgs#kubernetes-helm nixpkgs#shellcheck nixpkgs#yq-go
flux version --client   # confirm the version you intend to pin
```

### 1. Tailnet preparation (OWNER, Tailscale admin console)

Check these against the current Tailscale Kubernetes operator docs before you
start; the scope names have changed in the past.

1. **OWNER** Under DNS, enable MagicDNS and HTTPS certificates. The gateway
   Ingress needs HTTPS.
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

### 2. Git remote and gateway image (OWNER)

1. **OWNER** Create the Git remote (for example a private GitHub repo
   `agent-platform`), push `main`, and merge this branch. `flux bootstrap`
   commits to the branch it watches.
2. **OWNER** Make sure the gateway image is in GHCR (built by the gateway CI).
   In `infra/apps/gateway/kustomization.yaml`, replace `REPLACE_ME_OWNER` and
   `REPLACE_ME_TAG` (or pin a `digest:`).
3. **OWNER** Make the GHCR package public: it holds no secrets. If you keep it
   private, create a `ghcr-pull` docker-registry Secret as a `*.enc.yaml` in
   `apps/gateway/` and add `imagePullSecrets: [{name: ghcr-pull}]` to the
   Deployment.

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
cd -
```

- **OWNER** Produce `AP_ADMIN_KEY_HASH` as described in `gateway/`'s docs.
  Store the admin key in your password manager; it is never stored anywhere
  else.
- **OWNER** Get the Telegram bot token from @BotFather and your chat ID, and a
  Postmark server token with a verified sender for `AP_EMAIL_FROM`.
- Uncomment `- operator-oauth.enc.yaml` in
  `infrastructure/controllers/tailscale-operator/kustomization.yaml` and
  `- gateway-env.enc.yaml` in `apps/gateway/kustomization.yaml`.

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

**PLACEHOLDER**: the repo has no remote yet. Fill in the owner and repo name.
For GitHub, with a personal access token that can administer the repository
(bootstrap adds a deploy key and commits `flux-system/`):

```sh
export GITHUB_TOKEN=...            # OWNER: do not commit, do not echo
flux bootstrap github \
  --owner=REPLACE_ME_GITHUB_OWNER \
  --repository=REPLACE_ME_REPO \
  --branch=main \
  --path=infra/clusters/main \
  --personal \
  --private=true \
  --version=v2.10.1
```

Any other Git host:

```sh
flux bootstrap git \
  --url=ssh://git@REPLACE_ME_HOST/REPLACE_ME_OWNER/REPLACE_ME_REPO.git \
  --branch=main \
  --path=infra/clusters/main \
  --version=v2.10.1
```

Then `git pull`: bootstrap pushed `infra/clusters/main/flux-system/`.

### 10. Watch it reconcile

```sh
flux get kustomizations --watch     # flux-system, infra-controllers, infra-configs, apps -> Ready
flux get helmreleases -n tailscale
kubectl -n tailscale get pods
kubectl -n agent-platform get pods,pvc,svc,ingress
```

If `infra-controllers` fails with a decryption error, check the `sops-age`
Secret from step 8 and the recipient in `.sops.yaml`.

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

## Day-2 notes

- **Change a secret:** `cd` into its directory, `sops edit <file>.enc.yaml`,
  commit, push. Flux applies the change. The gateway reads env vars at start,
  so restart it: `kubectl -n agent-platform rollout restart deploy/gateway`.
- **Rebuild from scratch:** steps 5–10 with the same repo and age key. The
  gateway's SQLite file is on the node's disk. The nightly offsite copy
  (DESIGN.md) is not built yet, so a new node starts with an empty gateway
  database.
- **k3s kubelet config:** if a future k3s release stops honouring
  `kubelet-arg: config=...`, move `bootstrap/kubelet-config.yaml` into k3s's
  kubelet drop-in directory (`/var/lib/rancher/k3s/agent/etc/kubelet.conf.d/`).
  Re-check with the `configz` command the bootstrap script prints.
- **Network policy:** k3s's embedded NetworkPolicy controller is left on
  (nothing in `k3s-config.yaml` disables it). Step 1 adds no policies; the
  untrusted environment in step 3 depends on this controller.

## Offline validation

```sh
infra/scripts/validate.sh
```

It runs ShellCheck on the scripts and builds every kustomization. It checks
the output, the Flux entry points, the templates and the example with
kubeconform (strict, Kubernetes 1.36 schemas, Flux and Tailscale CRD schemas
from datreeio/CRDs-catalog). It renders the pinned tailscale-operator chart
with the HelmRelease values and checks that every `*.enc.yaml` is encrypted.
The first run downloads schemas and the chart, so it needs network access.
