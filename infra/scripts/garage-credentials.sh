#!/usr/bin/env bash
# Prints a plaintext Secret garage-credentials with fresh random values, for
# piping straight into sops (never redirect it to a file):
#
#   cd infra/apps/garage
#   ../../scripts/garage-credentials.sh \
#     | sops encrypt --filename-override garage-credentials.enc.yaml \
#         --input-type yaml --output-type yaml /dev/stdin \
#     > garage-credentials.enc.yaml
#
# Formats match what Garage and garage-init.sh accept: access key ids are
# "GK" + 24 hex chars, secret keys and the RPC secret are 64 hex chars.
# Needs openssl.

set -euo pipefail

hex() { openssl rand -hex "$1"; }

cat <<YAML
apiVersion: v1
kind: Secret
metadata:
  name: garage-credentials
  namespace: agent-platform
type: Opaque
stringData:
  rpc-secret: "$(hex 32)"
  admin-token: "$(openssl rand -base64 32)"
  gateway-access-key-id: "GK$(hex 12)"
  gateway-secret-key: "$(hex 32)"
  pages-access-key-id: "GK$(hex 12)"
  pages-secret-key: "$(hex 32)"
YAML
