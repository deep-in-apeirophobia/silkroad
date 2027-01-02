# Identity and permissions

[Home](../Home.md) › [Architecture](Overview.md) › Identity and permissions

Every gateway request carries `Authorization: Bearer <token>`. The gateway
turns the token into an **identity** (a name and a kind), then decides
what that identity may do. The full rules are in the
[gateway API contract](../gateway-api.md#authentication).

## Two kinds of credential

| Where the caller runs | Credential | Identity name | How it is checked |
|---|---|---|---|
| Outside the cluster (laptop, CI) | API key `ap_...` from `AP_API_KEY` or `~/.config/agent-platform/ap.env` | chosen at creation, for example `laptop` | SHA-256 hash lookup in SQLite |
| Inside the cluster | projected ServiceAccount token, audience `agent-platform-gateway` | `sa:<namespace>:<serviceaccount>` | Kubernetes TokenReview |
| The owner | bootstrap admin key | `admin` | hash in `AP_ADMIN_KEY_HASH` |

The same `ap` commands work in both places. Nothing secret is mounted into
agent pods: the projected token works only against the gateway, expires, and
rotates by itself.

```mermaid
sequenceDiagram
    autonumber
    participant ap as ap CLI
    participant gw as gateway
    participant db as SQLite
    participant k8s as Kubernetes API

    ap->>gw: request with Bearer token
    alt token starts with ap_
        gw->>db: look up sha256(token)
        db-->>gw: identity name and kind
    else anything else
        gw->>k8s: TokenReview, audience agent-platform-gateway
        k8s-->>gw: authenticated as system:serviceaccount:ns:sa
        Note over gw: identity sa:ns:sa, kind agent
    end
    alt no identity
        gw-->>ap: 401 unauthorized (exit 3)
    else TokenReview unreachable
        gw-->>ap: 503 unavailable, retry later
    else identity found
        gw->>gw: authorise the call (below)
    end
```

## Identity kinds

| Kind | Who | May |
|---|---|---|
| `agent` | agents with an API key, and every ServiceAccount (`sa:...`) | message the owner, use its own pages, artifacts and services, ask for things that need a grant |
| `ci` | CI pipelines | the same as `agent` today; reserved for the per-repository preview keys that are planned |
| `viewer` | the panel (`sa:agent-platform:panel`, via `AP_VIEWER_IDENTITIES`) | every `GET` and `HEAD`, seeing what `admin` sees, but secret names only; nothing else |
| `admin` | the owner | everything, including owner-only commands |

## Default deny, and the owner-command loop

Every identity may message the owner. Everything wider, and every action
that changes what an agent can reach, belongs to the owner. When an agent
asks for one of those, the gateway refuses with `403 grant_required` and an
`owner_command`: the exact `ap` command the owner can run to allow it. It
also sends that command to the owner, at most once an hour per identity and
command.

```mermaid
sequenceDiagram
    autonumber
    actor owner as Owner
    participant agent as Agent (ap)
    participant gw as gateway
    participant tg as Telegram or email

    agent->>gw: ap notify --to email:bob@example.com
    gw->>gw: no grant for (sa:agents-main:agent, email, bob)
    gw->>tg: "sa:agents-main:agent needs: ap grant add ..."
    tg->>owner: notice with the command
    gw-->>agent: 403 grant_required, owner_command, owner_notified true
    Note over agent: exit 4, do not retry, tell the user
    owner->>gw: ap grant add sa:agents-main:agent --channel email --to email:bob@example.com (admin key)
    agent->>gw: ap notify --to email:bob@example.com
    gw-->>agent: 202 sent
```

Things that work this way:

| Agent asks for | Refusal | Owner runs |
|---|---|---|
| a message to someone other than the owner | `grant_required` | `ap grant add <identity> --channel <c> --to <c>:<addr>` |
| a service that uses an unset secret | `grant_required` | `ap secret set <service> <KEY>` |
| a page kept past its expiry | `grant_required` | `ap page pin <name>` |
| a public share link | `grant_required` | `ap share <page>` |

## Ownership

Names are first come, first served, per identity:

- **Pages**: the first identity to publish a name owns it until it expires
  or is deleted. Others get `403 forbidden`.
- **Services**: the first identity to deploy a name owns it. Ownership
  survives a delete without `--purge`, so nobody else can inherit the old
  volume, database and secrets.
- **Artifacts**: stored under `<identity>/<key>`. Each identity sees only
  its own namespace.

`admin` may act on anything; `viewer` may read everything.

## Owner-only commands

No agent credential can run these. They need the admin key, which lives
on the owner's laptop. Only its hash is in the cluster.

```
ap identity create|list|revoke     ap grant add|list|remove
ap secret set|rm                    ap protect | ap unprotect
ap page pin|unpin                   ap service repo
ap expose | ap unexpose
ap share | share list | share revoke
ap service rm --purge
```

## Exit codes agents see

| Exit | Meaning | What to do |
|---|---|---|
| 0 | ok | |
| 1 | error, including `5xx` | `5xx` is worth retrying |
| 2 | usage | fix the command |
| 3 | authentication (`401`) | credentials are missing or wrong |
| 4 | permission (`403`): owner action required | do not retry; pass on `owner_command` if `owner_notified` is false |
| 5 | deployed service failed | read `ap logs`, fix, redeploy |
| 6 | timed out waiting for a deploy | not a failure; check `ap status` |

## Other identities in the system

| Identity | What it is |
|---|---|
| `sa:agents-main:agent` | `cluster-main`; the only identity that gets GitHub App tokens |
| `sa:agents-untrusted:agent` | `cluster-untrusted`; owner-only comms |
| `sa:services:<name>` | each deployed service; owner-only comms unless granted |
| `sa:agent-platform:panel` | the panel, a `viewer` |
| `sa:observability:crashloop-alerter` | sends crash-loop alerts to the owner |
| `gateway` | the gateway's own notices (owner commands) in the message list |
