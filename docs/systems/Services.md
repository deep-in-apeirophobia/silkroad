# Services

[Home](../Home.md) › Systems › Services

Agents deploy small, long-running services (Go or Rust preferred) with
`ap deploy`. The gateway does not talk to Helm or create Deployments itself.
It **commits a file to Git** and lets Flux apply it. A compromised gateway
can therefore change agent services, but not the platform.

Contract: [deploy-api](../deploy-api.md). CLI: `ap deploy`, `ap status`,
`ap logs`, `ap service rm`, `ap db create`.

Services are on the tailnet only, unless the owner approves a public
hostname for one (below, [Public services](#public-services)).

## How a deploy flows

```mermaid
sequenceDiagram
    autonumber
    participant ap as ap deploy thing
    participant gw as gateway
    participant pg as Postgres
    participant k as Kubernetes API<br/>(namespace services)
    participant repo as silkroad-services repo
    participant fx as Flux
    participant hc as helm-controller

    ap->>gw: GET /v1/services/thing (current spec)
    ap->>ap: refuse to drop volume, database or secret<br/>unless --drop names it
    ap->>gw: PUT /v1/services/thing {image, port, size, env, secrets, ...}
    gw->>gw: validate: image allow-list, ownership,<br/>protected-image check, secrets set?
    opt database: true (first time)
        gw->>pg: CREATE ROLE and DATABASE svc_thing,<br/>REVOKE CONNECT FROM PUBLIC
        gw->>k: Secret svc-thing: DATABASE_URL
    end
    gw->>repo: commit services/thing.yaml (HelmRelease)
    gw->>fx: POST Receiver webhook
    gw-->>ap: 202 {status: pending}
    fx->>repo: fetch services/*.yaml only
    fx->>k: apply HelmRelease as services-reconciler
    Note over k: admission policies check the shape
    hc->>k: install chart agent-service<br/>as platform.agent-service-installer
    loop until ready, failed or --timeout
        ap->>gw: GET /v1/services/thing
        gw->>k: read HelmRelease, Deployment, Pods, Events
        gw-->>ap: status, message
    end
    Note over ap: exit 0 ready, 5 failed (prints log tail), 6 timeout
```

## The release file

The gateway renders one document from typed Go structs, never from string
templates. Request data reaches only `spec.values`.

```yaml
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: thing
  namespace: services
spec:
  interval: 10m
  serviceAccountName: platform.agent-service-installer
  chartRef: {kind: HelmChart, name: agent-service, namespace: flux-system}
  install: {disableTakeOwnership: true}
  upgrade: {disableTakeOwnership: true}
  values:
    name: thing
    image: ghcr.io/owner/repo-thing:<40-char sha>
    port: 8080
```

**Git holds which services exist and their spec.** The gateway's SQLite
holds only what Git cannot: the owner, the protected flag and the source
repository.

## What one service becomes

```mermaid
flowchart LR
    hr["HelmRelease thing"] --> chart["chart agent-service<br/>values.schema.json, strict"]
    chart --> sa["ServiceAccount thing<br/>no RBAC, projected gateway token"]
    chart --> dep["Deployment thing<br/>1 replica, uid 65532, read-only root,<br/>/tmp 64Mi, 64Mi or 256Mi limit"]
    chart --> svc["Service thing :port"]
    chart --> route["IngressRoute on entry point tailnet<br/>/thing prefix stripped"]
    chart -. "public_host set" .-> proute["IngressRoute thing.public<br/>Host(thing.example.com) on websecure,<br/>Cloudflare mTLS, rate limit, priority 1"]
    chart --> np["NetworkPolicy"]
    chart --> pvc["PVC thing-data at /data<br/>(optional, kept on delete)"]
    secret["Secret svc-thing<br/>written by the gateway"] -. "only listed keys" .-> dep
```

| Spec field | Meaning |
|---|---|
| `image` | must start with an `AP_IMAGE_ALLOW` prefix |
| `port` | 1024 to 65535 |
| `size` | `small` (64Mi, default) or `medium` (256Mi); always one replica |
| `env` | plain values, not secrets; at most 64 |
| `secrets` | names of owner-set secrets to inject; at most 32 |
| `volume` | up to `5Gi` at `/data`; survives redeploys; size fixed at creation |
| `database` | own Postgres database and `DATABASE_URL` |
| `metrics` | scrape `/metrics` on `port`; export `http_requests_total{code}` for the panel |
| `health_path` | HTTP readiness and liveness; otherwise a TCP check |
| `public_host` | also serve at `https://<host>/` on the internet, once the owner approves the host |
| `sleep` | stored, no effect until Sablier lands (planned) |

The body is the **whole desired state**. A field left out returns to its
default.

### The deploy file

A repository can keep its spec next to its code, in `ap.yaml`, and deploy
with `ap deploy` and no name (`-f <file>` for another path):

```yaml
name: thing
image: ghcr.io/owner/thing   # no tag: the checked-out commit's full SHA
port: 8080
health_path: /healthz
env: {LOG_LEVEL: info}
secrets: [STRIPE_KEY]
public_host: thing.example.com
```

Only the CLI reads the file. The gateway sees an ordinary spec, so the file
cannot grant itself anything: secrets and public hosts still need the owner.

## Status

```mermaid
stateDiagram-v2
    [*] --> pending: PUT accepted
    pending --> progressing: HelmRelease has the new values
    progressing --> ready: Deployment available
    progressing --> failed: release failed, image pull error,<br/>crash loop, quota refused
    ready --> pending: next PUT
    failed --> pending: next PUT
```

After a `PUT`, the status always describes the spec just sent. It never
reports the previous spec's `ready` or `failed`. A gateway that cannot read
the cluster reports `pending` with a message, never `failed`.

## Confinement

The services repository is treated as **hostile input**: anyone holding the
gateway's token could write anything there. Five independent layers keep that
inside namespace `services`.

```mermaid
flowchart TD
    file["A file in silkroad-services"] --> l1["1 GitRepository ignore<br/>only services/*.yaml reach Flux"]
    l1 --> l2["2 Kustomization services<br/>as services-reconciler: HelmReleases in services only,<br/>targetNamespace services, no SOPS, no substitution"]
    l2 --> l3["3 ValidatingAdmissionPolicy<br/>chartRef = flux-system/agent-service,<br/>installer SA fixed, no valuesFrom, postRenderers,<br/>targetNamespace, releaseName; values.name = name;<br/>image under allowed prefixes; public_host one<br/>unreserved name under an allowed domain"]
    l3 --> l4["4 Installer RBAC + chart schema<br/>only the chart's kinds in services,<br/>additionalProperties false"]
    l4 --> l5["5 Namespace guards<br/>Pod Security restricted, ResourceQuota 1Gi,<br/>no NodePort or LoadBalancer, default-deny network"]
    l5 --> pod["Pods in services"]
```

Each escape attempt and the rule that stops it is listed in the
[infra README, "Confinement"](https://github.com/deep-in-apeirophobia/silkroad/blob/main/infra/README.md#confinement-how-a-hostile-services-repository-is-contained),
and tested by `infra/scripts/test-confinement.sh`.

## Secrets

- Set only by the owner: `ap secret set <service> <KEY>`. The value is read
  from stdin or a hidden prompt, never from an argument.
- Stored only in Kubernetes Secret `svc-<name>`. Never in Git or SQLite, and
  never logged.
- The chart injects only the keys the spec lists. Changing a secret restarts
  the service.
- Agents can list names (`ap secret list`) but never read values.
- Naming an unset secret in a deploy gets `grant_required` with
  `ap secret set <service> <KEY>`.

## Databases

`database: true`, or `ap db create <name>`, gives the service role and
database `svc_<name>` in the shared Postgres, with a random password, and
`DATABASE_URL` in its Secret. The service's pod gets a label that lets the
Postgres NetworkPolicy admit it. Turning the database off or deleting the
service keeps the data. Only `ap service rm <name> --purge` (owner) drops it.

## Protected services

`ap protect <service>` (owner) makes a service accept only images built from
its repository's default branch:

1. The owner records the source: `ap service repo <service> owner/name`.
2. The image tag must be a full 40-character commit SHA, with no digest.
3. GitHub's compare API must report that commit as behind or identical to
   the default branch.

A public service is held to the same rule against the repository the owner
approved with its host, whether or not it is also protected. Known limit: a
tag can be repointed by anyone who can push to the registry.

## Public services

A service can have a hostname of its own on the internet, such as
`thing.example.com`. It is opt-in, and the owner approves each host once.

```mermaid
sequenceDiagram
    autonumber
    participant a as Agent
    participant gw as gateway
    participant o as Owner
    participant cf as Cloudflare
    participant t as Traefik (websecure)

    a->>gw: PUT /v1/services/thing {public_host: thing.example.com}
    gw-->>a: 403 grant_required, owner_command:<br/>ap expose thing --host thing.example.com --repo owner/thing
    gw->>o: notice with the command
    o->>gw: ap expose thing --host ... --repo owner/thing
    o->>cf: proxied DNS record for the host
    a->>gw: PUT again, image from the default branch of owner/thing
    gw->>gw: commit release with public_host
    Note over gw,t: Flux applies it, the chart adds route thing.public
    cf->>t: request with Cloudflare's client certificate
    t->>t: verify origin pull, 30 req/s per visitor
    t-->>cf: the service, at the root of the host
```

- **Which hosts:** exactly one name under a domain in `AP_PUBLIC_DOMAINS`.
  `api`, `share` and `www` are reserved. The admission policy checks the same
  rule, so a release file written around the gateway cannot claim the share
  hosts or a zone apex.
- **Which images:** every deploy with a `public_host` must be a commit on
  the approved repository's default branch (see
  [Protected services](#protected-services)).
- **Only Cloudflare connects:** the route uses the TLSOption
  `platform-cloudflare-origin-pull`, the same origin-pull check as the share
  hosts. Each visitor (by `CF-Connecting-IP`) gets 30 requests per second,
  with a burst of 60.
- **Its own origin:** the service is served at `/`, nothing stripped, so
  storage and service workers belong to it. Shared pages and sibling services
  can still set cookies for the parent domain, so use `__Host-` cookies and
  check `Origin` or `Sec-Fetch-Site`. Use a public service,
  not a shared page, for an app that needs private storage, a service worker
  or installation: shared pages
  [all use one origin](Public-Sharing.md#one-shared-origin).
- **Lowest priority:** the route can never take a host from a platform route.
- **Taking it down:** `ap unexpose <service>` removes the host from the
  release and withdraws the approval; the service stays on the tailnet.
  Then delete the DNS record. Leaving `public_host` out of a deploy also
  removes the route but keeps the approval.

Per-domain and per-host setup in Cloudflare is in the
[infra README, "Public services"](https://github.com/deep-in-apeirophobia/silkroad/blob/main/infra/README.md#public-services).

## Reaching a service

| From | Address |
|---|---|
| Tailnet | `https://svc.<tailnet>.ts.net/<name>/` |
| Internet (approved hosts only) | `https://<public_host>/`, through Cloudflare |
| Other services | `http://<name>.services.svc.cluster.local:<port>` |
| Owner via CLI | `ap status <name>`, `ap logs <name> [--previous]` |
| Panel | service detail page with memory, restarts, request and error rate, log tail |

## Planned (step 5, second half)

- `--sleep` through Sablier: scale to zero after 15 idle minutes, private
  services only.
- PR previews `<service>-pr-<n>`, tailnet-only, no secrets or grants, empty
  database, deleted when the PR closes.
- Inbound: `<service>@agents.<domain>` and an optional Telegram bot per service.
