package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
	"github.com/devzero-inc/zxporter/gen/api/v1/apiv1connect"
	"github.com/devzero-inc/zxporter/internal/collector"
)

func TestSendResourceBatch_SendsRawJSONUnchanged(t *testing.T) {
	mock := &MockMetricsServer{}
	mux := http.NewServeMux()
	path, handler := apiv1connect.NewMetricsCollectorServiceHandler(mock)
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	defer server.Close()

	// 2^53+1 has no float64, so any decoding on the way would change it.
	raw := json.RawMessage(`{"object":{"n":9007199254740993},"truncated":false}`)
	_, err := NewDakrClient(server.URL, "test-token", logr.Discard()).SendResourceBatch(
		context.Background(), []collector.CollectedResource{{
			ResourceType: collector.ExternalResource, EventType: collector.EventTypeDelete, Key: "k", Object: raw,
		}}, collector.ExternalResource)
	require.NoError(t, err)

	require.Len(t, mock.receivedBatches, 1)
	require.Len(t, mock.receivedBatches[0].Resources, 1)
	item := mock.receivedBatches[0].Resources[0]
	assert.Equal(t, string(raw), string(item.GetDataBytes()))
	assert.Equal(t, "k", item.GetKey())
	assert.Equal(t, gen.EventType_EVENT_TYPE_DELETE, item.GetEventType())
	assert.Equal(t, gen.ResourceType_RESOURCE_TYPE_EXTERNAL_RESOURCE, item.GetResourceType())
}

func TestSplitBatchBySize_CountsRawJSON(t *testing.T) {
	item := &gen.ResourceItem{DataBytes: make([]byte, maxSendBatchSize/2+1)}
	batches := (&RealDakrClient{logger: logr.Discard()}).splitBatchBySize([]*gen.ResourceItem{item, item})
	assert.Len(t, batches, 2)
}
