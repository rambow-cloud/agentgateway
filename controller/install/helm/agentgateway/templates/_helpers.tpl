{{/*
Expand the name of the chart.
*/}}
{{- define "agentgateway.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "agentgateway.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "agentgateway.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "agentgateway.labels" -}}
helm.sh/chart: {{ include "agentgateway.chart" . }}
{{ include "agentgateway.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- with .Values.commonLabels | default dict }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "agentgateway.selectorLabels" -}}
agentgateway: agentgateway
app.kubernetes.io/name: {{ include "agentgateway.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "agentgateway.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "agentgateway.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Validate validation level and return the validated value.
Supported values: "standard" or "strict" (case-insensitive).
*/}}
{{- define "agentgateway.validationLevel" -}}
{{- $level := .Values.validation.level | lower | trimAll " " -}}
{{- if or (eq $level "standard") (eq $level "strict") -}}
{{- $level -}}
{{- else -}}
{{- printf "ERROR: Invalid validation.level '%s'. Must be 'standard' or 'strict' (case-insensitive). Current value: '%s'" $level .Values.validation.level | fail -}}
{{- end -}}
{{- end }}

{{/*
Get the image tag with 'v' prefix for semver tags.
If the input already starts with 'v', return it as-is.
If the input looks like a semver version (e.g., "1.2.3"), prepend 'v'.
Otherwise (e.g., "latest", "dev"), return it unchanged.
*/}}
{{- define "agentgateway.imageTag" -}}
{{- $tag := . -}}
{{- if hasPrefix "v" $tag -}}
{{- $tag -}}
{{- else if regexMatch "^[0-9]+\\.[0-9]+\\..*$" $tag -}}
{{- printf "v%s" $tag -}}
{{- else -}}
{{- $tag -}}
{{- end -}}
{{- end }}


{{/* A stock OSS installation does not include either enterprise API. */}}
{{- define "agentgateway.rlsBudgets" -}}
{{- if and (eq ((.Values.budgets | default dict).backend | default "rls") "rls")
      (include "agentgateway.budgetAPIs" .) -}}
true
{{- end -}}
{{- end -}}

{{- define "agentgateway.budgetAPIs" -}}
{{- if and (.Capabilities.APIVersions.Has "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgatewayBudget")
      (.Capabilities.APIVersions.Has "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgatewayPolicy") -}}
true
{{- end -}}
{{- end -}}

{{- define "agentgateway.cachePassword" -}}
{{- $auth := .Values.extCache.auth -}}
{{- if and $auth.enabled (not (include "agentgateway.classBudgets" .)) -}}
{name: {{ required "extCache.auth.secretName required" $auth.secretName | quote }}, key: {{ required "extCache.auth.passwordKey required" $auth.passwordKey | quote }}}
{{- else -}}
{name: ext-cache-password, key: password}
{{- end -}}
{{- end }}

{{/* A plain OSS install must not start extension discovery or gain its RBAC. */}}
{{- define "agentgateway.classBudgets" -}}
{{- if and (.Values.extensionDeployer | default dict).enabled (eq .Values.controller.xds.mode "tls") (include "agentgateway.budgetAPIs" .)
      (.Capabilities.APIVersions.Has "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgatewayParameters")
      (.Capabilities.APIVersions.Has "ratelimit.solo.io/v1alpha1/RateLimitConfig") -}}
true
{{- end -}}
{{- end -}}

{{/* Shared Helm Redis credentials and endpoints must never leak into another GatewayClass. */}}
{{- define "agentgateway.budgetRedis" -}}
{{- if include "agentgateway.classBudgets" . -}}
{{- dict "external" dict "auth" dict "certs" dict "service" (dict "name" "ext-cache" "db" "0" "port" .Values.extCache.service.port "socket" "tcp") | toJson -}}
{{- else -}}
{{- .Values.rateLimiter.redis | toJson -}}
{{- end -}}
{{- end -}}
