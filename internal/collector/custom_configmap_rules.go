package collector

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// CustomConfigMapRule selects ConfigMaps a user asked to have collected
// (chart value zxporter.customConfigMaps). The chart derives the RBAC grants
// from the same rules, and rejects the same mistakes at render time
// (templates/_custom-configmaps.tpl).
type CustomConfigMapRule struct {
	// Namespaces, NamespacePattern and AllNamespaces say where to look; exactly
	// one is set. NamespacePattern is a glob like NamePattern. RBAC cannot
	// express it, so it needs the same cluster-wide grant as AllNamespaces.
	Namespaces       []string `json:"namespaces,omitempty"`
	NamespacePattern string   `json:"namespacePattern,omitempty"`
	AllNamespaces    bool     `json:"allNamespaces,omitempty"`

	// Names selects exact names. It excludes MatchLabels and NamePattern, which
	// must both match when both are set.
	Names       []string          `json:"names,omitempty"`
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
	// NamePattern is a glob: * is any run of characters, ? is any one.
	NamePattern string `json:"namePattern,omitempty"`

	// DataKeys limits what is sent to these data keys. Empty means every key.
	DataKeys []string `json:"dataKeys,omitempty"`
}

// CustomConfigMapRules is the validated rule set of one zxporter.
type CustomConfigMapRules struct {
	rules []CustomConfigMapRule
	// ownNamespace is zxporter's namespace. Nothing in it is ever collected:
	// its ConfigMaps can hold the cluster token.
	ownNamespace string
}

// ParseCustomConfigMapRules reads a YAML or JSON list of rules. Unknown fields
// are errors, so that a misspelled limit (dataKey, namespace) cannot widen a
// rule without anyone noticing. Empty input is an empty rule set.
func ParseCustomConfigMapRules(raw, ownNamespace string) (*CustomConfigMapRules, error) {
	var rules []CustomConfigMapRule
	if strings.TrimSpace(raw) != "" {
		if err := yaml.UnmarshalStrict([]byte(raw), &rules); err != nil {
			return nil, fmt.Errorf("parsing custom ConfigMap rules: %w", err)
		}
	}
	for i, rule := range rules {
		if err := rule.validate(); err != nil {
			return nil, fmt.Errorf("custom ConfigMap rule %d: %w", i+1, err)
		}
	}
	return &CustomConfigMapRules{rules: rules, ownNamespace: ownNamespace}, nil
}

// namePatternSyntax is what a ConfigMap name can hold, plus the two wildcards.
// path.Match knows more (character classes, escapes), which stays out so that
// the chart can check a pattern with the same expression.
var namePatternSyntax = regexp.MustCompile(`^[-a-z0-9.*?]+$`)

// namespacePatternSyntax is the same for a namespace name, which has no dots.
var namespacePatternSyntax = regexp.MustCompile(`^[-a-z0-9*?]+$`)

func (r CustomConfigMapRule) validate() error {
	scopes := 0
	for _, set := range []bool{len(r.Namespaces) > 0, r.NamespacePattern != "", r.AllNamespaces} {
		if set {
			scopes++
		}
	}
	if scopes != 1 {
		return errors.New("set exactly one of namespaces, namespacePattern or allNamespaces: true")
	}
	for _, namespace := range r.Namespaces {
		if len(validation.IsDNS1123Label(namespace)) > 0 {
			return fmt.Errorf("%q is not a namespace name; use namespacePattern for a pattern", namespace)
		}
	}
	if r.NamespacePattern != "" && !namespacePatternSyntax.MatchString(r.NamespacePattern) {
		return fmt.Errorf("namespacePattern %q may hold only lowercase letters, digits, '-', '*' and '?'", r.NamespacePattern)
	}
	if len(r.Names) > 0 && (len(r.MatchLabels) > 0 || r.NamePattern != "") {
		return errors.New("names cannot be combined with matchLabels or namePattern")
	}
	if len(r.Names) == 0 && len(r.MatchLabels) == 0 && r.NamePattern == "" {
		return errors.New("set names, matchLabels or namePattern")
	}
	for _, name := range r.Names {
		if len(validation.IsDNS1123Subdomain(name)) > 0 {
			return fmt.Errorf("%q is not a ConfigMap name; use namePattern for a pattern", name)
		}
	}
	if r.NamePattern != "" && !namePatternSyntax.MatchString(r.NamePattern) {
		return fmt.Errorf("namePattern %q may hold only lowercase letters, digits, '-', '.', '*' and '?'", r.NamePattern)
	}
	if _, err := labels.ValidatedSelectorFromSet(r.MatchLabels); err != nil {
		return fmt.Errorf("matchLabels: %w", err)
	}
	if slices.Contains(r.DataKeys, "") {
		return errors.New("dataKeys has an empty key")
	}
	return nil
}

