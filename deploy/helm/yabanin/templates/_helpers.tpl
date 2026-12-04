{{- /* The account the chart creates and every workload pod spec take their
ServiceAccount name from here, so a pod reference cannot drift from the
rendered account. */}}
{{- define "yabanin.serviceAccountName" -}}
{{- $sa := .Values.serviceAccount | default dict -}}
{{- if $sa.create -}}
{{- default (printf "%s-yabanin" .Release.Name) $sa.name -}}
{{- else -}}
{{- required "serviceAccount.name is required when serviceAccount.create=false: pods must not fall back to the namespace default account" $sa.name -}}
{{- end -}}
{{- end -}}
