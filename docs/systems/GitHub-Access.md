# GitHub access

[Home](../Home.md) › Systems › GitHub access

Agents in `cluster-main` clone, push and open pull requests, but **no agent
pod holds a long-lived GitHub credential**. The gateway holds a GitHub App's
private key and mints a token for **one repository, for one hour**, each
time `git` or `gh` needs one.

Contract and setup: [github-app](../github-app.md).

## Token flow

```mermaid
sequenceDiagram
    autonumber
    participant git as git push / gh pr create
    participant ap as ap github credential<br/>(or the gh wrapper)
    participant gw as gateway
    participant gh as api.github.com

    git->>ap: credential request for https://github.com/owner/repo
    ap->>gw: POST /v1/github/token {repository: owner/repo}<br/>Bearer: projected ServiceAccount token
    gw->>gw: identity must be sa:agents-main:agent
    gw->>gw: owner/repo must be in AP_GITHUB_APP_REPOSITORIES
    gw->>gh: JWT signed with the App key, then<br/>installation token for this one repo
    gh-->>gw: ghs_... valid 1 hour
    gw-->>ap: {token, expires_at}  (logged without the token)
    ap-->>git: username + token
    git->>gh: push over HTTPS
```

Nothing stores the token. The gateway logs who got a token, for which
repository, and when it expires.

## How git and gh are wired

```mermaid
flowchart LR
    subgraph pod["cluster-main pod (AGENT_GITHUB_APP=1)"]
        git["git"] -- "https://github.com/...<br/>useHttpPath" --> helper["credential helper:<br/>ap github credential"]
        ghw["/usr/local/bin/gh<br/>wrapper gh.sh"] -- "repo from --repo, a URL,<br/>GH_REPO or origin" --> tok["ap github token owner/repo"]
        ghw --> realgh["real gh, GH_TOKEN for one call"]
        git -- "git@github.com:..." --> ssh["SSH key agent-github-ssh<br/>(optional, owner's account)"]
    end
    helper --> gw["gateway"]
    tok --> gw
```

- Only `https://github.com/...` remotes use the App. `git@github.com:`
  remotes use the optional SSH key, which acts as the owner's account, so none
  of the limits below apply to it.
- `gh` commands with no repository context (such as `gh auth status`) need
  `GH_REPO=owner/repo`.
- T3's own GitHub features (its PR views) are not signed in on
  `cluster-main`. T3 keeps one credential for all of GitHub.

## What a token can do

| Permission | Level |
|---|---|
| Contents, pull requests, issues | read and write |
| Checks, Actions | read |
| Metadata | read (GitHub adds it) |
| Workflows (`.github/workflows/` changes) | **not granted**, on purpose: workflows can read a repository's secrets |

So agents can push branches, open, review and merge pull requests, and read
CI. They cannot change workflow files, start `workflow_dispatch` runs, or
reach any repository other than the one the token was made for.

## Who gets tokens

| Caller | Result |
|---|---|
| `sa:agents-main:agent`, listed repository | token |
| `sa:agents-main:agent`, unlisted repository (or the wiki) | `403 forbidden`, exit 4 |
| `cluster-untrusted`, services, API keys, the admin key | `403 forbidden` |
| no App configured, or GitHub refused | `400 github_unavailable` |

The services repository (`AP_SERVICES_REPO`) must never be listed. The
gateway refuses to start if it is.

## Guard rails on GitHub's side

`contents: write` plus `pull_requests: write` would let an agent merge its
own work. Each listed repository therefore needs a ruleset on its default
branch:

- require a pull request with at least one approval;
- require review from Code Owners, with a `CODEOWNERS` file covering every
  path;
- block force pushes and deletions;
- never put the App on the bypass list.

## The limit of this design

Any process running as the agent in `cluster-main` can ask for a token for
every listed repository and use it for up to an hour. Scoping limits what one
leaked token opens, not what a compromised agent can reach. List only the
repositories agents actually work on.
