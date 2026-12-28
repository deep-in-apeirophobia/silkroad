# Observability and the panel, step 5 (first half)

The contract between `infra/` (the metrics and logs stores) and `panel/` (a
read-only web panel). These parts of step 5 do not depend on public exposure,
previews, service inbound or Slack, which follow in the second half.

## Stores

- **VictoriaMetrics**, single node: Service `victoria-metrics` in namespace
  `observability`, port 8428. Prometheus-compatible query API at
  `/api/v1/query` and `/api/v1/query_range`.
- **VictoriaLogs**, single node: Service `victoria-logs` in namespace
  `observability`, port 9428. LogsQL query API at `/select/logsql/query`.
- 14 days of retention for both. Together they stay within about 400 MiB of
  memory limits, including whatever collects logs.
- Reachable from inside the cluster only by the panel and the gateway, and
  from the tailnet through the stores' own web UIs (below). No Grafana.
- Both Services are a read-only front (vmauth). It forwards only these
  paths and refuses everything else, including every write:
  `/api/v1/query`, `/api/v1/query_range`, `/api/v1/series`,
  `/api/v1/labels`, `/api/v1/label/<name>/values`,
  `/api/v1/status/buildinfo`, and under `/select/logsql/`: `query`, `hits`,
  `facets`, `stats_query`, `stats_query_range`, `stream_ids`, `streams`,
  `stream_field_names`, `stream_field_values`, `field_names`,
  `field_values`, `tail`. The NetworkPolicy admits pods labelled
  `app.kubernetes.io/name: panel` or `gateway` in `agent-platform`.
- The same front also serves the stores' own web UIs to the owner on the
  tailnet, at `https://monitoring.<tailnet>.ts.net/vmui/` (metrics) and
  `/select/vmui/` (logs), with the few extra read-only paths they need
  (infra/README.md, "The web UIs on the tailnet"). Nothing here depends on
  them.

## What is scraped

- Platform: the gateway, the pages server, Garage, and the node and pod
  resource metrics the panel needs for memory per pod and restarts (kubelet
  cAdvisor, kube-state-metrics only if it fits the budget; otherwise the
  kubelet endpoints alone).
- Services: any pod in namespace `services` (and later `previews`) labelled
  `agent-platform/scrape: "true"`, at `/metrics` on the port named `http`.
  The `agent-service` chart sets that label when the spec says
  `metrics: true`.
- Pods are scraped directly at their pod address, never through Traefik, so a
  scrape cannot wake a sleeping service.

## Labels

Every series and log line from a pod carries `namespace`, `pod` and
`container`. Those from agent services also carry `service`, the service
name. The panel and, later, `ap logs` filter on these.

The `agent-service` chart names a service's Deployment `<service>` and labels
its pods `app.kubernetes.io/name: <service>`. Series scraped from the service
take `service` from that label; log lines take it from the pod name
(`<service>-<replicaset hash>-<suffix>`). Resource series about a pod
(kubelet, kube-state-metrics) are scraped from the node, not from the
service, so they carry `namespace`, `pod` and `container` but not `service`;
join them with kube-state-metrics' pod labels, for example:

```
container_memory_working_set_bytes{namespace="services", container!=""}
  * on (namespace, pod) group_left (service)
    label_replace(kube_pod_labels{namespace="services"}, "service", "$1",
                  "label_app_kubernetes_io_name", "(.+)")
```

Series the panel can use: `container_memory_working_set_bytes`,
`pod_memory_working_set_bytes`, `container_cpu_usage_seconds_total`,
`node_memory_working_set_bytes`, `machine_memory_bytes`,
`container_fs_usage_bytes` and `container_fs_limit_bytes` (node root
filesystem, `id="/"`), `container_memory_working_set_bytes{id="/"}` (node
memory in use), `container_spec_memory_limit_bytes` (per container),
`kube_pod_container_resource_limits`,
`kube_pod_container_resource_requests`,
`kube_pod_container_status_restarts_total`,
`kube_pod_container_status_waiting_reason`,
`kube_pod_container_status_last_terminated_reason`,
`kube_pod_container_status_ready`, `kube_pod_status_phase`,
`kube_pod_labels`, `kube_pod_info`, and whatever the platform pods and the
services expose.

