# Services, step 4

The contract between `gateway/`, `cli/`, `infra/` and the `agent-service`
Helm chart for build step 4: agents deploy small services through a narrow
API. It extends `docs/gateway-api.md`; authentication, error shape and codes
are the same unless stated here.

## How a deploy flows

1. `ap deploy` sends the service spec to the gateway.
2. The gateway validates it and writes one file, `services/<name>.yaml`, to
   the **services repository**: a Flux `HelmRelease` that uses the
   `agent-service` chart with the spec as values.
3. The gateway pokes Flux (a `Receiver` webhook) so it syncs at once.
4. Flux applies the release into the `services` namespace.
5. The gateway reports status by reading the cluster; the CLI polls until the
   rollout is ready or has failed.

Git is the source of truth for which services exist and how they are
configured. The gateway's SQLite holds only what Git cannot: who owns a
service, and whether it is protected.

## Two repositories

- The **platform repository** (this one) holds the chart at
  `infra/charts/agent-service` and all platform manifests. The gateway cannot
  write to it.
- The **services repository** holds only `services/*.yaml`. The gateway
  writes to it with a credential scoped to that repository alone.

Flux reconciles the services repository with a ServiceAccount that may manage
`HelmRelease` objects in the `services` namespace and nothing else, and those
releases install with a ServiceAccount confined to the `services` namespace.
So a compromised gateway, or a hostile file in the services repository, can
change agent services but cannot touch the platform.

### The HelmRelease file

`services/<name>.yaml` is exactly this, with the spec as `values` plus
`name`. An admission policy in the cluster refuses any other shape (another
chart or source, `valuesFrom`, `postRenderers`, `targetNamespace`,
`releaseName`, a different `serviceAccountName`, `values.name` different from
`metadata.name`, an image outside the allowed prefixes, and more; see
`infra/services/admission-policies.yaml`). `interval` (at least `1m`),
`timeout`, `install.remediation`, `upgrade.remediation`, `rollback`,
`uninstall`, `driftDetection`, `suspend` and `maxHistory` may be added.

```yaml
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: thing
  namespace: services
spec:
  interval: 10m
  serviceAccountName: platform.agent-service-installer
  chartRef:
    kind: HelmChart
    name: agent-service
    namespace: flux-system
  install:
    disableTakeOwnership: true
  upgrade:
    disableTakeOwnership: true
  values:
    name: thing
    image: ghcr.io/owner/repo-thing:0123456789abcdef0123456789abcdef01234567
    port: 8080
```

The gateway talks to the repository through an interface. The first
implementation is the GitHub Contents API (create, update, delete one file per
call), configured with `AP_SERVICES_REPO` (`owner/name`),
`AP_SERVICES_REPO_BRANCH` (default `main`) and `AP_SERVICES_REPO_TOKEN`.
Tangled or plain Git can be added behind the same interface.

## Service names and ownership

`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$` (at most 40 characters, ending with a
letter or digit: it is also a Kubernetes Service name), and not a reserved
word (`healthz`, `metrics`, `postgres`). The first identity to deploy a name owns it. Others get `403
forbidden`. `admin` may act on any service.

Each service runs as ServiceAccount `<name>` in namespace `services`, so its
gateway identity is `sa:services:<name>`. Comms grants for a service are
ordinary grants on that identity: `ap grant add sa:services:<name> ...`. By
default it can message only the owner.

## PUT /v1/services/{name}

Create or update a service.

```json
{
  "image": "ghcr.io/owner/repo-thing:<tag>",
  "port": 8080,
  "size": "small",
  "env": {"KEY": "value"},
  "secrets": ["STRIPE_KEY"],
  "volume": "1Gi",
  "database": false,
  "sleep": false,
  "metrics": false,
  "health_path": "/healthz"
}
```

- `image`: required. Must start with one of the prefixes in
  `AP_IMAGE_ALLOW` (comma-separated, for example `ghcr.io/<owner>/`);
  otherwise `403 forbidden`.
- `port`: required, 1024 to 65535.
- `size`: `small` (default; 64Mi memory limit) or `medium` (256Mi). One
  replica always.
- `env`: plain values. Keys match `^[A-Z][A-Z0-9_]*$`. Not for secrets.
- `secrets`: names of secrets the owner has set for this service (below).
  Naming one that is not set: `403 grant_required` with `owner_command`
  `ap secret set <service> <KEY>`.
