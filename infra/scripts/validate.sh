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

step "Claude Code hook of cluster-main"
python3 "$INFRA/scripts/test_self_pkill.py" || fail=1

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
  check "GitHub access (token, App, SSH key) in agents-main only" '
    select(agent_ns and .kind == "StatefulSet" and .metadata.namespace != "agents-main")
    | select(any(.spec.template.spec.containers[].env[]?; .name | IN("GH_TOKEN", "AGENT_GITHUB_APP"))
        or any(.spec.template.spec.volumes[]?; .secret.secretName == "agent-github-ssh"))
    | .metadata.namespace'
  check "the Telegram inbox (AP_INBOX) in agents-untrusted only" '
    select(agent_ns and .kind == "StatefulSet" and .metadata.namespace != "agents-untrusted")
    | select(any(.spec.template.spec.containers[].env[]?; .name | startswith("AP_INBOX")))
    | .metadata.namespace'
  check "the certificate of users' apps is not in apps, whose readiness agents and observability wait for" '
    select(.kind == "Certificate" and .metadata.name == "pages-public-user-tls") | "\(.kind) \(.metadata.name)"'
  check "the gateway gives inbox jobs to sa:agents-untrusted:agent only" '
    select(.kind == "Deployment" and .metadata.name == "gateway")
    | .spec.template.spec.containers[].env[]?
    | select(.name == "AP_INBOX_IDENTITY" and .value != "sa:agents-untrusted:agent") | .value'
  for ns in agents-main agents-untrusted; do
    check "$ns: default deny for ingress and egress" '
      [.[] | select(.kind == "NetworkPolicy" and .metadata.namespace == "'"$ns"'"
        and .spec.podSelector == {} and (.spec.policyTypes | index("Ingress") and index("Egress")))]
      | if length == 0 then "no default-deny NetworkPolicy" else empty end' all
    # agents/untrusted-mobile, if it is on, adds Traefik; checked below.
    check "$ns: ingress only from the agent-env tailnet proxy" '
      select(.kind == "NetworkPolicy" and .metadata.namespace == "'"$ns"'")
      | select((.metadata.namespace == "agents-untrusted" and (.metadata.name | IN("t3-mobile", "t3-mobile-acme"))) | not)
      | .spec.ingress[]?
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
  # Checked whether it is on or not.
  mobile="$(render "$INFRA/agents/untrusted-mobile" | yaml_to_json | jq -rs '
    def traefik($port): [{"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "kube-system"}},
                                    "podSelector": {"matchLabels": {"app.kubernetes.io/name": "traefik"}}}],
                          "ports": [{"port": $port, "protocol": "TCP"}]}];
    def one($kind; $name): [.[] | select(.kind == $kind and .metadata.name == $name)][0];
    (if any(.[]; .metadata.namespace != "agents-untrusted") then "an object outside agents-untrusted" else empty end),
    (if one("NetworkPolicy"; "t3-mobile").spec != {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "t3"}},
        "policyTypes": ["Ingress"], "ingress": traefik("http")} then "NetworkPolicy t3-mobile admits more than Traefik to T3" else empty end),
    (if one("NetworkPolicy"; "t3-mobile-acme").spec != {"podSelector": {"matchLabels": {"acme.cert-manager.io/http01-solver": "true"}},
        "policyTypes": ["Ingress"], "ingress": traefik(8089)} then "NetworkPolicy t3-mobile-acme admits more than Traefik to the solver" else empty end),
    (if one("TLSOption"; "t3-mobile-cloudflare").spec.clientAuth != {"secretNames": ["cloudflare-origin-pull-ca"],
        "clientAuthType": "RequireAndVerifyClientCert"} then "others than Cloudflare can connect" else empty end),
    (if one("Middleware"; "t3-mobile-https").spec.headers.customRequestHeaders["X-Forwarded-Proto"] != "https"
        then "WebSockets need X-Forwarded-Proto: https" else empty end),
    (one("IngressRoute"; "t3-mobile").spec
      | (if .tls.options.name != "t3-mobile-cloudflare" then "the route lacks the TLS option" else empty end),
        (if any(.routes[]; .observability.accessLogs != false) then "the route logs tickets" else empty end),
        (if any(.routes[]; [.middlewares[].name] != ["t3-mobile-limit", "t3-mobile-https"]) then "the route lacks a middleware" else empty end))')" \
    || mobile="render or jq error"
  if [[ -n "$mobile" ]]; then echo "FAIL  agents/untrusted-mobile: $mobile"; fail=1
  else echo "ok  agents/untrusted-mobile: Cloudflare to Traefik to T3 only"; fi
  if ! cmp -s "$INFRA/agents/untrusted-mobile/cloudflare-origin-pull-ca.crt" "$INFRA/apps/pages/cloudflare-origin-pull-ca.crt"; then
    echo "FAIL  agents/untrusted-mobile has another Cloudflare origin-pull CA than apps/pages"; fail=1
  fi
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
      elif . == {"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "tailscale"}},
                 "podSelector": {"matchLabels": {"agent-platform/tailnet-proxy": "observability"}}}
      then "tailscale/proxy:observability"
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
    {"query-gateway": ["agent-platform/panel", "agent-platform/gateway", "observability/crashloop-alerter",
                       "tailscale/proxy:observability"],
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
  obs_check "nothing is placed in agents-* and nothing is exposed but the tailnet UI Ingress" '
    select(((.metadata.namespace // "") | test("^agents-"))
      or (.kind == "Ingress" and .metadata.name != "monitoring-tailnet")
      or (.kind == "Service" and (.spec.type // "ClusterIP") != "ClusterIP"))
    | "\(.kind) \(.metadata.namespace)/\(.metadata.name)"'
  obs_check "monitoring-tailnet: tailnet only, ProxyClass observability, vmauth port 8428 only" '
    select(.kind == "Ingress" and .metadata.name == "monitoring-tailnet")
    | select(.metadata.namespace != "observability" or .spec.ingressClassName != "tailscale"
        or .metadata.labels["tailscale.com/proxy-class"] != "observability"
        or .spec.tls != [{"hosts": ["monitoring"]}] or has("defaultBackend")
        or .spec.rules != [{"http": {"paths": [{"path": "/", "pathType": "Prefix",
             "backend": {"service": {"name": "victoria-metrics", "port": {"name": "metrics"}}}}]}}])
    | "Ingress monitoring-tailnet \(.spec)"'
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
      (.unauthorized_user.url_map[] | select(keys != ["src_paths", "url_prefix"]) | "url_map entry with \(keys)"),
      # Exactly these routes. The query API is the contract
      # (docs/panel-observability.md); the rest is what the two web UIs read.
      ({"http://victoria-metrics-store.observability.svc.cluster.local:8428": [
         "(/prometheus)?/api/v1/query", "(/prometheus)?/api/v1/query_range",
         "(/prometheus)?/api/v1/series", "(/prometheus)?/api/v1/labels",
         "(/prometheus)?/api/v1/label/[^/]+/values", "(/prometheus)?/api/v1/status/buildinfo",
         "/vmui(/.*)?", "/prometheus/vmui/custom-dashboards",
         "(/prometheus)?/api/v1/status/(tsdb|top_queries|active_queries|metric_names_stats)",
         "(/prometheus)?/(prettify-query|expand-with-exprs)"],
       "http://victoria-logs-store.observability.svc.cluster.local:9428": [
         "/select/logsql/(query|hits|facets|stats_query|stats_query_range|stream_ids|streams|stream_field_names|stream_field_values|field_names|field_values|tail|query_time_range)",
         "/select/vmui(/.*)?", "/select/(buildinfo|tenant_ids)"]} as $want
      | (.unauthorized_user.url_map | map({key: .url_prefix, value: .src_paths}) | from_entries) as $have
      | if $have != $want then "routes differ from the allowed list: \($have)" else empty end)'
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
             or ([.relabel_configs[] | select(.source_labels == ["__meta_kubernetes_pod_container_port_name"]) | .regex] != ["http"])
             or ([(.metric_relabel_configs // [])[] | select(.source_labels == ["__name__"] and .action == "drop") | .regex]
                 != ["(node|machine|container|pod|kube|scrape)_.*|up"]))
         | "services: honor_labels, limits, port selection or the dropped metric names changed")'
  }
  obs_conf "log content is never parsed (fluent-bit.yaml, shape.lua)" obs_fb_parsing
  obs_conf "logs are collected from exactly the five namespaces" obs_fb_namespaces
  obs_conf "vmauth forwards the query paths and the UIs' read paths only, to the two stores" obs_vmauth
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

# ======================================================================
# Step 4: agent services (docs/deploy-api.md). Self-contained block: the
# agent-service chart, namespace services and its confinement, the "svc"
# tailnet route through Traefik, and Postgres. Uses render, kconform,
# yaml_to_json, step and fail from above, nothing else.
# ======================================================================
S4_FLUX_VERSION="v2.10.1"            # infra/README.md, Pinned versions
S4_TRAEFIK_CHART_VERSION="40.1.0"    # bundled with the pinned k3s (see below)
S4_CHART="$INFRA/charts/agent-service"
s4="$(mktemp -d)"
s4_check() {  # s4_check <what> <jq filter> <JSON-lines file> [jq options]: runs on
  # the array of all objects in the file; any output is a failure.
  local what="$1" filter="$2" file="$3" out
  # shellcheck disable=SC2086  # $4 is a list of jq options
  out="$(jq -r -s ${4:-} "$filter" "$file")" || { echo "FAIL  $what (jq error)"; fail=1; return; }
  if [[ -n "$out" ]]; then echo "FAIL  $what:"; printf '      %s\n' "${out//$'\n'/$'\n      '}"; fail=1
  else echo "ok  $what"; fi
}

step "step 4: agent-service chart: lint, render valid values, refuse invalid values"
# (lint renders as release "test-release", which the chart refuses, so lint
# checks the chart's structure; the renders below check the templates.)
if helm lint --strict "$S4_CHART" --namespace services \
     -f "$S4_CHART/test-values/valid/full.yaml" >"$s4/lint" 2>&1; then echo "ok  helm lint"
else echo "FAIL  helm lint"; cat "$s4/lint"; fail=1; fi
for f in "$S4_CHART"/test-values/valid/*.yaml; do
  base="$(basename "$f" .yaml)"
  name="$(yq -r .name "$f")"
  if helm template "$name" "$S4_CHART" --namespace services -f "$f" > "$s4/$base.yaml" 2>"$s4/err"; then
    echo "# valid/$base"
    kconform "$s4/$base.yaml" || fail=1
  else
    echo "FAIL  valid/$base does not render: $(cat "$s4/err")"; fail=1
  fi
done
for f in "$S4_CHART"/test-values/invalid/*.yaml; do
  if helm template thing "$S4_CHART" --namespace services -f "$f" >/dev/null 2>"$s4/err"; then
    echo "FAIL  invalid/$(basename "$f") renders: $(head -1 "$f")"; fail=1
  else
    echo "ok  refused invalid/$(basename "$f"): $(grep -m1 -oE "at '[^']*'.*|error calling.*|execution error.*" "$s4/err" | cut -c1-110)"
  fi
done
# The template checks hold even if schema validation were skipped (the
# admission policy forbids that; this is the second line).
for args in "thing --set name=thing --set-string image=ghcr.io/o/r:t --set port=8080 --namespace kube-system" \
            "other --set name=thing --set-string image=ghcr.io/o/r:t --set port=8080 --namespace services"; do
  # shellcheck disable=SC2086  # word splitting intended
  if helm template $args "$S4_CHART" >/dev/null 2>&1; then
    echo "FAIL  renders with: $args"; fail=1
  else echo "ok  refused: $args"; fi
done
if helm template thing "$S4_CHART" --namespace services --skip-schema-validation \
     -f "$S4_CHART/test-values/invalid/name-injection.yaml" >/dev/null 2>&1; then
  echo "FAIL  name injection renders when schema validation is skipped"; fail=1
else echo "ok  name injection refused by the templates too"; fi

step "step 4: invariants of every rendered release"
for f in "$S4_CHART"/test-values/valid/*.yaml; do
  base="$(basename "$f" .yaml)"
  [[ -s "$s4/$base.yaml" ]] || continue
  yaml_to_json < "$s4/$base.yaml" > "$s4/$base.json"
  yaml_to_json < "$f" | jq -c '{size: "small", env: {}, secrets: [], volume: "", database: false, metrics: false, health_path: "", public_host: ""} + .' > "$s4/$base.values.json"
  # shellcheck disable=SC2016  # jq variables
  s4_check "valid/$base: objects, security context, secrets, routes, network" '
    $v[0] as $v | $v.name as $n
    | ([.[] | .kind] | sort) as $kinds
    | (["Deployment","Middleware","NetworkPolicy","Service","ServiceAccount","IngressRoute"]
       + (if $v.volume != "" then ["PersistentVolumeClaim"] else [] end)
       + (if $v.public_host != "" then ["IngressRoute"] else [] end) | sort) as $want
    | (if $kinds != $want then "kinds \($kinds), want \($want)" else empty end),
      (.[] | select(.metadata.namespace != null) | "\(.kind) sets a namespace"),
      (.[] | select(.metadata.name | test("^\($n)(-strip|-data|[.]public)?$") | not) | "\(.kind) \(.metadata.name): name not derived from \($n)"),
      (.[] | select(.kind == "ServiceAccount" and .automountServiceAccountToken != false) | "ServiceAccount automounts a token"),
      (.[] | select(.kind == "Service") | select(.spec.type != "ClusterIP" or any(.spec.ports[]; has("nodePort"))) | "Service not ClusterIP"),
      (.[] | select(.kind == "Deployment") | .spec.template as $t | $t.spec as $p | $p.containers[0] as $c
        | (if $p.serviceAccountName != $n then "serviceAccountName \($p.serviceAccountName)" else empty end),
          (if $p.automountServiceAccountToken != false then "pod automounts a token" else empty end),
          (if $p.hostNetwork or $p.hostPID or $p.hostIPC then "host namespaces" else empty end),
          (if $p.securityContext.runAsNonRoot != true or $p.securityContext.seccompProfile.type != "RuntimeDefault" then "pod security context" else empty end),
          (if ($p.containers | length) != 1 or ($p.initContainers // []) != [] then "containers" else empty end),
          (if $c.securityContext.allowPrivilegeEscalation != false or $c.securityContext.readOnlyRootFilesystem != true
              or $c.securityContext.capabilities.drop != ["ALL"] or ($c.securityContext.capabilities.add // []) != []
           then "container security context" else empty end),
          (if $c.image != $v.image then "image \($c.image)" else empty end),
          (if $c.resources.limits.memory != ({"small": "64Mi", "medium": "256Mi"}[$v.size]) then "memory limit \($c.resources.limits.memory) for size \($v.size)" else empty end),
          (if ($c.envFrom // []) != [] then "envFrom" else empty end),
          ([$c.env[]? | select(.valueFrom) | .valueFrom | select(.secretKeyRef.name != "svc-\($n)" or (keys != ["secretKeyRef"])) ] | if length > 0 then "env from elsewhere than svc-\($n): \(.)" else empty end),
          ([$c.env[]? | select(.valueFrom) | .name] | sort) as $sk
          | (($v.secrets + (if $v.database then ["DATABASE_URL"] else [] end)) | unique) as $wantsk
          | (if $sk != $wantsk then "secret env \($sk), want \($wantsk)" else empty end),
          ([$c.env[]? | .name] | if length != (unique | length) then "duplicate env names" else empty end),
          ([$p.volumes[] | .name] | sort | if . != (["agent-platform-token","tmp"] + (if $v.volume != "" then ["data"] else [] end) | sort) then "volumes \(.)" else empty end),
          ($p.volumes[] | select(.name == "agent-platform-token") | .projected.sources[0].serviceAccountToken.audience
            | if . != "agent-platform-gateway" then "token audience \(.)" else empty end),
          (if ($t.metadata.labels["agent-platform/scrape"] == "true") != $v.metrics then "scrape label vs metrics" else empty end),
          (if ($t.metadata.labels["agent-platform/database"] == "true") != $v.database then "database label vs database" else empty end)),
      (.[] | select(.kind == "IngressRoute" and .metadata.name == "\($n).public") | .spec
        | select(. != {"entryPoints": ["websecure"],
            "routes": [{"kind": "Rule", "match": "Host(`\($v.public_host)`)", "priority": 1,
              "middlewares": [{"name": "platform.public-limit"}], "services": [{"kind": "Service", "name": $n, "port": $v.port}]}],
            "tls": {"options": {"name": "platform-cloudflare-origin-pull"}}}) | "public route \(.)"),
      (.[] | select(.kind == "IngressRoute" and .metadata.name != "\($n).public")
        | (if .spec.entryPoints != ["tailnet"] then "IngressRoute entryPoints \(.spec.entryPoints) (must be [tailnet] only)" else empty end),
          (.spec.routes[] | (if .match != "Path(`/\($n)`) || PathPrefix(`/\($n)/`)" then "route match \(.match)" else empty end),
            (if .middlewares != [{"name": "\($n)-strip"}] or ([.services[] | .name] != [$n]) then "route targets" else empty end))),
      (.[] | select(.kind == "Middleware") | select(.spec != {"stripPrefix": {"prefixes": ["/\($n)"]}}) | "Middleware \(.spec)"),
      (.[] | select(.kind == "NetworkPolicy")
        | (if any(.spec.egress[]?.to[]?, .spec.ingress[]?.from[]?; has("ipBlock")) then "chart NetworkPolicy has an ipBlock" else empty end),
          (if (any(.spec.egress[]?.to[]?; .podSelector.matchLabels["app.kubernetes.io/name"] == "postgres")) != $v.database then "postgres egress vs database" else empty end),
          (if (any(.spec.ingress[]?.from[]?; .namespaceSelector.matchLabels["kubernetes.io/metadata.name"] == "observability")) != $v.metrics then "observability ingress vs metrics" else empty end)),
      (.[] | select(.kind == "PersistentVolumeClaim") | select(.metadata.annotations["helm.sh/resource-policy"] != "keep") | "PVC not kept on uninstall")
  ' "$s4/$base.json" "--slurpfile v $s4/$base.values.json"
done

step "step 4: confinement of namespace services (infra/services)"
render "$INFRA/services" | yaml_to_json > "$s4/services.json"
render "$INFRA/agents" | yaml_to_json > "$s4/agents.json"
render "$INFRA/apps" | yaml_to_json > "$s4/apps.json"
S="$s4/services.json"
s4_check "namespace services enforces Pod Security restricted" '
  [.[] | select(.kind == "Namespace" and .metadata.name == "services")
   | select(.metadata.labels["pod-security.kubernetes.io/enforce"] == "restricted")]
  | if length != 1 then "missing" else empty end' "$S"
s4_check "every platform object in services is named platform.<x> (no release can collide)" '
  .[] | select(.metadata.namespace == "services" and .kind != "TLSOption") | select(.metadata.name | startswith("platform.") | not)
  | "\(.kind) \(.metadata.name)"' "$S"
s4_check "quota: 1Gi memory limits, no NodePort or LoadBalancer; LimitRange gives every container a limit" '
  ([.[] | select(.kind == "ResourceQuota" and .metadata.namespace == "services") | .spec.hard]
   | if length != 1 or .[0]["limits.memory"] != "1Gi" or .[0]["services.nodeports"] != "0"
        or .[0]["services.loadbalancers"] != "0" then "ResourceQuota \(.)" else empty end),
  ([.[] | select(.kind == "LimitRange" and .metadata.namespace == "services") | .spec.limits[] | select(.type == "Container")]
   | if length != 1 or .[0].default.memory == null or .[0].max.memory != "256Mi" then "LimitRange \(.)" else empty end)' "$S"
s4_check "services: default deny, ingress and egress" '
  [.[] | select(.kind == "NetworkPolicy" and .metadata.namespace == "services" and .spec.podSelector == {}
     and (.spec.policyTypes | index("Ingress") and index("Egress")))]
  | if length == 0 then "no default-deny NetworkPolicy" else empty end' "$S"
# shellcheck disable=SC2016
s4_check "services: internet egress excludes exactly what the agent environments exclude" '
  ($a | [.[] | select(.kind == "NetworkPolicy" and .metadata.name == "egress-internet") | .spec.egress[0].to[0].ipBlock] | unique) as $agents
  | [.[] | select(.kind == "NetworkPolicy" and .metadata.namespace == "services") | .spec.egress[]?.to[]? | select(has("ipBlock")) | .ipBlock]
  | if length != 1 or ($agents | length) != 1 or (.[0].except | sort) != ($agents[0].except | sort) or .[0].cidr != "0.0.0.0/0"
    then "services \(.), agents \($agents)" else empty end' "$S" "--slurpfile a $s4/agents.json"
s4_check "services: no other policy opens ingress or a CIDR" '
  .[] | select(.kind == "NetworkPolicy" and .metadata.namespace == "services")
  | select((.spec.ingress // []) != [] or (.metadata.name != "platform.egress-internet" and any(.spec.egress[]?.to[]?; has("ipBlock"))))
  | .metadata.name' "$S"
s4_check "no TLSOption has a dot in its name (Traefik would not find it)" '
  .[] | select(.kind == "TLSOption") | select(.metadata.name | contains(".")) | .metadata.name' "$S"
s4_check "public services: only Cloudflare may connect, and clients are rate limited" '
  ([.[] | select(.kind == "TLSOption" and .metadata.name == "platform-cloudflare-origin-pull" and .metadata.namespace == "services")
    | select(.spec.clientAuth == {"secretNames": ["platform.cloudflare-origin-pull-ca"], "clientAuthType": "RequireAndVerifyClientCert"})]
   | if length != 1 then "TLSOption missing or changed" else empty end),
  ([.[] | select(.kind == "Secret" and .metadata.name == "platform.cloudflare-origin-pull-ca" and .metadata.namespace == "services" and .data["ca.crt"] != null)]
   | if length != 1 then "CA Secret missing" else empty end),
  ([.[] | select(.kind == "Middleware" and .metadata.name == "platform.public-limit" and .spec.rateLimit.average > 0)]
   | if length != 1 then "rate limit missing" else empty end)' "$S"
if cmp -s "$INFRA/services/cloudflare-origin-pull-ca.crt" "$INFRA/apps/pages/cloudflare-origin-pull-ca.crt"; then
  echo "ok  both copies of the Cloudflare origin-pull CA are the same"
else echo "FAIL  the two copies of the Cloudflare origin-pull CA differ"; fail=1; fi
s4_check "nothing cluster-wide is granted (no ClusterRole or ClusterRoleBinding in infra/services)" '
  .[] | select(.kind == "ClusterRole" or .kind == "ClusterRoleBinding") | "\(.kind) \(.metadata.name)"' "$S"
s4_check "services-reconciler may manage HelmReleases in services and nothing else" '
  ([.[] | select(.kind == "Role" and .metadata.name == "platform.services-reconciler")]
   | if length != 1 or .[0].metadata.namespace != "services"
        or .[0].rules != [{"apiGroups": ["helm.toolkit.fluxcd.io"], "resources": ["helmreleases"],
                          "verbs": ["get","list","watch","create","update","patch","delete"]}]
     then "Role \(.)" else empty end),
  (.[] | select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding")
   | select(any(.subjects[]?; .name == "services-reconciler"))
   | select(.metadata.name != "platform.services-reconciler" or .metadata.namespace != "services"
            or .roleRef != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "platform.services-reconciler"})
   | "\(.kind) \(.metadata.name)")' "$S"
# shellcheck disable=SC2016  # $names are jq variables
s4_check "the release installer: kinds of the chart only, no RBAC, no subresources, no wildcards" '
  [.[] | select(.kind == "Role" and .metadata.name == "platform.agent-service-installer")]
  | if length != 1 or .[0].metadata.namespace != "services" then "Role missing or not in services"
    else .[0].rules[] | select(
      any(.apiGroups[]; . as $g | ["", "apps", "networking.k8s.io", "traefik.io"] | index($g) | not)
      or any(.resources[]; . == "*" or contains("/") or . == "roles" or . == "rolebindings")
      or any(.verbs[]; . == "*" or . == "escalate" or . == "bind" or . == "impersonate")
      or ((.resourceNames // []) != []))
      | "rule \(.)" end' "$S"
s4_check "the gateway Role in services is exactly the contract (docs/deploy-api.md)" '
  [.[] | select(.kind == "Role" and .metadata.name == "platform.gateway")]
  | if length != 1 or .[0].metadata.namespace != "services" then "Role missing"
    elif .[0].rules != [
      {"apiGroups": ["helm.toolkit.fluxcd.io"], "resources": ["helmreleases"], "verbs": ["get","list","watch"]},
      {"apiGroups": ["apps"], "resources": ["deployments"], "verbs": ["get","list","watch","patch"]},
      {"apiGroups": [""], "resources": ["pods","events"], "verbs": ["get","list","watch"]},
      {"apiGroups": [""], "resources": ["pods/log"], "verbs": ["get"]},
      {"apiGroups": ["events.k8s.io"], "resources": ["events"], "verbs": ["get","list","watch"]},
      {"apiGroups": [""], "resources": ["secrets"], "verbs": ["get","create","update","patch","delete"]},
      {"apiGroups": [""], "resources": ["persistentvolumeclaims"], "verbs": ["get","delete"]}]
    then "rules changed: \(.[0].rules)" else empty end' "$S"
# shellcheck disable=SC2016  # $names are jq variables
s4_check "Flux applies the services repository confined (Kustomization services)" '
  [.[] | select(.kind == "Kustomization" and .metadata.name == "services")]
  | if length != 1 then "missing" else .[0].spec as $s
    | (if $s.serviceAccountName != "services-reconciler" then "serviceAccountName \($s.serviceAccountName)" else empty end),
      (if $s.targetNamespace != "services" then "targetNamespace \($s.targetNamespace)" else empty end),
      (if $s.sourceRef != {"kind": "GitRepository", "name": "services"} then "sourceRef \($s.sourceRef)" else empty end),
      ($s | keys - ["interval","retryInterval","timeout","sourceRef","path","serviceAccountName","targetNamespace","prune","wait"]
       | if length > 0 then "unexpected fields \(.) (decryption, postBuild, kubeConfig, patches... widen what the repository can do)" else empty end)
    end' "$S"
s4_check "only services/*.yaml of the services repository is ever built" '
  [.[] | select(.kind == "GitRepository" and .metadata.name == "services") | .spec.ignore | split("\n") | map(select(. != ""))]
  | if . != [["/*", "!/services/", "/services/**", "!/services/*.yaml", "/services/*/", "/services/kustomization.yaml"]] then "ignore \(.)" else empty end' "$S"
# The list above, run through the matcher source-controller uses. The go
# workflow runs the same test on every pull request.
if command -v go >/dev/null; then
  if (cd "$INFRA/services/ignoretest" && CGO_ENABLED=0 go test -count=1 ./... >"$s4/ignoretest" 2>&1); then
    echo "ok  the ignore list admits only services/<name>.yaml (Flux matcher)"
  else echo "FAIL  the ignore list admits more than services/<name>.yaml:"; cat "$s4/ignoretest"; fail=1; fi
else
  echo "skip  ignore list matcher test (no go here; the go workflow runs infra/services/ignoretest)"
fi
s4_check "the chart comes from this repository (HelmChart agent-service), the Receiver pokes only the services source" '
  ([.[] | select(.kind == "HelmChart" and .metadata.name == "agent-service" and .metadata.namespace == "flux-system")
    | select(.spec.chart == "./infra/charts/agent-service" and .spec.sourceRef == {"kind": "GitRepository", "name": "flux-system"})]
   | if length != 1 then "HelmChart flux-system/agent-service missing or changed" else empty end),
  (.[] | select(.kind == "Receiver") | select(.spec.resources != [{"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository", "name": "services"}]) | "Receiver \(.metadata.name) resources")' "$S"
# shellcheck disable=SC2016  # $names are jq variables
s4_check "admission policies fail closed and deny, in namespace services" '
  ([.[] | select(.kind == "ValidatingAdmissionPolicy")] | map(.metadata.name) | sort) as $p
  | (if $p != ["agent-platform-gateway-deployments","agent-platform-gateway-secrets","agent-platform-installer-secrets","agent-platform-services-helmreleases"] then "policies \($p)" else empty end),
    (.[] | select(.kind == "ValidatingAdmissionPolicy" and .spec.failurePolicy != "Fail") | "\(.metadata.name) failurePolicy"),
    ([.[] | select(.kind == "ValidatingAdmissionPolicyBinding"
       and .spec.validationActions == ["Deny"]
       and .spec.matchResources.namespaceSelector.matchLabels == {"kubernetes.io/metadata.name": "services"}) | .spec.policyName] | sort
     | if . != $p then "bindings \(.)" else empty end)' "$S"
# shellcheck disable=SC2016  # $names are jq variables
s4_check "the HelmRelease policy names the installer, the chart and the gateway as they exist" '
  ([.[] | select(.kind == "ValidatingAdmissionPolicy") | .spec.validations[].expression, .spec.matchConditions[]?.expression] | join(" ")) as $e
  | (if ($e | contains("'"'"'platform.agent-service-installer'"'"'")) and any(.[]; .kind == "ServiceAccount" and .metadata.name == "platform.agent-service-installer" and .metadata.namespace == "services") | not then "installer" else empty end),
    (if ($e | contains("system:serviceaccount:services:platform.agent-service-installer")) | not then "installer username" else empty end),
    (if ($e | contains("system:serviceaccount:agent-platform:gateway")) | not then "gateway username" else empty end),
    (if ($e | contains("chartRef.name == '"'"'agent-service'"'"'")) | not then "chart name" else empty end)' "$S"
# shellcheck disable=SC2016  # $names are jq variables
s4_check "the gateway may update Deployments only to restart them" '
  [.[] | select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "agent-platform-gateway-deployments")] as $p
  | if ($p | length) != 1 then "policy missing" else $p[0].spec
    | (if .matchConstraints.resourceRules != [{"apiGroups": ["apps"], "apiVersions": ["v1"], "resources": ["deployments"], "operations": ["UPDATE"]}] then "resourceRules \(.matchConstraints.resourceRules)" else empty end),
      (if ([.matchConditions[]?.expression] | join(" ") | contains("system:serviceaccount:agent-platform:gateway")) | not then "does not name the gateway" else empty end),
      (if any(.validations[]; .expression | contains("object.spec.template.spec == oldObject.spec.template.spec")) | not then "pod spec is not pinned" else empty end),
      (if any(.validations[]; .expression | contains("kubectl.kubernetes.io/restartedAt")) | not then "restart annotation not named" else empty end)
    end' "$S"
if grep -q '"kubectl.kubernetes.io/restartedAt"' "$REPO/gateway/internal/kube/client.go"; then echo "ok  the gateway restarts with the annotation the policy allows"
else echo "FAIL  gateway/internal/kube/client.go no longer sets kubectl.kubernetes.io/restartedAt (admission-policies.yaml allows only that)"; fail=1; fi
s4_check "Postgres: pinned by digest, at most 256Mi, reachable only from the gateway and services pods with the database label" '
  ([.[] | select(.kind == "StatefulSet" and .metadata.name == "postgres") | .spec.template.spec.containers[0]]
   | if length != 1 or (.[0].image | test("@sha256:[0-9a-f]{64}$") | not) or .[0].resources.limits.memory != "256Mi"
     then "StatefulSet postgres \(.[0].image) \(.[0].resources)" else empty end),
  ([.[] | select(.kind == "NetworkPolicy" and .metadata.name == "postgres-ingress") | .spec.ingress]
   | if . != [[{"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "gateway"}}},
                        {"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "services"}},
                         "podSelector": {"matchLabels": {"agent-platform/database": "true"}}}],
                "ports": [{"port": 5432, "protocol": "TCP"}]}]] then "postgres-ingress \(.)" else empty end)' "$S"
s4_check "the gateway starts without the step 4 Secrets (gateway-services, postgres-admin optional)" '
  .[] | select(.kind == "Deployment" and .metadata.name == "gateway") | .spec.template.spec.containers[0]
  | (.envFrom[] | select(.secretRef.name == "gateway-services" and .secretRef.optional != true) | "gateway-services not optional"),
    (.env[] | select(.valueFrom.secretKeyRef.name == "postgres-admin" and .valueFrom.secretKeyRef.optional != true) | "postgres-admin not optional")' "$s4/apps.json"
# Secret references in infra/services (Postgres) have a template, as for apps
# and agents above.
while read -r ns name key; do
  mapfile -t tmpl < <(grep -l -x "  name: $name" "${templates[@]}" | xargs -r grep -l -x "  namespace: $ns" || true)
  if [[ "${#tmpl[@]}" -ne 1 ]] || ! grep -Eq "^  $key:" "${tmpl[0]}"; then
    echo "FAIL  Secret $ns/$name key $key has no single *.example.yaml template"; fail=1
  else echo "ok  $ns/$name $key"; fi
done < <(jq -r -s '.[] | select(.spec.template.spec.containers?) | .metadata.namespace as $ns
  | .spec.template.spec.containers[].env[]? | .valueFrom.secretKeyRef? // empty | "\($ns) \(.name) \(.key)"' "$S" | sort -u)

step "step 4: every HelmRelease field of Flux ${S4_FLUX_VERSION} was reviewed by the admission policy"
if curl --http1.1 -fsSL -m 120 -o "$s4/flux.yaml" \
     "https://github.com/fluxcd/flux2/releases/download/${S4_FLUX_VERSION}/install.yaml"; then
  yaml_to_json < "$s4/flux.yaml" \
    | jq -r 'select(.kind == "CustomResourceDefinition" and .metadata.name == "helmreleases.helm.toolkit.fluxcd.io")
             | .spec.versions[] | select(.name == "v2") | .schema.openAPIV3Schema.properties.spec.properties | keys[]' \
    | sort > "$s4/crd-fields"
  jq -r -s '.[] | select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "agent-platform-services-helmreleases")
         | .metadata.annotations["agent-platform/helmrelease-spec-fields-reviewed"] | split(",")[] | gsub("\\s"; "")' "$S" \
    | sort > "$s4/reviewed"
  new="$(comm -23 "$s4/crd-fields" "$s4/reviewed")"
  if [[ ! -s "$s4/crd-fields" ]]; then echo "FAIL  HelmRelease CRD not found in Flux ${S4_FLUX_VERSION}"; fail=1
  elif [[ -n "$new" ]]; then
    echo "FAIL  HelmRelease .spec fields not reviewed in infra/services/admission-policies.yaml: ${new//$'\n'/, }"; fail=1
  else echo "ok  $(wc -l < "$s4/crd-fields") fields, all reviewed"; fi
else
  echo "FAIL  could not download the Flux ${S4_FLUX_VERSION} install manifest"; fail=1
fi

step "step 4: Traefik chart ${S4_TRAEFIK_CHART_VERSION} with the tailnet entry point: never on the public interface"
# k3s v1.36.7+k3s1 ships Rancher's repackage traefik-40.1.8+up40.1.0 (from
# k3s's manifests/traefik.yaml). Render upstream 40.1.0 with k3s's values and
# the HelmChartConfig's.
# On france01 the HelmChartConfig is a file on the node, copied in
# services/traefik-node-config.yaml (not applied by Flux).
yaml_to_json < "$INFRA/services/traefik-node-config.yaml" \
  | jq -r 'select(.kind == "HelmChartConfig" and .metadata.name == "traefik") | .spec.valuesContent' \
  | yq 'del(.image)' > "$s4/traefik-ours.yaml"
# (The image pin is dropped for the render: upstream chart 40.1.0 refuses a
# Traefik newer than 3.7.1, k3s's repackage does not, and the tag does not
# change which ports are published.)
if jq -e -s 'any(.[]; .kind == "HelmChartConfig")' "$S" >/dev/null; then
  echo "FAIL  infra/services renders a HelmChartConfig: k3s owns kube-system/traefik on this node"; fail=1
fi
cat > "$s4/traefik-k3s.yaml" <<'EOF'
# The values k3s v1.36.7+k3s1 sets (manifests/traefik.yaml), minus image and
# registry overrides.
providers:
  kubernetesIngress:
    publishedService:
      enabled: true
priorityClassName: "system-cluster-critical"
service:
  spec:
    ipFamilyPolicy: "PreferDualStack"
EOF
if helm template traefik traefik --repo https://traefik.github.io/charts --version "$S4_TRAEFIK_CHART_VERSION" \
     --namespace kube-system -f "$s4/traefik-k3s.yaml" -f "$s4/traefik-ours.yaml" > "$s4/traefik.yaml" 2>"$s4/err"; then
  yaml_to_json < "$s4/traefik.yaml" > "$s4/traefik.json"
  # shellcheck disable=SC2016
  s4_check "entry point tailnet: container port, no hostPort, not on the LoadBalancer; traefik-tailnet selects the pod" '
    ([.[] | select(.kind == "Deployment") | .spec.template] | first) as $t
    | ($t.spec.containers[0]) as $c
    | (if ([$c.ports[] | select(.name == "tailnet" and .containerPort == 8100 and (has("hostPort") | not))] | length) != 1
       then "container port tailnet: \($c.ports)" else empty end),
      (if ($c.args | index("--entryPoints.tailnet.address=:8100/tcp")) == null then "no --entryPoints.tailnet.address arg" else empty end),
      (.[] | select(.kind == "Service" and .spec.type == "LoadBalancer") | .spec.ports[]
       | select(.name == "tailnet" or .port == 8100 or .targetPort == "tailnet" or .targetPort == 8100) | "LoadBalancer Service exposes \(.)"),
      (.[] | select(.kind == "DaemonSet" or (.spec.template.spec.hostNetwork // false)) | "\(.kind) \(.metadata.name) on the host network"),
      ($s[] | select(.kind == "Service" and .metadata.name == "traefik-tailnet")
       | (if (.spec.selector | to_entries | all(.value == $t.metadata.labels[.key])) | not then "traefik-tailnet selector \(.spec.selector) does not match \($t.metadata.labels)" else empty end),
         (if .spec.type != "ClusterIP" or .spec.ports[0].targetPort != "tailnet" then "traefik-tailnet \(.spec)" else empty end))
  ' "$s4/traefik.json" "--slurpfile s $S"
  s4_check "the svc tailnet Ingress sends everything to traefik-tailnet" '
    [.[] | select(.kind == "Ingress" and .metadata.name == "svc-tailnet")]
    | if length != 1 or .[0].spec.ingressClassName != "tailscale" or .[0].spec.tls != [{"hosts": ["svc"]}]
         or .[0].spec.rules[0].http.paths[0].backend.service.name != "traefik-tailnet"
      then "Ingress svc-tailnet \(.)" else empty end' "$S"
else
  echo "FAIL  helm template traefik: $(cat "$s4/err")"; fail=1
fi

step "step 4: confinement against a live API server (scripts/test-confinement.sh)"
if command -v kube-apiserver >/dev/null && command -v etcd >/dev/null; then
  bash "$INFRA/scripts/test-confinement.sh" || fail=1
else
  echo "SKIPPED: kube-apiserver and etcd not on PATH (add nixpkgs#kubernetes nixpkgs#etcd)"
fi
rm -rf "$s4"
# ====================== end of step 4 block ===========================

echo
if [[ "$fail" -ne 0 ]]; then echo "VALIDATION FAILED"; exit 1; fi
echo "ALL CHECKS PASSED"
