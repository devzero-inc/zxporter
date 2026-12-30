{{/*
Rejects a rule zxporter would reject at startup, where nobody would see it.
Keep in step with CustomConfigMapRule.validate (internal/collector); types and
unknown fields are left to values.schema.json.
*/}}
{{- define "zxporter.validateCustomConfigMaps" -}}
  {{- $namespaceName := "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" -}}
  {{- $subdomain := "[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*" -}}
  {{- $labelKey := printf "^(%s/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$" $subdomain -}}
  {{- $labelValue := "^([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?$" -}}
  {{- range $i, $rule := .Values.zxporter.customConfigMaps -}}
    {{- $at := printf "ERROR: zxporter.customConfigMaps[%d]" $i -}}
    {{- $scopes := compact (list ($rule.namespaces | default list | join ",") $rule.namespacePattern (ternary "all" "" ($rule.allNamespaces | default false))) -}}
    {{- if gt (len $scopes) 1 -}}
      {{- fail (printf "%s: set only one of namespaces, namespacePattern and allNamespaces." $at) -}}
    {{- end -}}
    {{- if not $scopes -}}
      {{- fail (printf "%s: set namespaces, or namespacePattern or allNamespaces: true, which both let zxporter read ConfigMaps in the whole cluster." $at) -}}
    {{- end -}}
    {{- if and $rule.names (or $rule.matchLabels $rule.namePattern) -}}
      {{- fail (printf "%s: names cannot be combined with matchLabels or namePattern." $at) -}}
    {{- end -}}
    {{- if not (or $rule.names $rule.matchLabels $rule.namePattern) -}}
      {{- fail (printf "%s: set names, matchLabels or namePattern." $at) -}}
    {{- end -}}
    {{- range $rule.namespaces -}}
      {{- if not (regexMatch $namespaceName .) -}}
        {{- fail (printf "%s: %q is not a namespace name. Use namespacePattern for a pattern." $at .) -}}
      {{- end -}}
      {{- if eq . $.Release.Namespace -}}
        {{- fail (printf "%s: %q is zxporter's own namespace, which it never collects from." $at .) -}}
      {{- end -}}
    {{- end -}}
    {{- if and $rule.namespacePattern (not (regexMatch "^[-a-z0-9*?]+$" $rule.namespacePattern)) -}}
      {{- fail (printf "%s: namespacePattern %q may hold only lowercase letters, digits, '-', '*' and '?'." $at $rule.namespacePattern) -}}
    {{- end -}}
    {{- range $rule.names -}}
      {{- if or (gt (len .) 253) (not (regexMatch (printf "^%s$" $subdomain) .)) -}}
        {{- fail (printf "%s: %q is not a ConfigMap name. Use namePattern for a pattern." $at .) -}}
      {{- end -}}
    {{- end -}}
    {{- if and $rule.namePattern (not (regexMatch "^[-a-z0-9.*?]+$" $rule.namePattern)) -}}
      {{- fail (printf "%s: namePattern %q may hold only lowercase letters, digits, '-', '.', '*' and '?'." $at $rule.namePattern) -}}
    {{- end -}}
    {{- range $key, $value := $rule.matchLabels -}}
      {{- $prefix := ternary (splitList "/" $key | first) "" (contains "/" $key) -}}
      {{- if or (gt (len $prefix) 253) (not (regexMatch $labelKey $key)) (not (regexMatch $labelValue $value)) -}}
        {{- fail (printf "%s: matchLabels %q: %q is not a valid label." $at $key $value) -}}
      {{- end -}}
    {{- end -}}
    {{- if has "" ($rule.dataKeys | default list) -}}
      {{- fail (printf "%s: dataKeys has an empty key." $at) -}}
    {{- end -}}
  {{- end -}}
{{- end }}
