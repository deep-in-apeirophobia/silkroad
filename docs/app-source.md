# Source of people's apps in Git

The agent that answers in Telegram builds apps for people (`docs/inbox.md`).
This keeps the source of each app in a private Git repository on the knot, and
lets its person open it with Git.

Status: built, **switched off**. It must stay off until the knot's and the PDS's
volumes and keys have a backup outside the server; see "Switching it on".

## How it works

1. After each change, the agent saves the app's source as the artifact
   `inbox/<person>/<app>.tgz`. It did that before, and nothing changes for it.
2. Once a minute, the gateway looks for new versions. It makes a private
   repository `<app>-<user label>` for an app that is published, and commits each
   new version to `main`.
3. `/git <Bluesky handle>` in the bot gives an account access to all
   repositories of the person who sends it. `/git` lists the addresses, `/git off`
   ends the access.

All repositories belong to one account on `pds.atrin.dev`, the *platform
account*. The gateway has an app password for it. For each call, the PDS signs a
token that works for that one method on the knot or on one repository. No agent
gets any of this, and the agents' network still does not reach the knot.

| Situation | What happens |
|---|---|
| The person pushed to `main` | The agent's versions go to the branch `telegram`. The gateway never overwrites a commit. Once `main` is at the agent's last commit, it uses `main` again |
| The app is removed with `/apps` | The repository stays, and new versions are still saved |
| The owner removes the person | Their access ends within a few minutes, and allowing them again does not bring it back: they send `/git` again. The repository stays |
| The knot does not answer when access changes | It may or may not have done it. The gateway keeps the account on record, adds it again while it is wanted, and removes it when it is not |
| The archive has `.git`, `node_modules`, `.venv`, `__pycache__` or links | Those are left out |
| More than 16 MiB or 2000 files | That version is refused and logged; the artifact is still there |
| The knot or PDS is down | The gateway tries again, at least once an hour |
| The repository's name is taken | The next one is `<app>-<user label>-2`, then `-3`, then no more: each new repository is public for good on `plc.directory`. The gateway logs `LEFTOVER repository`; delete it on the knot if nobody needs it |
| The knot no longer has the agent's last commit | The next version goes to `telegram`, on top of `main` |

The agent does not see what a person pushes. It goes on from its own copy.

## Private

- The knot refuses clones without a token, and lets in the platform account and
  the accounts added with `/git`. Knot admins manage the server but are not
  added to repositories.
- By default a knot lets Tangled's mirror read every new private repository.
  `KNOT_SYNC_INDEXERS: "[]"` in `infra/atproto/knot.yaml` turns that off. The
  list is copied into a repository when it is made, so it had to be set before
  the first one.
- **Before each push, the gateway tries to clone the repository without
  signing in, and reads its list of outside services.** If either shows that
  someone else could read it, it pushes nothing, logs `app source: exposed` and
  counts it in `ap_gateway_app_sources_total{result="exposed"}`. `/git` tells
  the person. It tries again every hour.
- One exception: a service that the person's own account let in, as Tangled
  allows. That account can already read and copy everything, so saving goes on,
  and `/git` says that the service can read it. `/git off` ends both.
- Each repository has a DID on `plc.directory`. That is public and permanent:
  anyone can see that a repository was made on this knot, and when, but not its
  name, owner or contents. This is why only published apps get one.
- The owner can read everything, as with the conversations.

What this does not protect: all agents in `cluster-untrusted` run as the same
user, so a misled agent could save a wrong version of another person's app. It
would appear as one more commit, and the earlier ones stay.

## Settings

Secret `gateway-app-source` (`infra/apps/gateway/gateway-app-source.example.yaml`).
Without it the feature is off and the bot does not know `/git`. With only some of
the settings, the gateway does not start.

