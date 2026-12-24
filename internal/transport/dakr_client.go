// internal/transport/dakr_client.go
package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/devzero-inc/zxporter/internal/collector"
	"github.com/devzero-inc/zxporter/internal/version"
	"github.com/go-logr/logr"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
	genconnect "github.com/devzero-inc/zxporter/gen/api/v1/apiv1connect"
	dto "github.com/prometheus/client_model/go"
)

const (
	// Maximum size per chunk (in bytes) - larger chunks are OK with compression
	// Connect RPC will compress these chunks automatically, reducing them by ~70-80%
	maxChunkSize = 8 * 1024 * 1024 // 8MB per chunk (will compress to ~2MB)
	// Maximum send batch size for grpc client (uncompressed size limit)
	// Connect RPC applies limits to uncompressed message size, not compressed
	maxSendBatchSize = 32 * 1024 * 1024 // 32MB uncompressed
	// Maximum read batch size for grpc client (uncompressed size limit)
	maxReadBatchSize = 32 * 1024 * 1024 // 32MB uncompressed

	DefaultOperatorType = "zxporter"

	// Header keys for client identification in transport layer
	HeaderClient          = "X-Client"
	HeaderOperatorType    = "X-Operator-Type"
	HeaderOperatorVersion = "X-Operator-Version"
	HeaderOperatorGitSHA  = "X-Operator-Git-SHA"
)

// RetryPolicy defines the parameters for retrying.
type RetryPolicy struct {
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	IsRetryable    func(err error) bool
}

// ClientHeaders holds the operator identification information for transport headers.
// This struct is used by the interceptor to access current client information.
type ClientHeaders struct {
	mu           sync.RWMutex
	clusterToken string
	version      string
	gitCommit    string
	operatorType string
}

// NewClientHeaders creates a new ClientHeaders instance
func NewClientHeaders(clusterToken string) *ClientHeaders {
	versionInfo := version.Get()
	return &ClientHeaders{
		clusterToken: clusterToken,
		version:      versionInfo.String(),
		gitCommit:    versionInfo.GitCommit,
		operatorType: DefaultOperatorType,
	}
}

// SetClusterToken updates the cluster token (thread-safe)
func (h *ClientHeaders) SetClusterToken(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clusterToken = token
}

// GetClusterToken returns the current cluster token (thread-safe)
func (h *ClientHeaders) GetClusterToken() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.clusterToken
}

// AttachToRequest adds all client identification headers to a Connect request.
// This is the core method that sets:
// - Authorization: Bearer token for authentication
// - X-Client: Combined operator type and version (e.g., "zxporter/1.0.0")
// - X-Operator-Type: The operator type identifier
// - X-Operator-Version: The operator version
// - X-Operator-Git-SHA: The git commit SHA of the operator build
func (h *ClientHeaders) AttachToRequest(header http.Header) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	if h.clusterToken != "" {
		header.Set("Authorization", fmt.Sprintf("Bearer %s", h.clusterToken))
	}

	clientHeader := h.operatorType
	if h.version != "" {
		clientHeader = fmt.Sprintf("%s/%s", h.operatorType, h.version)
	}
	header.Set(HeaderClient, clientHeader)

	header.Set(HeaderOperatorType, h.operatorType)
	if h.version != "" {
		header.Set(HeaderOperatorVersion, h.version)
	}
	if h.gitCommit != "" {
		header.Set(HeaderOperatorGitSHA, h.gitCommit)
	}
}

// noRetryProcedures lists the RPCs that must never be retried by the client, no
// matter what the retry policy says is retryable.
//
// A retry is only safe when the server can tell a duplicate from a new fact.
// SendContainerRedMetrics cannot: the items are per-minute counter deltas written
// into a SummingMergeTree, so a batch that reached the server, wrote its rows and
// lost only its response is added to the one already stored. The result is a minute
// that looks busier than it was, with no error and nothing to detect it. Losing a
// minute is recoverable by reading the next one; inflating one is not recoverable at
// all. See docs/features/red-metrics/INVARIANTS.md, "Never retry a flush batch".
//
// Interceptors in connect-go are per-client, not per-method, so opting a single
// procedure out has to happen here rather than at the call site.
var noRetryProcedures = map[string]struct{}{
	genconnect.MetricsCollectorServiceSendContainerRedMetricsProcedure: {},
}

