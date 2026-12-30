package controller

import (
	"testing"

	"github.com/go-logr/logr"

	"github.com/devzero-inc/zxporter/internal/collector"
)

// The collector of user-selected ConfigMaps exists only when a valid rule asks
// for it, and a rule that does not parse costs nothing but itself.
func TestResourceCollectorSpecs_CustomConfigMapsAreOptIn(t *testing.T) {
	r, metricsClient := newSpecTestReconciler(t)
	without := len(r.resourceCollectorSpecs(logr.Discard(), &PolicyConfig{}, metricsClient))

	for name, tc := range map[string]struct {
		rules string
		want  bool
	}{
		"no rules":       {"", false},
		"an empty list":  {"[]", false},
		"a valid rule":   {`[{"namespaces":["bots"],"namePattern":"*-config"}]`, true},
		"an invalid one": {`[{"namePattern":"*"}]`, false},
	} {
		t.Run(name, func(t *testing.T) {
			specs := r.resourceCollectorSpecs(logr.Discard(), &PolicyConfig{CustomConfigMapRules: tc.rules}, metricsClient)
			got := false
			for _, spec := range specs {
				got = got || spec.name == collector.CustomConfigMap
			}
			if got != tc.want {
				t.Errorf("registered = %v, want %v", got, tc.want)
			}
			others := len(specs)
			if got {
				others--
			}
			if others != without {
				t.Errorf("%d other collectors, want %d", others, without)
			}
		})
	}
}

func TestIdentifyAffectedCollectors_CustomConfigMapRules(t *testing.T) {
	r := &CollectionPolicyReconciler{}
	affected := r.identifyAffectedCollectors(&PolicyConfig{}, &PolicyConfig{CustomConfigMapRules: "[]"})
	if len(affected) != 1 || !affected[collector.CustomConfigMap.String()] {
		t.Errorf("affected = %v, want only %s", affected, collector.CustomConfigMap)
	}
}
