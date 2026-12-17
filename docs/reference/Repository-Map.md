# Repository map

[Home](../Home.md) › Reference › Repository map

```mermaid
flowchart LR
    repo["silkroad/"]
    repo --> gw["gateway/<br/>Go: comms gateway"]
    repo --> cli["cli/<br/>Go: ap binary"]
    repo --> pages["pages/<br/>Go: pages server"]
    repo --> panel["panel/<br/>Go: read-only panel"]
    repo --> env["agent-env/<br/>T3 environment image"]
    repo --> skill["skill/ap/, skill/nix/<br/>agent skills"]
    repo --> infra["infra/<br/>bootstrap, Flux, charts,<br/>manifests"]
    repo --> docs["docs/<br/>this wiki + contracts"]
    repo --> gh[".github/workflows/<br/>CI and image builds"]
    repo --> flake["flake.nix<br/>ap, gateway, pages,<br/>Home Manager module"]
```

`gateway/`, `cli/`, `pages/` and `panel/` are separate Go modules. CI finds
every `go.mod` and tests each one.

## Top level

| Path | What | Read first |
|---|---|---|
| `DESIGN.md` | settled decisions, memory budget, build order | always |
| `README.md` | project summary, system diagram, `ap` on a workstation | |
| `flake.nix` | Nix packages `ap` (with the skill), `gateway`, `pages`; `homeManagerModules.default`; dev shell | |
| `gateway/` | the comms gateway | [gateway README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/gateway/README.md) |
| `cli/` | `ap`: `cmd/ap`, `internal/ap` (one file per command group) | [ap CLI](ap-CLI.md) |
| `pages/` | pages server, tailnet and public modes | [pages README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/pages/README.md) |
| `panel/` | owner panel | [panel README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/panel/README.md) |
| `agent-env/` | Dockerfile, `entrypoint.sh`, `gh.sh` wrapper, seeded `settings.json` | [agent-env README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/agent-env/README.md) |
| `skill/ap/SKILL.md` | how agents should use `ap` | |
| `skill/nix/SKILL.md` | how cluster agents get toolchains with Nix | |
| `assets/` | icon | |

## infra/

| Path | What |
|---|---|
| `bootstrap/` | run once on the VPS: zram, sysctls, k3s config, pinned k3s install |
| `clusters/main/` | Flux entry points, one Kustomization per layer; `flux-system/` |
| `infrastructure/controllers/` | Tailscale operator HelmRelease |
| `infrastructure/configs/` | ProxyClasses `default`, `agent-env`, `observability` |
| `apps/` | namespace `agent-platform`: `gateway/`, `garage/`, `pages/` (tailnet and public), `panel/`, `namespace/` (NetworkPolicies) |
| `agents/` | `base/` (StatefulSet `t3`, policies, `providers.sh`), `cluster-main/`, `cluster-untrusted/`, `untrusted-recycle/` |
| `services/` | namespace `services`: quota, RBAC, admission policies, Flux wiring for the services repo, `svc` route, `postgres/` |
| `charts/agent-service/` | the service chart; `values.schema.json` is the gateway contract; `test-values/` |
| `observability/` | VictoriaMetrics, VictoriaLogs, vmauth, kube-state-metrics, Fluent Bit, crash-loop alerter |
| `scripts/` | `validate.sh`, `test-confinement.sh`, `garage-credentials.sh` |
| `examples/` | pod spec for a gateway caller with a projected token |
| `*.example.yaml` / `*.enc.yaml` | Secret templates / SOPS-encrypted Secrets |

## docs/

| Path | What |
|---|---|
| `Home.md` | wiki start page |
| `architecture/` | overview, components, identity, network, GitOps |
| `systems/` | one page per capability |
| `reference/` | CLI, this map, glossary, operations, docs guide |
| `*-api.md`, `agent-env.md`, `github-app.md`, `panel-observability.md` | contracts between components; change these first |
| `.obsidian/app.json` | shared Obsidian settings (Markdown links, relative paths) |
| `publish-wiki.py` | checks the docs and mirrors `docs/` into the GitHub wiki (run by `.github/workflows/wiki.yml`) |

## Where to change what

| To change | Edit | Then |
|---|---|---|
| an API | the contract in `docs/`, then gateway and CLI | tests in both modules |
| what a service can be | `docs/deploy-api.md`, `values.schema.json`, the chart, `internal/service`, admission policies | `validate.sh`, `test-confinement.sh` |
| a platform image | the component's code | merge, then pin the new SHA in its kustomization |
| a secret | `sops edit infra/.../*.enc.yaml` | restart the pod that reads it |
| T3 or Claude Code version | `agent-env/Dockerfile` | merge, then pin in `infra/agents/base/kustomization.yaml` |
| agent behaviour around `ap` | `skill/ap/SKILL.md` | ships with the next `ap` and agent-env builds |
