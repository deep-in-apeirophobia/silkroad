#!/bin/bash
# `gh` in the agent environments. With AGENT_GITHUB_APP=1 (cluster-main) each
# call runs with a fresh GitHub App token for the one repository it is about,
# and `gh auth token|status` with one for AGENT_GITHUB_OWNER's repositories
# (docs/github-app.md). Otherwise, or with a token already set, it is plain gh.
set -euo pipefail
real=/opt/gh/gh

if [[ ${AGENT_GITHUB_APP:-} != 1 || -n ${GH_TOKEN:-}${GITHUB_TOKEN:-} ]]; then
  exec "$real" "$@"
fi
case ${1:-} in
  '' | help | version | completion | config | alias | --help | -h | --version) exec "$real" "$@" ;;
esac

# `gh auth token` and `gh auth status` are about github.com, not one
# repository. T3 Code runs them from its working directory, which is no clone,
# and uses the answer for every repository it shows. With AGENT_GITHUB_OWNER
# they get a token for all of that owner's repositories the gateway covers.
if [[ ${1:-} == auth && ${2:-} =~ ^(token|status)$ && -n ${AGENT_GITHUB_OWNER:-} ]]; then
  token=$(ap github token --owner "$AGENT_GITHUB_OWNER") || exit
  GH_TOKEN=$token exec "$real" "$@"
fi

# Accepts owner/repo, github.com/owner/repo, and https or SSH URLs, each with
# an optional path after the repository. Prints nothing for anything else.
to_repo() {
  local r=$1
  if [[ $r =~ ^((ssh|https)://)?([^@/]+@)?github\.com[:/](.*)$ ]]; then
    r=${BASH_REMATCH[4]}
  fi
  if [[ $r =~ ^([A-Za-z0-9-]+/[A-Za-z0-9._-]+)([/?#].*)?$ ]]; then
    printf '%s' "${BASH_REMATCH[1]%.git}"
  fi
}

# --repo wins. Otherwise the first argument that names a repository:
# repos/owner/repo/... for gh api, owner/repo for gh repo, a github.com URL
# for the rest.
flag=
named=
args=("$@")
for ((i = 1; i < $#; i++)); do
  arg=${args[i]}
  case $arg in
    --help | -h) exec "$real" "$@" ;;
    -R | --repo) flag=$(to_repo "${args[i + 1]:-}"); break ;;
    --repo=*) flag=$(to_repo "${arg#--repo=}"); break ;;
    -R?*) flag=$(to_repo "${arg#-R}"); break ;;
    # Values that are free text or a branch, not the repository of this call.
    -b | --body | --branch | -t | --title | --subject | -n | --notes | --description | \
      -S | --search | -q | --jq | -T | --template)
      ((++i)); continue ;;
    -f | -F | --field | --raw-field | -H | --header | -X | --method | --input)
      [[ $1 != api ]] || ((++i)); continue ;;
    -s | --source)
      [[ $1 != repo ]] || ((++i)); continue ;;
  esac
  [[ -z $named ]] || continue
  case $1 in
    api) [[ ! $arg =~ ^/?repos/ ]] || named=$(to_repo "${arg#*repos/}") ;;
    repo) ((i < 2)) || named=$(to_repo "$arg") ;;
    *) [[ ! $arg =~ ^https://github\.com/[^[:space:]]+$ ]] || named=$(to_repo "$arg") ;;
  esac
done
repo=${flag:-$named}
[[ -n $repo || -z ${GH_REPO:-} ]] || repo=$(to_repo "$GH_REPO")
if [[ -z $repo ]] && url=$(git remote get-url origin 2>/dev/null); then
  [[ $url != *github.com[:/]* ]] || repo=$(to_repo "$url")
fi
if [[ -z $repo ]]; then
  echo "gh: cannot tell which repository this is about; set GH_REPO=OWNER/REPO (tokens cover one repository)" >&2
  exit 1
fi

# Stop on failure: gh with an empty token gives a misleading login error.
token=$(ap github token "$repo") || exit
GH_TOKEN=$token exec "$real" "$@"
