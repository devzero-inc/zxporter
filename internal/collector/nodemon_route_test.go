package collector

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const routeTestNamespace = "devzero-system"

// routeTestContainer carries every nodemon-only field, CFS throttling and PSI
// included: the fields the kubelet fallback cannot supply.
var routeTestContainer = UnifiedContainerMetric{
	NodeName: "node-a", Namespace: "ns", Pod: "pod", Container: "app",
	Timestamp:         time.Date(2026, time.December, 11, 12, 0, 0, 0, time.UTC),
	CPUUsageNanoCores: 42, MemoryWorkingSet: 84, MemoryCacheBytes: 89,
	NetworkRxBytes: 87, NetworkTxBytes: 88,
	CfsPeriods: 11, CfsThrottledPeriods: 12, CfsThrottledUsec: 13,
	CPUPressureSomeUsec: 15, MemoryPressureSomeUsec: 16, MemoryPressureFullUsec: 17,
}

// routeTestCluster is one node whose nodemon pod is served both directly (the
// pod IP) and through a fake API server's pods/proxy subresource.
type routeTestCluster struct {
	client *NodemonClient

	directBlocked atomic.Bool
	// proxyTimesOut makes the proxy request time out, as when the API server
	// cannot reach the pod IP either.
	proxyTimesOut atomic.Bool
	// proxyStatus, when non-zero, is what the API server answers on the
	// proxy instead of forwarding (403: zxporter lacks pods/proxy RBAC).
	proxyStatus atomic.Int32

	mu            sync.Mutex
	directPaths   []string
	proxiedPods   []string
	proxiedPaths  []string
	currentTimeAt time.Time
}

func (c *routeTestCluster) directCalls(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, p := range c.directPaths {
		if p == path {
			n++
		}
	}
	return n
}

func (c *routeTestCluster) proxyCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.proxiedPaths)
}

func (c *routeTestCluster) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.currentTimeAt = c.currentTimeAt.Add(d)
}

