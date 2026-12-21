{{/* Labels Helm and tools use to tell which release owns an object. */}}
{{- define "dp.labels" -}}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
app.kubernetes.io/part-of: donation-payments
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* The Secret with db-password and webhook-secret. */}}
{{- define "dp.secretName" -}}
{{ .Values.secrets.existingSecret | default "donation-secrets" }}
{{- end }}

{{/* DATABASE_URL; the password comes from the DB_PASSWORD env var. */}}
{{- define "dp.databaseUrl" -}}
postgres://{{ .Values.database.user }}:$(DB_PASSWORD)@{{ .Values.database.host }}:5432/{{ .Values.database.name }}?sslmode={{ .Values.database.sslmode }}
{{- end }}

{{/* One pod per zone; see the comments in api.yaml. */}}
{{- define "dp.zoneSpread" -}}
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: {{ .root.Values.zoneLabel }}
    whenUnsatisfiable: DoNotSchedule
    labelSelector:
      matchLabels: {app: {{ .app }}}
    # Count only pods of the same revision. Without it, a rolling update
    # places new pods around old ones that are about to go, and the
    # spread is lost once they are gone.
    matchLabelKeys: [pod-template-hash]
    # A drained (cordoned) node does not count as a zone to fill;
    # otherwise an evicted pod would wait for it and stay Pending.
    nodeTaintsPolicy: Honor
{{- end }}

{{/* Restart pods when the Secret the chart made changes. */}}
{{- define "dp.secretChecksum" -}}
{{- if not .Values.secrets.existingSecret }}
checksum/secret: {{ include (print $.Template.BasePath "/secret.yaml") . | sha256sum }}
{{- end }}
{{- end }}
