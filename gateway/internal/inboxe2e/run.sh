#!/usr/bin/env bash
# Runs the Telegram inbox end to end in a container without a network: the real
# gateway, pages server, `ap inbox run`, agent-env entrypoint and T3 Code, with
# fakes for Telegram, S3, the Kubernetes TokenReview and `claude`.
# See gateway/README.md, "End-to-end test of the inbox".
#
#   gateway/internal/inboxe2e/run.sh [go test flags, e.g. -test.failfast]
#
# AGENT_ENV_IMAGE: an agent-env image (any with the pinned T3 release; ap and
# the entrypoint are taken from this checkout). Default: agent-env:dev.
set -euo pipefail

image=${AGENT_ENV_IMAGE:-agent-env:dev}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)

if ! docker image inspect "$image" >/dev/null 2>&1; then
  echo "no image $image; build it first (needs a network):" >&2
  echo "  docker build -f agent-env/Dockerfile -t $image $root" >&2
  exit 2
fi
want=$(sed -n 's/^ARG T3_VERSION=//p' "$root/agent-env/Dockerfile")
have=$(docker run --rm --network none --entrypoint /opt/t3/t3 "$image" --version)
if [[ "$have" != "t3 v$want" ]]; then
  echo "$image has $have, but agent-env/Dockerfile pins $want" >&2
  exit 2
fi

bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
chmod 755 "$bin"
export CGO_ENABLED=0
(cd "$root/gateway" && go build -o "$bin/gateway" ./cmd/gateway && go test -c -o "$bin/e2e" ./internal/inboxe2e)
(cd "$root/cli" && go build -o "$bin/ap" ./cmd/ap)
(cd "$root/pages" && go build -o "$bin/pages" ./cmd/pages)

docker run --rm --init --network none --add-host api.telegram.org:127.0.0.1 \
  --tmpfs /var/run/secrets:uid=1000,gid=1000 \
  -v "$bin:/e2e:ro" \
  -v "$bin/ap:/usr/local/bin/ap:ro" \
  -v "$bin/e2e:/usr/local/bin/claude:ro" \
  -v "$root/agent-env/entrypoint.sh:/opt/agent-env/entrypoint.sh:ro" \
  -e INBOX_E2E=1 --entrypoint /e2e/e2e "$image" \
  -test.v -test.timeout 30m "$@"
