#!/bin/sh
# Recreates cluster-untrusted: pod t3-0 and its volume data-t3-0.
#
# StatefulSet agents-untrusted/t3 has persistentVolumeClaimRetentionPolicy
# whenScaled: Delete, so scaling it to 0 makes the controller delete the PVC
# once the pod is gone; scaling to 1 then creates a new pod on a new, empty
# volume. Runs with the untrusted-recycler ServiceAccount, which may only
# scale that one StatefulSet and look at that one pod and PVC (rbac.yaml).
#
# Whatever happens after the scale-down, the script scales back to 1 before it
# exits, so a failure leaves the environment running (possibly on its old
# volume) and the Job marked failed.
set -eu

NS=agents-untrusted
STS=t3
POD=t3-0
PVC=data-t3-0
TIMEOUT_SECONDS=600
API=https://kubernetes.default.svc
SA=/var/run/secrets/kubernetes.io/serviceaccount

log() { echo "recycle: $*"; }

# api METHOD PATH [curl args...] -> prints the HTTP status code.
api() {
  method=$1 path=$2
  shift 2
  curl -sS -o /dev/null -w '%{http_code}' --max-time 30 \
    --cacert "$SA/ca.crt" \
    -H "Authorization: Bearer $(cat "$SA/token")" \
    -X "$method" "$@" "$API$path"
}

scale() {
  code=$(api PATCH "/apis/apps/v1/namespaces/$NS/statefulsets/$STS/scale" \
    -H 'Content-Type: application/merge-patch+json' \
    --data "{\"spec\":{\"replicas\":$1}}")
  if [ "$code" != 200 ]; then
    log "scale $STS to $1: HTTP $code"
    return 1
  fi
  log "scaled $STS to $1"
}

# wait_gone PATH NAME: poll until GET PATH returns 404.
wait_gone() {
  deadline=$(($(date +%s) + TIMEOUT_SECONDS))
  while :; do
    code=$(api GET "$1")
    case $code in
      404) log "$2 is gone"; return 0 ;;
      200) ;;
      *) log "get $2: HTTP $code"; return 1 ;;
    esac
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "timed out after ${TIMEOUT_SECONDS}s waiting for $2 to go away"
      return 1
    fi
    sleep 5
  done
}

scaled_down=0
finish() {
  rc=$?
  if [ "$scaled_down" = 1 ]; then
    scale 1 || rc=1
  fi
  if [ "$rc" = 0 ]; then log "done: $NS recreated"; else log "FAILED (exit $rc)"; fi
  exit "$rc"
}
trap finish EXIT

scaled_down=1
scale 0
wait_gone "/api/v1/namespaces/$NS/pods/$POD" "pod $POD"
wait_gone "/api/v1/namespaces/$NS/persistentvolumeclaims/$PVC" "pvc $PVC"
