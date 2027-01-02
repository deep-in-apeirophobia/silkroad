---
name: github
description: Work on GitHub from this environment with `git` and `gh`. Use to push a branch, open, update or merge a pull request, comment on or review a pull request or issue, or read CI checks and logs, and when a push or `gh` call is refused (`ap github` exit 4, `github_unavailable`, "cannot tell which repository", a rejected workflow file).
---

# GitHub

`git` over HTTPS and `gh` sign themselves in. Each call gets a GitHub App
token from the gateway (`ap github token`) that covers **one repository** for
one hour. Run commands as usual. Leave `gh auth` and `GH_TOKEN` alone, and
never print, save or export a token.

Create, comment on, review and merge pull requests with `gh`. T3's own pull
request tools also work here, signed in as the same bot, but only for the
repositories of the owner in `AGENT_GITHUB_OWNER`. When a T3 pull request
tool fails to sign in (another owner's repository), do the same step with
`gh`, then link the pull request in T3 as its instructions say.

## Which repository a call is for

The token is for the repository the call names. `gh` takes it from, in order:
`--repo OWNER/REPO`, a `repos/OWNER/REPO/...` path in `gh api`, a
`https://github.com/OWNER/REPO/...` URL among the arguments, `GH_REPO`, the
`origin` remote. Inside a clone of the repository no flag is needed. Outside
one, pass `--repo OWNER/REPO`, or set `GH_REPO=OWNER/REPO` for commands
without that flag (`gh api graphql`). Writing to any other repository, a
fork included, is refused.

Clone with `https://github.com/OWNER/REPO.git`.

## Pull requests and comments

```sh
git push -u origin my-branch
gh pr create --base main --title "..." --body-file body.md
gh pr comment 12 --body "..."                         # conversation comment
gh pr review 12 --comment --body "..."                # see below for --approve
gh api repos/OWNER/REPO/pulls/12/comments \
  -f body="..." -f commit_id="$(git rev-parse HEAD)" -f path=src/x.go -F line=40 -f side=RIGHT
gh issue create --title "..." --body "..."; gh issue comment 7 --body "..."
gh pr checks 12; gh run view <run-id> --log-failed
gh pr merge 12 --squash
```

- Push branches to the repository itself, not to a fork.
- Pull requests, comments and reviews are posted by the App's bot account,
  not by the owner. Commits carry the git identity of this environment.
- Every agent here is that same bot, and GitHub refuses `--approve` and
  `--request-changes` on a pull request the bot opened. Review those with
  `--comment`.
- Expect the default branch to reject direct pushes. Open a pull request,
  and merge it only when asked to.
- Changes to `.github/workflows/` are pushed like any other file. If GitHub
  still answers "refusing to allow a GitHub App to create or update
  workflow", the gateway or the App lacks the Workflows permission: tell the
  owner.

## What the token cannot do

- Start or re-run a workflow (`gh workflow run`, `gh run rerun`). A push to
  the branch starts its workflows again.
- Change repository settings, secrets, branch rules or webhooks.

## When a call is refused

`gh` exits with the code of `ap github`. A refused `git push` or `git fetch`
exits 128 with `fatal: could not read Username ... terminal prompts
disabled`; the reason is the `ap:` line just above it. Match that line
below and leave the git credential settings as they are.

| Error | Meaning | Do |
|-------|---------|----|
| `ap github` exit 4 `forbidden`, message "is the services repository" | agents never get tokens for it; only the gateway writes to it | stop; use `ap deploy` instead. Do not ask for it to be added |
| `ap github` exit 4 `forbidden`, any other message | the repository is not covered by the gateway's list, or this environment gets no tokens (only cluster-main does) | stop; ask the owner to add `OWNER/REPO` to `AP_GITHUB_APP_REPOSITORIES` and install the App on it |
| exit 1 `github_unavailable` | no App on the gateway, or GitHub refused the App (not installed there, suspended, missing permission) | stop and tell the owner; retrying does not help |
| exit 1 `unavailable` (503) | GitHub unreachable or rate limiting | retry in a few minutes |
| "cannot tell which repository" | the call names no repository and there is no `origin` | add `--repo OWNER/REPO` or set `GH_REPO` |
| HTTP 403 "Resource not accessible by integration" | the call needs a permission the App lacks (see above) | report what you tried to the owner |
