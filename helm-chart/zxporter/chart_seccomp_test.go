package zxporter_test

import (
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// The controller, the CRD-adoption hook and the bundled nodemon DaemonSets all
// have to carry a seccomp profile for the release to install where one is
// enforced.
func TestEveryPodRunsUnderAnAdmissibleSeccompProfile(t *testing.T) {
	charttest.AssertSeccompProfiles(t, platformSpec, []string{
		"Deployment/devzero-zxporter-controller-manager",
		"Job/release-zxporter-crd-adopt",
		"DaemonSet/zxporter-nodemon",
		"DaemonSet/zxporter-nodemon-gpu",
	})
}