func newRouteTestCluster(t *testing.T) *routeTestCluster {
	t.Helper()
	cluster := &routeTestCluster{currentTimeAt: time.Date(2026, time.December, 11, 12, 0, 0, 0, time.UTC)}

	nodemon := http.NewServeMux()
	nodemon.HandleFunc(nodemonHealthPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("OK"))
	})
	nodemon.HandleFunc(containerSnapshotPath, func(w http.ResponseWriter, _ *http.Request) {
		writeNodeSnapshotTestJSON(t, w, map[string]any{
			"schema_version":    1,
			"container_metrics": []UnifiedContainerMetric{routeTestContainer},
			"runtime_metrics":   NodemonRuntimeMetrics{},
			"sections": map[string]any{
				"containers": map[string]any{"state": "ready"},
				"runtime":    map[string]any{"state": "disabled"},
			},
		})
	})
	nodemon.HandleFunc("/v2/container/metrics", func(w http.ResponseWriter, _ *http.Request) {
		writeNodeSnapshotTestJSON(t, w, []UnifiedContainerMetric{routeTestContainer})
	})
	nodemon.HandleFunc(nodeSnapshotPath, func(w http.ResponseWriter, _ *http.Request) {
		writeNodeSnapshotTestJSON(t, w, map[string]any{
			"schema_version": 1,
			"node_metrics":   map[string]any{"node_name": "node-a", "cpu_usage_nanocores": 7},
			"sections": map[string]any{
				"node": map[string]any{"state": "ready"},
				"gpu":  map[string]any{"state": "disabled"},
			},
		})
	})
	nodemon.HandleFunc("/pvc/metrics", func(w http.ResponseWriter, _ *http.Request) {
		writeNodeSnapshotTestJSON(t, w, []UnifiedPVCMetric{{Namespace: "ns", PVCName: "data", UsedBytes: 5}})
	})
	nodemon.HandleFunc("/container/runtime-metrics", func(w http.ResponseWriter, _ *http.Request) {
		writeNodeSnapshotTestJSON(t, w, NodemonRuntimeMetrics{
			Runtimes: []NodemonRuntimeProcessMetrics{{Runtime: "go", Pod: "pod"}},
		})
	})

	direct := httptest.NewServer(nodemon)
	t.Cleanup(direct.Close)
	directURL, err := url.Parse(direct.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(directURL.Port())
	require.NoError(t, err)

	podsPath := "/api/v1/namespaces/" + routeTestNamespace + "/pods"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == podsPath {
			writeNodeSnapshotTestJSON(t, w, corev1.PodList{
				TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"},
				Items: []corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{Name: "zxporter-nodemon-abcde", Namespace: routeTestNamespace},
					Spec:       corev1.PodSpec{NodeName: "node-a"},
					Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
				}},
			})
			return
		}
		remainder, ok := strings.CutPrefix(r.URL.Path, podsPath+"/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		pod, path, ok := strings.Cut(remainder, "/proxy")
		if !ok {
			http.NotFound(w, r)
			return
		}
		cluster.mu.Lock()
		cluster.proxiedPods = append(cluster.proxiedPods, pod)
		cluster.proxiedPaths = append(cluster.proxiedPaths, path)
		cluster.mu.Unlock()
		if status := cluster.proxyStatus.Load(); status != 0 {
			w.WriteHeader(int(status))
			return
		}
		r.URL.Path = path
		nodemon.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)

	k8sClient, err := kubernetes.NewForConfig(&rest.Config{Host: api.URL})
	require.NoError(t, err)
	client := NewNodemonClient(k8sClient, routeTestNamespace, logr.Discard(), time.Second)
	client.port = port
	client.routes.now = func() time.Time {
		cluster.mu.Lock()
		defer cluster.mu.Unlock()
		return cluster.currentTimeAt
	}
	client.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cluster.mu.Lock()
		cluster.directPaths = append(cluster.directPaths, r.URL.Path)
		cluster.mu.Unlock()
		if cluster.directBlocked.Load() {
			return nil, routeTestTimeoutError{}
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	require.NotNil(t, client.proxy)
	apiTransport := client.proxy.client.Transport
	if apiTransport == nil {
		apiTransport = http.DefaultTransport
	}
	client.proxy.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if cluster.proxyTimesOut.Load() {
			cluster.mu.Lock()
			cluster.proxiedPaths = append(cluster.proxiedPaths, r.URL.Path)
			cluster.mu.Unlock()
			return nil, routeTestTimeoutError{}
		}
		return apiTransport.RoundTrip(r)
	})
	cluster.client = client
	return cluster
}

func TestFetchAllContainerSnapshots_ProxyFallbackWhenThePodIPIsBlocked(t *testing.T) {
	tests := []struct {
		name           string
		proxyStatus    int
		wantContainers []UnifiedContainerMetric
		wantFailed     bool
	}{
		{
			name:           "proxy answers: full nodemon metrics, node not failed",
			wantContainers: []UnifiedContainerMetric{routeTestContainer},
		},
		{
			name:        "proxy refused too: node goes to the kubelet fallback",
			proxyStatus: http.StatusForbidden,
			wantFailed:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newRouteTestCluster(t)
			cluster.directBlocked.Store(true)
			cluster.proxyStatus.Store(int32(tt.proxyStatus))

			got, err := cluster.client.FetchAllContainerSnapshots(t.Context())
			require.NoError(t, err)

			require.Equal(t, tt.wantContainers, got.ContainerMetrics)
			_, failed := got.FailedContainerNodes["node-a"]
			require.Equal(t, tt.wantFailed, failed)
			require.Equal(t, 1, cluster.directCalls(containerSnapshotPath))
			cluster.mu.Lock()
			defer cluster.mu.Unlock()
			require.Equal(t, []string{"zxporter-nodemon-abcde:" + strconv.Itoa(cluster.client.port)}, cluster.proxiedPods)
			require.Equal(t, []string{containerSnapshotPath}, cluster.proxiedPaths)
		})
	}
}

