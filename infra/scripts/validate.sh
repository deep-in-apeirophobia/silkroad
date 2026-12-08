#!/usr/bin/env bash
# Offline validation of everything under infra/. No cluster needed.
#
# Needs kubectl (for `kubectl kustomize`) or kustomize, plus kubeconform, helm,
# yq (either the Go or the Python flavour) and the ShellCheck linter. With Nix:
#   nix shell nixpkgs#kubectl nixpkgs#kubeconform nixpkgs#kubernetes-helm \
#     nixpkgs#shellcheck nixpkgs#yq-go -c infra/scripts/validate.sh
#
# If actionlint is on the PATH, the GitHub workflows in ../.github are linted
# too (add nixpkgs#actionlint); otherwise that step is skipped with a note.
#
# kubeconform downloads JSON schemas on first use (Kubernetes from
# github.com/yannh/kubernetes-json-schema, CRDs from
# github.com/datreeio/CRDs-catalog), so the first run needs network access.

set -euo pipefail

INFRA="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REPO="$(cd "$INFRA/.." && pwd)"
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
# Includes scripts shipped in ConfigMaps (apps/garage/garage-init.sh).
mapfile -t scripts < <(find "$INFRA" -name '*.sh' | sort)
shellcheck "${scripts[@]}" || fail=1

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
mapfile -t templates < <(find "$INFRA" -name '*.example.yaml' | sort)
kconform \
  "$INFRA"/clusters/main/*.yaml \
  "$INFRA"/examples/*.yaml \
  "${templates[@]}" || fail=1

step "every Secret the apps reference has a template with those keys"
# Secrets are owner-created (*.enc.yaml) and absent from the build, so a typo
# in a secretKeyRef would only show up as a pod stuck in
# CreateContainerConfigError. Check every reference against the *.example.yaml
# templates instead. Parses kustomize output, whose keys are sorted
# (secretKeyRef: key before name).
refs="$(render "$INFRA/apps" | awk '
  /secretKeyRef:$/ { sk = 1; k = ""; n = ""; next }
  sk && $1 == "key:"  { k = $2 }
  sk && $1 == "name:" { n = $2 }
  sk && k != "" && n != "" { print n " " k; sk = 0 }
  /secretRef:$/ { sr = 1; next }
  sr && $1 == "name:" { print $2 " *"; sr = 0 }
' | sort -u)"
[[ -n "$refs" ]] || { echo "no Secret references found; parser out of date?"; fail=1; }
while read -r name key; do
  tmpl="$(grep -l -x "  name: $name" "${templates[@]}" || true)"
  if [[ -z "$tmpl" ]]; then
    echo "Secret $name is referenced but has no *.example.yaml template"; fail=1
  elif [[ "$key" != "*" ]] && ! grep -Eq "^  $key:" "$tmpl"; then
    echo "Secret $name has no key $key in ${tmpl#"$INFRA"/}"; fail=1
  else
    echo "ok  $name ${key/\*/(all keys)}"
  fi
done <<< "$refs"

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

step "actionlint for .github/workflows"
if command -v actionlint >/dev/null; then
  (cd "$REPO" && actionlint) || fail=1
else
  echo "SKIPPED: actionlint not on PATH (nix shell nixpkgs#actionlint)"
fi

echo
if [[ "$fail" -ne 0 ]]; then echo "VALIDATION FAILED"; exit 1; fi
echo "ALL CHECKS PASSED"