// RealDakrClient implements communication with Dakr service
type RealDakrClient struct {
	logger               logr.Logger
	client               genconnect.MetricsCollectorServiceClient
	clusterClient        genconnect.ClusterServiceClient
	clientHeaders        *ClientHeaders
	operatorHealthClient genconnect.OperatorHealthServiceClient
	k8sClient            genconnect.K8SServiceClient
}

// NewDakrClient creates a new client for Dakr service
func NewDakrClient(dakrBaseURL string, clusterToken string, logger logr.Logger) DakrClient {
	clientHeaders := NewClientHeaders(clusterToken)

	// Define the retry policy
	retryPolicy := RetryPolicy{
		MaxAttempts:    3,
		InitialBackoff: 250 * time.Millisecond,
		MaxBackoff:     3 * time.Second,
		IsRetryable: func(err error) bool {
			code := connect.CodeOf(err)
			return code == connect.CodeUnavailable ||
				code == connect.CodeDeadlineExceeded ||
				code == connect.CodeResourceExhausted ||
				code == connect.CodeUnknown ||
				code == connect.CodeCanceled ||
				code == connect.CodeAborted
		},
	}

	// Create the retry interceptor directly using connect.UnaryInterceptorFunc
	retryLog := logger.WithName("retry-interceptor")
	retryInterceptor := connect.UnaryInterceptorFunc(
		func(next connect.UnaryFunc) connect.UnaryFunc {
			return connect.UnaryFunc(
				func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
					if _, exempt := noRetryProcedures[req.Spec().Procedure]; exempt {
						return next(ctx, req)
					}

					var lastErr error
					for currentAttempt := 0; currentAttempt < retryPolicy.MaxAttempts; currentAttempt++ {
						if currentAttempt > 0 { // Backoff only for retries
							multiplier := time.Duration(1 << (currentAttempt - 1))
							backoffDuration := retryPolicy.InitialBackoff * multiplier
							if backoffDuration > retryPolicy.MaxBackoff {
								backoffDuration = retryPolicy.MaxBackoff
							}
							retryLog.V(1).Info("Retrying request",
								"attempt", currentAttempt,
								"procedure", req.Spec().Procedure,
								"delay", backoffDuration.String(),
								"error", lastErr)
							select {
							case <-time.After(backoffDuration):
							case <-ctx.Done():
								retryLog.Info(
									"Context cancelled during backoff",
									"procedure",
									req.Spec().Procedure,
									"error",
									ctx.Err(),
								)
								return nil, ctx.Err()
							}
						}

						resp, err := next(ctx, req)
						if err == nil {
							return resp, nil
						}
						lastErr = err

						if retryPolicy.IsRetryable != nil && retryPolicy.IsRetryable(err) {
							if currentAttempt == retryPolicy.MaxAttempts-1 { // Last attempt, don't retry further
								retryLog.Info("Max retry attempts reached",
									"procedure", req.Spec().Procedure,
									"attempts", retryPolicy.MaxAttempts,
									"error", lastErr)
								break
							}
							continue // Continue to next attempt in the loop
						} else { // Non-retryable error
							retryLog.V(1).Info("Non-retryable error or IsRetryable not defined",
								"procedure", req.Spec().Procedure,
								"error", lastErr)
							break // Exit loop for non-retryable errors
						}
					}
					return nil, lastErr // Return the last error encountered
				},
			)
		},
	)

	clientHeadersInterceptor := newClientHeadersInterceptor(clientHeaders)

	httpClient := &http.Client{
		Timeout:   120 * time.Second,
		Transport: newDakrTransport(),
	}

	// Common options for all clients
	clientOptions := []connect.ClientOption{
		connect.WithGRPC(),
		connect.WithSendGzip(),             // Enable gzip compression for requests
		connect.WithCompressMinBytes(1024), // Only compress if payload > 1KB
		connect.WithInterceptors(clientHeadersInterceptor, retryInterceptor),
		connect.WithSendMaxBytes(maxSendBatchSize),
		connect.WithReadMaxBytes(maxReadBatchSize),
	}

	// We're using the connect client for the Dakr service
	client := genconnect.NewMetricsCollectorServiceClient(
		httpClient,
		dakrBaseURL,
		clientOptions...,
	)

	// Create cluster service client
	clusterClient := genconnect.NewClusterServiceClient(
		httpClient,
		dakrBaseURL,
		clientOptions...,
	)

	operatorHealthClient := genconnect.NewOperatorHealthServiceClient(
		httpClient,
		dakrBaseURL,
		clientOptions...,
	)

	k8sClient := genconnect.NewK8SServiceClient(
		httpClient,
		dakrBaseURL,
		clientOptions...,
	)

	return &RealDakrClient{
		logger:               logger.WithName("dakr-client"),
		client:               client,
		clusterClient:        clusterClient,
		clientHeaders:        clientHeaders,
		operatorHealthClient: operatorHealthClient,
		k8sClient:            k8sClient,
	}
}

