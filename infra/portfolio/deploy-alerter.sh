#!/bin/sh
# Failed-deploy alert for the portfolio: one message to the owner through the
# gateway when Flux cannot fetch or roll out the site.
#
# Every INTERVAL seconds it reads the Ready condition of the OCIRepository
# (did the chart arrive?) and the HelmRelease (did the rollout work?). Ready is
# Unknown while a rollout runs and False when it failed, also after a
# successful rollback. When an object has not been Ready for HOLD seconds and
# is False, that is a failure: one POST /v1/messages. HOLD skips a registry or
# API hiccup that the next reconciliation fixes.
#
# The idempotency key is the object, the attempted version and the UTC date.
# So a restart of this pod never repeats a message, a failure of the next
# version sends a new one, and a failure nobody fixed is reported once a day.
#
# Authentication: two projected ServiceAccount tokens, read on every request.
# One for the Kubernetes API (rbac.yaml: get these two objects), one with
# audience agent-platform-gateway; the gateway sees sa:portfolio:deploy-alerter,
# which may message the owner.
set -u

API="${API:-https://kubernetes.default.svc}"
API_DIR="${API_DIR:-/var/run/secrets/kubernetes.io/serviceaccount}"
GATEWAY_URL="${GATEWAY_URL:-http://gateway.agent-platform.svc.cluster.local:8080}"
TOKEN_FILE="${TOKEN_FILE:-/var/run/secrets/agent-platform/token}"
STATE_DIR="${STATE_DIR:-/state}"
INTERVAL="${INTERVAL:-60}"
HOLD="${HOLD:-300}"
NS=portfolio

log() { echo "deploy-alerter: $*"; }

# get <API path> -> the object as compact JSON on stdout. curl alone would get
# it indented.
get() {
  printf 'Authorization: Bearer %s\n' "$(cat "$API_DIR/token")" \
    | curl -fsS --max-time 20 --cacert "$API_DIR/ca.crt" -H @- "$API$1?pretty=false"
}

# The Ready condition of the object on stdin, as "<status> <message>". The
# message stays JSON-escaped, so it can go into another JSON string as it is.
# The API server sorts the keys of custom resources.
ready() {
  grep -oE '\{"lastTransitionTime":"[^"]*","message":"([^"\\]|\\.)*",("observedGeneration":[0-9]+,)?"reason":"[^"]*","status":"[^"]*","type":"Ready"\}' \
    | head -n 1 \
    | sed -E 's/^\{"lastTransitionTime":"[^"]*","message":"(([^"\\]|\\.)*)",.*"status":"([^"]*)","type":"Ready"\}$/\3 \1/'
}

# send <key> <subject> <JSON-escaped body>
# -> 0 when done with it (delivered, or refused for good), 1 to retry later.
send() {
  printf '{"subject":"%s","body":"%s","idempotency_key":"%s"}' "$2" "$3" "$1" \
    > "$STATE_DIR/message.json"
  code=$(printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")" \
    | curl -sS -o "$STATE_DIR/response" -w '%{http_code}' --max-time 30 \
        -H @- -H 'Content-Type: application/json' \
        --data-binary "@$STATE_DIR/message.json" "$GATEWAY_URL/v1/messages")
  case "$code" in
    2??) log "sent: $1"; return 0 ;;
    # A changed Flux message under a key already used is a 409: sent before.
    4??) log "gateway refused $1 with HTTP $code, not retrying: $(head -c 300 "$STATE_DIR/response")"; return 0 ;;
    *) log "gateway unavailable for $1 (HTTP $code), will retry"; return 1 ;;
  esac
}

# check <name> <API path> <subject> <JSON-escaped explanation>
check() {
  name=$1 file="$STATE_DIR/${1%%/*}"
  since_file="$file.since" sent_file="$file.sent"
  if ! object=$(get "$2"); then log "cannot read $name; skipping it this round"; return; fi
  condition=$(printf '%s' "$object" | ready)
  status=${condition%% *} message=${condition#* }
  now=$(date +%s)

  if [ "$status" = True ]; then
    [ -f "$since_file" ] && log "$name is ready again"
    rm -f "$since_file"
    return
  fi
  [ -f "$since_file" ] || { log "$name is not ready (${status:-no status})"; echo "$now" > "$since_file"; }
  [ "$status" = False ] || return
  [ $((now - $(cat "$since_file"))) -ge "$HOLD" ] || return

  version=$(printf '%s' "$object" | grep -oE '"lastAttemptedRevision":"[0-9A-Za-z.+-]+"' | head -n 1 | cut -d'"' -f4)
  key="deploy/$NS/$name/${version:-none}/$(date -u +%F)"
  [ "$(cat "$sent_file" 2>/dev/null)" = "$key" ] && return
  # Cutting a long message could split an escape sequence, so leave it out.
  [ "${#message}" -le 4000 ] || message="(too long, see the command below)"
  send "$key" "$3" "$4\\n\\nVersion: ${version:-unknown}\\nFlux: $message\\n\\nDetails: kubectl -n $NS describe $name" \
    && echo "$key" > "$sent_file"
}

log "checking every ${INTERVAL}s"
while :; do
  check ocirepository/portfolio \
    "/apis/source.toolkit.fluxcd.io/v1/namespaces/$NS/ocirepositories/portfolio" \
    "atrin.dev: cannot fetch new versions" \
    "Flux cannot fetch the portfolio chart from GHCR. The site keeps running, but new deploys do not arrive."
  check helmrelease/atrin-portfolio \
    "/apis/helm.toolkit.fluxcd.io/v2/namespaces/$NS/helmreleases/atrin-portfolio" \
    "atrin.dev: deploy failed" \
    "The latest portfolio deploy did not become healthy. Flux goes back to the previous version when there is one."
  sleep "$INTERVAL"
done