Series a service exposes under the names `up`, `node_*`, `machine_*`,
`container_*`, `pod_*`, `kube_*` or `scrape_*` are dropped: the panel and the
alerter select the node, kubelet and kube-state-metrics series by name.

## Logs

Container stdout and stderr for the namespaces `agent-platform`, `services`,
`agents-main`, `agents-untrusted` and `observability`. Logs from
`agents-untrusted` are untrusted text: stored and shown, never interpreted.

Each entry has `_time` (the container runtime's timestamp), `_msg` (the line
as written, never parsed), `namespace`, `pod`, `container`, `stream`
(`stdout` or `stderr`), `service` (pods in `services` only) and
`truncated: "true"` when the line was cut. The log stream is
`{namespace, pod, container}`, so `{namespace="services", pod="..."}` is a
stream filter. Lines are cut at 32 KiB, and at 4 KiB in `agents-untrusted`,
whose logs are also capped at about 10 lines a second. `services` and
`agents-main` are each capped at about 50 lines a second for the whole
namespace; lines over the cap are dropped.

## Alerts

A crash-looping pod in `agent-platform` or `services` results in one message
to the owner through the gateway (`POST /v1/messages`), not one per restart.
The alerting component authenticates as its ServiceAccount, like any other
in-cluster caller (`sa:observability:crashloop-alerter`). Keep this as small as possible: a rule evaluator that
calls a webhook, or a tiny job, rather than a full Alertmanager, if that fits.

## Panel

A read-only web page for the owner. Its own Go module in `panel/`, one static
binary, server-rendered HTML, no JavaScript build step. It never changes
anything; changes stay in the `ap` CLI.

It shows:

- Services: name, owner, status, protected, public, memory against limit,
  restarts, request rate and error rate when the service exposes metrics, a
  log tail, the tailnet link.
- Pages: name, owner, size, expiry or pinned, link, and a `public` tag on
  pages with active share links. Below it, the active public links from
  `GET /v1/shares`: page, kind (`token` or `slug`), link, which version it
  serves, expiry (or `permanent`) and share id. Signed token URLs are never
  given to viewers, so the panel cannot show or leak them; slug URLs are
  public and shown as links on `PANEL_SHARE_HOSTS`. "Serving" is `current
  version`, or for a permanent share that holds its generation, `old version
  (republished)` or `page expired, still serving` (both until its expiry). A
  gateway without sharing (404) shows "no public links".
- Identities and their grants.
- Recent messages: time, sender, channel, recipient, status. Bodies are shown
  truncated.
- The agent environments: memory against limit, restarts.
- Node totals: memory and disk used.

Data sources: the gateway's `GET` endpoints, called with the panel's
ServiceAccount token as a `viewer` identity (`docs/deploy-api.md`), and the
two stores above. The panel has no database and no Kubernetes API access.

### Gateway endpoint the panel needs: `GET /v1/messages`

Recent messages have no list endpoint in `docs/gateway-api.md`. The gateway
adds one, for `admin` and `viewer` identities only (others get `403
forbidden`):

`GET /v1/messages?limit=<n>` (default 50, at most 200), newest first:
`{"messages": [{"id", "identity", "channel", "to", "subject"?, "body",
"body_truncated", "status", "error"?, "created_at"}]}`. `identity` is the
sender, `channel` the channel actually used, `to` as sent (`owner`,
`telegram:<id>`, `email:<address>`). `body` is cut to at most 1000 bytes on
a UTF-8 boundary, with `body_truncated: true` when cut. Until a gateway has
it, the panel shows the messages section as unavailable.

### What the panel queries

So the infra side knows which series must exist (all optional; a missing
one shows as unavailable or `—`):

- Memory per pod: `container_memory_working_set_bytes` and
  `container_spec_memory_limit_bytes` (kubelet cAdvisor), by `namespace` and
  `pod`, for `services`, `agents-main`, `agents-untrusted`,
  `agent-platform` and `observability`.
