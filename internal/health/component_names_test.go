package health

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestComponentNames_AreDistinct(t *testing.T) {
	names := []string{
		ComponentCollectorManager,
		ComponentBufferQueue,
		ComponentDakrTransport,
		ComponentMpaServer,
		ComponentPrometheus,
		ComponentGPURuntimeResolver,
		ComponentClusterSizer,
		ComponentMemoryPressure,
		ComponentContainerRedMetrics,
		ComponentNodemonCoverage,
	}
	seen := make(map[string]bool)
	for _, name := range names {
		assert.NotEmpty(t, name)
		assert.False(t, seen[name], "duplicate component name: %s", name)
		seen[name] = true
	}
}

func TestComponentGPURuntimeResolver_Name(t *testing.T) {
	assert.Equal(t, "gpu_runtime_resolver", ComponentGPURuntimeResolver)
}

func TestComponentMemoryPressure_Name(t *testing.T) {
	assert.Equal(t, "memory_pressure", ComponentMemoryPressure)
}

func TestComponentContainerRedMetrics_Name(t *testing.T) {
	assert.Equal(t, "container_red_metrics", ComponentContainerRedMetrics)
}
