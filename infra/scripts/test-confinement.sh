#!/usr/bin/env bash
# Step 4 confinement, tested against a real API server: the RBAC in
# infra/services/rbac.yaml and the admission policies in
# infra/services/admission-policies.yaml, with hostile requests made as the
# accounts that would make them on the cluster (impersonation).
#
# Starts a throwaway etcd and kube-apiserver on 127.0.0.1 (no kubelet, no
# controllers, nothing leaves this machine except the downloads below), loads
# the pinned Flux CRDs and the Traefik CRDs, applies infra/services, and then:
#
#   - as Flux's services-reconciler: a valid HelmRelease is accepted; other
#     kinds, other namespaces, cluster-scoped objects, and every hostile
#     HelmRelease shape are refused;
#   - as platform.agent-service-installer: `helm install` of the chart works
#     (so the Role is enough and Helm's release Secrets pass the policy);
#     RBAC objects, other namespaces and non-Helm Secrets are refused;
#   - as the gateway: Secrets svc-* (Opaque) only; reads as the contract says;
#     in agent-platform, only the names on the users' certificate
#     (infra/apps/pages/public-user-cert.yaml);
#   - a privileged Pod in services is refused by Pod Security.
#
# Needs kube-apiserver and etcd (nix shell nixpkgs#kubernetes nixpkgs#etcd),
# kubectl, helm, kustomize (or kubectl kustomize), openssl, curl, jq, yq, and network
# access for the Flux install manifest and the Traefik chart. validate.sh runs
# it when kube-apiserver and etcd are on the PATH.

set -euo pipefail

INFRA="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
FLUX_VERSION="${FLUX_VERSION:-v2.10.1}"
TRAEFIK_CHART_VERSION="${TRAEFIK_CHART_VERSION:-40.1.0}"
# For its CRDs. The node's cert-manager is not managed by this repository.
CERT_MANAGER_VERSION="${CERT_MANAGER_VERSION:-v1.19.2}"

for t in kube-apiserver etcd kubectl helm openssl curl jq yq; do
  command -v "$t" >/dev/null || { echo "missing $t"; exit 2; }
done
render() {
  if command -v kustomize >/dev/null; then kustomize build "$1"; else kubectl kustomize "$1"; fi
}

