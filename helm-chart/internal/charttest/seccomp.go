package charttest

import (
	"slices"
	"sort"
	"testing"
)

// admissibleSeccomp are the profile types Pod Security "restricted" and
// Kyverno's restrict-seccomp-strict (rule check-seccomp-strict) accept.
var admissibleSeccomp = []string{"RuntimeDefault", "Localhost"}

func seccompType(securityContext any) string {
	sc, _ := securityContext.(map[string]any)
	profile, _ := sc["seccompProfile"].(map[string]any)
	typ, _ := profile["type"].(string)
	return typ
}

// AssertSeccompProfiles fails for every container, in every pod template the
// chart renders (subcharts included), whose effective seccomp profile -- its
// own, else the pod's -- is not RuntimeDefault or Localhost. On a cluster that
// enforces one, a single such pod keeps the release from installing.
//
// wantWorkloads names pod templates (as Describe prints them) that must be in
// the render, so a render that produced no pods cannot pass.
func AssertSeccompProfiles(t *testing.T, spec Spec, wantWorkloads []string, extraArgs ...string) {
	t.Helper()
	AssertObjectsSeccompProfiles(t, Objects(t, Render(t, spec, extraArgs...)), wantWorkloads)
}

// AssertObjectsSeccompProfiles is AssertSeccompProfiles over objects already
// decoded, such as a pre-rendered manifest bundle.
func AssertObjectsSeccompProfiles(t *testing.T, objects []Object, wantWorkloads []string) {
	t.Helper()

	templates := PodTemplates(objects, false)
	// Standalone Pods (hook Pods) are admitted like any other; PodTemplates
	// only covers workloads, so wrap each Pod's spec the same way.
	for _, obj := range objects {
		if obj.Doc["kind"] == "Pod" {
			templates[Describe(obj.Doc)] = map[string]any{"spec": obj.Doc["spec"]}
		}
	}
	for _, want := range wantWorkloads {
		if _, ok := templates[want]; !ok {
			t.Errorf("%s did not render", want)
		}
	}

	var bad []string
	for workload, template := range templates {
		pod, _ := template["spec"].(map[string]any)
		podType := seccompType(pod["securityContext"])
		for _, field := range []string{"initContainers", "containers", "ephemeralContainers"} {
			list, _ := pod[field].([]any)
			for _, entry := range list {
				container, _ := entry.(map[string]any)
				effective := seccompType(container["securityContext"])
				if effective == "" {
					effective = podType
				}
				if !slices.Contains(admissibleSeccomp, effective) {
					name, _ := container["name"].(string)
					bad = append(bad, workload+"/"+name+" ("+effective+")")
				}
			}
		}
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Errorf("containers without a RuntimeDefault/Localhost seccomp profile: %v\n"+
			"Set spec.template.spec.securityContext.seccompProfile.type: RuntimeDefault on the pod.", bad)
	}
}
