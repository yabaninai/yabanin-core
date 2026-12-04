{{- /* The single source of the pod identity: the account the chart creates
and every workload pod spec take their name from here. Output sites pipe it
through `quote`: bare, a valid name such as "123" or "null" renders as a
number or as null, the latter leaving the pods on the default account. */}}
{{- define "yabanin.serviceAccountName" -}}
{{- $sa := .Values.serviceAccount | default dict -}}
{{- if $sa.create -}}
{{- default (printf "%s-yabanin" .Release.Name) $sa.name -}}
{{- else -}}
{{- required "serviceAccount.name is required when serviceAccount.create=false: pods must not fall back to the namespace default account" $sa.name -}}
{{- end -}}
{{- end -}}