// newDakrTransport returns the transport every dakr client shares.
//
// It negotiates HTTP/2 over TLS through ALPN and falls back to HTTP/1.1 when
// the server does not offer h2. Setting DialContext makes net/http stop
// attempting HTTP/2 on its own, so without ForceAttemptHTTP2 this client spoke
// only HTTP/1.1: an AWS ALB whose target group uses the HTTP2 or gRPC protocol
// version answers every such request with HTTP 464, and zxporter crash-looped
// on its first call (the PAT exchange). An http:// URL still uses HTTP/1.1.
//
// Proxy is not set, as before: zxporter has never honoured HTTPS_PROXY for
// dakr, and turning it on here would change where an existing install sends
// its traffic.
func newDakrTransport() *http.Transport {
	return &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   false,
		DisableCompression:  false,
	}
}

func newClientHeadersInterceptor(headers *ClientHeaders) connect.UnaryInterceptorFunc {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return connect.UnaryFunc(
			func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				headers.AttachToRequest(req.Header())
				return next(ctx, req)
			},
		)
	})
}

// toStructpb converts an arbitrary object to structpb.Struct. With stripEnvVars
// it removes environment variables from the decoded copy (never from data,
// which may be an informer-cached object) before building the struct.
func (c *RealDakrClient) toStructpb(data interface{}, stripEnvVars bool) (*structpb.Struct, error) {
	// First convert to JSON
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal to JSON: %w", err)
	}

	// Then unmarshal into a map
	var jsonMap map[string]interface{}
	if err := json.Unmarshal(jsonBytes, &jsonMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal JSON to map: %w", err)
	}

	if stripEnvVars {
		collector.StripEnvVars(jsonMap)
	}

	// Finally convert to structpb
	return structpb.NewStruct(jsonMap)
}

// SendResource sends the resource to Dakr through gRPC
func (c *RealDakrClient) SendResource(
	ctx context.Context,
	resource collector.CollectedResource,
) (string, error) {
	// Convert resource.Object to a protobuf struct using the helper
	dataStruct, err := c.toStructpb(resource.Object, resource.StripEnvVars)
	if err != nil {
		c.logger.Error(err, "Failed to convert resource data to structpb")
		return "", fmt.Errorf("failed to convert resource data to structpb: %w", err)
	}

	// Create the request
	res := &gen.SendResourceRequest{
		ResourceType: resource.ResourceType.ProtoType(),
		Key:          resource.Key,
		Timestamp:    timestamppb.New(resource.Timestamp),
		EventType:    resource.EventType.ProtoType(),
		Data:         dataStruct,
	}

	req := connect.NewRequest(res)

	if ctx.Value("cluster_id") != nil {
		clusterString, _ := ctx.Value("cluster_id").(string)
		req.Header().Set("cluster_id", clusterString)
	}

	// Send to Dakr
	resp, err := c.client.SendResource(ctx, req)
	if err != nil {
		c.logger.Error(err, "Failed to send resource to Dakr")
		return "", fmt.Errorf("failed to send resource to Dakr: %w", err)
	}

	return resp.Msg.ClusterIdentifier, nil
}

// estimateResourceSize estimates the uncompressed size of a resource item in bytes
// This is important because Connect RPC applies size limits to the uncompressed message,
// not the compressed size.
func estimateResourceSize(item *gen.ResourceItem) int {
	// Use proto.Size for efficient size calculation without marshaling
	// This returns the exact encoded protobuf size
	size := proto.Size(item)
	if size <= 0 {
		// Fallback to a reasonable default if size calculation fails
		return 1024 // 1KB default estimate
	}

	// Add small per-item framing overhead for the repeated field encoding
	// (field tag + length varint when this item is part of a repeated field)
	const perItemOverhead = 10 // Conservative overhead for tag and varint
	estimatedSize := size + perItemOverhead

	// Ensure minimum size to account for any additional protocol overhead
	if estimatedSize < 256 {
		estimatedSize = 256
	}

	return estimatedSize
}

