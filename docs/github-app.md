# GitHub App for agents

Agents in `cluster-main` clone, push and open pull requests with tokens from
a GitHub App the owner controls. The gateway holds the App's private key and
hands out a token for one repository at a time, or for every repository of
an owner for T3 Code's own GitHub features. No agent pod holds a long-lived
GitHub credential.

```
git / gh ──> ap github ... ──> gateway ──> api.github.com
              ServiceAccount     App key     installation token:
              token                          1 repository, 1 hour
```

- Only the identity `sa:agents-main:agent` gets tokens. `cluster-untrusted`,
  API keys and the admin key are refused.
- Only repositories covered by `AP_GITHUB_APP_REPOSITORIES` are served: by
  name, or every repository of an owner with `owner/*`. The services
  repository is always refused.
- A token covers one repository with write access to contents, pull
  requests, issues and workflow files, and read access to checks and Actions
  (GitHub adds `metadata: read`). GitHub expires it after one hour.
- An owner token has the same permissions on every repository of an owner
  that an `owner/*` entry covers, minus the services repository. Only
  `gh auth token` and `gh auth status` ask for one (T3 Code, below).
- The gateway logs who got a token for which repository and when it expires,
  never the token. Neither the gateway nor `ap` stores tokens.

## Create the App

On GitHub: Settings > Developer settings > GitHub Apps > New GitHub App (or
the same page of an organization).

1. Name and homepage URL: anything. Webhook: clear "Active". No callback URL,
   no user authorization.
2. Repository permissions, and nothing else:
   - Contents: Read and write
   - Pull requests: Read and write
   - Issues: Read and write
   - Workflows: Read and write
   - Checks: Read-only
   - Actions: Read-only
   - Metadata: Read-only (GitHub selects it)
3. "Where can this GitHub App be installed?": "Any account" if you need
   repositories of more than one owner, otherwise "Only on this account".
4. After creating it, note the **App ID** (a number, not the Client ID) and
   generate a **private key**. GitHub downloads a `.pem` file.

All of them are required. If one is missing, GitHub refuses every
token request. If you change permissions later, each installation has to
accept the change.

## Install it

Install the App once per owner (user or organization). Choose "Only select
repositories" when you list repositories by name, or "All repositories" for
an `owner/*` entry, so that repositories created later are covered too. The
installation ID is the number at the end of the
installation's settings URL:

- user: `https://github.com/settings/installations/<id>`
- organization: `https://github.com/organizations/<org>/settings/installations/<id>`

## Protect the default branches first

`contents: write` lets an agent push to any branch, and together with
`pull_requests: write` lets it merge. GitHub has no token permission for
"feature branches only", so add a ruleset to each listed repository:

- Target the default branch, and release branches or tags if they matter.
- Require a pull request with at least one approval, and block force pushes
  and deletions.
- Require review from Code Owners, with a `CODEOWNERS` file that covers every
  path. Without it an agent can push a commit to somebody else's pull
  request, approve it as the App and merge. Nobody can approve their own
  pull request, so this needs a second person.
- With no required approval, agents cannot push to the branch directly but
  can merge their own pull requests.
- Do not put the App on the bypass list.

This matters most for repositories whose default branch deploys something:
this platform's own repository, and any repository behind a service you have
marked with `ap protect`.

Never list the services repository (`AP_SERVICES_REPO`). Only the gateway
writes to it, and the gateway refuses to start if it is on the list. The
check compares names: after renaming that repository, update
`AP_SERVICES_REPO` as well.

## Configure the gateway

| Variable | Value |
|---|---|
| `AP_GITHUB_APP_ID` | the App ID |
| `AP_GITHUB_APP_PRIVATE_KEY` | content of the `.pem` file, with its line breaks (secret) |
| `AP_GITHUB_APP_REPOSITORIES` | JSON object: `owner/repo` or `owner/*` to installation ID |

```json
{"alice/*": 11111111, "acme/api": 22222222}
```

Repository names are matched without regard to case. `owner/*` covers every
repository of that owner, including ones created later; a repository listed
by name uses its own entry. `*` stands only for the whole repository name:
there are no other patterns. After renaming or transferring a repository
listed by name, update the list.

`AP_SERVICES_REPO` is refused even when an `owner/*` entry covers it. With an
`owner/*` entry and no `AP_SERVICES_REPO`, the gateway does not start: Flux
follows the services repository either way, and the gateway could not tell
which one to refuse.

| Settings | Result |
|---|---|
| no App ID and no key | off: token requests answer `github_unavailable`; the rest of the gateway is unaffected |
| only one of App ID and key | the gateway does not start |
| App ID and key, no repositories | the gateway starts and refuses every repository |
| unreadable key or repository list | the gateway does not start; the error never quotes the key |

They are in Secret `gateway-github`
(`infra/apps/gateway/gateway-github.example.yaml`). Set them only on the
gateway, and delete the downloaded `.pem` once
it is in the encrypted Secret. Configuration is read at startup, so restart
the gateway after a change.

## Git and gh in the agent environment

`AGENT_GITHUB_APP=1` (set for `cluster-main` in
`infra/agents/cluster-main/environment.yaml`) turns both on:

- **git**: the image's entrypoint makes `ap github credential` the only
  credential helper for `https://github.com`, with `useHttpPath` so that Git
  sends the repository name the token is scoped to. Only
  `https://github.com/...` remotes use the App. `git@github.com:` remotes use
  the SSH key in Secret `agent-github-ssh` instead, which none of the limits
  on this page apply to.
