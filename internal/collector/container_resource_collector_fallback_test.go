package collector

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// kubeletContainerSummaryRoundTripper fakes the API-server node proxy
// (/api/v1/nodes/<node>/proxy/stats/summary) for the container fallback: each
// node's summary carries one pod, "pod-<node>", with one container "app".
// Every request sleeps delay first; nodes in failNodes answer 500. It records
// the peak number of requests in flight at once.
type kubeletContainerSummaryRoundTripper struct {
	delay     time.Duration
	failNodes map[string]bool

	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (rt *kubeletContainerSummaryRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	const prefix = "/api/v1/nodes/"
	const suffix = "/proxy/stats/summary"
	path := req.URL.Path
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return jsonResponse(http.StatusNotFound, map[string]string{"error": "unexpected path " + path}), nil
	}
	nodeName := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)

	n := rt.inFlight.Add(1)
	defer rt.inFlight.Add(-1)
	for {
		peak := rt.maxInFlight.Load()
		if n <= peak || rt.maxInFlight.CompareAndSwap(peak, n) {
			break
		}
	}
	if err := simSleep(req, rt.delay); err != nil {
		return nil, err
	}

	if rt.failNodes[nodeName] {
		return jsonResponse(http.StatusInternalServerError, map[string]string{"error": "kubelet unavailable"}), nil
	}
	usage := uint64(100_000_000)
	working := uint64(64 * 1024 * 1024)
	return jsonResponse(http.StatusOK, kubeletSummary{
		Node: kubeletNodeStats{NodeName: nodeName},
		Pods: []kubeletPodStats{{
			PodRef: kubeletPodReference{Name: "pod-" + nodeName, Namespace: "ns1"},
			Containers: []kubeletContainerStats{{
				Name:   "app",
				CPU:    &kubeletCPUStats{Time: time.Now(), UsageNanoCores: &usage},
				Memory: &kubeletMemoryStats{WorkingSetBytes: &working},
			}},
		}},
	}), nil
}

// newFallbackTestCollector builds a ContainerResourceCollector with one pod
// on each of nodeCount nodes ("node-00", "node-01", ...) and no nodemon pod
// anywhere, so every node is uncovered and goes through the kubelet fallback,
// served by rt. Returns the collector and the node names.
func newFallbackTestCollector(t *testing.T, nodeCount int, rt *kubeletContainerSummaryRoundTripper) (*ContainerResourceCollector, []string) {
	t.Helper()
	nodes := make([]string, nodeCount)
	pods := make([]*corev1.Pod, nodeCount)
	for i := range nodeCount {
		nodes[i] = fmt.Sprintf("node-%02d", i)
		pods[i] = testPod("ns1", "pod-"+nodes[i], nodes[i], "app")
	}
	informer, stopCh := newSyncedPodInformer(t, pods...)
	t.Cleanup(func() { close(stopCh) })

	client, err := kubernetes.NewForConfigAndClient(
		&rest.Config{Host: "http://fake-apiserver", QPS: -1},
		&http.Client{Transport: rt},
	)
	require.NoError(t, err)

	return &ContainerResourceCollector{
		// An empty, fresh discovery cache: no node has a nodemon pod.
		nodemonClient: &NodemonClient{log: logr.Discard(), nodeToIP: map[string]string{}, lastRefreshed: time.Now()},
		kubeletClient: NewKubeletSummaryClient(client, logr.Discard(), 0),
		podInformer:   informer,
		logger:        logr.Discard(),
	}, nodes
}

// fallbackPodNames returns the sorted pod names of the fallback's metrics.
func fallbackPodNames(metrics []UnifiedContainerMetric) []string {
	names := make([]string, 0, len(metrics))
	for _, m := range metrics {
		names = append(names, m.Pod)
	}
	sort.Strings(names)
	return names
}

// With 45 uncovered nodes and a kubelet proxy that takes 100ms per call, the
// fallback must finish in about ceil(45/20) = 3 rounds (~300ms), not 45 serial
// calls (~4.5s), never exceed maxConcurrentKubeletFallbackFetches in flight,
// and still return every node's container.
func TestFallbackContainerMetrics_FetchesUncoveredNodesConcurrentlyWithinTheLimit(t *testing.T) {
	const nodeCount = 45
	const delay = 100 * time.Millisecond
	rt := &kubeletContainerSummaryRoundTripper{delay: delay}
	c, nodes := newFallbackTestCollector(t, nodeCount, rt)

	start := time.Now()
	got := c.fallbackContainerMetrics(context.Background(), nil)
	elapsed := time.Since(start)

	want := make([]string, 0, nodeCount)
	for _, n := range nodes {
		want = append(want, "pod-"+n)
	}
	sort.Strings(want)
	require.Equal(t, want, fallbackPodNames(got), "every uncovered node's container must be returned")
	for _, m := range got {
		require.Equal(t, "pod-"+m.NodeName, m.Pod, "metric attributed to the wrong node")
	}

	rounds := (nodeCount + maxConcurrentKubeletFallbackFetches - 1) / maxConcurrentKubeletFallbackFetches
	require.Equal(t, int32(maxConcurrentKubeletFallbackFetches), rt.maxInFlight.Load(),
		"fallback must run exactly maxConcurrentKubeletFallbackFetches proxy calls at once")
	require.GreaterOrEqual(t, elapsed, time.Duration(rounds)*delay)
	// Serial would be nodeCount*delay = 4.5s; allow generous scheduling slack
	// over the ideal 300ms while staying far below that.
	require.Less(t, elapsed, time.Duration(rounds+5)*delay,
		"fallback took %s for %d nodes; serial would take %s", elapsed, nodeCount, time.Duration(nodeCount)*delay)
}

// A node whose kubelet proxy call fails is skipped; every other node's
// container is still returned.
func TestFallbackContainerMetrics_SkipsOnlyTheNodeWhoseKubeletCallFails(t *testing.T) {
	rt := &kubeletContainerSummaryRoundTripper{failNodes: map[string]bool{"node-03": true}}
	c, nodes := newFallbackTestCollector(t, 8, rt)

	got := c.fallbackContainerMetrics(context.Background(), nil)

	var want []string
	for _, n := range nodes {
		if n != "node-03" {
			want = append(want, "pod-"+n)
		}
	}
	require.Equal(t, want, fallbackPodNames(got))
}
