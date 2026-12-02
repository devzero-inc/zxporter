{{/*
Cluster identity the platform umbrella sets once for every component:

  global.clusterName  the name dakr shows for the cluster
  global.dakrUrl      the dakr endpoint the component reports to
  global.k8sProvider  the cloud provider (aws, gcp, azure, oci, other)

Each helper takes (list $ <the chart's own value> [<built-in default>]) and
resolves, in this order:

  1. the chart's own value, when someone set it;
  2. the global, when set;
  3. the built-in default, when given;
  4. "".

A component value wins over the umbrella-wide global because setting it is an
explicit choice. That holds only while the chart's values.yaml leaves the key
empty: a non-empty default there is indistinguishable from a choice and would
silently shadow the global. Keep such a default out of values.yaml and pass it
here as the built-in default instead, so a standalone install with no global
renders exactly what the old values.yaml default rendered. The result is a
plain string; quote it at the call site.

Usage: DAKR_URL: {{ include "devzero-common.dakrUrl" (list . .Values.zxporter.dakrUrl "https://dakr.devzero.io") | quote }}
*/}}
{{- define "devzero-common.clusterName" -}}
{{- include "devzero-common.ownOrGlobal" (concat (list (index . 0) "clusterName") (rest .)) -}}
{{- end -}}

{{- define "devzero-common.dakrUrl" -}}
{{- include "devzero-common.ownOrGlobal" (concat (list (index . 0) "dakrUrl") (rest .)) -}}
{{- end -}}

{{- define "devzero-common.k8sProvider" -}}
{{- include "devzero-common.ownOrGlobal" (concat (list (index . 0) "k8sProvider") (rest .)) -}}
{{- end -}}

{{/*
(list $ <global key> <own value> [<built-in default>]): the own value unless it
is null or "", else global.<key> unless it is null or "", else the built-in
default, else "". Only null and "" count as unset: Helm's default would also
skip 0, and a cluster named 0 must not silently report as another name. Not
for direct use: call the named helpers above, which fix the set of keys.
*/}}
{{- define "devzero-common.ownOrGlobal" -}}
{{- $ctx := index . 0 -}}
{{- $v := index . 2 -}}
{{- if or (kindIs "invalid" $v) (eq (toString $v) "") -}}
{{- $v = index ($ctx.Values.global | default dict) (index . 1) -}}
{{- end -}}
{{- if and (or (kindIs "invalid" $v) (eq (toString $v) "")) (gt (len .) 3) -}}
{{- $v = index . 3 -}}
{{- end -}}
{{- if kindIs "invalid" $v }}{{ else }}{{ $v }}{{ end -}}
{{- end -}}
