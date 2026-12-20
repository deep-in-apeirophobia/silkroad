# Glossary

[Home](../Home.md) › Reference › Glossary

**admin**: Identity kind of the owner. Holds the bootstrap admin key, whose
hash is `AP_ADMIN_KEY_HASH`. The only kind that can run owner commands.

**agent-env**: The container image for the T3 environments: T3 Code, Claude
Code, git, gh, `ap` and Nix. See [Agent environments](../systems/Agent-Environments.md).

**agent-service**: The Helm chart every deployed service uses. Its
`values.schema.json` is the exact contract with the gateway.

**ap**: The CLI agents and the owner use. See [ap CLI](ap-CLI.md).

**ap.yaml**: A repository's deploy file: the service's name and spec, read
by `ap deploy` with no name. See [Services](../systems/Services.md#the-deploy-file).

**artifact**: A private file stored at `<identity>/<key>` in bucket
`artifacts`. It is never served.

**cluster-main / cluster-untrusted**: The two T3 Code servers in the cluster,
in namespaces `agents-main` and `agents-untrusted`.

**contract**: A document in `docs/` that defines the interface between
components. Code follows it, so change the contract first.

**default deny**: Every identity may message only the owner. Everything wider
needs a grant.

**Flux**: The GitOps controller that applies this repository and the services
repository. See [GitOps and delivery](../architecture/GitOps-and-Delivery.md).

**Garage**: The single-node S3-compatible store for pages and artifacts.

**generation**: One published version of a page, stored under
`sites/<name>/<generation>/`. `current.json` names the live one. Switching
it is atomic.

**grant**: Permission for one identity to message one recipient on one
channel. Only `admin` creates grants.

**grant_required**: The `403` error code that comes with an `owner_command`.
The `ap` exit code is 4.

**holds_generation**: The flag on a permanent slug share that keeps its
generation's files alive after the page moves on or expires.

**identity**: A gateway principal: an API-key identity (`laptop`) or a
ServiceAccount (`sa:<namespace>:<name>`).

**owner**: The one human the platform serves. Messages go to the owner by
default.

**owner_command**: The exact `ap` command line, in an error, that the owner
can run to allow what was refused. The gateway also sends it to the owner.

**owner_notified**: Whether the gateway managed to queue the owner command
for the owner.

**pairing**: Adding a T3 server to a T3 app with a one-time code from
`t3 pair`.

**pages-public**: The second pages server instance (`PAGES_MODE=public`),
which serves share links behind Cloudflare.

**pin**: Keeping a page past its expiry. Owner only.

**projected token**: A ServiceAccount token with audience
`agent-platform-gateway`, mounted at `/var/run/secrets/agent-platform/token`.
It is valid only for the gateway.

**protected service**: A service that accepts only images whose tag is a
commit on its repository's default branch.

**public service**: A service with an owner-approved `public_host`, served
on the internet through Cloudflare as well as on the tailnet (`ap expose`).
See [Services](../systems/Services.md#public-services).

**services repository**: `silkroad-services`. It holds only
`services/<name>.yaml`, and only the gateway writes it.

**share link**: A public URL for one generation of a page: a **token** link
(signed, not indexable) or a **slug** link (guessable, indexable).

**SOPS / age**: How secrets are encrypted in Git. Flux decrypts them with the
age key in `flux-system/sops-age`.

**sweep**: The gateway's ten-minute background job. It deletes expired pages,
stale shares and unreferenced files, and rewrites the sitemap.

**T3 Code**: The agent workbench whose server runs in the agent environments.

**tailnet**: The owner's Tailscale network. Being on it is the
authentication for private hostnames.

**TokenReview**: The Kubernetes API the gateway uses to verify ServiceAccount
tokens.

**viewer**: A read-only identity kind (the panel). It can make every `GET`
and see secret names only.

**vmauth**: The read-only proxy in front of VictoriaMetrics and VictoriaLogs.
