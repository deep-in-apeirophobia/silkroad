# Observability and panel

[Home](../Home.md) › Systems › Observability and panel

Small on purpose. Two single-node stores with 14 days of retention, a log
collector that never parses content, a shell-script alerter, and a read-only
panel. There is no Grafana, no Alertmanager and no node-exporter. All of it
fits in 400 MiB of limits.

Contract: [panel-observability](../panel-observability.md).

## Pipeline

```mermaid
flowchart LR
    subgraph sources["Sources"]
        kubelet["kubelet cAdvisor<br/>memory, CPU, disk"]
        ksm["kube-state-metrics<br/>restarts, waiting reasons"]
        plat["gateway, pages,<br/>pages-public, Garage"]
        svcs["services pods with<br/>agent-platform/scrape=true"]
        files["/var/log/containers<br/>5 namespaces"]
    end

    vm[("VictoriaMetrics<br/>scrapes by itself, 14 d")]
    vl[("VictoriaLogs<br/>14 d, 20 GiB cap")]
    fb["Fluent Bit DaemonSet<br/>shape.lua, no parsers"]
    vmauth["vmauth query-gateway<br/>read-only paths only"]

    kubelet & ksm & plat & svcs -- "scrape pod IP directly,<br/>never through Traefik" --> vm
    files --> fb -- "/insert/jsonline" --> vl

    vm --> vmauth
    vl --> vmauth
    vmauth --> panel["panel"]
    vmauth --> gw["gateway"]
    vmauth --> alert["crashloop-alerter"]
    vmauth --> ui["tailnet: monitoring<br/>/vmui, /select/vmui"]
    alert -- "POST /v1/messages" --> gw2["gateway"] --> owner(["Owner"])
```

- **Scrapes go to pod IPs, never through Traefik**, so a scrape can never
  wake a sleeping service once Sablier arrives.
- **vmauth is the only way in.** One port on each store serves reads and
  writes, and a NetworkPolicy cannot tell them apart. vmauth forwards only
  the query paths and answers 400 to everything else, including every write,
  export and delete.
- Series a service exports named `up`, `node_*`, `machine_*`, `container_*`,
  `pod_*`, `kube_*` or `scrape_*` are dropped, so a service cannot forge
  platform metrics.

## Logs, and hostile content

Logs from `agents-untrusted` are text an attacker may control. The
collector therefore builds every record from scratch:

```mermaid
flowchart LR
    line["CRI log line<br/>2026-...Z stdout F {json?}"] --> lua["shape.lua"]
    fname["file name<br/>pod_namespace_container-id.log"] --> lua
    lua --> rec["record<br/>_msg = the line, as one string<br/>namespace, pod, container from the file name<br/>stream from the runtime prefix<br/>service from the pod name (services only)<br/>truncated flag"]
```

No JSON, klog or logfmt parser touches the content, so a line such as
`{"namespace":"agent-platform"}` stays text inside `_msg`. `validate.sh`
fails if a parser is added.

| Namespace | Line cap | Rate cap |
|---|---|---|
| `agents-untrusted` | 4 KiB | about 10 lines a second |
| `agents-main`, `services` | 32 KiB | about 50 lines a second per namespace |
| `agent-platform`, `observability` | 32 KiB | none |

## Crash-loop alert

```mermaid
sequenceDiagram
    autonumber
    participant a as crashloop-alerter (every minute)
    participant q as vmauth
    participant gw as gateway
    actor o as Owner

    a->>q: increase(kube_pod_container_status_restarts_total[20m]) >= 2<br/>or waiting reason CrashLoopBackOff<br/>(agent-platform, services)
    q-->>a: containers in trouble
    alt new container in the result
        a->>a: open incident (emptyDir)
        a->>gw: POST /v1/messages, idempotency_key = incident
        gw->>o: one message per incident
    else still in the result
        a->>a: keep incident open, no new message
    else no longer in the result
        a->>a: close incident
    end
```

The 20-minute window is four times the kubelet's longest back-off. The
restart count matters more than the waiting reason: on k3s a container in
back-off spends most of its time reported as `terminated`.

## Memory

| Component | Limit |
|---|---|
| VictoriaMetrics | 128Mi |
| VictoriaLogs | 128Mi |
| vmauth | 32Mi |
| Fluent Bit | 48Mi |
| kube-state-metrics | 48Mi |
| crashloop-alerter | 16Mi |
| **Total** (validate.sh fails above this) | **400Mi** |

## The panel

A read-only web page for the owner: one static Go binary, server-rendered
HTML, no JavaScript, no database, and no Kubernetes API access. It only ever
sends `GET`. Every change stays in the `ap` CLI.

```mermaid
flowchart LR
    owner(["Owner"]) -- "tailnet, no login<br/>panel.tailnet.ts.net" --> l1[":8080 tailnet listener<br/>Host allow-list against DNS rebinding"]
    owner -. "planned: public hostname,<br/>Bluesky OAuth, one DID" .-> l2[":8081 public listener"]
    l1 & l2 --> panel["panel"]
    panel -- "GET as viewer<br/>sa:agent-platform:panel" --> gw["gateway"]
    panel -- "PromQL, LogsQL" --> vmauth["vmauth"]
```

It shows:

- **Services**: owner, status, protected, memory against limit, restarts,
  request and error rate (from `http_requests_total{code}`), log tail, link.
- **Pages**: owner, size, expiry or pinned, and active public links (slug
  URLs only, never token URLs).
- **Identities and grants**, and **recent messages** (bodies truncated).
- **Agent environments** and **platform pods**: memory and restarts.
- **Node**: memory and disk used.

Every source degrades on its own. A missing series shows `—`, and a log
store outage falls back to `GET /v1/services/{name}/logs`. Everything from
agents or services (names, messages, log lines) is HTML-escaped, and links go
only to the configured tailnet hostnames.

The public listener with Bluesky login is built and tested, but not yet
exposed. Exposing it is only an ingress change. Details:
[panel README](https://github.com/deep-in-apeirophobia/silkroad/blob/main/panel/README.md).
