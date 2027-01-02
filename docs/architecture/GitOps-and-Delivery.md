# GitOps and delivery

[Home](../Home.md) › [Architecture](Overview.md) › GitOps and delivery

The cluster is whatever Git says it is. Two repositories feed Flux:

| Repository | Contains | Written by | Flux applies it as |
|---|---|---|---|
| **silkroad** (this one, public) | platform manifests, the `agent-service` chart, all source code | people, through pull requests | cluster-admin (it is the platform) |
| **silkroad-services** (private) | only `services/<name>.yaml`, one HelmRelease per service | the gateway only | ServiceAccount `services-reconciler`, which can manage HelmReleases in namespace `services` and nothing else |

Nothing pushes to `main` of this repository directly. Agents push branches
and open pull requests; the owner merges.

## From a commit to a running pod

```mermaid
flowchart LR
    dev(["Agent or owner"]) -- "branch + PR" --> pr["Pull request"]
    pr --> ci["CI on the PR<br/>go vet and test, nix build,<br/>image builds without push"]
    ci --> merge["Merge to main"]
    merge --> push["Image workflows push<br/>ghcr.io/...-component:SHA and latest"]
    push --> pin["PR: set newTag to that SHA<br/>in the app's kustomization"]
    pin --> merge2["Merge"]
    merge2 --> flux["Flux pulls main,<br/>decrypts SOPS secrets,<br/>applies kustomizations"]
    flux --> pods["Pods roll out<br/>with the pinned image"]
```

Images are pinned by full commit SHA, never by `latest`, so the cluster
changes only when Git changes. A new image is two pull requests: the code
change, then the pin.

| Workflow | Runs on | Does |
|---|---|---|
| `go.yml` | pull requests | `go vet` and `go test` in every Go module |
| `nix.yml` | pull requests | builds `ap`, `gateway` and `pages` with Nix, `nix flake check` (catches a stale `vendorHash`) |
| `image-gateway.yml`, `image-pages.yml`, `image-panel.yml` | PRs (build), `main` (build and push) | reusable `build-image.yml`, context = the component directory |
| `image-agent-env.yml` | PRs, `main` | standalone: its build context is the repository root, because it builds `ap` and copies the skill |
| `wiki.yml` | PRs and `main` touching `docs/` or the README | checks links, anchors and that every Mermaid diagram renders; on `main`, mirrors `docs/` into the GitHub wiki |

Every action is pinned by commit SHA, and workflows start with
`permissions: {}`.

## Flux layout

`flux bootstrap` points Flux at `infra/clusters/main`. Each file there is a
Flux Kustomization. They depend on each other so that a broken layer never
holds back an unrelated one.

```mermaid
flowchart TD
    root["flux-system<br/>GitRepository: silkroad main"]
    ctrl["infra-controllers<br/>Tailscale operator and CRDs"]
    cfg["infra-configs<br/>ProxyClasses"]
    apps["apps<br/>agent-platform: gateway, Garage,<br/>pages, pages-public, panel"]
    agents["agents<br/>agents-main, agents-untrusted,<br/>untrusted-recycle CronJob"]
    obs["observability<br/>stores, vmauth, collector,<br/>kube-state-metrics, alerter"]
    svcp["services-platform<br/>namespace services, quota, RBAC,<br/>admission policies, Postgres, svc route"]
    obss["observability-services<br/>scrape access in services"]
    svc["services<br/>GitRepository silkroad-services<br/>applied as services-reconciler"]
    hr["HelmRelease per service<br/>chart agent-service from silkroad"]

    root --> ctrl --> cfg
    cfg --> apps
    apps --> agents
    apps --> obs
    cfg --> svcp
    obs --> obss
    svcp --> obss
    svcp --> svc --> hr
```

| Kustomization | Path | Depends on | Why separate |
|---|---|---|---|
| `infra-controllers` | `infra/infrastructure/controllers` | – | CRDs must exist before objects that use them |
| `infra-configs` | `infra/infrastructure/configs` | controllers | objects of those CRDs |
| `apps` | `infra/apps` | configs | the platform itself |
| `agents` | `infra/agents` | apps | a T3 upgrade that breaks probes must not hold back the platform |
| `observability` | `infra/observability` | apps | independent of agents and services |
| `services-platform` | `infra/services` | configs | owner values still missing here hold back nothing else |
| `observability-services` | `infra/observability/services` | observability, services-platform | needs namespace `services` |
| `services` | `services/` in the services repo | (child of services-platform) | untrusted input, narrow rights |

## Secrets in Git

Secrets are committed encrypted with [SOPS](https://github.com/getsops/sops)
and an age key.

```mermaid
flowchart LR
    ex["*.example.yaml<br/>template, plain"] -- "owner fills in,<br/>sops encrypt" --> enc["*.enc.yaml<br/>committed, encrypted"]
    enc --> flux["Flux kustomize-controller"]
    key["Secret flux-system/sops-age<br/>age private key, created by hand"] --> flux
    flux --> k8s["Kubernetes Secret"]
```

- Every encrypted Secret has a plain `*.example.yaml` template next to it
  listing its keys. `validate.sh` checks that every key a workload references
  exists in a template, and that every `*.enc.yaml` is actually encrypted.
- The age private key exists only on the owner's machine and in
  `flux-system/sops-age`. It is the one thing needed, besides the repository,
  to rebuild the cluster.
- The gateway reads its environment at start. After changing its Secret,
  restart it.
- Agent service secrets are **not** in Git. The owner sets them with
  `ap secret set`, and the gateway writes them straight to Kubernetes
  Secrets.

## Offline validation

`infra/scripts/validate.sh` renders every kustomization and the chart and
checks them before anything reaches the cluster: kubeconform with Flux and
Tailscale CRD schemas, ShellCheck, chart test values (valid ones must
render, invalid ones must be refused), isolation invariants for the agent
namespaces, the observability memory cap and log-collector parsing rules,
and actionlint. `infra/scripts/test-confinement.sh` runs the RBAC and
admission tests for namespace `services` against a throwaway API server.

See [Operations](../reference/Operations.md) for how to run them.
