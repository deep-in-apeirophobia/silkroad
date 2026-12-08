#!/bin/sh
# Idempotent Garage setup, run by the garage-init Job (garage-init-job.yaml)
# through the admin API v2 (Garage v2.x). Safe to run any number of times.
#
# 1. Assigns this single node a role in the cluster layout, if it has none.
# 2. Creates the buckets `pages` and `artifacts`, if missing.
# 3. Imports the two access keys from Secret garage-credentials and deletes
#    keys they replace (rotation).
# 4. Sets permissions to exactly what docs/pages-api.md says:
#      gateway key: read + write on pages and artifacts
#      pages key:   read on pages, nothing else
#
# The image (curlimages/curl) has curl and busybox but no jq, so responses
# are matched with grep. Values from the Secret are validated first, so they
# are safe to put in JSON and in grep patterns.

set -eu

ADMIN_URL="${GARAGE_ADMIN_URL:-http://garage.agent-platform.svc.cluster.local:3903}"
ZONE="${GARAGE_ZONE:-dc1}"
CAPACITY="${GARAGE_CAPACITY_BYTES:?}"
AUTH="Authorization: Bearer ${GARAGE_ADMIN_TOKEN:?}"

die() { echo "garage-init: $*" >&2; exit 1; }
log() { echo "garage-init: $*"; }

check_key_id() { printf '%s' "$1" | grep -Eq '^GK[0-9a-f]{24}$' || die "$2 must match GK + 24 hex chars"; }
check_secret() { printf '%s' "$1" | grep -Eq '^[0-9a-f]{64}$' || die "$2 must be 64 hex chars"; }

check_key_id "${GATEWAY_ACCESS_KEY_ID:?}" gateway-access-key-id
check_secret "${GATEWAY_SECRET_KEY:?}" gateway-secret-key
check_key_id "${PAGES_ACCESS_KEY_ID:?}" pages-access-key-id
check_secret "${PAGES_SECRET_KEY:?}" pages-secret-key
printf '%s' "$CAPACITY" | grep -Eq '^[0-9]+$' || die "GARAGE_CAPACITY_BYTES must be an integer"

# call METHOD ENDPOINT [JSON]: sets $status and $body (whitespace removed).
call() {
  if [ $# -ge 3 ]; then
    resp=$(curl -sS -w '\n%{http_code}' -X "$1" -H "$AUTH" \
      -H 'Content-Type: application/json' --data "$3" "$ADMIN_URL/v2/$2")
  else
    resp=$(curl -sS -w '\n%{http_code}' -X "$1" -H "$AUTH" "$ADMIN_URL/v2/$2")
  fi
  status=$(printf '%s\n' "$resp" | tail -n 1)
  body=$(printf '%s\n' "$resp" | sed '$d' | tr -d ' \t\n')
}

# must METHOD ENDPOINT [JSON]: like call, but any non-2xx is fatal.
must() {
  call "$@"
  case "$status" in
    2??) ;;
    *) die "$1 $2: HTTP $status: $(printf '%s' "$body" | head -c 300)" ;;
  esac
}

# First 64-hex-char "id" in $body (node ids and bucket ids have this form).
first_id() { printf '%s' "$body" | grep -o '"id":"[0-9a-f]\{64\}"' | head -n 1 | cut -d '"' -f 4; }

log "waiting for the admin API at $ADMIN_URL"
tries=0
until curl -sSf -o /dev/null -H "$AUTH" "$ADMIN_URL/v2/GetClusterStatus"; do
  tries=$((tries + 1))
  [ "$tries" -lt 60 ] || die "admin API not reachable after 5 minutes"
  sleep 5
done

# 1. Layout.
must GET GetClusterLayout
if printf '%s' "$body" | grep -q '"roles":\[\]'; then
  must GET GetClusterStatus
  node=$(first_id)
  [ -n "$node" ] || die "no node id in GetClusterStatus"
  version=$(printf '%s' "$body" | grep -o '"layoutVersion":[0-9]*' | cut -d : -f 2)
  log "assigning node $(printf '%.16s' "$node")... zone $ZONE, capacity $CAPACITY bytes"
  must POST UpdateClusterLayout \
    "{\"roles\":[{\"id\":\"$node\",\"zone\":\"$ZONE\",\"capacity\":$CAPACITY,\"tags\":[]}]}"
  must POST ApplyClusterLayout "{\"version\":$((version + 1))}"
  log "layout version $((version + 1)) applied"
