{{/*
Infrastructure abstraction helpers.

Phase 2 reads the new public values API (`matrix.*`, `gateway.*`, `storage.*`).
The Higress dependency still consumes top-level `higress:` values because the
dependency name remains `higress`; `gateway.higress.enabled` is only the
materialized condition flag.
*/}}

{{- define "agentteams.matrix.internalURL" -}}
{{- if and (eq .Values.matrix.provider "tuwunel") (eq .Values.matrix.mode "managed") -}}
{{- include "agentteams.tuwunel.internalURL" . -}}
{{- else -}}
{{- .Values.matrix.internalURL | default "" -}}
{{- end -}}
{{- end }}

{{- define "agentteams.matrix.serverName" -}}
{{- if and (eq .Values.matrix.provider "tuwunel") (eq .Values.matrix.mode "managed") -}}
{{- include "agentteams.tuwunel.serverName" . -}}
{{- else -}}
{{- .Values.matrix.serverName | default "" -}}
{{- end -}}
{{- end }}

{{- define "agentteams.gateway.publicURL" -}}
{{- required "gateway.publicURL is required" .Values.gateway.publicURL -}}
{{- end }}

{{- define "agentteams.gateway.internalURL" -}}
{{- if and (eq .Values.gateway.provider "higress") (eq .Values.gateway.mode "managed") -}}
{{- include "agentteams.higress.gatewayURL" . -}}
{{- else if eq .Values.gateway.provider "ai-gateway" -}}
{{/* External APIG: workers reach the gateway via its public URL. */ -}}
{{- include "agentteams.gateway.publicURL" . -}}
{{- else -}}
{{- fail (printf "unsupported gateway combination %s/%s" .Values.gateway.provider .Values.gateway.mode) -}}
{{- end -}}
{{- end }}

{{- define "agentteams.gateway.adminURL" -}}
{{- if and (eq .Values.gateway.provider "higress") (eq .Values.gateway.mode "managed") -}}
{{- include "agentteams.higress.consoleURL" . -}}
{{- else if eq .Values.gateway.provider "ai-gateway" -}}
{{/* APIG does not expose a console URL from within the cluster: the
     controller talks to it via the regional Aliyun OpenAPI endpoint, so
     no admin URL is meaningful here. Leave empty to mean "unset" and let
     callers decide whether to guard emission of AGENTTEAMS_AI_GATEWAY_ADMIN_URL. */ -}}
{{- else -}}
{{- fail (printf "unsupported gateway admin combination %s/%s" .Values.gateway.provider .Values.gateway.mode) -}}
{{- end -}}
{{- end }}

{{- define "agentteams.gateway.higress.enabled" -}}
{{- if and (eq .Values.gateway.provider "higress") (eq .Values.gateway.mode "managed") -}}true{{- else -}}false{{- end -}}
{{- end }}

{{- define "agentteams.storage.endpoint" -}}
{{- if and (eq .Values.storage.provider "minio") (eq .Values.storage.mode "managed") -}}
{{- include "agentteams.minio.internalURL" . -}}
{{- else if eq .Values.storage.provider "oss" -}}
{{/* External OSS: the authoritative endpoint is returned by the
     credential-provider sidecar alongside each STS token. If the chart
     user supplies an override (storage.oss.endpoint) we honour it so that
     worker scripts can hard-code mc hosts when the provider isn't
     reachable from the worker network (rare). */ -}}
{{- .Values.storage.oss.endpoint | default "" -}}
{{- else if and (eq .Values.storage.provider "s3") (eq .Values.storage.mode "existing") -}}
{{/* External S3-compatible backend (e.g. RustFS): the endpoint is a
     deployment-time static value supplied by the chart user. */ -}}
{{- .Values.storage.s3.endpoint -}}
{{- else -}}
{{- fail (printf "unsupported storage combination %s/%s" .Values.storage.provider .Values.storage.mode) -}}
{{- end -}}
{{- end }}

{{/* S3 provider: name of the Secret holding the root/admin credentials
     (user-supplied existingSecret, or the chart-rendered one for inline
     dev credentials). */}}
{{- define "agentteams.storage.s3.secretName" -}}
{{- if .Values.storage.s3.existingSecret -}}
{{- .Values.storage.s3.existingSecret -}}
{{- else -}}
{{- printf "%s-s3" (include "agentteams.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end }}

{{- define "agentteams.storage.s3.accessKeyKey" -}}
{{- .Values.storage.s3.accessKeySecretKey | default "accesskey" -}}
{{- end }}

{{- define "agentteams.storage.s3.secretKeyKey" -}}
{{- .Values.storage.s3.secretKeySecretKey | default "secretkey" -}}
{{- end }}

{{- define "agentteams.storage.bucket" -}}
{{- required "storage.bucket is required" .Values.storage.bucket -}}
{{- end }}

{{- define "agentteams.storage.remoteRoot" -}}
{{- printf "agentteams/%s" (include "agentteams.storage.bucket" .) -}}
{{- end }}

{{- define "agentteams.storage.adminSecretName" -}}
{{- if and (eq .Values.storage.provider "minio") (eq .Values.storage.mode "managed") -}}
{{- include "agentteams.minio.fullname" . -}}
{{- end -}}
{{- end }}

{{- define "agentteams.storage.adminAccessKeyKey" -}}
{{- if and (eq .Values.storage.provider "minio") (eq .Values.storage.mode "managed") -}}MINIO_ROOT_USER{{- end -}}
{{- end }}

{{- define "agentteams.storage.adminSecretKeyKey" -}}
{{- if and (eq .Values.storage.provider "minio") (eq .Values.storage.mode "managed") -}}MINIO_ROOT_PASSWORD{{- end -}}
{{- end }}

{{- define "agentteams.manager.spec" -}}
{{- if .Values.manager.subscription -}}
{{- $key := "" -}}
{{- if and (eq .Values.manager.runtime "codex") (eq .Values.manager.subscription "chatgpt") -}}
{{- $key = "AGENTTEAMS_K8S_CODEX_ACCOUNT_IMAGE" -}}
{{- else if and (eq .Values.manager.runtime "antigravity") (eq .Values.manager.subscription "google-ai") -}}
{{- $key = "AGENTTEAMS_K8S_ANTIGRAVITY_IMAGE" -}}
{{- else -}}
{{- fail "Unsupported Manager runtime and subscription pair" -}}
{{- end -}}
{{- $env := .Values.controller.env | default dict -}}
{{- if not (index $env $key) -}}{{ fail (printf "Set controller.env.%s for Manager subscription" $key) }}{{- end -}}
{{- if not (or $env.AGENTTEAMS_K8S_ACCOUNT_STORAGE_CLASS $env.AGENTTEAMS_K8S_CODEX_ACCOUNT_STORAGE_CLASS) -}}{{ fail "Set controller.env.AGENTTEAMS_K8S_ACCOUNT_STORAGE_CLASS for Manager subscription" }}{{- end -}}
{{- dict "runtime" .Values.manager.runtime "subscription" .Values.manager.subscription "model" "" "resources" .Values.manager.resources | toJson -}}
{{- else -}}
{{- $spec := dict
  "model" (.Values.manager.model | default .Values.credentials.defaultModel)
  "runtime" (.Values.manager.runtime | default "qwenpaw")
  "image" (include "agentteams.manager.image" .)
  "resources" .Values.manager.resources
-}}
{{- $spec | toJson -}}
{{- end -}}
{{- end }}