// splitBatchBySize splits resources into batches that don't exceed maxSendBatchSize
func (c *RealDakrClient) splitBatchBySize(resourceItems []*gen.ResourceItem) [][]*gen.ResourceItem {
	var batches [][]*gen.ResourceItem
	var currentBatch []*gen.ResourceItem
	currentSize := 0

	for _, item := range resourceItems {
		itemSize := estimateResourceSize(item)

		// If single item exceeds max size, send it alone (will likely fail but log it)
		if itemSize > maxSendBatchSize {
			c.logger.Error(nil, "Single resource exceeds max batch size",
				"size", itemSize, "maxSize", maxSendBatchSize, "key", item.Key)
			// Add current batch if not empty
			if len(currentBatch) > 0 {
				batches = append(batches, currentBatch)
				currentBatch = nil
				currentSize = 0
			}
			// Add oversized item alone
			batches = append(batches, []*gen.ResourceItem{item})
			continue
		}

		// If adding this item would exceed the limit, start a new batch
		if currentSize+itemSize > maxSendBatchSize && len(currentBatch) > 0 {
			batches = append(batches, currentBatch)
			currentBatch = nil
			currentSize = 0
		}

		currentBatch = append(currentBatch, item)
		currentSize += itemSize
	}

	// Add remaining batch
	if len(currentBatch) > 0 {
		batches = append(batches, currentBatch)
	}

	return batches
}

// SendResourceBatch sends a batch of resources to Dakr through gRPC
func (c *RealDakrClient) SendResourceBatch(
	ctx context.Context,
	resources []collector.CollectedResource,
	resourceType collector.ResourceType,
) (string, error) {
	resourceItems := make([]*gen.ResourceItem, 0, len(resources))

	for _, resource := range resources {
		// A collector that built the final JSON itself, env vars already removed,
		// has it sent unchanged.
		if raw, ok := resource.Object.(json.RawMessage); ok {
			resourceItems = append(resourceItems, &gen.ResourceItem{
				Key:          resource.Key,
				Timestamp:    timestamppb.New(resource.Timestamp),
				EventType:    resource.EventType.ProtoType(),
				DataBytes:    raw,
				ResourceType: resource.ResourceType.ProtoType(),
			})
			continue
		}

		// Convert resource data to structpb for protobuf serialization
		data, err := c.toStructpb(resource.Object, resource.StripEnvVars)
		if err != nil {
			c.logger.Error(
				err,
				"Failed to convert resource data to structpb for batch item",
				"key",
				resource.Key,
			)
			// Skip this item
			continue
		}

		// Create the resource item
		// TODO: Future optimization - use data_bytes field instead of data field
		// This would avoid the JSON->structpb conversion overhead and slightly reduce payload size
		// Example future implementation:
		// jsonBytes, _ := json.Marshal(resource.Object)
		// item := &gen.ResourceItem{
		//     Key:          resource.Key,
		//     Timestamp:    timestamppb.New(resource.Timestamp),
		//     EventType:    resource.EventType.ProtoType(),
		//     DataBytes:    jsonBytes,  // Direct JSON bytes, no structpb conversion
		//     ResourceType: resource.ResourceType.ProtoType(),
		// }
		item := &gen.ResourceItem{
			Key:          resource.Key,
			Timestamp:    timestamppb.New(resource.Timestamp),
			EventType:    resource.EventType.ProtoType(),
			Data:         data, // Using structpb for now
			ResourceType: resource.ResourceType.ProtoType(),
		}
		resourceItems = append(resourceItems, item)
	}

	if len(resourceItems) == 0 {
		c.logger.Info("No valid resources to send in the batch", "type", resourceType)
		return "", nil
	}

	// Split into smaller batches if needed
	batches := c.splitBatchBySize(resourceItems)
	c.logger.Info("Splitting resources into batches",
		"originalCount", len(resourceItems),
		"batchCount", len(batches),
		"resourceType", resourceType)

	var lastClusterID string
	var lastError error

	// Send each batch
	for i, batch := range batches {
		// Create the batch request
		batchReq := &gen.SendResourceBatchRequest{
			Resources: batch,
		}

		req := connect.NewRequest(batchReq)

		if ctx.Value("cluster_id") != nil {
			clusterString, _ := ctx.Value("cluster_id").(string)
			req.Header().Set("cluster_id", clusterString)
		}

		// Send to Dakr
		resp, err := c.client.SendResourceBatch(ctx, req)
		if err != nil {
			c.logger.Error(err, "Failed to send resource batch to Dakr",
				"batchIndex", i+1,
				"totalBatches", len(batches),
				"batchSize", len(batch),
				"type", resourceType)
			lastError = err
			// Continue trying other batches even if one fails
			continue
		}

		if resp.Msg != nil {
			lastClusterID = resp.Msg.ClusterIdentifier
		}

		c.logger.Info("Successfully sent batch",
			"batchIndex", i+1,
			"totalBatches", len(batches),
			"batchSize", len(batch))
	}

	// If all batches failed, return the last error
	if lastError != nil && lastClusterID == "" {
		return "", fmt.Errorf("failed to send resource batch to Dakr: %w", lastError)
	}

	return lastClusterID, nil
}