- `volume`: optional size, at most `5Gi`. Mounted at `/data`. Survives
  redeploys. Enough for SQLite.
- `database`: `true` gives the service its own database in the shared
  Postgres and a `DATABASE_URL` variable (below).
- `sleep`: `true` lets the service scale to zero when idle. Accepted and
  stored in this step; it takes effect when Sablier arrives in step 5.
- `metrics`: `true` marks the pod for scraping at `/metrics` on `port`.
- `health_path`: optional; used for readiness and liveness. Without it, a TCP
  check on `port`.
- A **protected** service accepts only images built from the default branch
  (below). Otherwise: `403 forbidden`, code `protected`.
- Response `202`: the service object (below) with `status: "pending"`.

The body is the whole desired state: a field left out returns to its default.

## Service object

```json
{
  "name": "thing",
  "owner": "sa:agents-main:agent",
  "protected": false,
  "public": false,
  "spec": { "...": "as sent" },
  "url": "https://svc.<tailnet>.ts.net/thing/",
  "internal_url": "http://thing.services.svc.cluster.local:8080",
  "status": "pending | progressing | ready | failed | sleeping",
  "message": "human-readable reason when not ready",
  "updated_at": "RFC 3339"
}
```

- `status` is derived live from the HelmRelease and the Deployment.
  `failed` covers a failed release, an image that cannot be pulled, and a
  crash loop; `message` says which and carries the last relevant event.
- `public` is always `false` in this step. Public exposure is step 5.

## Other service endpoints

- `GET /v1/services`: `{"services": [...]}`. Callers see their own; `admin`
  and `viewer` see all.
- `GET /v1/services/{name}`.
- `DELETE /v1/services/{name}`: owner or `admin`; `204`. Removes the release.
  The volume, database and secrets are kept; `?purge=true` (`admin` only)
  removes them too.
- `GET /v1/services/{name}/logs?tail=<n>&since=<duration>`: plain text, the
  current pod's log, `tail` default 200, at most 5000. Add `&previous=true`
  for the previous container after a crash.
- `POST /v1/services/{name}/protect`, `DELETE .../protect`: `admin` only.

## Private access

Every service is reachable on the tailnet at
`https://svc.<tailnet>.ts.net/<name>/`, through Traefik on a single tailnet
hostname `svc`, with the `/<name>` prefix stripped before the request reaches
the service. One hostname for all services keeps the cost at one Tailscale
proxy, not one per service. Services must not assume they are served at `/`
in links they generate.

Inside the cluster, pods in `services` may call each other at `internal_url`.

## Secrets

Set only by the owner, referenced by name, never readable by agents.

- `PUT /v1/services/{name}/secrets/{KEY}`: `admin` only. Body is the raw
  value, at most 64 KiB. `204`. Works before the service exists.
- `DELETE /v1/services/{name}/secrets/{KEY}`: `admin` only.
- `GET /v1/services/{name}/secrets`: `{"secrets": ["KEY", ...]}`, names only,
  for the service owner, `admin` and `viewer`.

The gateway stores them in one Kubernetes Secret per service,
`svc-<name>`, type `Opaque`, in namespace `services`. They are never written
to Git or to SQLite, and never logged. The chart injects only the keys the
spec names. Changing a secret restarts the service: after writing the Secret,
the gateway rewrites `services/<name>.yaml` with the annotations
`reconcile.fluxcd.io/requestedAt` and `reconcile.fluxcd.io/forceAt` both set
to the same new value (for example the current time in RFC 3339). Flux then
upgrades the release, and the chart puts a hash of the keys it reads into the
pod template, so the pod restarts only if one of them changed.

## Databases

- `database: true` in the spec makes the gateway create, once, a Postgres
  role and database both named `svc_<name>` (dashes become underscores) with a
  random password, and store `DATABASE_URL` in `svc-<name>`. Idempotent.
- The service's role can reach only its own database.
- Turning `database` off, or deleting the service, keeps the data. Only
  `DELETE /v1/services/{name}?purge=true` drops it.
