#!/bin/sh
# Runs INSIDE agents-main/t3-0 (cronjob.yaml streams it to `sh -s` over
# kubectl exec), so both CLIs use the pod's own logins: CLAUDE_CODE_OAUTH_TOKEN
# from the environment, and Codex's ChatGPT login in /data/home/.codex. Codex
# rotates its refresh token, so a copy of auth.json in another pod would break
# one of the two.
#
# Sends one tiny prompt to each provider so its 5-hour usage window starts
# without waiting for real use. Each provider is pinged at most once every
# INTERVAL seconds: the CronJob fires hourly, and a stamp file on the volume
# records the last successful ping. A failed ping (usage limit, network) leaves
# the stamp alone, so the next hourly run tries again.
set -u

STATE=/data/home/.local/state/keepalive
INTERVAL=18000 # 5 hours
SLACK=600      # tolerate a run starting a few minutes early or late
PROMPT='respond with one word'
CODEX=/data/provider-cache/installed/bin/codex
WORK=/tmp/keepalive

log() { echo "keepalive: $*"; }

mkdir -p "$STATE" "$WORK" && cd "$WORK" || exit 1

# due NAME: true when NAME has no stamp or its stamp is old enough.
due() {
  [ -f "$STATE/$1" ] || return 0
  last=$(cat "$STATE/$1" 2>/dev/null) || return 0
  case $last in '' | *[!0-9]*) return 0 ;; esac
  [ $(($(date +%s) - last)) -ge $((INTERVAL - SLACK)) ]
}

failed=0

# ping NAME COMMAND...: run COMMAND if NAME is due, stamp it on success.
ping() {
  name=$1
  shift
  if ! due "$name"; then
    log "$name: skipped, last ping at $(date -u -d "@$(cat "$STATE/$name")" '+%H:%M UTC')"
    return 0
  fi
  if out=$(timeout 180 "$@" </dev/null 2>"$WORK/$name.err"); then
    date +%s >"$STATE/$name"
    log "$name: ok: $(printf '%s' "$out" | tail -n 1)"
  else
    rc=$?
    log "$name: FAILED (exit $rc)"
    tail -n 5 "$WORK/$name.err" | sed "s/^/keepalive: $name: /"
    failed=1
  fi
}

ping claude claude -p "$PROMPT" --model haiku \
  --no-session-persistence --strict-mcp-config
ping codex "$CODEX" exec --skip-git-repo-check --ephemeral -s read-only \
  -m gpt-6-luna "$PROMPT"

exit "$failed"
