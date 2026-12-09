#!/bin/sh
# Crash-loop alert: one message to the owner through the gateway per incident
# (docs/panel-observability.md, "Alerts").
#
# Every INTERVAL seconds it asks VictoriaMetrics which containers in
# agent-platform and services crash-looped in the last WINDOW
# (kube-state-metrics): they restarted at least MIN_RESTARTS times, or were
# seen waiting in CrashLoopBackOff. Both are needed. Measured on k3s v1.36:
# during the back-off the kubelet reports the container as terminated
# (reason Error) almost all of the time and as waiting/CrashLoopBackOff only
# briefly, so a scrape rarely sees the waiting reason. A container that
# appears is a new incident: one POST /v1/messages. It stays open, with no
# further messages, while it keeps appearing; it closes when it no longer
# does. WINDOW is four times the kubelet's longest back-off (5 minutes), so
# a container at the longest back-off still restarts MIN_RESTARTS times
# inside it and does not open a new incident each time.
#
# Open incidents are kept in $STATE_DIR/open, an emptyDir, so a crash of this
# container does not repeat messages. If the pod itself is replaced (a config
# change or a node reboot), incidents still open at that moment are reported
# once more.
#
# Authentication: the projected ServiceAccount token (audience
# agent-platform-gateway), read on every request; the gateway sees
# sa:observability:crashloop-alerter, which may message the owner.
#
# Names in the query result are Kubernetes names (DNS labels and
# subdomains); anything else is skipped, so they are safe to put into JSON
# and into the message without escaping.
set -u

VM_URL="${VM_URL:-http://victoria-metrics.observability.svc.cluster.local:8428}"
GATEWAY_URL="${GATEWAY_URL:-http://gateway.agent-platform.svc.cluster.local:8080}"
TOKEN_FILE="${TOKEN_FILE:-/var/run/secrets/agent-platform/token}"
STATE_DIR="${STATE_DIR:-/state}"
INTERVAL="${INTERVAL:-60}"
WINDOW="${WINDOW:-20m}"
MIN_RESTARTS="${MIN_RESTARTS:-2}"
NAMESPACES="${NAMESPACES:-agent-platform|services}"
# At most this many messages per round; the rest wait for the next round.
MAX_SENDS="${MAX_SENDS:-5}"

OPEN="$STATE_DIR/open"
QUERY="max by (namespace, pod, container) (max_over_time(kube_pod_container_status_waiting_reason{reason=\"CrashLoopBackOff\", namespace=~\"$NAMESPACES\"}[$WINDOW]) or (increase(kube_pod_container_status_restarts_total{namespace=~\"$NAMESPACES\"}[$WINDOW]) >= $MIN_RESTARTS))"
NAME_RE='^[a-z0-9]([-a-z0-9.]*[a-z0-9])?/[a-z0-9]([-a-z0-9.]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?$'

log() { echo "crashloop-alerter: $*"; }

# query <MetricsQL> -> JSON response on stdout; non-zero on any failure.
query() {
  curl -fsS --max-time 20 --get --data-urlencode "query=$1" "$VM_URL/api/v1/query"
}

# One "<namespace>/<pod>/<container>" per line from a vector result.
incidents() {
  tr '{' '\n' | awk '
    function get(k,   re) {
      re = "\"" k "\":\"[^\"]*\""
      if (match($0, re)) return substr($0, RSTART + length(k) + 4, RLENGTH - length(k) - 5)
      return ""
    }
    /"pod":"/ { print get("namespace") "/" get("pod") "/" get("container") }' \
    | sort -u
}

# send <namespace/pod/container> <first seen, unix seconds>
# -> 0 when done with it (delivered, or refused for good), 1 to retry later.
send() {
  key=$1 since=$2
  ns=${key%%/*} rest=${key#*/}
  pod=${rest%%/*} container=${rest#*/}
  when=$(date -u -d "@$since" '+%Y-%m-%d %H:%M UTC')
  hint="kubectl -n $ns logs $pod -c $container --previous"
  if [ "$ns" = services ]; then
    # Pods of a service are named <service>-<replicaset hash>-<suffix>.
    svc=$(echo "$pod" | sed -n 's/^\(.*\)-[a-z0-9]*-[a-z0-9]*$/\1/p')
    [ -n "$svc" ] && hint="ap logs $svc --previous (or $hint)"
  fi
  printf '{"subject":"Crash loop: %s/%s","body":"Pod %s/%s, container %s, is crash-looping (restarting repeatedly since about %s). No more messages for it until it has been stable for %s.\\n\\nLast output: %s","idempotency_key":"crashloop/%s/%s"}' \
    "$ns" "$pod" "$ns" "$pod" "$container" "$when" "$WINDOW" "$hint" "$key" "$since" \
    > "$STATE_DIR/message.json"
  # The token goes in through stdin, not the command line.
  code=$(printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")" \
    | curl -sS -o "$STATE_DIR/response" -w '%{http_code}' --max-time 30 \
        -H @- -H 'Content-Type: application/json' \
        --data-binary "@$STATE_DIR/message.json" "$GATEWAY_URL/v1/messages")
  case "$code" in
    2??) log "sent: $key"; return 0 ;;
    4??) log "gateway refused $key with HTTP $code, not retrying: $(head -c 300 "$STATE_DIR/response")"; return 0 ;;
    *) log "gateway unavailable for $key (HTTP $code), will retry"; return 1 ;;
  esac
}

round() {
  # Without kube-state-metrics the incident query is empty; that must not
  # close open incidents (they would be reported again when it is back).
  if ! up=$(query 'up{job="kube-state-metrics"}'); then
    log "VictoriaMetrics query failed; skipping this round"; return
  fi
  if ! echo "$up" | grep -q '"value":\[[0-9.]*,"1"\]'; then
    log "kube-state-metrics is not up; skipping this round"; return
  fi
  if ! result=$(query "$QUERY"); then
    log "VictoriaMetrics query failed; skipping this round"; return
  fi

  now=$(date +%s)
  touch "$OPEN"
  : > "$STATE_DIR/next"
  echo "$result" | incidents | while read -r key; do
    if ! echo "$key" | grep -Eq "$NAME_RE"; then
      log "skipping unexpected label values: $key"; continue
    fi
    line=$(awk -v k="$key" '$1 == k { print; exit }' "$OPEN")
    if [ -n "$line" ]; then
      echo "$line" >> "$STATE_DIR/next"
    else
      log "new incident: $key"
      echo "$key $now 0" >> "$STATE_DIR/next"
    fi
  done
  cut -d' ' -f1 "$OPEN" | while read -r key; do
    awk -v k="$key" '$1 == k { found = 1 } END { exit !found }' "$STATE_DIR/next" \
      || log "incident over: $key"
  done

  sends=0
  : > "$STATE_DIR/next.sent"
  while read -r key since sent; do
    if [ "$sent" = 0 ] && [ "$sends" -lt "$MAX_SENDS" ]; then
      sends=$((sends + 1))
      send "$key" "$since" && sent=1
    fi
    echo "$key $since $sent" >> "$STATE_DIR/next.sent"
  done < "$STATE_DIR/next"
  mv "$STATE_DIR/next.sent" "$OPEN"
}

log "checking every ${INTERVAL}s for crash loops in namespaces $NAMESPACES"
while :; do
  round
  sleep "$INTERVAL"
done
