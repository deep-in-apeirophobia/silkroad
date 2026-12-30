#!/bin/sh
# Runs INSIDE agents-main/t3-0 (cronjob.yaml streams it to `sh -s` over
# kubectl exec), so both CLIs use the pod's own logins: CLAUDE_CODE_OAUTH_TOKEN
# from the environment, and Codex's ChatGPT login in /data/home/.codex. Codex
# rotates its refresh token, so a copy of auth.json in another pod would break
# one of the two.
#
# Sends one tiny prompt to each provider as soon as its 5-hour usage window has
# ended, so the next window starts without waiting for real use. A file per
# provider on the volume holds the time (epoch seconds) before which there is
# nothing to do: the reset time the provider itself reported.
#
#   claude: every reply carries the reset time. If real use already opened the
#           window, the ping lands in it and reports that window's reset.
#   codex:  the app-server reports it without a prompt, so an open window is
#           found before pinging.
#
# A ping that fails without a reset time (network, login) is retried on the
# next run.
set -u

STATE=/data/home/.local/state/keepalive
WINDOW=18000 # 5 hours
PROMPT='respond with one word'
CODEX=/data/provider-cache/installed/bin/codex
WORK=/tmp/keepalive

log() { echo "keepalive: $*"; }
at() { date -u -d "@$1" '+%Y-%m-%d %H:%M:%S UTC'; }

mkdir -p "$STATE" "$WORK" && cd "$WORK" || exit 1

failed=0

# is_epoch VALUE: true for a plain whole number.
is_epoch() { case $1 in '' | *[!0-9]*) return 1 ;; esac }

# due NAME: true when NAME has no recorded reset time or it has passed.
due() {
  until=$(cat "$STATE/$1" 2>/dev/null)
  is_epoch "$until" && [ "$(date +%s)" -lt "$until" ] || return 0
  log "$1: skipped, window open until $(at "$until")"
  return 1
}

# hold NAME RESET: do nothing for NAME until RESET. Never longer than one
# window, so a wrong value or a weekly limit lifted early costs 5 hours at most.
hold() {
  max=$(($(date +%s) + WINDOW))
  until=$2
  [ "$until" -le "$max" ] || until=$max
  echo "$until" >"$STATE/$1"
}

# record NAME RESET: hold after a successful ping, whatever was reported.
record() {
  if is_epoch "$2"; then
    hold "$1" "$2"
    log "$1: window resets at $(at "$2")"
  else
    hold "$1" $(($(date +%s) + WINDOW))
    log "$1: no reset time reported, assuming 5 hours from now"
  fi
}

# The reset time in a Claude stream-json reply. When the request was rejected,
# that of the limit that rejected it (5-hour or weekly).
claude_reset() {
  jq -rn 'last(inputs | select(.type == "rate_limit_event") | .rate_limit_info
    | if .status == "rejected" then .resetsAt
      else .unifiedWindows.five_hour.resetsAt
        // (select(.rateLimitType == "five_hour") | .resetsAt)
      end) // empty | floor' "$WORK/claude.out" 2>/dev/null
}

claude_keepalive() {
  due claude || return 0
  timeout 180 claude -p "$PROMPT" --model haiku \
    --no-session-persistence --strict-mcp-config \
    --output-format stream-json --verbose \
    </dev/null >"$WORK/claude.out" 2>"$WORK/claude.err"
  rc=$?
  reset=$(claude_reset)
  reply=$(jq -rn 'last(inputs | select(.type == "result") | .result) // empty' \
    "$WORK/claude.out" 2>/dev/null | tail -n 1)
  if [ "$rc" -eq 0 ]; then
    log "claude: ok: $reply"
    record claude "$reset"
    return 0
  fi
  log "claude: FAILED (exit $rc): $reply"
  tail -n 5 "$WORK/claude.err" | sed 's/^/keepalive: claude: /'
  if is_epoch "$reset"; then
    hold claude "$reset"
    log "claude: next try after $(at "$until")"
  fi
  failed=1
}

# codex_limits: Codex's rate limits as JSON. Uses no quota. The app-server
# quits when stdin closes, hence the sleep.
codex_limits() {
  {
    echo '{"id":1,"method":"initialize","params":{"clientInfo":{"name":"keepalive","version":"1"}}}'
    echo '{"method":"initialized"}'
    echo '{"id":2,"method":"account/rateLimits/read"}'
    sleep 15
  } | timeout 30 "$CODEX" app-server 2>/dev/null |
    jq -c 'select(.id == 2) | .result.rateLimits // empty' 2>/dev/null
}

# codex_reset: reads codex_limits on stdin, prints the 5-hour window's reset.
codex_reset() {
  jq -r '[.primary, .secondary][]
    | select(.windowDurationMins? == 300) | .resetsAt // empty | floor' 2>/dev/null
}

# codex_blocked: reads codex_limits on stdin, prints when a used-up longer
# (weekly) limit resets, if there is one.
codex_blocked() {
  jq -r '[.primary, .secondary][]
    | select(.windowDurationMins? != 300 and .usedPercent? >= 100)
    | .resetsAt // empty | floor' 2>/dev/null
}

codex_keepalive() {
  due codex || return 0
  limits=$(codex_limits)
  now=$(date +%s)

  blocked=$(printf '%s' "$limits" | codex_blocked)
  if is_epoch "$blocked" && [ "$blocked" -gt "$now" ]; then
    hold codex "$blocked"
    log "codex: skipped, weekly limit used up until $(at "$blocked")"
    return 0
  fi

  # A reset a full window away is no proof of an open window: with none open,
  # "now + 5 hours" may be reported. Ping then; at worst it is one extra prompt.
  reset=$(printf '%s' "$limits" | codex_reset)
  if is_epoch "$reset" && [ "$reset" -gt "$now" ] &&
    [ "$reset" -lt $((now + WINDOW - 60)) ]; then
    hold codex "$reset"
    log "codex: skipped, window already open until $(at "$reset")"
    return 0
  fi

  if timeout 180 "$CODEX" exec --skip-git-repo-check --ephemeral -s read-only \
    -m gpt-6-luna "$PROMPT" </dev/null >"$WORK/codex.out" 2>"$WORK/codex.err"; then
    log "codex: ok: $(tail -n 1 "$WORK/codex.out")"
    record codex "$(codex_limits | codex_reset)"
  else
    rc=$?
    log "codex: FAILED (exit $rc)"
    tail -n 5 "$WORK/codex.err" | sed 's/^/keepalive: codex: /'
    failed=1
  fi
}

claude_keepalive
codex_keepalive

exit "$failed"
