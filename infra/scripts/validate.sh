#!/usr/bin/env bash
# Offline validation of everything under infra/. No cluster needed.
#
# Needs kubectl (for `kubectl kustomize`) or kustomize, plus kubeconform, helm,
# yq (either the Go or the Python flavour), jq and the ShellCheck linter. With
# Nix:
#   nix shell nixpkgs#kubectl nixpkgs#kubeconform nixpkgs#kubernetes-helm \
#     nixpkgs#shellcheck nixpkgs#yq-go nixpkgs#jq -c infra/scripts/validate.sh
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

# Multi-document YAML on stdin -> one JSON document per line, with either yq.
yaml_to_json() {
  if yq --version 2>&1 | grep -q mikefarah; then
    yq -o=json -I=0 'select(. != null)'
  else
    yq -c 'select(. != null)'
  fi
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

step "every Secret the apps and agents reference has a template with those keys"
# Secrets are owner-created (*.enc.yaml) and absent from the build, so a typo
# in a secretKeyRef would only show up as a pod stuck in
# CreateContainerConfigError. Check every reference against the *.example.yaml
# templates instead, matching on namespace too (agents-main and
# agents-untrusted both have a Secret agent-model). Parses kustomize output,
# whose keys are sorted (secretKeyRef: key before name; a document's
# metadata.namespace before its spec).
refs="$( { render "$INFRA/apps"; echo '---'; render "$INFRA/agents"; } | awk '
  /^---$/ { ns = "" }
  /^  namespace: / { ns = $2 }
  /secretKeyRef:$/ { sk = 1; k = ""; n = ""; next }
  sk && $1 == "key:"  { k = $2 }
  sk && $1 == "name:" { n = $2 }
  sk && k != "" && n != "" { print ns " " n " " k; sk = 0 }
  /secretRef:$/ { sr = 1; next }
  sr && $1 == "name:" { print ns " " $2 " *"; sr = 0 }
' | sort -u)"
[[ -n "$refs" ]] || { echo "no Secret references found; parser out of date?"; fail=1; }
while read -r ns name key; do
  mapfile -t tmpl < <(grep -l -x "  name: $name" "${templates[@]}" \
    | xargs -r grep -l -x "  namespace: $ns" || true)
  if [[ "${#tmpl[@]}" -ne 1 ]]; then
    echo "Secret $ns/$name is referenced but has ${#tmpl[@]} *.example.yaml templates (want 1)"; fail=1
  elif [[ "$key" != "*" ]] && ! grep -Eq "^  $key:" "${tmpl[0]}"; then
    echo "Secret $ns/$name has no key $key in ${tmpl[0]#"$INFRA"/}"; fail=1
  else
    echo "ok  $ns/$name ${key/\*/(all keys)}"
  fi
done <<< "$refs"

step "agent environments: isolation invariants (docs/agent-env.md)"
# Properties of agents-main and agents-untrusted that must not regress. Checked
# on the rendered output of everything Flux applies (apps, infrastructure,
# agents), as JSON with jq.
if ! command -v jq >/dev/null; then
  echo "jq not on PATH (nix shell nixpkgs#jq)"; fail=1
else
  all_json="$(mktemp)"
  {
    for root in apps agents infrastructure/configs infrastructure/controllers; do
      render "$INFRA/$root"; echo '---'
    done
  } | yaml_to_json > "$all_json"
  # Each check prints offending objects; empty output means pass. The filter
  # runs once per object; with a third argument "all", once on the array of
  # all objects.
  check() {
    local what="$1" filter="$2" out
    local -a mode=()
    [[ "${3:-}" == all ]] && mode=(-s)
    out="$(jq -r "${mode[@]}" "$jq_defs $filter" "$all_json")" || { echo "FAIL  $what (jq error)"; fail=1; return; }
    if [[ -n "$out" ]]; then echo "FAIL  $what:"; printf '      %s\n' "${out//$'\n'/$'\n      '}"; fail=1
    else echo "ok  $what"; fi
  }
  # In a namespace of an agent environment.
  jq_defs='def agent_ns: ((.metadata.namespace // "") | test("^agents-"));'
  check "no RoleBinding or ClusterRoleBinding grants anything to an agents-* ServiceAccount or group" '
    select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding")
    | select(any(.subjects[]?; ((.namespace // "") | test("^agents-"))
                              or ((.name // "") | test("serviceaccounts:agents-"))))
    | "\(.kind) \(.metadata.name)"'
  check "agents-* holds no ServiceAccount but agent and no RBAC but the recycler's" '
    select(agent_ns) | select(.kind == "Role" or .kind == "RoleBinding"
      or (.kind == "ServiceAccount" and .metadata.name != "agent"))
    | select(.metadata.name != "t3-recycle")
    | "\(.kind) \(.metadata.namespace)/\(.metadata.name)"'
  check "Role t3-recycle can only scale t3 and read t3-0 / data-t3-0" '
    select(.kind == "Role" and .metadata.name == "t3-recycle")
    | .rules[] | select(
        ((.resourceNames // []) | length) == 0
        or any(.verbs[]; . != "get" and . != "patch")
        or any(.resources[]; . != "statefulsets/scale" and . != "pods" and . != "persistentvolumeclaims")
        or (any(.verbs[]; . == "patch") and .resources != ["statefulsets/scale"]))
    | "rule \(.)"'
  # `kubectl exec t3-0 -- t3 pair` mints a pairing code, and a paired device
  # controls the environment (docs/agent-env.md, "Linking"); port-forward
  # bypasses the NetworkPolicy fence. So exec, attach and port-forward are
  # the owner's alone (cluster-admin): no Role or ClusterRole in this repo may
  # grant them, directly or through a wildcard.
  check "no Role or ClusterRole grants pods/exec, pods/attach or pods/portforward" '
    select(.kind == "Role" or .kind == "ClusterRole") | .rules[]?
    | select(any(.resources[]?; . == "*" or . == "pods/*" or . == "pods/exec"
                               or . == "pods/attach" or . == "pods/portforward"))
    | "rule \(.)"'
  check "ServiceAccount agent never automounts an API token" '
    select(agent_ns and .kind == "ServiceAccount" and .automountServiceAccountToken != false)
    | "\(.metadata.namespace)/\(.metadata.name)"'
  # shellcheck disable=SC2016  # $obj and $p are jq variables
  check "agent pods: no API token, no host access, restricted security context, memory limit" '
    select(agent_ns and (.kind == "StatefulSet" or .kind == "Deployment"))
    | "\(.metadata.namespace)/\(.metadata.name)" as $obj
    | .spec.template.spec as $p
    | [ (if $p.automountServiceAccountToken != false then "automountServiceAccountToken" else empty end),
        (if $p.hostNetwork or $p.hostPID or $p.hostIPC then "host namespaces" else empty end),
        (if any($p.volumes[]?; has("hostPath")) then "hostPath volume" else empty end),
        (if $p.securityContext.runAsNonRoot != true then "runAsNonRoot" else empty end),
        (if ($p.initContainers // []) != [] then "init containers (none needed: docs/agent-env.md, /data ownership)" else empty end),
        ($p.containers[] | select(.securityContext.runAsNonRoot == false or .securityContext.runAsUser == 0)
            | "container \(.name) runs as root"),
        ($p.containers[] | select(.securityContext.allowPrivilegeEscalation != false
            or .securityContext.readOnlyRootFilesystem != true
            or .securityContext.capabilities.drop != ["ALL"]
            or (.securityContext.capabilities.add // []) != []
            or .resources.limits.memory == null) | "container \(.name) security context or limit") ]
    | .[] | "\($obj): \(.)"' 
  check "memory limits match docs/agent-env.md (3.5 GiB main, 1.5 GiB untrusted)" '
    select(.kind == "StatefulSet" and .metadata.name == "t3")
    | {ns: .metadata.namespace, mem: .spec.template.spec.containers[0].resources.limits.memory}
    | select((.ns == "agents-main" and .mem != "3584Mi") or (.ns == "agents-untrusted" and .mem != "1536Mi"))
    | "\(.ns): \(.mem)"'
  # shellcheck disable=SC2016  # $ns is a jq variable
  check "T3 probes use /.well-known/t3/environment (T3 answers any other path with 200)" '
    select(.kind == "StatefulSet" and .metadata.name == "t3") | .metadata.namespace as $ns
    | .spec.template.spec.containers[] | select(.name == "t3")
    | [.startupProbe, .readinessProbe, .livenessProbe][]
    | select(.httpGet.path != "/.well-known/t3/environment" or .httpGet.port != "http")
    | "\($ns): probe \(.)"'
  # shellcheck disable=SC2016  # $ns is a jq variable
  check "agent pods do not override what the image fixes (HOME, T3CODE_HOME, TMPDIR, ...)" '
    select(.kind == "StatefulSet" and .metadata.name == "t3") | .metadata.namespace as $ns
    | .spec.template.spec.containers[].env[]?
    | select(.name | IN("HOME", "T3CODE_HOME", "TMPDIR", "T3CODE_ENVIRONMENT_MACHINE_KIND", "DISABLE_AUTOUPDATER"))
    | "\($ns): \(.name)"'
  check "GH_TOKEN is set in agents-main only" '
    select(agent_ns and .kind == "StatefulSet" and .metadata.namespace != "agents-main")
    | select(any(.spec.template.spec.containers[].env[]?; .name == "GH_TOKEN"))
    | .metadata.namespace'
  for ns in agents-main agents-untrusted; do
    check "$ns: default deny for ingress and egress" '
      [.[] | select(.kind == "NetworkPolicy" and .metadata.namespace == "'"$ns"'"
        and .spec.podSelector == {} and (.spec.policyTypes | index("Ingress") and index("Egress")))]
      | if length == 0 then "no default-deny NetworkPolicy" else empty end' all
    check "$ns: ingress only from the agent-env tailnet proxy" '
      select(.kind == "NetworkPolicy" and .metadata.namespace == "'"$ns"'") | .spec.ingress[]?
      | select((.from // []) == [] or any(.from[];
          .namespaceSelector.matchLabels != {"kubernetes.io/metadata.name": "tailscale"}
          or .podSelector.matchLabels != {"agent-platform/tailnet-proxy": "agent-env"}))
      | "rule \(.)"'
    check "$ns: egress only to CoreDNS, the gateway and the internet minus internal ranges" '
      select(.kind == "NetworkPolicy" and .metadata.namespace == "'"$ns"'") | .spec.egress[]?
      | select((.to // []) == [] or any(.to[];
          if has("ipBlock") then
            .ipBlock.cidr != "0.0.0.0/0"
            or ((["0.0.0.0/8","10.0.0.0/8","100.64.0.0/10","127.0.0.0/8","169.254.0.0/16",
                  "172.16.0.0/12","192.0.0.0/24","192.168.0.0/16","224.0.0.0/4","240.0.0.0/4"]
                 - (.ipBlock.except // [])) | length > 0)
            or ([.ipBlock.except[] | select(endswith("/32"))] | length == 0)
          else
            . != {"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "kube-system"}},
                  "podSelector": {"matchLabels": {"k8s-app": "kube-dns"}}}
            and . != {"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "agent-platform"}},
                      "podSelector": {"matchLabels": {"app.kubernetes.io/name": "gateway"}}}
          end))
      | "rule \(.)"'
  done
  check "Garage admits no pod outside agent-platform" '
    select(.kind == "NetworkPolicy" and .metadata.name == "garage-ingress") | .spec.ingress[]
    | select((.from // []) == [] or any(.from[]; has("namespaceSelector") or has("ipBlock")))
    | "rule \(.)"'
  check "the recreation CronJob targets StatefulSet t3 in agents-untrusted" '
    [.[] | select(.kind == "StatefulSet" and .metadata.namespace == "agents-untrusted")
     | .spec.persistentVolumeClaimRetentionPolicy.whenScaled]
    | if . != ["Delete"] then "whenScaled is \(.), want Delete (untrusted-recycle relies on it)" else empty end' all
  rm -f "$all_json"
fi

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
