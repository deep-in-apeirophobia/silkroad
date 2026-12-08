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
        or (any(.verbs[]; . == "patch") and .resources != ["statefulsets/scale"]))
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
  # Step 5 adds exactly one outside peer: VictoriaMetrics, on the admin port
  # (/metrics).
  check "Garage admits no pod outside agent-platform but VictoriaMetrics on 3903" '
    select(.kind == "NetworkPolicy" and .metadata.name == "garage-ingress") | .spec.ingress[]
    | select(. != {"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "observability"}},
                             "podSelector": {"matchLabels": {"app.kubernetes.io/name": "victoria-metrics"}}}],
                   "ports": [{"port": 3903, "protocol": "TCP"}]})
    | select((.from // []) == [] or any(.from[]; has("namespaceSelector") or has("ipBlock")))
    | "rule \(.)"'
  check "the recreation CronJob targets StatefulSet t3 in agents-untrusted" '
    [.[] | select(.kind == "StatefulSet" and .metadata.namespace == "agents-untrusted")
     | .spec.persistentVolumeClaimRetentionPolicy.whenScaled]
    | if . != ["Delete"] then "whenScaled is \(.), want Delete (untrusted-recycle relies on it)" else empty end' all
  rm -f "$all_json"
fi

# ---------------------------------------------------------------------------
# Step 5 (first half): observability. Self-contained: own render, own helper.
step "observability: isolation invariants (docs/panel-observability.md)"
# What must not regress: who can reach the stores (queries only from the
# panel, the gateway and the alerter via the read-only vmauth front; writes
# only from the log collector), that the agent namespaces gain no route, the
# exact RBAC, pod hardening, the memory budget, and that log content is never
# parsed.
# shellcheck disable=SC2016  # the single-quoted strings are jq programs
if ! command -v jq >/dev/null; then
  echo "jq not on PATH (nix shell nixpkgs#jq)"; fail=1
else
  OBS="$INFRA/observability"
  obs_json="$(mktemp)"
  { render "$OBS"; echo '---'; render "$OBS/services"; } | yaml_to_json > "$obs_json"
  # obs_check NAME FILTER [all]: like check above, on the observability render.
  obs_check() {
    local what="$1" filter="$2" out
    local -a mode=()
    [[ "${3:-}" == all ]] && mode=(-s)
    out="$(jq -r "${mode[@]}" "$obs_defs $filter" "$obs_json")" || { echo "FAIL  $what (jq error)"; fail=1; return; }
    if [[ -n "$out" ]]; then echo "FAIL  $what:"; printf '      %s\n' "${out//$'\n'/$'\n      '}"; fail=1
    else echo "ok  $what"; fi
  }
  obs_defs='
    def obs_ns: (.metadata.namespace // "") as $n | $n == "observability" or $n == "log-collector";
    def app: .matchLabels["app.kubernetes.io/name"] // "?";
    def peer($ns):
      if has("ipBlock") then "ipBlock"
      elif (has("namespaceSelector") and ((.namespaceSelector // {}) | keys != ["matchLabels"]
            or ((.matchLabels // {}) | keys) != ["kubernetes.io/metadata.name"])) then "namespaceSelector \(.namespaceSelector)"
      elif ((.podSelector // {}) | (keys != ["matchLabels"]) or (((.matchLabels // {}) | keys) != ["app.kubernetes.io/name"]))
      then "podSelector \(.podSelector)"
      else "\(.namespaceSelector.matchLabels["kubernetes.io/metadata.name"] // $ns)/\(.podSelector | app)" end;
    def mib: if endswith("Mi") then .[:-2] | tonumber elif endswith("Gi") then (.[:-2] | tonumber) * 1024
             else error("unexpected memory unit \(.)") end;
    def pod_spec: select(.kind == "Deployment" or .kind == "DaemonSet" or .kind == "StatefulSet") | .spec.template.spec;'

  obs_check "observability and log-collector deny ingress and egress by default" '
    [.[] | select(.kind == "NetworkPolicy" and .spec.podSelector == {}
      and (.spec.policyTypes | index("Ingress") and index("Egress"))) | .metadata.namespace] as $have
    | ["observability", "log-collector"] - $have | .[] | "no default-deny in \(.)"' all
  obs_check "stores and exporters admit exactly the documented peers" '
    {"query-gateway": ["agent-platform/panel", "agent-platform/gateway", "observability/crashloop-alerter"],
     "victoria-metrics": ["observability/query-gateway"],
     "victoria-logs": ["observability/query-gateway", "log-collector/log-collector"],
     "kube-state-metrics": ["observability/victoria-metrics"]} as $allowed
    | select(.kind == "NetworkPolicy" and obs_ns) | .metadata.namespace as $ns
    | (.spec.podSelector | app) as $p | .spec.ingress[]?
    | if (.from // []) == [] then "\($ns)/\($p): ingress rule without from: \(.)"
      else .from[] | peer($ns) | select(. as $x | ($allowed[$p] // []) | index($x) | not)
        | "\($ns)/\($p) admits \(.)" end'
  obs_check "nothing in observability admits agents-*, services or an IP block" '
    select(.kind == "NetworkPolicy" and obs_ns) | .spec.ingress[]?.from[]?
    | select(has("ipBlock") or ((.namespaceSelector.matchLabels["kubernetes.io/metadata.name"] // "")
        | test("^(agents-|services$|previews$)")) or .namespaceSelector == {})
    | "peer \(.)"'
  obs_check "log collector may connect to DNS and VictoriaLogs only" '
    select(.kind == "NetworkPolicy" and .metadata.namespace == "log-collector") | .spec.egress[]?
    | select(. != {"to": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "kube-system"}},
                          "podSelector": {"matchLabels": {"k8s-app": "kube-dns"}}}],
                   "ports": [{"port": 53, "protocol": "UDP"}, {"port": 53, "protocol": "TCP"}]}
          and . != {"to": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "observability"}},
                            "podSelector": {"matchLabels": {"app.kubernetes.io/name": "victoria-logs"}}}],
                    "ports": [{"port": 9428, "protocol": "TCP"}]})
    | "rule \(.)"'
  obs_check "open egress only for VictoriaMetrics (all) and kube-state-metrics (TCP 6443)" '
    select(.kind == "NetworkPolicy" and obs_ns) | (.spec.podSelector | app) as $p | .spec.egress[]?
    | select((.to // []) == [])
    | select(($p == "victoria-metrics" and . == {}) or ($p == "kube-state-metrics" and . == {"ports": [{"port": 6443, "protocol": "TCP"}]}) | not)
    | "\($p): \(.)"'
  obs_check "services: VictoriaMetrics may reach labelled pods on port http, nothing more" '
    select(.kind == "NetworkPolicy" and .metadata.namespace == "services")
    | select(. as $np | $np.metadata.name != "allow-metrics-scrape"
        or $np.spec.podSelector != {"matchLabels": {"agent-platform/scrape": "true"}}
        or $np.spec.ingress != [{"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "observability"}},
                                            "podSelector": {"matchLabels": {"app.kubernetes.io/name": "victoria-metrics"}}}],
                                  "ports": [{"port": "http", "protocol": "TCP"}]}]
        or $np.spec.policyTypes != ["Ingress"])
    | "NetworkPolicy \(.metadata.name): \(.spec)"'
  obs_check "nothing is placed in agents-* and nothing is exposed outside the cluster" '
    select(((.metadata.namespace // "") | test("^agents-")) or .kind == "Ingress"
      or (.kind == "Service" and (.spec.type // "ClusterIP") != "ClusterIP"))
    | "\(.kind) \(.metadata.namespace)/\(.metadata.name)"'
  obs_check "Services victoria-metrics:8428 and victoria-logs:9428 are the read-only front" '
    [.[] | select(.kind == "Service" and .metadata.namespace == "observability"
      and (.metadata.name == "victoria-metrics" or .metadata.name == "victoria-logs")
      and .spec.selector == {"app.kubernetes.io/name": "query-gateway"})
     | "\(.metadata.name):\(.spec.ports[0].port)"] | sort
    | if . != ["victoria-logs:9428", "victoria-metrics:8428"] then "found \(.)" else empty end' all
  obs_check "RBAC is exactly: kubelet metrics, and list/watch pods" '
    [{"apiGroups": [""], "resources": ["nodes/metrics"], "verbs": ["get"]}] as $kubelet
    | [{"apiGroups": [""], "resources": ["pods"], "verbs": ["list", "watch"]}] as $pods
    | select(.kind == "Role" or .kind == "ClusterRole")
    | select(((.kind == "ClusterRole" and .metadata.name == "observability-kubelet-metrics" and .rules == $kubelet)
        or (.kind == "ClusterRole" and .metadata.name == "observability-kube-state-metrics" and .rules == $pods)
        or (.kind == "Role" and .metadata.name == "victoria-metrics-discovery" and .rules == $pods
            and (.metadata.namespace == "agent-platform" or .metadata.namespace == "services"))) | not)
    | "\(.kind) \(.metadata.namespace // "")/\(.metadata.name): \(.rules)"'
  obs_check "bindings go to the VictoriaMetrics and kube-state-metrics ServiceAccounts only" '
    select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding")
    | select(((.subjects | length) == 1 and .subjects[0].kind == "ServiceAccount"
        and .subjects[0].namespace == "observability"
        and ((.roleRef.name == "observability-kube-state-metrics" and .subjects[0].name == "kube-state-metrics")
          or ((.roleRef.name == "observability-kubelet-metrics" or .roleRef.name == "victoria-metrics-discovery")
              and .subjects[0].name == "victoria-metrics"))) | not)
    | "\(.kind) \(.metadata.namespace // "")/\(.metadata.name)"'
  obs_check "observability pods: hardening, API token only where needed, memory limits" '
    select(obs_ns) | "\(.metadata.namespace)/\(.metadata.name)" as $obj | .metadata.name as $app
    | pod_spec as $p
    | [ (if ($app == "victoria-metrics" or $app == "kube-state-metrics") != ($p.automountServiceAccountToken == true)
         then "automountServiceAccountToken \($p.automountServiceAccountToken)" else empty end),
        (if $p.hostNetwork or $p.hostPID or $p.hostIPC then "host namespaces" else empty end),
        (if $app != "log-collector" and $p.securityContext.runAsNonRoot != true then "runAsNonRoot" else empty end),
        (if $app != "log-collector" and any($p.volumes[]?; has("hostPath")) then "hostPath volume" else empty end),
        (if $app == "log-collector" and ([$p.volumes[] | select(has("hostPath")) | .hostPath.path] | sort)
            != ["/var/lib/agent-platform/log-collector", "/var/log/containers", "/var/log/pods"]
         then "unexpected hostPath volumes" else empty end),
        ($p.containers[] | select(.securityContext.allowPrivilegeEscalation != false
            or .securityContext.readOnlyRootFilesystem != true
            or .securityContext.capabilities.drop != ["ALL"]
            or (.securityContext.capabilities.add // []) != []
            or .securityContext.privileged == true
            or .resources.limits.memory == null) | "container \(.name) security context or limit"),
        ($p.containers[].volumeMounts[]? | select(.mountPath | startswith("/var/log")) | select(.readOnly != true)
            | "\(.mountPath) not read-only") ]
    | .[] | "\($obj): \(.)"'
  obs_check "memory limits add up to at most 400Mi (infra/README.md, observability budget)" '
    [.[] | select(obs_ns) | pod_spec | .containers[].resources.limits.memory | mib] | add
    | if . > 400 then "total \(.)Mi" else empty end' all
  obs_check "the alerter authenticates with the projected gateway token only" '
    select(.kind == "Deployment" and .metadata.name == "crashloop-alerter") | .spec.template.spec
    | select(.automountServiceAccountToken != false
        or ([.volumes[] | .projected.sources[]?.serviceAccountToken | select(. != null)]
            != [{"audience": "agent-platform-gateway", "expirationSeconds": 3600, "path": "token"}])
        or ([.containers[].volumeMounts[] | select(.name == "agent-platform-token") | .mountPath]
            != ["/var/run/secrets/agent-platform"]))
    | "projected token, audience or mount path changed"'
  rm -f "$obs_json"

  # Config files that are not Kubernetes objects.
  obs_conf() {  # obs_conf NAME COMMAND...: the command prints offending lines.
    local what="$1" out; shift
    out="$("$@" 2>&1)" || true
    if [[ -n "$out" ]]; then echo "FAIL  $what:"; printf '      %s\n' "${out//$'\n'/$'\n      '}"; fail=1
    else echo "ok  $what"; fi
  }
  fb="$OBS/log-collector/fluent-bit.yaml"
  # No parser, Kubernetes filter, Merge_Log or per-pod parser annotation may
  # interpret log content; the only parsing is the CRI prefix (multiline cri).
  obs_fb_parsing() {
    sed 's/#.*//' "$fb" | grep -inE '(^|[^.])parser|merge_log|k8s-logging|name: *(kubernetes|multiline|nest|modify|parser)\b'
    [[ "$(sed 's/#.*//' "$fb" | grep -cE '^ *multiline\.parser: cri *$')" == 1 ]] || echo "multiline.parser: cri missing"
    grep -q '^function shape' "$OBS/log-collector/shape.lua" || echo "shape.lua: no shape()"
  }
  obs_fb_namespaces() {
    local got want="agent-platform agents-main agents-untrusted observability services "
    got="$(sed -n 's/^ *path: //p' "$fb" | tr , '\n' \
      | sed -n 's#^/var/log/containers/\*_\([a-z0-9-]*\)_\*\.log$#\1#p' | sort | tr '\n' ' ')"
    [[ "$got" == "$want" ]] || echo "path namespaces: $got(want $want)"
  }
  obs_vmauth() {
    yaml_to_json < "$OBS/query-gateway/auth.yaml" | jq -r '
      (if has("users") or (.unauthorized_user | has("url_prefix") or has("default_url"))
       then "users, url_prefix or default_url present" else empty end),
      (.unauthorized_user.url_map[]
       | (.src_paths[] | select(test("insert|write|import|delete|admin|export|federate|snapshot|config|flags|internal|vmui")
                                or (startswith("/api/v1/") or startswith("/select/logsql/") | not))),
         (.url_prefix | select(. != "http://victoria-metrics-store.observability.svc.cluster.local:8428"
                           and . != "http://victoria-logs-store.observability.svc.cluster.local:9428")))'
  }
  obs_scrape() {
    yaml_to_json < "$OBS/victoria-metrics/scrape.yaml" | jq -r '
      .scrape_configs[] | .job_name as $j
      | ((.kubernetes_sd_configs // [])[]
         | select(.namespaces.names != ["agent-platform"] and .namespaces.names != ["services"])
         | "\($j): discovers \(.namespaces)"),
        ((.static_configs // [])[].targets[]
         | select(. != "%{NODE_IP}:10250" and . != "kube-state-metrics.observability.svc.cluster.local:8080")
         | "\($j): static target \(.)"),
        (select($j == "services")
         | select(.honor_labels != false or .sample_limit == null or .series_limit == null
             or ([.relabel_configs[] | select(.source_labels == ["__meta_kubernetes_pod_container_port_name"]) | .regex] != ["http"]))
         | "services: honor_labels, limits or port selection changed")'
  }
  obs_conf "log content is never parsed (fluent-bit.yaml, shape.lua)" obs_fb_parsing
  obs_conf "logs are collected from exactly the five namespaces" obs_fb_namespaces
  obs_conf "vmauth forwards query paths only, to the two stores" obs_vmauth
  obs_conf "scrape config: pod discovery in agent-platform and services only; services untrusted and limited" obs_scrape
fi
# --- end of observability checks ---------------------------------------------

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
