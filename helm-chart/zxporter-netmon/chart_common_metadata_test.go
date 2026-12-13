package zxporternetmon_test

import (
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

func TestCommonMetadataContract(t *testing.T) {
	charttest.RunContract(t, charttest.Spec{
		ChartDir: ".",
		Variants: map[string][]string{
			// Edge machines add a kubeconfig ConfigMap and pod annotations.
			"edge machines": {"--set", "global.edgeMachines.enabled=true",
				"--set", "global.edgeMachines.apiServer=https://main.example:443"},
		},
	})
}
