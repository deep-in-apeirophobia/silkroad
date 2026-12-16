#!/bin/bash
# `gh` in the agent environments. With AGENT_GITHUB_APP=1 (cluster-main) each
# call runs with a fresh GitHub App token for the one repository it is about
# (docs/github-app.md). Otherwise, or with a token already set, it is plain gh.
set -euo pipefail
real=/opt/gh/gh

if [[ ${AGENT_GITHUB_APP:-} != 1 || -n ${GH_TOKEN:-}${GITHUB_TOKEN:-} ]]; then
  exec "$real" "$@"
fi
case ${1:-} in
  '' | help | version | completion | config | alias | --help | -h | --version) exec "$real" "$@" ;;
esac

# Accepts owner/repo, github.com/owner/repo, and https or SSH URLs.
to_repo() {
  local r=$1
  r=${r#ssh://}; r=${r#https://}; r=${r#*@}
  r=${r#github.com[:/]}
  if [[ $r =~ ^([A-Za-z0-9-]+/[A-Za-z0-9._-]+)(/.*)?$ ]]; then
    printf '%s' "${BASH_REMATCH[1]%.git}"
  fi
}

repo=
args=("$@")
for ((i = 0; i < $#; i++)); do
  case ${args[i]} in
    --help | -h) exec "$real" "$@" ;;
    -R | --repo) repo=$(to_repo "${args[i + 1]:-}"); break ;;
    --repo=*) repo=$(to_repo "${args[i]#--repo=}"); break ;;
    -R?*) repo=$(to_repo "${args[i]#-R}"); break ;;
  esac
done
if [[ -z $repo ]]; then
  # gh repo view owner/repo, gh pr view https://..., gh api repos/owner/repo/...
  case "$1 ${2:-}" in
    "repo "*) [[ ${3:-} != */* ]] || repo=$(to_repo "$3") ;;
    "api repos/"* | "api /repos/"*) path=${2#/}; repo=$(to_repo "${path#repos/}") ;;
    *) [[ ${3:-} != https://github.com/* ]] || repo=$(to_repo "$3") ;;
  esac
fi
[[ -n $repo || -z ${GH_REPO:-} ]] || repo=$(to_repo "$GH_REPO")
if [[ -z $repo ]] && url=$(git remote get-url origin 2>/dev/null); then
  [[ $url != *github.com[:/]* ]] || repo=$(to_repo "$url")
fi
if [[ -z $repo ]]; then
  echo "gh: cannot tell which repository this is about; add --repo OWNER/REPO (tokens cover one repository)" >&2
  exit 1
fi

# Stop on failure: gh with an empty token gives a misleading login error.
token=$(ap github token "$repo") || exit
GH_TOKEN=$token exec "$real" "$@"
