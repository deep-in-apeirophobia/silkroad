#!/usr/bin/env bash
# Builds the PDS image and runs the whole sign-in against it: real PDS, real
# gateway and ap, fake Telegram and PLC directory, with the settings from
# infra/atproto/pds.yaml. The container has no network, so nothing here can
# reach a real service.
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
image=silkroad-pds:test
docker build -q -t "$image" "$root/pds"
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
export CGO_ENABLED=0 GOOS=linux
(cd "$root/gateway" && go build -o "$bin/gateway" ./cmd/gateway)
(cd "$root/cli" && go build -o "$bin/ap" ./cmd/ap)
chmod 755 "$bin"
docker run --rm --network none --user 1000:1000 --cap-drop ALL --tmpfs /pds:uid=1000,gid=1000 --tmpfs /tmp \
  -e IMAGE_CMD="$(docker image inspect -f '{{json .Config.Cmd}}' "$image")" \
  -v "$bin:/bin-test:ro" \
  -v "$root/pds/test/e2e.mjs:/app/e2e.mjs:ro" \
  -v "$root/infra/atproto/pds.yaml:/app/pds.yaml:ro" \
  "$image" node --test-reporter=spec e2e.mjs