// Every caller of the shared client gets the proxy fallback, not only the
// container collector's snapshot.
func TestNodemonClient_EveryFetchUsesTheProxyWhenThePodIPIsBlocked(t *testing.T) {
	tests := []struct {
		name  string
		fetch func(t *testing.T, c *NodemonClient)
	}{
		{name: "PVC metrics", fetch: func(t *testing.T, c *NodemonClient) {
			got, _, err := c.FetchAllPVCMetrics(t.Context())
			require.NoError(t, err)
			require.Equal(t, []UnifiedPVCMetric{{Namespace: "ns", PVCName: "data", UsedBytes: 5}}, got)
		}},
		{name: "node snapshot", fetch: func(t *testing.T, c *NodemonClient) {
			got, err := c.FetchNodeSnapshotByNode(t.Context(), "node-a")
			require.NoError(t, err)
			require.NotNil(t, got.NodeMetric)
			require.Equal(t, uint64(7), got.NodeMetric.CPUUsageNanoCores)
		}},
		{name: "runtime metrics", fetch: func(t *testing.T, c *NodemonClient) {
			got, err := c.FetchAllRuntimeMetrics(t.Context())
			require.NoError(t, err)
			require.Equal(t, []NodemonRuntimeProcessMetrics{{Runtime: "go", Pod: "pod"}}, got.Runtimes)
		}},
		{name: "container metrics", fetch: func(t *testing.T, c *NodemonClient) {
			got, failed, err := c.FetchAllContainerMetrics(t.Context())
			require.NoError(t, err)
			require.Empty(t, failed)
			require.Equal(t, []UnifiedContainerMetric{routeTestContainer}, got)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newRouteTestCluster(t)
			cluster.directBlocked.Store(true)
			tt.fetch(t, cluster.client)
			require.Equal(t, 1, cluster.proxyCalls())
		})
	}
}

func TestFetchAllContainerSnapshots_RemembersTheProxyAndReturnsToDirectOnceItHeals(t *testing.T) {
	cluster := newRouteTestCluster(t)
	cluster.directBlocked.Store(true)
	sweep := func() {
		t.Helper()
		got, err := cluster.client.FetchAllContainerSnapshots(t.Context())
		require.NoError(t, err)
		require.Equal(t, []UnifiedContainerMetric{routeTestContainer}, got.ContainerMetrics)
	}

	// Sweep 1 learns the pod IP is blocked.
	sweep()
	require.Equal(t, 1, cluster.directCalls(containerSnapshotPath))
	require.Equal(t, 1, cluster.proxyCalls())

	// Sweep 2, inside the re-probe interval, goes straight to the proxy.
	cluster.advance(nodemonDirectReprobeInterval - time.Second)
	sweep()
	require.Equal(t, 1, cluster.directCalls(containerSnapshotPath))
	require.Zero(t, cluster.directCalls(nodemonHealthPath))
	require.Equal(t, 2, cluster.proxyCalls())

	// The network heals. Sweep 3, past the interval, still serves from the
	// proxy and probes the direct route in the background.
	cluster.directBlocked.Store(false)
	cluster.advance(time.Second)
	sweep()
	require.Equal(t, 3, cluster.proxyCalls())
	require.Eventually(t, func() bool {
		cluster.client.routes.mu.Lock()
		defer cluster.client.routes.mu.Unlock()
		return !cluster.client.routes.byNode["node-a"].useProxy
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, cluster.directCalls(nodemonHealthPath))

	// Sweep 4 is direct again.
	sweep()
	require.Equal(t, 2, cluster.directCalls(containerSnapshotPath))
	require.Equal(t, 3, cluster.proxyCalls())
}

// routeTestTimeoutError is a dial that timed out: a net.Error whose Timeout is
// true, as http.Client reports a request that hit its timeout.
type routeTestTimeoutError struct{}

func (routeTestTimeoutError) Error() string   { return "dial tcp 127.0.0.1:6061: i/o timeout" }
func (routeTestTimeoutError) Timeout() bool   { return true }
func (routeTestTimeoutError) Temporary() bool { return true }

// A node that neither route reaches costs one request timeout per route. When
// every route timed out, later sweeps skip the node for the backoff instead of
// paying both timeouts again; a fast refusal, or a replaced nodemon pod, does
// not wait.
func TestFetchAllContainerSnapshots_SkipsANodeWhoseEveryRouteTimedOut(t *testing.T) {
	tests := []struct {
		name string
		// proxyRefused answers the proxy with 403 instead of timing it out.
		proxyRefused bool
		// podReplaced gives the node a new nodemon pod before the second sweep.
		podReplaced bool
		// wantSecondSweepCalls is the requests the second sweep sends, over
		// both routes together.
		wantSecondSweepCalls int
	}{
		{name: "both routes time out: second sweep sends nothing", wantSecondSweepCalls: 0},
		{name: "proxy refused fast: second sweep tries both again", proxyRefused: true, wantSecondSweepCalls: 2},
		{name: "nodemon pod replaced: second sweep tries both again", podReplaced: true, wantSecondSweepCalls: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newRouteTestCluster(t)
			cluster.directBlocked.Store(true)
			if tt.proxyRefused {
				cluster.proxyStatus.Store(http.StatusForbidden)
			} else {
				cluster.proxyTimesOut.Store(true)
			}
			calls := func() int { return cluster.directCalls(containerSnapshotPath) + cluster.proxyCalls() }

			got, err := cluster.client.FetchAllContainerSnapshots(t.Context())
			require.NoError(t, err)
			require.Contains(t, got.FailedContainerNodes, "node-a")
			require.Equal(t, 2, calls())

			if tt.podReplaced {
				cluster.client.mu.Lock()
				cluster.client.nodeToPod["node-a"] = "zxporter-nodemon-fghij"
				cluster.client.mu.Unlock()
			}
			cluster.advance(nodemonUnreachableBackoff - time.Second)
			got, err = cluster.client.FetchAllContainerSnapshots(t.Context())
			require.NoError(t, err)
			require.Contains(t, got.FailedContainerNodes, "node-a")
			require.Equal(t, 2+tt.wantSecondSweepCalls, calls())
		})
	}
}