func (r CustomConfigMapRule) inScope(namespace string) bool {
	if r.NamespacePattern != "" {
		// namespacePatternSyntax leaves nothing path.Match can reject.
		ok, _ := path.Match(r.NamespacePattern, namespace)
		return ok
	}
	return r.AllNamespaces || slices.Contains(r.Namespaces, namespace)
}

func (r CustomConfigMapRule) matches(meta metav1.Object) bool {
	if !r.inScope(meta.GetNamespace()) {
		return false
	}
	if len(r.Names) > 0 {
		return slices.Contains(r.Names, meta.GetName())
	}
	if r.NamePattern != "" {
		// namePatternSyntax leaves nothing path.Match can reject.
		if ok, _ := path.Match(r.NamePattern, meta.GetName()); !ok {
			return false
		}
	}
	return labels.SelectorFromSet(r.MatchLabels).Matches(labels.Set(meta.GetLabels()))
}

// Empty reports whether there is nothing to collect.
func (s *CustomConfigMapRules) Empty() bool {
	return s == nil || len(s.rules) == 0
}

// Selects reports whether any rule selects a ConfigMap, by its metadata alone.
func (s *CustomConfigMapRules) Selects(meta metav1.Object) bool {
	if s.Empty() || meta.GetNamespace() == s.ownNamespace {
		return false
	}
	return slices.ContainsFunc(s.rules, func(r CustomConfigMapRule) bool { return r.matches(meta) })
}

// clusterTokenKeys are the data keys under which DevZero's own components store
// their credentials, in any namespace.
var clusterTokenKeys = []string{"CLUSTER_TOKEN", "PAT_TOKEN"}

func holdsClusterToken(cm *corev1.ConfigMap) bool {
	return slices.ContainsFunc(clusterTokenKeys, func(key string) bool {
		_, inData := cm.Data[key]
		_, inBinary := cm.BinaryData[key]
		return inData || inBinary
	})
}

// AllowedKeys returns the data keys of cm that may be sent, sorted, and whether
// cm may be collected at all. A ConfigMap several rules select gets the union
// of their keys.
func (s *CustomConfigMapRules) AllowedKeys(cm *corev1.ConfigMap) (keys []string, selected bool) {
	if !s.Selects(cm) || holdsClusterToken(cm) {
		return nil, false
	}
	allowed := map[string]bool{}
	every := false
	for _, rule := range s.rules {
		if !rule.matches(cm) {
			continue
		}
		every = every || len(rule.DataKeys) == 0
		for _, key := range rule.DataKeys {
			allowed[key] = true
		}
	}
	keys = []string{}
	for key := range cm.Data {
		if every || allowed[key] {
			keys = append(keys, key)
		}
	}
	for key := range cm.BinaryData {
		if every || allowed[key] {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys, true
}

// customConfigMapWatch is one list/watch the rules need. The selectors run on
// the API server; a name or namespace pattern cannot, so those are matched on
// metadata here.
type customConfigMapWatch struct {
	namespace     string // empty: every namespace
	labelSelector string
	fieldSelector string
}

// watches returns the smallest set of list/watches that covers every rule. An
// exact name gets its own, because RBAC authorizes a list against resourceNames
// only when it carries a metadata.name field selector.
func (s *CustomConfigMapRules) watches() []customConfigMapWatch {
	if s.Empty() {
		return nil
	}
	seen := map[customConfigMapWatch]bool{}
	var out []customConfigMapWatch
	add := func(w customConfigMapWatch) {
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	for _, rule := range s.rules {
		namespaces := rule.Namespaces
		if rule.AllNamespaces || rule.NamespacePattern != "" {
			namespaces = []string{metav1.NamespaceAll}
		}
		for _, namespace := range namespaces {
			if namespace == s.ownNamespace && namespace != metav1.NamespaceAll {
				continue
			}
			for _, name := range rule.Names {
				add(customConfigMapWatch{
					namespace:     namespace,
					fieldSelector: fields.OneTermEqualSelector(metav1.ObjectNameField, name).String(),
				})
			}
			if len(rule.Names) == 0 {
				add(customConfigMapWatch{
					namespace:     namespace,
					labelSelector: labels.SelectorFromSet(rule.MatchLabels).String(),
				})
			}
		}
	}
	return out
}

// String is what logs show of the rules. They hold no ConfigMap content.
func (s *CustomConfigMapRules) String() string {
	if s.Empty() {
		return "[]"
	}
	out, err := json.Marshal(s.rules)
	if err != nil {
		return fmt.Sprintf("%d rules", len(s.rules))
	}
	return string(out)
}