- Restarts: `kube_pod_container_status_restarts_total` (kube-state-metrics).
  Without it, restarts show as `—`.
- Node: `node_memory_MemTotal_bytes`, `node_memory_MemAvailable_bytes`,
  `node_filesystem_size_bytes`/`node_filesystem_avail_bytes` with
  `mountpoint="/"` (node exporter) if present, otherwise the cAdvisor root
  cgroup (`id="/"`): `container_memory_working_set_bytes`,
  `machine_memory_bytes`, `container_fs_usage_bytes`,
  `container_fs_limit_bytes`.
- Request and error rate of a service with `metrics: true`: the service
  exports `http_requests_total` with a `code` label holding the HTTP status;
  the panel shows `rate(...[5m])` and the share with `code=~"5.."`. The
  skill should tell agents this.
- Service pods are matched to services by name (`<service>-<hash>-<id>`, the
  chart's Deployment is named after the service).
- Log tail: LogsQL `namespace:="services" service:="<name>"` over the last
  day, 100 lines. If the logs store is unavailable, the panel falls back to
  `GET /v1/services/{name}/logs`.

Everything the panel displays that originated from an agent or a service
(names, messages, log lines) is untrusted and is HTML-escaped. Links it
renders go only to the tailnet hostnames it is configured with.

### Two ways in

- **Tailnet**: listener on port 8080, no login. Exposed on the tailnet as
  hostname `panel`.
- **Public**: a second listener on port 8081 that requires a Bluesky login
  (AT Protocol OAuth). Exactly one account is allowed, identified by DID in
  `PANEL_ALLOWED_DID`; the handle is not trusted for this. Sessions are
  signed cookies, `Secure`, `HttpOnly`, `SameSite=Lax`, 12 hours. The public
  listener is not exposed to the internet in this half of step 5; that comes
  with public exposure. It must be complete and tested so that exposing it is
  only an ingress change.

### Configuration

`PANEL_GATEWAY_URL` (default the in-cluster gateway), `PANEL_METRICS_URL`,
`PANEL_LOGS_URL` (default the in-cluster stores above),
`PANEL_TAILNET_ADDR` (default `:8080`), `PANEL_PUBLIC_ADDR`
(default `:8081`; empty disables it), `PANEL_PUBLIC_URL`,
`PANEL_ALLOWED_DID`, `PANEL_SESSION_KEY`.

Also:

- `PANEL_TAILNET_DOMAIN` (e.g. `tail1234.ts.net`): links go only to
  `https://svc.<domain>/` and `https://pages.<domain>/`, and the tailnet
  listener accepts the Host `panel.<domain>` (plus in-cluster names and IP
  literals; anything else is refused, against DNS rebinding). Empty: no
  links.
- `PANEL_SHARE_HOSTS` (comma-separated, e.g.
  `share.atrin.dev,share.atrin-hojjat.com`): slug share URLs on these hosts
  are links. Empty: they are shown as text. `PANEL_SHARE_WILDCARD_DOMAINS`
  does the same for subdomain shares, `https://<slug>.<domain>/`.
- `PANEL_GATEWAY_TOKEN_FILE` (default
  `/var/run/secrets/agent-platform/token`, the projected token): re-read on
  every call.
- `PANEL_PUBLIC_URL` is an `https` origin without port or path; the OAuth
  client metadata document (the `client_id`) is served at
  `<PANEL_PUBLIC_URL>/oauth-client-metadata.json` and the redirect URI is
  `<PANEL_PUBLIC_URL>/oauth/callback`. For local testing only,
  `http://127.0.0.1:<port>` uses the atproto loopback client instead.
- `PANEL_SESSION_KEY`: at least 32 bytes. Session cookies are keyed by it
  and by `PANEL_ALLOWED_DID`, so changing either ends every session.

In the cluster: Deployment and Service `panel` in namespace `agent-platform`,
ServiceAccount `panel` with the projected gateway token, a memory limit of
about 64 MiB.
