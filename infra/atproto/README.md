# AT Protocol on france-01

The `atproto` namespace runs one [Bluesky PDS](https://github.com/bluesky-social/pds)
and one [Tangled knot](https://tangled.org/docs/self-hosting/knot/). Each has
a local-path claim and a Recreate deployment. The knot is independent of
the PDS. It uses the existing DID of `atrin.dev` as administrator. Creating
a PDS account doesn't grant access to the knot.

## Create an account

From the repository root with Python 3 and the `atrin-ctx` kubectl context:

```sh
python3 infra/atproto/create_user.py alice alice@example.org
```

Type the new user's password at the hidden prompt. For automation, pipe a
single line containing the password on stdin. The command prints just the
handle and DID as JSON and returns a nonzero exit code on failure. You can
also import the Python function:

```python
from infra.atproto.create_user import create_user

account = create_user("alice", "alice@example.org", password)
```

The example registers a real public identity, `alice.pds.atrin.dev`.
Sign in with hosting provider `https://pds.atrin.dev`. Use a unique email
address. Outbound email for verification and password recovery needs an
SMTP provider and is not configured.

For a trusted backend, inject `PDS_ADMIN_PASSWORD` through your secret
manager. Otherwise the helper uses kubectl to read it from `pds-env`.
Keep it out of clients and logs. It grants full PDS admin access.
The helper calls `com.atproto.server.createInviteCode` with one use, then
`com.atproto.server.createAccount`. It attempts to revoke the invite on
failure. After a timeout, check whether the handle resolves before retrying.

## Use the knot

In Tangled, sign in as `atrin.dev` and add `knot.atrin.dev` under Settings →
Knots. Add your public SSH key to Tangled. To use the standard SSH clone
URLs, add this to your SSH configuration:

```
Host knot.atrin.dev
    Port 2222
```

Alternatively use `ssh://git@knot.atrin.dev:2222/<repo-path>`. Admission is
closed. New repositories use SHA-1 for GitHub compatibility. There is no
local CI runner or Tangled frontend.

Private repositories are readable by their owner and collaborators only.
Tangled's mirror, which a knot lets in by default, is not
(`KNOT_SYNC_INDEXERS`), so they do not appear on `tangled.org`: use Git. A
repository made while that was unset keeps the mirror on its own list.

## Operations

- The Flux entry point is `infra/clusters/main/atproto.yaml`. The two
  application Secrets are encrypted with SOPS. Don't apply encrypted YAML
  directly. Restart the corresponding deployment after changing its
  ConfigMap or Secret.
- DNS-only A records for `pds.atrin.dev`, `*.pds.atrin.dev`, and
  `knot.atrin.dev` point to the node. Traefik terminates HTTPS. The
  namespaced cert-manager issuer uses Cloudflare DNS-01.
- Two credentials are managed outside Git in namespace `atproto`.
  `cloudflare-dns` key `api-token` needs DNS Edit and Zone Read on
  `atrin.dev` for renewals. `atcr-pull` is a dockerconfigjson Secret for
  `atcr.io` with a dedicated app password for image pulls.
- Back up both claims off-node with the writers stopped or use consistent
  snapshots. Keep the SOPS age key and encrypted application Secrets
  separately. Restoring the knot requires its sealed keys and matching
  master key. Preserve the PDS databases, actor keys, blobs and PLC rotation
  key together. No automatic off-node backup is included.
- Check `/xrpc/_health` on both hosts and
  `https://pds.atrin.dev/xrpc/com.atproto.server.describeServer`.
  A registered handle serves its DID at `https://<handle>/.well-known/atproto-did`.
