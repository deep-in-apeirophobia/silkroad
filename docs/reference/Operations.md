# Operations

[Home](../Home.md) › Reference › Operations

The authoritative runbooks are in the
[infra README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/infra/README.md).
This page is a map of them, plus the checks used most often.

## Runbooks

| Task | Where |
|---|---|
| Empty VPS to a working platform (steps 0–13) | infra README, "Runbook: empty VPS to gateway, pages and agent environments on the tailnet" |
| Agent services (step 14) | infra README, "14. Runbook: agent services" |
| Observability | infra README, "Step 5 (first half): observability" |
| Public share links | infra README, "Public share links on france01" |
| How the current server differs from the runbook | infra README, "This deployment: france01" |
| GitHub App setup, rotation, revocation | [github-app](../github-app.md) |
| Pair a device with a T3 environment | [agent-env, "Linking"](../agent-env.md#linking) |
| Day-2 notes (secrets, rotation, upgrades, rebuild) | infra README, "Day-2 notes" |

## Bring-up order

```mermaid
flowchart LR
    a["Tailnet prep<br/>OAuth client, tags"] --> b["Images on GHCR"] --> c["age key"] --> d["Encrypted secrets"]
    d --> e["VPS + node-bootstrap.sh<br/>zram, k3s"] --> f["Flux bootstrap<br/>+ sops-age Secret"]
    f --> g["apps: gateway, Garage,<br/>pages, panel"] --> h["agents: pair devices"]
    g --> i["services-platform<br/>services repo, Postgres"]
    g --> j["observability"]
```

## Everyday commands

```sh
# Is Flux happy?
flux get kustomizations
flux get helmreleases -n services

# Platform pods
kubectl -n agent-platform get pods
kubectl -n agent-platform logs deploy/gateway

# Restart after a secret change (env is read at start)
kubectl -n agent-platform rollout restart deploy/gateway

# Pair a device
kubectl -n agents-main exec t3-0 -- t3 pair --label phone

# Gateway health from the tailnet
curl -fsS https://gateway.<tailnet>.ts.net/healthz
ap whoami
```

## Validate before merging

```sh
nix shell nixpkgs#kubeconform nixpkgs#shellcheck nixpkgs#kustomize nixpkgs#actionlint \
  nixpkgs#kubernetes-helm nixpkgs#yq-go nixpkgs#jq \
  --command bash infra/scripts/validate.sh

# RBAC and admission for namespace services, against a throwaway API server.
# validate.sh runs it too when kube-apiserver and etcd are on the PATH.
nix shell nixpkgs#kubernetes nixpkgs#etcd --command bash infra/scripts/test-confinement.sh

(cd gateway && go test ./...)            # likewise cli/, pages/, panel/
```

## Rotations

| Secret | How | Side effects |
|---|---|---|
| Admin key | new key with `gateway hash-key`, new hash in `gateway-env`, restart | old key stops working |
| Garage credentials | `scripts/garage-credentials.sh`, new key ids, restart garage, gateway and pages, re-run `garage-init` | none for stored data |
| `AP_SHARE_KEY` | new value in `gateway-env`, restart gateway and pages-public | every token link dies; slug links are unaffected |
| GitHub App key | second key on GitHub, update `gateway-github`, restart, delete the old key | none |
| Model credentials | update `agent-model` in the namespace, restart StatefulSet `t3` | none |

## Known gaps

- The gateway's SQLite file and secrets are not yet copied offsite. A new
  node starts with an empty gateway database and empty buckets.
- There is no backup of Garage, Postgres or service volumes, by design.
- One node: no redundancy.
