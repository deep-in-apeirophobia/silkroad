#!/usr/bin/env bash
# Offline validation of everything under infra/. No cluster needed.
#
# Needs kubectl (for `kubectl kustomize`) or kustomize, plus kubeconform, helm,
# yq (either the Go or the Python flavour) and the ShellCheck linter. With Nix:
#   nix shell nixpkgs#kubectl nixpkgs#kubeconform nixpkgs#kubernetes-helm \
#     nixpkgs#shellcheck nixpkgs#yq-go -c infra/scripts/validate.sh
#
# kubeconform downloads JSON schemas on first use (Kubernetes from
# github.com/yannh/kubernetes-json-schema, CRDs from
# github.com/datreeio/CRDs-catalog), so the first run needs network access.

set -euo pipefail

INFRA="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
K8S_VERSION="${K8S_VERSION:-1.36.0}"
TAILSCALE_CHART_VERSION="$(sed -n 's/^ *version: "\(.*\)"$/\1/p' \
  "$INFRA/infrastructure/controllers/tailscale-operator/helmrelease.yaml")"

fail=0
step() { printf '\n--- %s\n' "$*"; }

render() {
  if command -v kustomize >/dev/null; then kustomize build "$1"; else kubectl kustomize "$1"; fi
}

kconform() {
  kubeconform -strict -summary \
    -kubernetes-version "$K8S_VERSION" \
    -schema-location default \
    -schema-location 'https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json' \
    "$@"
}

step "shellcheck"
shellcheck "$INFRA"/bootstrap/*.sh "$INFRA"/scripts/*.sh || fail=1

step "kustomize build + kubeconform for every kustomization"
while IFS= read -r k; do
  dir="$(dirname "$k")"
  echo "# ${dir#"$INFRA"/}"
  # Secrets are skipped here: SOPS-encrypted ones carry a top-level `sops:`
  # field that -strict rejects. Their shape is checked via the *.example.yaml
  # templates below and their encryption by the last step.
  render "$dir" | kconform -skip Secret - || fail=1
done < <(find "$INFRA" -name kustomization.yaml -not -path '*/flux-system/*' | sort)

step "kubeconform for Flux entry points, templates and examples"
kconform \
  "$INFRA"/clusters/main/*.yaml \
  "$INFRA"/examples/*.yaml \
  "$INFRA"/infrastructure/controllers/tailscale-operator/operator-oauth.example.yaml \
  "$INFRA"/apps/gateway/gateway-env.example.yaml || fail=1

step "kubelet config file sanity"
# Not an API-server object, so kubeconform has no schema for it.
grep -q '^kind: KubeletConfiguration$' "$INFRA/bootstrap/kubelet-config.yaml" || fail=1

step "helm template tailscale-operator ${TAILSCALE_CHART_VERSION} with the HelmRelease values"
values="$(mktemp)"
trap 'rm -f "$values"' EXIT
# Extract spec.values from the HelmRelease. Go yq prints YAML, Python yq prints
# JSON; helm accepts either.
yq '.spec.values' "$INFRA/infrastructure/controllers/tailscale-operator/helmrelease.yaml" > "$values"
helm template tailscale-operator tailscale-operator \
  --repo https://pkgs.tailscale.com/helmcharts --version "$TAILSCALE_CHART_VERSION" \
  --namespace tailscale -f "$values" \
  | kconform -skip CustomResourceDefinition - || fail=1
# (kubeconform has no schema for CustomResourceDefinition itself; the chart's
# CRDs are skipped, everything else in the chart is validated.)

step "no plaintext Secrets committed"
# Every Secret in a rendered path must come from a SOPS-encrypted *.enc.yaml.
while IFS= read -r f; do
  if ! grep -q '^sops:' "$f" || ! grep -q 'ENC\[' "$f"; then
    echo "NOT ENCRYPTED: $f"; fail=1
  fi
done < <(find "$INFRA" -name '*.enc.yaml')
while IFS= read -r f; do
  case "$f" in
    *.enc.yaml|*.example.yaml) ;;
    *) echo "plaintext Secret manifest outside *.enc.yaml / *.example.yaml: $f"; fail=1 ;;
  esac
done < <(grep -rl --include='*.yaml' '^kind: Secret$' "$INFRA" || true)

echo
if [[ "$fail" -ne 0 ]]; then echo "VALIDATION FAILED"; exit 1; fi
echo "ALL CHECKS PASSED"