- **gh**: `/usr/local/bin/gh` is a wrapper (`agent-env/gh.sh`) that gets a
  token for the repository of each call and runs the real `gh` with it. It
  takes the repository from `--repo`, a `repos/OWNER/REPO` path or github.com
  URL among the arguments, `GH_REPO`, or the `origin` remote, in that order,
  and stops with an error if there is none. For commands without `--repo`,
  such as `gh auth status`, set `GH_REPO=OWNER/REPO`.
- **T3's own GitHub features** (pull request views, push and open a pull
  request, reviews) get their credential from `gh auth token --hostname
  github.com`, run from T3's working directory, which is not a clone. T3
  keeps that one token for every repository on github.com and asks again
  every five minutes. With `AGENT_GITHUB_OWNER=OWNER` (set for `cluster-main`
  in `infra/agents/cluster-main/environment.yaml`) the wrapper answers
  `gh auth token` and `gh auth status` with an owner token, so T3 works for
  every repository of that owner the gateway covers. Repositories of other
  owners show no pull requests in T3, even ones listed by name; agents' own
  `git` and `gh` calls still work for them. T3 shows the App's bot as the
  signed-in account.
- **The `github` skill** (`skill/github/`) tells agents this: use `gh` for
  pull requests, comments and reviews, and what each refusal means. The
  entrypoint installs it only with `AGENT_GITHUB_APP=1`.

Outside the image, `GH_TOKEN="$(ap github token OWNER/REPO)" gh ...` does the
same for one call. Do not export a token for a whole session.
`ap github token --owner OWNER` prints an owner token.

### What gh can and cannot do

Pull requests (create, edit, review, merge), issues, `gh pr checks` and
reading workflow runs and logs are covered. So is pushing changes to
`.github/workflows/`: a workflow on a pushed branch runs before anybody
reviews it and can read the repository's Actions secrets, so keep sensitive
ones in an environment restricted to the default branch. These are not
covered:

- Starting a workflow with `workflow_dispatch` or re-running one (Actions is
  read-only). Workflows triggered by a push, a pull request or
  `repository_dispatch` do run.
- Commit statuses set by older CI integrations.
- Repository settings, and any repository other than the one the token was
  made for (forks included).

To add one, grant it to the App, accept it on each installation, and add it
to `appPermissions` in `gateway/internal/github/app.go`, in that order.

## API

`POST /v1/github/token` with `{"repository": "owner/repo"}` answers `200`:

```json
{"repository": "owner/repo", "token": "ghs_...", "expires_at": "2026-12-01T13:00:00Z"}
```

With `{"owner": "owner"}` instead, the token covers every repository the
installation of the `owner/*` entry reaches, except the services repository:

```json
{"owner": "owner", "repositories": ["owner/a", "owner/b"], "token": "ghs_...", "expires_at": "2026-12-01T13:00:00Z"}
```

GitHub can only leave a repository out of a token by listing the others, so
the gateway first lists the installation's repositories with a
metadata-only token it keeps to itself and revokes afterwards. An owner
with only repositories listed by name gets `403`. GitHub puts at most 500
repositories in one token; past that the answer is `github_unavailable`.

Authentication and error shape are those of `docs/gateway-api.md`.

| Answer | `ap` exit code | Meaning |
|---|---|---|
| `403 forbidden` | 4 | wrong identity, the repository is not listed, or the owner has no `owner/*` entry |
| `400 github_unavailable` | 1 | no App configured, or GitHub refused: wrong key, not installed there, suspended, missing permission, or an installation ID of another owner. Retrying does not help |
| `400 invalid_request` | 1 | not an `owner/repo` name |
| `503 unavailable` | 1 | GitHub is unreachable or rate limiting. Retry later |

The gateway log line `github token` has GitHub's reason for a refusal. The
metric is `ap_gateway_github_tokens_total{result}`, with results `ok`,
`invalid`, `forbidden`, `unavailable` and `error`.

## Check it

From the `cluster-main` pod:

```sh
ap github token alice/website >/dev/null && echo ok
git ls-remote https://github.com/alice/website.git
```

From the `cluster-untrusted` pod the first command must end with exit code 4.
For T3 Code, from `/data/repos` in the `cluster-main` pod:

```sh
gh auth status        # Logged in to github.com account <app>[bot] (GH_TOKEN)
```

T3 logs `GitHubNotSignedInError` in `/data/t3/userdata/logs/server.trace.ndjson`
while it has no token.

## Rotate or revoke

- **Rotate the key**: generate a second key on the App's page, update the
  Secret, restart the gateway, then delete the old key on GitHub.
- **Remove a repository**: delete it from `AP_GITHUB_APP_REPOSITORIES` and
  restart, and deselect it in the installation. A repository covered by
  `owner/*` can only be removed by deselecting it: switch the installation to
  "Only select repositories", or replace `owner/*` with a list of names. Tokens already issued expire
  within the hour; deselecting it also cuts those off.
- **Stop everything**: suspend the installation, or delete the App's keys.
  Deleting keys stops new tokens; suspending also blocks the existing ones.

## What this does not protect against

Any process running as the agent in `cluster-main` can ask for a token for
every covered repository and use it for up to an hour. The scoping limits what
one leaked token opens, not what a compromised agent can reach. With `owner/*`
that is every repository of the owner, private ones and ones created later
included; list repositories by name to keep it smaller.

An `owner/*` entry also lets the agent ask for an owner token, and T3 holds
one in memory. A leaked owner token opens every repository of the owner
except the services repository, not one. Without `AGENT_GITHUB_OWNER` T3 asks
for none, but the agent still can: remove the `owner/*` entry to rule owner
tokens out.