// Once the backoff ends the node is tried again, and a route that answers
// brings its metrics back.
func TestFetchAllContainerSnapshots_RetriesAnUnreachableNodeAfterTheBackoff(t *testing.T) {
	cluster := newRouteTestCluster(t)
	cluster.directBlocked.Store(true)
	cluster.proxyTimesOut.Store(true)
	_, err := cluster.client.FetchAllContainerSnapshots(t.Context())
	require.NoError(t, err)

	cluster.proxyTimesOut.Store(false)
	cluster.advance(nodemonUnreachableBackoff)
	got, err := cluster.client.FetchAllContainerSnapshots(t.Context())
	require.NoError(t, err)
	require.Equal(t, []UnifiedContainerMetric{routeTestContainer}, got.ContainerMetrics)
	require.Empty(t, got.FailedContainerNodes)
}

func testDirectEndpoint(c *NodemonClient, baseURL string) nodemonEndpoint {
	return nodemonEndpoint{route: nodemonRouteDirect, baseURL: baseURL, client: c.httpClient}
}

// A node remembered on the proxy still reaches nodemon directly when the API
// server starts refusing the proxy (its RBAC removed, say), within one sweep.
func TestFetchAllContainerSnapshots_ProxiedNodeFallsBackToDirectWhenTheProxyIsRefused(t *testing.T) {
	cluster := newRouteTestCluster(t)
	cluster.directBlocked.Store(true)
	_, err := cluster.client.FetchAllContainerSnapshots(t.Context())
	require.NoError(t, err)

	cluster.directBlocked.Store(false)
	cluster.proxyStatus.Store(http.StatusForbidden)
	got, err := cluster.client.FetchAllContainerSnapshots(t.Context())
	require.NoError(t, err)
	require.Equal(t, []UnifiedContainerMetric{routeTestContainer}, got.ContainerMetrics)
	require.Empty(t, got.FailedContainerNodes)
	require.Equal(t, 2, cluster.proxyCalls())
	require.Equal(t, 2, cluster.directCalls(containerSnapshotPath))
}