// SendTelemetryMetrics sends telemetry metrics to Dakr
func (c *RealDakrClient) SendTelemetryMetrics(
	ctx context.Context,
	metrics []*dto.MetricFamily,
) (int32, error) {
	// Create the request
	telemetryReq := &gen.SendTelemetryMetricsRequest{
		MetricFamilies: metrics,
	}

	// Set cluster ID if available in context
	if ctx.Value("cluster_id") != nil {
		clusterString, _ := ctx.Value("cluster_id").(string)
		telemetryReq.ClusterId = clusterString
	}

	req := connect.NewRequest(telemetryReq)

	// Send to Dakr
	resp, err := c.client.SendTelemetryMetrics(ctx, req)
	if err != nil {
		c.logger.Error(err, "Failed to send telemetry metrics to Dakr")
		return 0, fmt.Errorf("failed to send telemetry metrics to Dakr: %w", err)
	}

	return resp.Msg.ProcessedCount, nil
}

// SendClusterSnapshotStream sends cluster snapshot data in chunks via streaming
func (c *RealDakrClient) SendClusterSnapshotStream(
	ctx context.Context,
	snapshot *gen.ClusterSnapshot,
	snapshotID string,
	timestamp time.Time,
) (string, *gen.ClusterSnapshot, error) {
	c.logger.Info("Sending cluster snapshot", "snapshotId", snapshotID)

	protoBytes, err := proto.Marshal(snapshot)
	if err != nil {
		c.logger.Error(err, "Failed to proto.Marshal cluster snapshot")
		return "", nil, fmt.Errorf("failed to proto.Marshal cluster snapshot: %w", err)
	}

	totalSize := len(protoBytes)
	totalChunks := int(math.Ceil(float64(totalSize) / float64(maxChunkSize)))

	// Establish the stream
	stream := c.client.SendClusterSnapshotStream(ctx)

	c.clientHeaders.AttachToRequest(stream.RequestHeader())

	clusterID := ""
	teamID := ""
	if ctx.Value("cluster_id") != nil {
		clusterID, _ = ctx.Value("cluster_id").(string)
	}
	if ctx.Value("team_id") != nil {
		teamID, _ = ctx.Value("team_id").(string)
	}

	// Send chunks
	for chunkNum := 0; chunkNum < totalChunks; chunkNum++ {
		start := chunkNum * maxChunkSize
		end := start + maxChunkSize
		if end > totalSize {
			end = totalSize
		}

		chunkData := protoBytes[start:end]

		chunk := &gen.ClusterSnapshotChunk{
			ClusterId:    clusterID,
			TeamId:       teamID,
			Timestamp:    timestamppb.New(timestamp),
			SnapshotId:   snapshotID,
			ChunkNumber:  int32(chunkNum),
			TotalChunks:  int32(totalChunks),
			ChunkData:    chunkData,
			IsFinalChunk: chunkNum == totalChunks-1,
		}

		// Send the raw chunk message directly.
		if err := stream.Send(chunk); err != nil {
			c.logger.Error(err, "Failed to send chunk", "chunkNum", chunkNum)
			return "", nil, fmt.Errorf("failed to send chunk %d: %w", chunkNum, err)
		}

		c.logger.Info("Sent chunk", "chunkNum", chunkNum, "size", len(chunkData))
	}

	resp, err := stream.CloseAndReceive()
	if err != nil {
		c.logger.Error(err, "Failed to close stream and receive response")
		return "", nil, fmt.Errorf("failed to close stream and receive response: %w", err)
	}

	c.logger.Info("Successfully sent cluster snapshot via streaming",
		"snapshotId", snapshotID,
		"chunksReceived", resp.Msg.ChunksReceived,
		"status", resp.Msg.Status)

	return resp.Msg.ClusterId, resp.Msg.MissingResources, nil
}