- Postgres runs in namespace `agent-platform` as Service `postgres`, port
  5432. The gateway connects with `AP_POSTGRES_ADMIN_URL`. Without it,
  `database: true` is `400 storage_unavailable`.

## Protected services

A protected service accepts an image only if:

- the service has a repository on record (`repo`, set by `admin` with
  `PUT /v1/services/{name}/repo` body `{"repo": "owner/name"}`), and
- the image tag is a full 40-character commit SHA, and
- GitHub reports that commit as reachable from the repository's default
  branch (checked with `AP_GITHUB_TOKEN`, read-only).

Known limit: a tag can be repointed by anyone who can push to the registry.
Pinning by digest with provenance attestation is later work.

## Viewer identities

A new identity kind, `viewer`: may call every `GET` endpoint in the API and
see everything `admin` sees, and may not call anything else. `GET` on secrets
still returns names only. The panel uses it. `AP_VIEWER_IDENTITIES` is a
comma-separated list of identity names (typically
`sa:agent-platform:panel`) that are viewers without being created.

## What the gateway may do in the cluster

In namespace `services` only: read HelmReleases, Deployments, Pods, Pod logs
and Events; get, create, update, patch and delete Secrets named `svc-*` of
type `Opaque` (no list or watch: read them by name); get and delete
PersistentVolumeClaims (`?purge=true` deletes `<name>-data`). Nothing
cluster-wide beyond the TokenReview it already has.

## Gateway configuration

`AP_SERVICES_REPO`, `AP_SERVICES_REPO_BRANCH`, `AP_SERVICES_REPO_TOKEN`,
`AP_FLUX_RECEIVER_URL` (optional; without it Flux picks changes up on its
interval), `AP_IMAGE_ALLOW`, `AP_SERVICES_BASE_URL`
(`https://svc.<tailnet>.ts.net`), `AP_POSTGRES_ADMIN_URL`, `AP_GITHUB_TOKEN`,
`AP_VIEWER_IDENTITIES`. Without `AP_SERVICES_REPO` every service call returns
`400 storage_unavailable` and the rest of the gateway works.

## Chart values

`infra/charts/agent-service/values.schema.json` is the exact contract between
the gateway and the chart. The values are the spec above plus `name`. The
chart renders: ServiceAccount (no RBAC, token not auto-mounted, projected
gateway token as in `infra/examples`), Deployment (Pod Security `restricted`,
read-only root filesystem, `/tmp` emptyDir), Service, optional PVC, the
Traefik route with prefix stripping, the scrape marking, and a NetworkPolicy
(ingress from Traefik, from other `services` pods, and from namespace
`observability` when `metrics` is true; egress to other `services` pods, the
gateway, and Postgres only when `database` is true; DNS and the internet come
from namespace-wide policies in `infra/services`, because the node's address
is an owner setting).

Value formats: `volume` is `<n>Gi` or `<n>Mi`, at most `5Gi`; `secrets`
entries follow the `env` key pattern; optional fields may be left out, and
`volume` and `health_path` may also be `""` (meaning none). The volume's size
is fixed when it is first created. Services run as uid/gid 65532 whatever the
image says, with a read-only root filesystem: they may write only `/tmp`
(64 MiB) and `/data`. Traefik passes the stripped prefix in
`X-Forwarded-Prefix`.

Namespace `services` has a ResourceQuota of 1Gi total memory limits, in line
with the budget in `DESIGN.md`. A deploy that would exceed it fails with a
clear `message`.

## CLI

- `ap deploy <name> --image <ref> --port <n> [--size small|medium]
  [--env K=V ...] [--secret KEY ...] [--volume <size>] [--database]
  [--sleep] [--metrics] [--health-path <path>] [--timeout 3m] [--no-wait]`.
  Waits for `ready` or `failed`. On failure it prints `message` and the log
  tail, and exits non-zero.
- `ap status [<name>]`, `ap logs <name> [--tail n] [--since 10m]
  [--previous]`, `ap service rm <name>`.
- `ap db create <name>`: sets `database: true` on an existing service and
  redeploys it.
- Owner only: `ap secret set <service> <KEY>` (value from stdin or a prompt,
  never from an argument), `ap secret rm`, `ap secret list`, `ap protect
  <service>`, `ap unprotect <service>`, `ap service repo <service>
  <owner/name>`, `ap service rm <name> --purge`.