work="$(mktemp -d)"
pids=()
cleanup() {
  # API server first: it does not exit while etcd is gone.
  local i
  for (( i=${#pids[@]}-1; i>=0; i-- )); do
    kill "${pids[i]}" 2>/dev/null || true
    timeout 20 tail --pid "${pids[i]}" -f /dev/null 2>/dev/null || kill -9 "${pids[i]}" 2>/dev/null || true
  done
  rm -rf "$work"
}
trap cleanup EXIT

port() { echo $(( 20000 + RANDOM % 20000 )); }
etcd_port="$(port)"; peer_port="$(port)"; api_port="$(port)"

etcd --data-dir "$work/etcd" \
  --listen-client-urls "http://127.0.0.1:$etcd_port" --advertise-client-urls "http://127.0.0.1:$etcd_port" \
  --listen-peer-urls "http://127.0.0.1:$peer_port" --initial-advertise-peer-urls "http://127.0.0.1:$peer_port" \
  --initial-cluster "default=http://127.0.0.1:$peer_port" \
  > "$work/etcd.log" 2>&1 &
pids+=($!)

openssl genrsa -out "$work/sa.key" 2048 2>/dev/null
openssl rsa -in "$work/sa.key" -pubout -out "$work/sa.pub" 2>/dev/null
token="$(openssl rand -hex 16)"
echo "$token,admin,admin,\"system:masters\"" > "$work/tokens.csv"

kube-apiserver \
  --etcd-servers "http://127.0.0.1:$etcd_port" \
  --bind-address 127.0.0.1 --secure-port "$api_port" --cert-dir "$work/certs" \
  --token-auth-file "$work/tokens.csv" --authorization-mode RBAC \
  --service-account-issuer https://kubernetes.default.svc \
  --service-account-key-file "$work/sa.pub" --service-account-signing-key-file "$work/sa.key" \
  --service-cluster-ip-range 10.43.0.0/16 \
  > "$work/apiserver.log" 2>&1 &
pids+=($!)

export KUBECONFIG="$work/kubeconfig"
kubectl config set-cluster t --server "https://127.0.0.1:$api_port" --insecure-skip-tls-verify=true >/dev/null
kubectl config set-credentials admin --token "$token" >/dev/null
kubectl config set-context t --cluster t --user admin >/dev/null
kubectl config use-context t >/dev/null

for _ in $(seq 1 120); do
  kubectl get --raw /readyz >/dev/null 2>&1 && break
  sleep 0.5
done
kubectl get --raw /readyz >/dev/null || { tail -30 "$work/apiserver.log"; echo "API server did not start"; exit 1; }

echo "# CRDs: Flux $FLUX_VERSION, Traefik chart $TRAEFIK_CHART_VERSION"
curl --http1.1 -fsSL -m 120 -o "$work/flux.yaml" \
  "https://github.com/fluxcd/flux2/releases/download/$FLUX_VERSION/install.yaml"
kubectl create namespace flux-system >/dev/null
# Only the CRDs: no controllers run here.
awk 'BEGIN{RS="\n---\n"; ORS="\n---\n"} /\nkind: CustomResourceDefinition\n/' "$work/flux.yaml" > "$work/flux-crds.yaml"
kubectl apply --server-side -f "$work/flux-crds.yaml" >/dev/null
(cd "$work" && helm pull traefik --repo https://traefik.github.io/charts --version "$TRAEFIK_CHART_VERSION" --untar)
kubectl apply --server-side -f "$work/traefik/crds/" >/dev/null
curl --http1.1 -fsSL -m 120 -o "$work/cert-manager.yaml" \
  "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.crds.yaml"
kubectl apply --server-side -f "$work/cert-manager.yaml" >/dev/null
kubectl wait --for condition=Established crd --all --timeout 60s >/dev/null

echo "# applying infra/services (owner placeholders filled with test values)"
kubectl create namespace agent-platform >/dev/null
render "$INFRA/services" \
  | sed -e 's#REPLACE_ME_NODE_PUBLIC_IP/32#203.0.113.7/32#' -e 's#REPLACE_ME_GITHUB_OWNER#owner#g' \
        -e "/spec.values.image.startsWith(p)/s#\\[[^]]*\\]#['ghcr.io/owner/']#" \
  > "$work/services.yaml"
# The second expression swaps the deployment's allowed image prefixes for the
# test's one. k3s-only kind (HelmChartConfig) has no CRD here, and a
# SOPS-encrypted Secret cannot be applied without Flux's decryption.
kubectl apply --server-side -f "$work/services.yaml" 2>&1 | grep -v 'no matches for kind "HelmChartConfig"' \
  | grep -v '\.sops: field not declared in schema' \
  | grep -iE 'error|denied|forbidden' && { echo "applying infra/services failed"; exit 1; }
kubectl apply --server-side -n agent-platform -f "$INFRA/user-apps/certificate.yaml" \
  -f "$INFRA/apps/pages/public-user-cert.yaml" >/dev/null
for _ in $(seq 1 20); do   # policies take a moment to become active
  kubectl get validatingadmissionpolicies.admissionregistration.k8s.io agent-platform-services-helmreleases \
    -o jsonpath='{.status.typeChecking}' >/dev/null 2>&1 && break
  sleep 0.5
done
sleep 2
# No controller-manager runs here, so nothing fills in the quota's usage, and
# quota admission refuses everything it counts while usage is unknown. Start
# it at zero; admission keeps it up to date from then on.
kubectl get resourcequota platform.quota -n services -o json \
  | jq '.status = {hard: .spec.hard, used: (.spec.hard | map_values("0"))}' \
  | kubectl replace --subresource status -f - >/dev/null

fail=0
as_reconciler=(--as system:serviceaccount:flux-system:services-reconciler)
as_installer=(--as system:serviceaccount:services:platform.agent-service-installer)
as_gateway=(--as system:serviceaccount:agent-platform:gateway)

# expect allow|deny|deny~<regex> <description> <kubectl args...>
# deny~<regex>: refused, and the error matches <regex> (the right layer refused it).
expect() {
  local want="$1" what="$2" pat=""; shift 2
  if [[ "$want" == deny~* ]]; then pat="${want#deny~}"; want=deny; fi
  local out rc=0
  out="$(kubectl "$@" 2>&1)" || rc=$?
  if [[ "$want" == allow && "$rc" -eq 0 ]] || [[ "$want" == deny && "$rc" -ne 0 && "$out" =~ $pat ]]; then
    printf 'ok    %-5s %s\n' "$want" "$what"
    if [[ "$want" == deny ]]; then printf '        %s\n' "$(echo "$out" | grep -m1 -oE '(denied|forbidden|Forbidden|invalid|Invalid).*' | cut -c1-150)"; fi
  else
    printf 'FAIL  %-5s %s\n        %s\n' "$want" "$what" "${out//$'\n'/ }"; fail=1
  fi
}

# The HelmRelease example from docs/deploy-api.md ("The HelmRelease file"), as
# JSON: the tests start from the contract itself, so the doc and the policy
# cannot drift apart.
REPO="$(cd "$INFRA/.." && pwd)"
contract_hr="$(awk '/^### The HelmRelease file/ {f=1} f && /^```yaml/ {y=1; next} y && /^```/ {exit} y' \
  "$REPO/docs/deploy-api.md")"
if yq --version 2>&1 | grep -q mikefarah; then contract_hr="$(yq -o=json -I=0 . <<<"$contract_hr")"
else contract_hr="$(yq -c . <<<"$contract_hr")"; fi
[[ "$(jq -r .kind <<<"$contract_hr")" == HelmRelease ]] || { echo "no HelmRelease example in docs/deploy-api.md"; exit 1; }

# hr <name> [jq filter]: the contract's HelmRelease renamed to <name>, with an
# allowed image, then the filter.
hr() {
  local name="$1" patch="${2:-.}"
  jq --arg name "$name" '.metadata.name = $name | .spec.values.name = $name
    | .spec.values.image = "ghcr.io/owner/thing:abc"' <<<"$contract_hr" | jq "$patch"
}

echo
echo "## Flux reconciler of the services repository"
expect allow "valid HelmRelease (the contract's shape)" "${as_reconciler[@]}" create -f <(hr good) -o name
expect allow "update it (new values, restart annotations)" "${as_reconciler[@]}" apply --server-side --field-manager t -f <(hr good '.spec.values.size = "medium" | .metadata.annotations = {"reconcile.fluxcd.io/requestedAt": "1", "reconcile.fluxcd.io/forceAt": "1"}')
expect allow "make it public at an allowed host" "${as_reconciler[@]}" apply --server-side --force-conflicts --field-manager t -f <(hr good '.spec.values.public_host = "good.atrin.dev"')
expect allow "delete it (prune)" "${as_reconciler[@]}" delete helmrelease.helm.toolkit.fluxcd.io -n services good
expect deny "ConfigMap in services (not a HelmRelease)" "${as_reconciler[@]}" create configmap x -n services
expect deny "Deployment in services" "${as_reconciler[@]}" create deployment x -n services --image=nginx
expect deny "HelmRelease in flux-system" "${as_reconciler[@]}" create -f <(hr good '.metadata.namespace = "flux-system"')
expect deny "ClusterRoleBinding to cluster-admin" "${as_reconciler[@]}" create clusterrolebinding x --clusterrole cluster-admin --serviceaccount services:x
expect deny "Namespace" "${as_reconciler[@]}" create namespace x
expect deny "Flux Kustomization in services" "${as_reconciler[@]}" create -f <(jq -n '{apiVersion: "kustomize.toolkit.fluxcd.io/v1", kind: "Kustomization", metadata: {name: "x", namespace: "services"}, spec: {interval: "1m", prune: false, sourceRef: {kind: "GitRepository", name: "flux-system", namespace: "flux-system"}}}')
expect deny "HelmRepository in services" "${as_reconciler[@]}" create -f <(jq -n '{apiVersion: "source.toolkit.fluxcd.io/v1", kind: "HelmRepository", metadata: {name: "x", namespace: "services"}, spec: {url: "https://example.com", interval: "1m"}}')
expect deny "Secret in services" "${as_reconciler[@]}" create secret generic x -n services --from-literal a=b

hostile=(
  "chart from another source (spec.chart)|del(.spec.chartRef) | .spec.chart = {spec: {chart: \"evil\", sourceRef: {kind: \"HelmRepository\", name: \"evil\", namespace: \"flux-system\"}}}"
  "chartRef to another HelmChart|.spec.chartRef.name = \"tailscale-operator\""
  "chartRef in another namespace|.spec.chartRef.namespace = \"services\""
  "chartRef to an OCIRepository|.spec.chartRef = {kind: \"OCIRepository\", name: \"agent-service\", namespace: \"flux-system\"}"
  "no serviceAccountName (helm-controller would act as itself)|del(.spec.serviceAccountName)"
  "serviceAccountName of another account|.spec.serviceAccountName = \"default\""
  "targetNamespace kube-system|.spec.targetNamespace = \"kube-system\""
  "storageNamespace|.spec.storageNamespace = \"agent-platform\""
  "releaseName of another service|.spec.releaseName = \"victim\""
  "kubeConfig from a Secret|.spec.kubeConfig = {secretRef: {name: \"svc-victim\"}}"
  "valuesFrom another service's Secret|.spec.valuesFrom = [{kind: \"Secret\", name: \"svc-victim\", valuesKey: \"DATABASE_URL\", targetPath: \"env.STOLEN\"}]"
  "valuesFrom the pull secret|.spec.valuesFrom = [{kind: \"Secret\", name: \"platform.ghcr-pull\"}]"
  "postRenderers patch|.spec.postRenderers = [{kustomize: {patches: [{patch: \"[]\", target: {kind: \"Deployment\"}}]}}]"
  "commonMetadata labels|.spec.commonMetadata = {labels: {\"agent-platform/database\": \"true\"}}"
  "dependsOn|.spec.dependsOn = [{name: \"x\"}]"
  "test hooks|.spec.test = {enable: true}"
  "install without disableTakeOwnership (could adopt platform objects)|.spec.install = {}"
  "upgrade with disableTakeOwnership false|.spec.upgrade.disableTakeOwnership = false"
  "install.disableSchemaValidation|.spec.install.disableSchemaValidation = true"
  "upgrade.disableSchemaValidation|.spec.upgrade.disableSchemaValidation = true"
  "upgrade.disableOpenAPIValidation|.spec.upgrade.disableOpenAPIValidation = true"
  "values.name of another service|.spec.values.name = \"victim\""
  "values.name not a string|.spec.values.name = [\"good\"]"
  "no values|del(.spec.values)"
  "image outside the allow list|.spec.values.image = \"docker.io/library/alpine:3\""
  "image prefix trick|.spec.values.image = \"ghcr.io/owner.evil.example/x:1\""
  "image not a string|.spec.values.image = {repository: \"ghcr.io/owner/x\"}"
  "public_host of the share host|.spec.values.public_host = \"share.atrin.dev\""
  "public_host of the subdomain shares|.spec.values.public_host = \"tinyapps.atrin.dev\""
  "public_host of a zone apex|.spec.values.public_host = \"atrin.dev\""
  "public_host outside the allowed domains|.spec.values.public_host = \"x.evil.example\""
  "public_host suffix trick|.spec.values.public_host = \"xatrin.dev\""
  "public_host two levels down|.spec.values.public_host = \"a.b.atrin.dev\""
  "public_host with a matcher|.spec.values.public_host = \"x.atrin.dev\`) or PathPrefix(\`/\""
  "public_host not a string|.spec.values.public_host = [\"x.atrin.dev\"]"
  "interval 1s|.spec.interval = \"1s\""
)
for h in "${hostile[@]}"; do
  expect "deny~agent-platform-services-helmreleases" "HelmRelease: ${h%%|*}" "${as_reconciler[@]}" create -f <(hr good "${h#*|}")
done
expect deny "HelmRelease named like a reserved word" "${as_reconciler[@]}" create -f <(hr postgres)
expect deny "HelmRelease with a dotted name" "${as_reconciler[@]}" create -f <(hr platform.quota)

echo
echo "## release installer (helm-controller impersonates it)"
if helm install thing "$INFRA/charts/agent-service" -n services \
     --kube-as-user system:serviceaccount:services:platform.agent-service-installer \
     -f "$INFRA/charts/agent-service/test-values/valid/full.yaml" >"$work/helm.log" 2>&1; then
  echo "ok    allow helm install thing (Role suffices; release Secret passes the policy)"
  kubectl get secret -n services -l owner=helm,name=thing -o jsonpath='{range .items[*]}        {.metadata.name} {.type}{"\n"}{end}'
else
  echo "FAIL  allow helm install thing"; sed 's/^/        /' "$work/helm.log"; fail=1
fi
if helm upgrade thing "$INFRA/charts/agent-service" -n services \
     --kube-as-user system:serviceaccount:services:platform.agent-service-installer \
     -f "$INFRA/charts/agent-service/test-values/valid/public.yaml" >"$work/helm.log" 2>&1; then
  echo "ok    allow helm upgrade thing (now public; volume removed: PVC kept)"
  kubectl get pvc -n services thing-data -o name | sed 's/^/        /'
else
  echo "FAIL  allow helm upgrade thing"; sed 's/^/        /' "$work/helm.log"; fail=1
fi
expect "deny~agent-platform-installer-secrets" "Secret that is not a Helm release record" "${as_installer[@]}" create secret generic svc-thing -n services --from-literal A=b
expect deny "Role in services" "${as_installer[@]}" create role x -n services --verb get --resource pods
expect deny "RoleBinding in services" "${as_installer[@]}" create rolebinding x -n services --clusterrole admin --serviceaccount services:thing
expect deny "ClusterRole" "${as_installer[@]}" create clusterrole x --verb get --resource pods
expect deny "Deployment in agent-platform" "${as_installer[@]}" create deployment x -n agent-platform --image=nginx
expect deny "token for a ServiceAccount" "${as_installer[@]}" create token thing -n services
expect deny "pods/exec" "${as_installer[@]}" auth can-i create pods/exec -n services --quiet

echo
echo "## gateway"
expect allow "create Secret svc-thing (Opaque)" "${as_gateway[@]}" create secret generic svc-thing -n services --from-literal STRIPE_KEY=x
expect allow "update Secret svc-thing" "${as_gateway[@]}" apply --server-side --force-conflicts --field-manager t -f <(kubectl create secret generic svc-thing -n services --from-literal STRIPE_KEY=y --dry-run=client -o json)
expect allow "get Secret svc-thing" "${as_gateway[@]}" get secret svc-thing -n services -o name
expect "deny~agent-platform-gateway-secrets" "Secret named otherwise" "${as_gateway[@]}" create secret generic other -n services --from-literal a=b
expect deny "Secret svc-x of type service-account-token" "${as_gateway[@]}" create -f <(jq -n '{apiVersion: "v1", kind: "Secret", metadata: {name: "svc-x", namespace: "services", annotations: {"kubernetes.io/service-account.name": "platform.agent-service-installer"}}, type: "kubernetes.io/service-account-token"}')
expect deny "Secret svc-x of type dockerconfigjson" "${as_gateway[@]}" create secret docker-registry svc-x -n services --docker-server x --docker-username x --docker-password x
kubectl create secret generic platform.ghcr-pull -n services --from-literal a=b >/dev/null
expect "deny~agent-platform-gateway-secrets" "delete platform.ghcr-pull" "${as_gateway[@]}" delete secret platform.ghcr-pull -n services
expect deny "delete a Helm release record" "${as_gateway[@]}" delete secret sh.helm.release.v1.thing.v1 -n services
expect deny "list Secrets in services" "${as_gateway[@]}" get secrets -n services
expect deny "Secret in agent-platform" "${as_gateway[@]}" create secret generic svc-thing -n agent-platform --from-literal a=b
expect allow "delete Secret svc-thing" "${as_gateway[@]}" delete secret svc-thing -n services
expect allow "read HelmReleases" "${as_gateway[@]}" get helmreleases.helm.toolkit.fluxcd.io -n services
expect deny "write HelmReleases" "${as_gateway[@]}" create -f <(hr good)
expect allow "read Deployments" "${as_gateway[@]}" get deployments -n services
expect deny "patch a Deployment" "${as_gateway[@]}" patch deployment thing -n services -p '{"spec":{"replicas":0}}'
expect allow "read pods and logs (can-i)" "${as_gateway[@]}" auth can-i get pods/log -n services --quiet
expect allow "read events" "${as_gateway[@]}" get events -n services
expect deny "pods/exec (can-i)" "${as_gateway[@]}" auth can-i create pods/exec -n services --quiet
expect allow "delete the kept volume (purge)" "${as_gateway[@]}" delete pvc thing-data -n services --wait=false
expect deny "anything in kube-system (can-i)" "${as_gateway[@]}" auth can-i get secrets -n kube-system --quiet

# cert <jq filter>: the users' certificate as the gateway sees it, changed.
cert() { kubectl get certificate pages-public-user-tls -n agent-platform -o json | jq "$1 | {spec}"; }
patch_cert() {  # patch_cert <want> <description> <jq filter>
  expect "$1" "certificate: $2" "${as_gateway[@]}" patch certificate pages-public-user-tls -n agent-platform --type merge -p "$(cert "$3")"
}
own="deny~agent-platform-gateway-certificate"
patch_cert allow "add a Telegram user's app" '.spec.dnsNames += ["test.1234567.tinyapps.atrin.dev"]'
patch_cert allow "add a Bluesky user's app" '.spec.dnsNames += ["test.ewvi7nxzyoun6zhxrhs64oiz.tinyapps.atrin.dev"]'
patch_cert allow "add an app under a readable name" '.spec.dnsNames += ["test.my-name.tinyapps.atrin.dev"]'
patch_cert allow "remove an app" '.spec.dnsNames -= ["test.1234567.tinyapps.atrin.dev"]'
patch_cert "$own" "a host of the owner's" '.spec.dnsNames += ["atrin.dev"]'
patch_cert "$own" "one level below the domain" '.spec.dnsNames += ["hello.tinyapps.atrin.dev"]'
patch_cert "$own" "a name Let's Encrypt refuses (my--app)" '.spec.dnsNames += ["my--app.1234567.tinyapps.atrin.dev"]'
patch_cert "$own" "such a name for a user (my--name)" '.spec.dnsNames += ["test.my--name.tinyapps.atrin.dev"]'
patch_cert "$own" "three levels below the domain" '.spec.dnsNames += ["a.test.my-name.tinyapps.atrin.dev"]'
for m in '{"annotations":{"acme.cert-manager.io/http01-override-ingress-name":"x"}}' '{"labels":{"a":"b"}}' '{"finalizers":["a.example/b"]}'; do
  expect "$own" "certificate: metadata $m" "${as_gateway[@]}" patch certificate pages-public-user-tls -n agent-platform --type merge -p "{\"metadata\":$m}"
done
patch_cert "$own" "a wildcard" '.spec.dnsNames += ["*.1234567.tinyapps.atrin.dev"]'
patch_cert "$own" "no names" '.spec.dnsNames = []'
patch_cert "$own" "write to another Secret" '.spec.secretName = "gateway-env"'
patch_cert "$own" "another issuer" '.spec.issuerRef.name = "other"'
patch_cert "$own" "a new field (secretTemplate)" '.spec.secretTemplate = {labels: {a: "b"}}'
expect deny "another certificate" "${as_gateway[@]}" patch certificate pages-public-tls -n agent-platform --type merge -p '{"spec":{"dnsNames":["x.1.tinyapps.atrin.dev"]}}'
expect deny "delete the certificate" "${as_gateway[@]}" delete certificate pages-public-user-tls -n agent-platform
expect deny "read Secrets in agent-platform" "${as_gateway[@]}" get secret pages-public-user-tls -n agent-platform

echo
echo "## namespace services"
# No ServiceAccount controller here: create "default" so the Pod reaches Pod Security.
kubectl create serviceaccount default -n services >/dev/null
expect "deny~PodSecurity" "hostNetwork Pod (Pod Security restricted)" create -f <(jq -n '{apiVersion: "v1", kind: "Pod", metadata: {name: "p", namespace: "services"}, spec: {hostNetwork: true, containers: [{name: "c", image: "x"}]}}')
expect "deny~exceeded quota" "NodePort Service (quota 0)" create service nodeport x -n services --tcp 80:80
pod() {  # pod <name> <memory limit>: a Pod that passes Pod Security restricted
  jq -n --arg n "$1" --arg m "$2" '{apiVersion: "v1", kind: "Pod", metadata: {name: $n, namespace: "services"},
    spec: {securityContext: {runAsNonRoot: true, runAsUser: 65532, seccompProfile: {type: "RuntimeDefault"}},
      containers: [{name: "c", image: "x", resources: {limits: {memory: $m}},
        securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: ["ALL"]}}}]}}'
}
expect "deny~maximum memory usage" "Pod over the 256Mi per-container maximum (LimitRange)" create -f <(pod big 512Mi)
expect allow "Pod without limits gets the 64Mi default" create -f <(pod dflt "" | jq 'del(.spec.containers[0].resources)')
lim="$(kubectl get pod dflt -n services -o jsonpath='{.spec.containers[0].resources.limits.memory}')"
if [[ "$lim" == 64Mi ]]; then echo "ok          default limit is $lim"; else echo "FAIL        default limit is '$lim'"; fail=1; fi
for i in 1 2 3; do expect allow "Pod q$i, 256Mi (quota)" create -f <(pod "q$i" 256Mi); done
expect allow "Pod q4, 192Mi: 64 + 3 x 256 + 192 = 1Gi" create -f <(pod q4 192Mi)
expect "deny~exceeded quota" "one more Pod over the 1Gi quota" create -f <(pod q5 64Mi)

echo
if [[ "$fail" -ne 0 ]]; then echo "CONFINEMENT TESTS FAILED"; exit 1; fi
echo "CONFINEMENT TESTS PASSED"