// SendTelemetryLogs sends a batch of log entries to the Dakr service.
func (c *RealDakrClient) SendTelemetryLogs(
	ctx context.Context,
	in *gen.SendTelemetryLogsRequest,
) (*gen.SendTelemetryLogsResponse, error) {
	c.logger.V(1).Info("Sending telemetry logs to Dakr", "count", len(in.Logs))

	req := connect.NewRequest(in)

	// Set cluster and team IDs if they are not already in the request body
	// (this is where we set the cluster id and team id, my assumption is that we always have those thing in our parent context)
	if in.ClusterId == "" {
		if clusterID, ok := ctx.Value("cluster_id").(string); ok {
			in.ClusterId = clusterID
		}
	}
	if in.TeamId == "" {
		if teamID, ok := ctx.Value("team_id").(string); ok {
			in.TeamId = teamID
		}
	}

	// Send to Dakr
	resp, err := c.client.SendTelemetryLogs(ctx, req)
	if err != nil {
		c.logger.Error(err, "Failed to send telemetry logs to Dakr")
		return nil, fmt.Errorf("failed to send telemetry logs to Dakr: %w", err)
	}

	c.logger.V(1).
		Info("Successfully sent telemetry logs to Dakr", "processed_count", resp.Msg.ProcessedCount)
	return resp.Msg, nil
}

// ExchangePATForClusterToken exchanges a PAT token for a cluster token
func (c *RealDakrClient) ExchangePATForClusterToken(
	ctx context.Context,
	in ClusterTokenExchangeRequest,
) (ClusterTokenExchangeResult, error) {
	// Create the request
	req := connect.NewRequest(&gen.CreateClusterTokenRequest{
		ClusterName:   in.ClusterName,
		K8SProvider:   in.K8sProvider,
		KubeSystemUid: in.KubeSystemUID,
		ClusterId:     in.ClusterID,
	})
	// Add PAT token to the request header (overrides the default client headers auth)
	req.Header().Set("Authorization", fmt.Sprintf("Bearer %s", in.PATToken))

	// Note: We use the clientHeaders but manually override the Authorization header above
	versionInfo := version.Get()
	clientHeader := DefaultOperatorType
	if versionInfo.String() != "" {
		clientHeader = fmt.Sprintf("%s/%s", DefaultOperatorType, versionInfo.String())
	}
	req.Header().Set(HeaderClient, clientHeader)
	req.Header().Set(HeaderOperatorType, DefaultOperatorType)
	if versionInfo.String() != "" {
		req.Header().Set(HeaderOperatorVersion, versionInfo.String())
	}
	if versionInfo.GitCommit != "" {
		req.Header().Set(HeaderOperatorGitSHA, versionInfo.GitCommit)
	}

	// Call the cluster service
	resp, err := c.clusterClient.CreateClusterToken(ctx, req)
	if err != nil {
		c.logger.Error(err, "Failed to exchange PAT for cluster token")
		return ClusterTokenExchangeResult{}, fmt.Errorf("failed to exchange PAT for cluster token: %w", err)
	}

	c.logger.Info("Exchanged PAT for cluster token",
		"clusterId", resp.Msg.ClusterId, "reattached", resp.Msg.Reattached)
	return ClusterTokenExchangeResult{
		Token: resp.Msg.Token, ClusterID: resp.Msg.ClusterId, Reattached: resp.Msg.Reattached,
	}, nil
}

// SendNetworkTrafficMetrics pushes network traffic metrics from a node
func (c *RealDakrClient) SendNetworkTrafficMetrics(
	ctx context.Context,
	req *gen.SendNetworkTrafficMetricsRequest,
) (*gen.SendNetworkTrafficMetricsResponse, error) {
	connectReq := connect.NewRequest(req)

	// Pass through context values if needed (e.g. cluster_id)
	if ctx.Value("cluster_id") != nil {
		clusterString, _ := ctx.Value("cluster_id").(string)
		connectReq.Header().Set("cluster_id", clusterString)
	}

	c.logger.Info("Sending network traffic metrics to Dakr",
		"items", len(req.Items),
		"dns_lookups", len(req.DnsLookups),
		"node", req.NodeName)

	resp, err := c.client.SendNetworkTrafficMetrics(ctx, connectReq)
	if err != nil {
		c.logger.Error(err, "Failed to send network traffic metrics to Dakr")
		return nil, fmt.Errorf("failed to send network traffic metrics to Dakr: %w", err)
	}

	c.logger.Info("Successfully sent network traffic metrics", "status", "ok")

	return resp.Msg, nil
}

