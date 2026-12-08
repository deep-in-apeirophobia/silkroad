{{/*
Every value reaches a manifest through one of the helpers below or through
toJson/quote, so no value can add YAML structure. values.schema.json already
refuses anything outside the contract; the checks here repeat the ones that
object names and arithmetic depend on, in case schema validation is ever
skipped (the admission policy forbids disableSchemaValidation).
*/}}

{{- define "svc.name" -}}
{{- $n := required "name is required" .Values.name -}}
{{- if not (kindIs "string" $n) -}}{{- fail "name must be a string" -}}{{- end -}}
{{- if not (regexMatch "^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$" $n) -}}
{{- fail (printf "name %q does not match ^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$" $n) -}}
{{- end -}}
{{- if has $n (list "healthz" "metrics" "postgres" "kustomization") -}}{{- fail (printf "name %q is reserved" $n) -}}{{- end -}}
{{- if ne .Release.Name $n -}}
{{- fail (printf "release name %q must equal values.name %q" .Release.Name $n) -}}
{{- end -}}
{{- if ne .Release.Namespace "services" -}}
{{- fail (printf "agent services install into namespace services, not %q" .Release.Namespace) -}}
{{- end -}}
{{- $n -}}
{{- end -}}

{{- define "svc.port" -}}
{{- $p := required "port is required" .Values.port -}}
{{- if not (or (kindIs "float64" $p) (kindIs "int" $p) (kindIs "int64" $p)) -}}{{- fail "port must be an integer" -}}{{- end -}}
{{- $p = int64 $p -}}
{{- if or (lt $p 1024) (gt $p 65535) -}}{{- fail (printf "port %d is outside 1024-65535" $p) -}}{{- end -}}
{{- $p -}}
{{- end -}}

{{/* Memory limit and request per size. Limits count against the 1Gi quota. */}}
{{- define "svc.memory" -}}
{{- $size := .Values.size | default "small" -}}
{{- if eq $size "small" -}}{"limit":"64Mi","request":"32Mi"}
{{- else if eq $size "medium" -}}{"limit":"256Mi","request":"128Mi"}
{{- else -}}{{- fail (printf "size %q is not small or medium" $size) -}}
{{- end -}}
{{- end -}}

{{- define "svc.selectorLabels" -}}
app.kubernetes.io/name: {{ include "svc.name" . | quote }}
app.kubernetes.io/instance: {{ include "svc.name" . | quote }}
{{- end -}}

{{- define "svc.labels" -}}
{{ include "svc.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: agent-services
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
agent-platform/service: {{ include "svc.name" . | quote }}
{{- end -}}

{{/* Keys of Secret svc-<name> that the pod reads, in a stable order. */}}
{{- define "svc.secretKeys" -}}
{{- $keys := list -}}
{{- range (.Values.secrets | default list) -}}
{{- if not (regexMatch "^[A-Z][A-Z0-9_]*$" .) -}}{{- fail (printf "secret key %q does not match ^[A-Z][A-Z0-9_]*$" .) -}}{{- end -}}
{{- $keys = append $keys . -}}
{{- end -}}
{{- if .Values.database -}}{{- $keys = append $keys "DATABASE_URL" -}}{{- end -}}
{{- $keys | uniq | sortAlpha | toJson -}}
{{- end -}}
