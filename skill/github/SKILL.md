---
name: github
description: Work on GitHub from this environment with `git` and `gh`. Use to push a branch, open, update or merge a pull request, comment on or review a pull request or issue, or read CI checks and logs, and when a push or `gh` call is refused (`ap github` exit 4, `github_unavailable`, "cannot tell which repository", a rejected workflow file).
---

# GitHub

`git` over HTTPS and `gh` sign themselves in. Each call gets a GitHub App
token from the gateway (`ap github token`) that covers **one repository** for
one hour. Run commands as usual. Leave `gh auth` and `GH_TOKEN` alone, and
never print, save or export a token.

Use `gh` for all pull request and issue work. T3's own pull request tools
and views have no GitHub sign-in here, so they fail. When the T3 instructions
say to use them, use the `gh` command below instead.

## Which repository a call is for

The token is for the repository the call names. `gh` takes it from, in order:
`--repo OWNER/REPO`, a `repos/OWNER/REPO/...` path in `gh api`, a
`https://github.com/OWNER/REPO/...` URL among the arguments, `GH_REPO`, the
`origin` remote. Inside a clone of the repository no flag is needed. Outside
one, pass `--repo OWNER/REPO`, or set `GH_REPO=OWNER/REPO` for commands
without that flag (`gh auth status`). Writing to any other repository, a
fork included, is refused.

Clone with `https://github.com/OWNER/REPO.git`.

## Pull requests and comments

```sh
git push -u origin my-branch
gh pr create --base main --title "..." --body-file body.md
gh pr comment 12 --body "..."                         # conversation comment
gh pr review 12 --comment --body "..."                # or --approve, --request-changes
gh api repos/OWNER/REPO/pulls/12/comments \
  -f body="..." -f commit_id="$(git rev-parse HEAD)" -f path=src/x.go -F line=40 -f side=RIGHT
gh issue create --title "..." --body "..."; gh issue comment 7 --body "..."
gh pr checks 12; gh run view <run-id> --log-failed
gh pr merge 12 --squash
```

- Push branches to the repository itself, not to a fork.
- Pull requests, comments and reviews are posted by the App's bot account,
  not by the owner. Commits carry the git identity of this environment.
- Expect the default branch to reject direct pushes. Open a pull request,
  and merge it only when asked to.

## What the token cannot do

- Push a change to `.github/workflows/`: GitHub rejects the push ("refusing
  to allow a GitHub App to create or update workflow"). Push the other
  changes without it and give the owner the workflow change to apply.
- Start or re-run a workflow (`gh workflow run`, `gh run rerun`). A push to
  the branch starts its workflows again.
- Change repository settings, secrets, branch rules or webhooks.

## When a call is refused

| Error | Meaning | Do |
|-------|---------|----|
| `ap github` exit 4 `forbidden` | the repository is not on the gateway's list, or this environment gets no tokens (only cluster-main does) | stop; ask the owner to add `OWNER/REPO` to `AP_GITHUB_APP_REPOSITORIES` and install the App on it |
| exit 1 `github_unavailable` | no App on the gateway, or GitHub refused the App (not installed there, suspended, missing permission) | stop and tell the owner; retrying does not help |
| exit 1 `unavailable` (503) | GitHub unreachable or rate limiting | retry in a few minutes |
| "cannot tell which repository" | the call names no repository and there is no `origin` | add `--repo OWNER/REPO` or set `GH_REPO` |
| HTTP 403 "Resource not accessible by integration" | the call needs a permission the App lacks (see above) | report what you tried to the owner |