// SendScalerMetrics pushes a batch of KEDA scaler metric samples to Dakr.
// If clusterID or teamID are empty the values are resolved from the context
// ("cluster_id" / "team_id" keys) so callers that don't carry them at
// construction time can still pass "" and rely on context injection.
//
// Note: in production the manager starts collectors with a bare context, so
// the context path above is rarely populated. The authoritative cluster_id and
// team_id are set server-side by dakr's ClusterTokenAuth middleware from the
// Bearer token — the same pattern used by SendNetworkTrafficMetrics. Do not
// rely on the context values being present; they are a convenience fallback
// only.
func (c *RealDakrClient) SendScalerMetrics(
	ctx context.Context,
	clusterID string,
	teamID string,
	samples []*gen.ScalerMetricSample,
) error {
	if clusterID == "" {
		if v, ok := ctx.Value("cluster_id").(string); ok {
			clusterID = v
		}
	}
	if teamID == "" {
		if v, ok := ctx.Value("team_id").(string); ok {
			teamID = v
		}
	}

	req := &gen.SendScalerMetricsRequest{
		ClusterId: clusterID,
		TeamId:    teamID,
		Samples:   samples,
	}

	connectReq := connect.NewRequest(req)

	c.logger.Info("Sending KEDA scaler metrics to Dakr",
		"samples", len(samples),
		"cluster_id", clusterID)

	_, err := c.client.SendScalerMetrics(ctx, connectReq)
	if err != nil {
		c.logger.Error(err, "Failed to send KEDA scaler metrics to Dakr")
		return fmt.Errorf("failed to send KEDA scaler metrics to Dakr: %w", err)
	}

	c.logger.Info("Successfully sent KEDA scaler metrics")
	return nil
}

// SendContainerRedMetrics pushes per-container inbound RED metrics from a node.
//
// There is no retry here, and there must not be one. The items are per-minute
// deltas destined for a SummingMergeTree, so a re-sent batch is added to the one
// that already landed and is indistinguishable from real extra traffic. Losing a
// minute is recoverable by looking at the next one; double counting one is not
// recoverable at all.
//
// That is enforced by noRetryProcedures rather than by this comment: the client's
// retry interceptor applies to every procedure it wraps, so the exemption has to be
// registered there. TestSendContainerRedMetricsIsNeverRetried is what fails if the
// registration is dropped.
func (c *RealDakrClient) SendContainerRedMetrics(
	ctx context.Context,
	req *gen.SendContainerRedMetricsRequest,
) (*gen.SendContainerRedMetricsResponse, error) {
	connectReq := connect.NewRequest(req)

	// Pass through context values if needed (e.g. cluster_id)
	if ctx.Value("cluster_id") != nil {
		clusterString, _ := ctx.Value("cluster_id").(string)
		connectReq.Header().Set("cluster_id", clusterString)
	}

	c.logger.Info("Sending container RED metrics to Dakr",
		"items", len(req.Items),
		"node", req.NodeName)

	resp, err := c.client.SendContainerRedMetrics(ctx, connectReq)
	if err != nil {
		c.logger.Error(err, "Failed to send container RED metrics to Dakr")
		return nil, fmt.Errorf("failed to send container RED metrics to Dakr: %w", err)
	}

	c.logger.Info("Successfully sent container RED metrics", "status", "ok")

	return resp.Msg, nil
}

// ReportHealth reports the health status of the operator to Dakr
func (c *RealDakrClient) ReportHealth(ctx context.Context, req *gen.ReportHealthRequest) error {
	_, err := c.operatorHealthClient.ReportHealth(ctx, connect.NewRequest(req))
	return err
}

// NewPercentileFetcher creates a DakrPercentileFetcher that uses the DAKR
// control plane to retrieve pre-computed workload percentiles, replacing the
// local Prometheus dependency for historical metrics.
func (c *RealDakrClient) NewPercentileFetcher() *DakrPercentileFetcher {
	return NewDakrPercentileFetcher(c.k8sClient, c.clientHeaders, c.logger)
}