| Variable | Value here |
|---|---|
| `AP_APP_SOURCE_KNOT_URL` | `http://knot.atproto.svc.cluster.local:5555` |
| `AP_APP_SOURCE_PDS_URL` | `http://pds.atproto.svc.cluster.local:3000` |
| `AP_APP_SOURCE_ACCOUNT` | the platform account's handle |
| `AP_APP_SOURCE_PASSWORD` | its app password |
| `AP_APP_SOURCE_SSH_URL` | `ssh://git@knot.atrin.dev:2222` |

Metric: `ap_gateway_app_sources_total{result}`.

## Switching it on

All of this is the owner's to do, from a computer with `kubectl` and `sops`.

1. **Backup first.** Both volumes in namespace `atproto`, the gateway's database,
   the two encrypted Secrets and the SOPS key, somewhere outside the server.
   Restore it once as a test. See `infra/atproto/README.md`, "Operations".
2. Make the platform account. It is a permanent public identity, so make one only:

   ```sh
   python3 infra/atproto/create_user.py apps <an email address of yours>
   ```

   Keep the password. Then get an app password; this asks for the password and
   prints the new one once:

   ```sh
   read -rs PW; P=https://pds.atrin.dev/xrpc/com.atproto.server
   J=$(jq -n --arg p "$PW" '{identifier:"apps.pds.atrin.dev",password:$p}' | curl -s $P.createSession --json @- | jq -r .accessJwt)
   curl -s $P.createAppPassword -H "Authorization: Bearer $J" --json '{"name":"gateway"}' | jq -r .password; unset PW J
   ```

3. Admission to the knot is closed. Sign in to Tangled as `atrin.dev`, and add
   `apps.pds.atrin.dev` as a member under Settings → Knots → `knot.atrin.dev`.
4. Let the gateway reach both: add `gateway-access.yaml` to `resources` in
   `infra/atproto/kustomization.yaml`.
5. Encrypt the settings and uncomment the file in
   `infra/apps/gateway/kustomization.yaml`:

   ```sh
   cd infra/apps/gateway
   cp gateway-app-source.example.yaml gateway-app-source.enc.yaml
   # fill in the password, then:
   sops encrypt -i gateway-app-source.enc.yaml
   ```

6. Merge. The gateway reads its settings only when it starts, so restart it once
   Flux has applied the Secret:
   `kubectl -n agent-platform rollout restart deploy/gateway`.
7. Check with an app of your own:
   - `kubectl -n agent-platform logs deploy/gateway | grep 'app source'` says
     `made a repository`, with its name and DID, and no `exposed`.
   - Without signing in, this must fail with 401:
     `curl -s -o /dev/null -w '%{http_code}\n' 'https://knot.atrin.dev/<DID>/info/refs?service=git-upload-pack'`
   - Send `/git <your handle>` to the bot, wait a few minutes, send `/git`, and
     clone the address it gives.

To switch it off, comment the file out again, merge, and restart the gateway the
same way; until then it stays on. The repositories stay, and so does the access
people have to them: nothing removes it while the feature is off.

Someone without a Bluesky account can get one on the PDS: `ap pds user create`
(`docs/pds-login.md`). They sign in to Tangled with a code from Telegram.

## After a restore

With either one, the agent's last commit and `main` may no longer match. New
versions then go to `telegram` until `main` is moved there.

- **The gateway's database, from an older backup.** It does not know the accounts
  added since, so `/git off` does not remove them. Compare each repository's
  collaborators on the knot with `app_sources.collaborator` in the database, and
  remove the others on the knot. An app whose repository is newer than the backup
  gets another one, `-2`; the log names the old one.
- **The knot's volume, from an older backup.** Accounts removed since have access
  again: remove them on the knot. An app whose repository is newer than the
  backup fails with an `error` in the log; delete its row in `app_sources`, and it
  gets a new repository.

## Tests

`gateway/internal/knot` pushes to real Git over HTTP, behind a fake PDS and a
stand-in for the knot's API. The API was written from the source of the deployed
version, v1.21.0. **It has not run against a real knot yet**; step 7 is the first
time.