else
  log "layout already has a role, leaving it"
fi

# 2. Buckets. Prints the bucket id.
ensure_bucket() {
  call GET "GetBucketInfo?globalAlias=$1"
  case "$status" in
    2??) ;;
    404)
      echo "garage-init: creating bucket $1" >&2
      must POST CreateBucket "{\"globalAlias\":\"$1\"}"
      ;;
    *) die "GetBucketInfo $1: HTTP $status" ;;
  esac
  id=$(first_id)
  [ -n "$id" ] || die "no id for bucket $1"
  printf '%s' "$id"
}
pages_bucket=$(ensure_bucket pages)
artifacts_bucket=$(ensure_bucket artifacts)

# 3. Keys: ensure_key ID SECRET NAME.
# Garage never accepts a key id twice, not even after the key is deleted, so a
# rotation needs a new id as well as a new secret (scripts/garage-credentials.sh
# prints a fresh set). The key it replaces is deleted below.
ensure_key() {
  call GET "GetKeyInfo?id=$1&showSecretKey=true"
  case "$status" in
    2??)
      printf '%s' "$body" | grep -q "\"secretAccessKey\":\"$2\"" \
        || die "key $3 ($1) exists with a different secret. To rotate, generate a new access key id too."
      log "key $3 ($1) present"
      ;;
    404)
      log "importing key $3 ($1)"
      call POST ImportKey "{\"accessKeyId\":\"$1\",\"secretAccessKey\":\"$2\",\"name\":\"$3\"}"
      case "$status" in
        2??) ;;
        409) die "key id $1 was used before and deleted; Garage cannot reuse it. Generate a new access key id." ;;
        *) die "POST ImportKey: HTTP $status: $(printf '%s' "$body" | head -c 300)" ;;
      esac
      ;;
    *) die "GetKeyInfo $1: HTTP $status" ;;
  esac
}
ensure_key "$GATEWAY_ACCESS_KEY_ID" "$GATEWAY_SECRET_KEY" gateway
ensure_key "$PAGES_ACCESS_KEY_ID" "$PAGES_SECRET_KEY" pages

# Delete keys named gateway or pages that are no longer the current ones
# (left over from a rotation).
must GET ListKeys
printf '%s' "$body" | grep -o '"id":"[^"]*","name":"[^"]*"' | while IFS= read -r entry; do
  id=$(printf '%s' "$entry" | cut -d '"' -f 4)
  name=$(printf '%s' "$entry" | cut -d '"' -f 8)
  case "$name:$id" in
    "gateway:$GATEWAY_ACCESS_KEY_ID" | "pages:$PAGES_ACCESS_KEY_ID") ;;
    gateway:* | pages:*)
      log "deleting superseded key $name ($id)"
      must POST "DeleteKey?id=$id"
      ;;
  esac
done

# 4. Permissions: perms ALLOW|DENY BUCKET_ID KEY_ID READ WRITE OWNER.
perms() {
  must POST "${1}BucketKey" \
    "{\"bucketId\":\"$2\",\"accessKeyId\":\"$3\",\"permissions\":{\"read\":$4,\"write\":$5,\"owner\":$6}}"
}
perms Allow "$pages_bucket" "$GATEWAY_ACCESS_KEY_ID" true true false
perms Allow "$artifacts_bucket" "$GATEWAY_ACCESS_KEY_ID" true true false
perms Deny "$pages_bucket" "$GATEWAY_ACCESS_KEY_ID" false false true
perms Deny "$artifacts_bucket" "$GATEWAY_ACCESS_KEY_ID" false false true
perms Allow "$pages_bucket" "$PAGES_ACCESS_KEY_ID" true false false
perms Deny "$pages_bucket" "$PAGES_ACCESS_KEY_ID" false true true
perms Deny "$artifacts_bucket" "$PAGES_ACCESS_KEY_ID" true true true

log "done: buckets pages, artifacts; keys gateway (rw both), pages (read pages)"
