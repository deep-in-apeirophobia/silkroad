# Network and exposure

[Home](../Home.md) › [Architecture](Overview.md) › Network and exposure

Three rules decide what is reachable:

1. **Private things are on the tailnet only.** Each tailnet hostname is a
   Tailscale proxy pod made by the Tailscale operator. Nothing private is
   bound to the node's public IP.
2. **Public things go through Cloudflare.** That means the share link
   server, `pages-public`, and any service the owner gave a public hostname.
   Cloudflare must present its origin-pull client certificate, so a direct
   connection to the node is refused.
3. **Inside the cluster, NetworkPolicies deny by default.** k3s's embedded
   kube-router enforces them. Each namespace opens only the paths it needs.

## Ways in

```mermaid
flowchart LR
    subgraph tailnet["Tailnet: owner's devices, workstations"]
        dev(["browser, T3 apps, ap"])
    end
    internet(["Internet"])

    subgraph node["k3s node"]
        subgraph tsns["tailscale: one proxy per hostname"]
            pgw["gateway"]
            ppg["pages"]
            ppn["panel"]
            pmon["monitoring"]
            pt3m["t3-main"]
            pt3u["t3-untrusted"]
            psvc["svc"]
        end
        subgraph ks["kube-system: Traefik"]
            ep_t["entry point tailnet :8100<br/>no hostPort, not on the LB"]
            ep_s["entry point websecure :443<br/>mTLS origin pull, 30 rps per client"]
        end
        gw["gateway :8080<br/>/v1 and /healthz only"]
        pages["pages :8080"]
        panel["panel :8080"]
        vmauth["vmauth :8428<br/>/vmui, /select/vmui"]
        t3m["cluster-main :3773"]
        t3u["cluster-untrusted :3773"]
        svcs["services /name/ prefix stripped"]
        pub["pages-public :8081"]
        psvcs["public services<br/>Host(name.domain) at /"]
    end

    dev --> pgw --> gw
    dev --> ppg --> pages
    dev --> ppn --> panel
    dev --> pmon --> vmauth
    dev --> pt3m --> t3m
    dev --> pt3u --> t3u
    dev --> psvc --> ep_t --> svcs
    internet --> cf["Cloudflare<br/>share.domain, approved hosts"] --> ep_s --> pub
    ep_s --> psvcs
```

| Hostname | Serves | Login |
|---|---|---|
| `https://gateway.<tailnet>.ts.net` | gateway API for workstation agents (`/v1`, `/healthz`; `/metrics` stays in-cluster) | API key |
| `https://pages.<tailnet>.ts.net/<name>/` | published pages | none |
| `https://svc.<tailnet>.ts.net/<name>/` | every agent service, through Traefik | none (services may add their own) |
| `https://panel.<tailnet>.ts.net` | read-only panel | none |
| `https://monitoring.<tailnet>.ts.net` | VictoriaMetrics and VictoriaLogs web UIs, read-only | none |
| `https://t3-main.<tailnet>.ts.net` | T3 server `cluster-main` | T3 pairing |
| `https://t3-untrusted.<tailnet>.ts.net` | T3 server `cluster-untrusted` | T3 pairing |
| `https://share.<domain>/<token or slug>/` | public share links, all on one origin | the link is the credential |
| `https://<name>.<domain>/` | a [public service](../systems/Services.md#public-services), approved by the owner | none (services may add their own) |

One `svc` hostname serves every service, so the cost is one Tailscale proxy
instead of one per service. Services must not assume they are served at
`/`. Traefik passes the stripped prefix in `X-Forwarded-Prefix`.

## Inside the cluster

```mermaid
flowchart LR
    subgraph agents["agents-main, agents-untrusted"]
        t3["T3 pods"]
    end
    subgraph svcns["services"]
        s1["service A"]
        s2["service B"]
    end
    subgraph ap["agent-platform"]
        gw["gateway"]
        garage[("Garage")]
        pg[("Postgres")]
        pages["pages"]
        panel["panel"]
    end
    subgraph obs["observability"]
        vmauth["vmauth"]
        vm["VictoriaMetrics"]
    end
    dns["CoreDNS"]
    net(["Internet, minus internal ranges"])

    t3 --> gw
    t3 --> dns
    t3 --> net
    s1 <--> s2
    s1 --> gw
    s1 -- "only with database: true" --> pg
    s1 --> net
    gw --> garage
    gw --> pg
    pages --> garage
    panel --> gw
    panel --> vmauth
    vm -- "scrape /metrics" --> s1
    vm -- "scrape" --> gw

    t3 -. "refused" .-x garage
    t3 -. "refused" .-x pg
    s1 -. "refused" .-x garage
```

| Namespace | Ingress allowed | Egress allowed |
|---|---|---|
| `agents-main`, `agents-untrusted` | the `agent-env` tailnet proxy only, on the T3 port | cluster DNS, the gateway pod, public IPv4 on any port. Not the Kubernetes API, the node, Garage, Postgres, cloud metadata or IPv6 |
| `services` | Traefik, other services, `observability` when `metrics: true` | DNS, other services, the gateway, Postgres when `database: true`, the internet minus internal ranges and the node |
| `agent-platform` | default deny; gateway and pages open on 8080 (callers authenticate per request); Garage S3 only from gateway and pages; Postgres from the gateway and services labelled for a database; panel only from its proxy and the scraper | not restricted |
| `observability` | the stores only through vmauth; vmauth from panel, gateway, alerter and its tailnet proxy | each component reaches only what it needs (VictoriaMetrics is open: it scrapes the node and pods) |

The agent namespaces and `services` also have **no RBAC** for their
ServiceAccounts and no Kubernetes API token mounted. `cluster-untrusted`
additionally logs at reduced volume (4 KiB lines, about 10 lines a second).
See [Agent environments](../systems/Agent-Environments.md).

## Public share links

```mermaid
sequenceDiagram
    autonumber
    actor v as Visitor
    participant cf as Cloudflare
    participant tr as Traefik websecure
    participant pp as pages-public
    participant s3 as Garage, bucket pages

    v->>cf: GET https://share.domain/id.expiry.sig/
    cf->>tr: TLS with origin-pull client certificate
    tr->>tr: verify client cert, rate limit by CF-Connecting-IP
    tr->>pp: forward to :8081
    pp->>pp: verify HMAC signature and expiry
    pp->>s3: shares/id.json, sites/page/current.json
    pp->>s3: sites/page/generation/index.html
    pp-->>v: page, no service workers, noindex, no-store
```

Details: [Public sharing](../systems/Public-Sharing.md).

## What is not closed

The infra README lists accepted gaps in full. The ones worth knowing:

- Anyone on the tailnet reaches every page and every service. Being on the
  tailnet is the authentication.
- Services trust each other's network. They must authenticate their own
  callers.
- Agent environments and services have internet egress on every port.
- Pods resolve names through CoreDNS forwarding to 1.1.1.1 and 8.8.8.8
  (`coredns-custom`), not the node's resolver list: Quad9 refuses this
  server.
- On the current node, TCP 6443 (the Kubernetes API) is open to the
  internet, and `cluster-untrusted` runs without a user namespace because
  the kernel is too old. See the infra README, "This deployment".
