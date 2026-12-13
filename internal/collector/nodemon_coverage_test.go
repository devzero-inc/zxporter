package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
	"github.com/devzero-inc/zxporter/internal/health"
	"github.com/devzero-inc/zxporter/internal/nodemon"
)

// coverageInput builds the inputs computeNodemonCoverage reads for a cluster
// whose nodes split into served / kubelet-fallback / no-data counts. Fallback
// and no-data nodes alternate between "has a nodemon pod that failed" and "has
// no nodemon pod", so both ways of losing nodemon are exercised.
func coverageInput(served, viaKubelet, noData int) (map[string]*corev1.Pod, map[string]bool, map[string]struct{}, []UnifiedContainerMetric) {
	pods := map[string]*corev1.Pod{}
	nodemonNodes := map[string]bool{}
	failed := map[string]struct{}{}
	var fallback []UnifiedContainerMetric
	addNode := func(node string) {
		pod := testPod("ns", "pod-"+node, node, "app")
		pods["ns/pod-"+node] = pod
	}
	for i := 0; i < served; i++ {
		node := fmt.Sprintf("served-%d", i)
		addNode(node)
		nodemonNodes[node] = true
	}
	for i := 0; i < viaKubelet; i++ {
		node := fmt.Sprintf("kubelet-%d", i)
		addNode(node)
		if i%2 == 0 {
			nodemonNodes[node] = true
			failed[node] = struct{}{}
		}
		fallback = append(fallback, UnifiedContainerMetric{NodeName: node, Namespace: "ns", Pod: "pod-" + node, Container: "app"})
	}
	for i := 0; i < noData; i++ {
		node := fmt.Sprintf("nodata-%d", i)
		addNode(node)
		if i%2 == 0 {
			nodemonNodes[node] = true
			failed[node] = struct{}{}
		}
	}
	return pods, nodemonNodes, failed, fallback
}

func newCoverageTestCollector(hm *health.HealthManager, tl *fakeTelemetryLogger) *ContainerResourceCollector {
	c := &ContainerResourceCollector{logger: logr.Discard(), telemetryLogger: tl}
	c.SetHealthManager(hm)
	return c
}

func TestReportNodemonCoverage_StatusByShareOfNodesWithoutNodemon(t *testing.T) {
	tests := []struct {
		name                       string
		served, viaKubelet, noData int
		wantStatus                 health.HealthStatus
	}{
		{name: "all served", served: 100, wantStatus: health.HealthStatusHealthy},
		{name: "9 percent uncovered", served: 91, viaKubelet: 9, wantStatus: health.HealthStatusHealthy},
		{name: "exactly 10 percent uncovered", served: 90, viaKubelet: 6, noData: 4, wantStatus: health.HealthStatusHealthy},
		{name: "11 percent uncovered", served: 89, viaKubelet: 6, noData: 5, wantStatus: health.HealthStatusDegraded},
		{name: "11 percent with no data only", served: 89, noData: 11, wantStatus: health.HealthStatusDegraded},
		{name: "prod shape: 2 of 254 served", served: 2, viaKubelet: 252, wantStatus: health.HealthStatusDegraded},
		{name: "no nodes with pods", wantStatus: health.HealthStatusHealthy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hm := health.NewHealthManager()
			tl := &fakeTelemetryLogger{}
			c := newCoverageTestCollector(hm, tl)

			pods, nodemonNodes, failed, fallback := coverageInput(tt.served, tt.viaKubelet, tt.noData)
			// Sustained for exactly the cycles DEGRADED waits for.
			for i := 0; i < nodemonCoverageDegradedCycles; i++ {
				c.reportNodemonCoverage(computeNodemonCoverage(pods, nodemonNodes, failed, fallback, 2500*time.Millisecond))
			}

			wantNodemon, wantStreak := "installed", "0"
			if len(nodemonNodes) == 0 {
				wantNodemon = "not_installed"
			}
			if tt.wantStatus == health.HealthStatusDegraded {
				wantStreak = strconv.Itoa(nodemonCoverageDegradedCycles)
			}

			st, ok := hm.GetStatus(health.ComponentNodemonCoverage)
			require.True(t, ok)
			require.Equal(t, tt.wantStatus, st.Status)
			require.Equal(t, map[string]string{
				"nodemon_pods":             strconv.Itoa(len(nodemonNodes)),
				"nodes_with_pods":          strconv.Itoa(tt.served + tt.viaKubelet + tt.noData),
				"served":                   strconv.Itoa(tt.served),
				"kubelet_fallback":         strconv.Itoa(tt.viaKubelet),
				"no_data":                  strconv.Itoa(tt.noData),
				"fargate_nodes":            "0",
				"cycle_seconds":            "2.5",
				"nodemon":                  wantNodemon,
				"nodemon_pods_not_running": "0",
				"degraded_cycles":          wantStreak,
			}, st.Metadata)

			warns := tl.reportsWithEventType("nodemon_coverage_degraded")
			if tt.wantStatus == health.HealthStatusDegraded {
				require.Len(t, warns, 1, "one WARN per DEGRADED cycle, not per node or per sub-threshold cycle")
				require.Equal(t, gen.LogLevel_LOG_LEVEL_WARN, warns[0].level)
				require.Equal(t, strconv.Itoa(tt.viaKubelet), warns[0].fields["kubelet_fallback"])
				require.Equal(t, strconv.Itoa(tt.noData), warns[0].fields["no_data"])
			} else {
				require.Empty(t, warns)
			}
		})
	}
}

func TestComputeNodemonCoverage_CountsOnlyNodesWithRunningPods(t *testing.T) {
	running := testPod("ns", "run", "node-a", "app")
	pending := testPod("ns", "pending", "", "app")
	pending.Status.Phase = corev1.PodPending
	completed := testPod("ns", "done", "node-b", "app")
	completed.Status.Phase = corev1.PodSucceeded

	cov := computeNodemonCoverage(
		map[string]*corev1.Pod{"ns/run": running, "ns/pending": pending, "ns/done": completed},
		map[string]bool{"node-a": true, "node-c": true},
		nil, nil, 0,
	)

	// node-b's only pod finished, so it needs no metrics; node-c has nodemon
	// but no watched pods. Neither may count against coverage.
	require.Equal(t, nodemonCoverage{NodemonPods: 2, NodesWithPods: 1, Served: 1}, cov)
}

// EKS Fargate nodes cannot run the nodemon DaemonSet. They are counted apart
// and kept out of the ratio, whether recognised by the pod's scheduler or by
// the node's name, so 9 served nodes plus 2 Fargate nodes read HEALTHY rather
// than 2 of 11 (18%) uncovered.
func TestComputeNodemonCoverage_FargateNodesDoNotCountAgainstCoverage(t *testing.T) {
	pods, nodemonNodes, failed, fallback := coverageInput(9, 0, 0)

	byScheduler := testPod("karpenter", "karpenter-a", "ip-10-0-1-1.ec2.internal", "controller")
	byScheduler.Spec.SchedulerName = "fargate-scheduler"
	byName := testPod("karpenter", "karpenter-b", "fargate-ip-10-0-1-2.ec2.internal", "controller")
	pods["karpenter/karpenter-a"] = byScheduler
	pods["karpenter/karpenter-b"] = byName
	fallback = append(fallback,
		UnifiedContainerMetric{NodeName: byScheduler.Spec.NodeName, Namespace: "karpenter", Pod: "karpenter-a", Container: "controller"},
		UnifiedContainerMetric{NodeName: byName.Spec.NodeName, Namespace: "karpenter", Pod: "karpenter-b", Container: "controller"},
	)

	cov := computeNodemonCoverage(pods, nodemonNodes, failed, fallback, 0)

	require.Equal(t, nodemonCoverage{NodemonPods: 9, NodesWithPods: 9, FargateNodes: 2, Served: 9}, cov)
	require.False(t, cov.degraded())
}

// When nodemon discovery itself fails, neither nodemon nor the kubelet
// fallback runs, so the cycle collected nothing: the component must say so
// instead of keeping the previous cycle's HEALTHY.
func TestCollectAllContainerResources_DiscoveryFailureReportsNoData(t *testing.T) {
	informer, stopCh := newSyncedPodInformer(t,
		testPod("ns1", "pod-a", "node-a", "app"),
		testPod("ns1", "pod-b", "node-b", "app"),
	)
	defer close(stopCh)

	client := k8sfake.NewSimpleClientset()
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})

	hm := health.NewHealthManager()
	tl := &fakeTelemetryLogger{}
	c := &ContainerResourceCollector{
		nodemonClient:   &NodemonClient{k8sClient: client, namespace: "devzero-system", log: logr.Discard()},
		podInformer:     informer,
		logger:          logr.Discard(),
		telemetryLogger: tl,
	}
	c.SetHealthManager(hm)
	// A previous cycle left the component HEALTHY.
	c.reportNodemonCoverage(nodemonCoverage{NodemonPods: 2, NodesWithPods: 2, Served: 2})
	// This cycle is the last one DEGRADED waits for (the streak itself is
	// covered by TestReportNodemonCoverage_DegradedOnlyAfterConsecutiveCycles).
	c.coverageDegradedStreak = nodemonCoverageDegradedCycles - 1

	c.collectAllContainerResources(context.Background())

	st, ok := hm.GetStatus(health.ComponentNodemonCoverage)
	require.True(t, ok)
	require.Equal(t, health.HealthStatusDegraded, st.Status)
	require.Equal(t, "2", st.Metadata["nodes_with_pods"])
	require.Equal(t, "0", st.Metadata["served"])
	require.Equal(t, "2", st.Metadata["no_data"])
	// Zero nodemon pods here means discovery failed, not "not installed".
	require.Equal(t, "discovery_failed", st.Metadata["nodemon"])
	require.Len(t, tl.reportsWithEventType("nodemon_coverage_degraded"), 1)
}

func TestCollectionManagerRegisterCollector_NodemonCoverageUnspecifiedBeforeFirstCycle(t *testing.T) {
	hm := health.NewHealthManager()
	m := NewCollectionManager(&CollectionConfig{}, nil, getTestTelemetryMetrics(), logr.Discard(), &noopTelemetryLogger{}, hm)

	require.NoError(t, m.RegisterCollector(&ContainerResourceCollector{logger: logr.Discard()}))

	st, ok := hm.GetStatus(health.ComponentNodemonCoverage)
	require.True(t, ok, "registering the container collector must register nodemon_coverage")
	require.Equal(t, health.HealthStatusUnspecified, st.Status)
}

func TestContainerResourceCollectorStop_DeregistersNodemonCoverage(t *testing.T) {
	hm := health.NewHealthManager()
	c := newCoverageTestCollector(hm, &fakeTelemetryLogger{})
	c.stopCh = make(chan struct{})
	c.reportNodemonCoverage(nodemonCoverage{NodesWithPods: 1, Served: 1})

	require.NoError(t, c.Stop())

	_, ok := hm.GetStatus(health.ComponentNodemonCoverage)
	require.False(t, ok, "a stopped collector must not keep reporting its last coverage")
}

// summaryRoundTripper serves kubelet /stats/summary through the API-server
// node proxy path for the nodes in podsByNode, one container "app" per pod,
// and 404s every other node.
type summaryRoundTripper struct {
	podsByNode map[string][]string
}

func (rt summaryRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	node := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/api/v1/nodes/"), "/proxy/stats/summary")
	pods, ok := rt.podsByNode[node]
	if !ok {
		return jsonResponse(http.StatusNotFound, map[string]string{"error": "no kubelet for " + node}), nil
	}
	usage := uint64(100_000_000)
	summary := kubeletSummary{Node: kubeletNodeStats{NodeName: node}}
	for _, name := range pods {
		summary.Pods = append(summary.Pods, kubeletPodStats{
			PodRef: kubeletPodReference{Name: name, Namespace: "ns1"},
			Containers: []kubeletContainerStats{{
				Name: "app",
				CPU:  &kubeletCPUStats{Time: time.Now(), UsageNanoCores: &usage},
			}},
		})
	}
	return jsonResponse(http.StatusOK, summary), nil
}

// TestCollectAllContainerResources_ReportsNodemonCoverage drives one real cycle
// over three nodes: node-a's nodemon serves, node-b's nodemon fails and the
// kubelet supplies its containers, node-c has no nodemon and its kubelet fails.
// That is 2 of 3 nodes without nodemon data, so the component is DEGRADED and
// one WARN is emitted for the cycle.
func TestCollectAllContainerResources_ReportsNodemonCoverage(t *testing.T) {
	informer, stopCh := newSyncedPodInformer(t,
		testPod("ns1", "pod-a", "node-a", "app"),
		testPod("ns1", "pod-b", "node-b", "app"),
		testPod("ns1", "pod-c", "node-c", "app"),
	)
	defer close(stopCh)

	// node-a and node-b share the test server; node-b's pod IP is "localhost",
	// so the Host header tells them apart and node-b's nodemon answers 500.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "localhost") || r.URL.Path != containerSnapshotPath {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(containerSnapshotResponse{
			SchemaVersion: snapshotSchemaVersion,
			ContainerMetrics: []UnifiedContainerMetric{{
				NodeName: "node-a", Namespace: "ns1", Pod: "pod-a", Container: "app",
				Timestamp: time.Now(), CPUUsageNanoCores: 1, MemoryWorkingSet: 1,
			}},
			Sections: containerSnapshotSections{
				Containers: snapshotSectionStatus{State: snapshotStateReady},
				Runtime:    snapshotSectionStatus{State: snapshotStateDisabled},
			},
		})
	}))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(parsed.Port())
	require.NoError(t, err)

	kubeletK8s, err := kubernetes.NewForConfigAndClient(
		&rest.Config{Host: "http://fake-apiserver", QPS: -1},
		&http.Client{Transport: summaryRoundTripper{podsByNode: map[string][]string{"node-b": {"pod-b"}}}},
	)
	require.NoError(t, err)

	hm := health.NewHealthManager()
	tl := &fakeTelemetryLogger{}
	c := &ContainerResourceCollector{
		nodemonClient: &NodemonClient{
			port: port, httpClient: server.Client(), log: logr.Discard(),
			nodeToIP:      map[string]string{"node-a": parsed.Hostname(), "node-b": "localhost"},
			lastRefreshed: time.Now(),
		},
		kubeletClient:    NewKubeletSummaryClient(kubeletK8s, logr.Discard(), 0),
		podInformer:      informer,
		batchChan:        make(chan CollectedResource, 10),
		config:           ContainerResourceCollectorConfig{DisableGPUMetrics: true},
		excludedPods:     map[types.NamespacedName]bool{},
		logger:           logr.Discard(),
		telemetryLogger:  tl,
		throttle:         throttleTracker{lastEmitted: make(map[string]time.Time)},
		networkByteRates: nodemon.NewRateCalculator(),
	}
	c.SetHealthManager(hm)
	c.coverageDegradedStreak = nodemonCoverageDegradedCycles - 1

	c.collectAllContainerResources(context.Background())

	st, ok := hm.GetStatus(health.ComponentNodemonCoverage)
	require.True(t, ok)
	require.Equal(t, health.HealthStatusDegraded, st.Status)
	require.Equal(t, "2", st.Metadata["nodemon_pods"])
	require.Equal(t, "3", st.Metadata["nodes_with_pods"])
	require.Equal(t, "1", st.Metadata["served"])
	require.Equal(t, "1", st.Metadata["kubelet_fallback"])
	require.Equal(t, "1", st.Metadata["no_data"])
	require.Len(t, tl.reportsWithEventType("nodemon_coverage_degraded"), 1)
}

// A cluster running no nodemon pod uses the kubelet fallback on every node by
// design. However long that lasts, it reads HEALTHY with nodemon=not_installed
// and never raises the degraded WARN (prod had three such clusters that would
// otherwise hold an open incident forever).
func TestReportNodemonCoverage_NoNodemonPodsIsNotInstalledNotDegraded(t *testing.T) {
	hm := health.NewHealthManager()
	tl := &fakeTelemetryLogger{}
	c := newCoverageTestCollector(hm, tl)

	pods, _, _, fallback := coverageInput(0, 10, 0)
	for i := 0; i < 2*nodemonCoverageDegradedCycles; i++ {
		c.reportNodemonCoverage(computeNodemonCoverage(pods, map[string]bool{}, nil, fallback, time.Second))
	}

	st, ok := hm.GetStatus(health.ComponentNodemonCoverage)
	require.True(t, ok)
	require.Equal(t, health.HealthStatusHealthy, st.Status)
	require.Equal(t, "not_installed", st.Metadata["nodemon"])
	require.Equal(t, "10", st.Metadata["kubelet_fallback"])
	require.Equal(t, "0", st.Metadata["degraded_cycles"])
	require.Empty(t, tl.reportsWithEventType("nodemon_coverage_degraded"))
}

// DEGRADED needs nodemonCoverageDegradedCycles consecutive degraded cycles; a
// healthy cycle in between starts the count again.
func TestReportNodemonCoverage_DegradedOnlyAfterConsecutiveCycles(t *testing.T) {
	hm := health.NewHealthManager()
	tl := &fakeTelemetryLogger{}
	c := newCoverageTestCollector(hm, tl)

	bad := nodemonCoverage{NodemonPods: 10, NodesWithPods: 10, Served: 5, KubeletFallback: 5}
	good := nodemonCoverage{NodemonPods: 10, NodesWithPods: 10, Served: 10}
	steps := []struct {
		cov       nodemonCoverage
		want      health.HealthStatus
		wantWarns int
	}{
		{bad, health.HealthStatusHealthy, 0},
		{bad, health.HealthStatusHealthy, 0},
		{good, health.HealthStatusHealthy, 0},
		{bad, health.HealthStatusHealthy, 0},
		{bad, health.HealthStatusHealthy, 0},
		{bad, health.HealthStatusDegraded, 1},
		{bad, health.HealthStatusDegraded, 2},
		{good, health.HealthStatusHealthy, 2},
	}
	for i, step := range steps {
		c.reportNodemonCoverage(step.cov)
		st, ok := hm.GetStatus(health.ComponentNodemonCoverage)
		require.True(t, ok)
		require.Equal(t, step.want, st.Status, "cycle %d", i+1)
		require.Len(t, tl.reportsWithEventType("nodemon_coverage_degraded"), step.wantWarns, "cycle %d", i+1)
	}
}

// Nodemon discovery lists Running pods only, so a cluster that runs no nodemon
// pod either has none installed or has them all stuck (Pending on a bad image
// tag or pull secret). Only the first may read as not_installed; a stuck
// install counts every node against coverage, and a failed List is a failed
// discovery.
func TestClassifyNoRunningNodemon(t *testing.T) {
	nodemonPod := func(name string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "devzero-system", Labels: map[string]string{"app.kubernetes.io/name": "zxporter-nodemon"}},
			Status:     corev1.PodStatus{Phase: phase},
		}
	}
	tests := []struct {
		name         string
		objects      []runtime.Object
		listErr      error
		wantState    string
		wantDegraded bool
	}{
		{name: "no nodemon pods at all", wantState: "not_installed", wantDegraded: false},
		{name: "nodemon pods all Pending", objects: []runtime.Object{nodemonPod("nm-a", corev1.PodPending), nodemonPod("nm-b", corev1.PodPending)}, wantState: "not_running", wantDegraded: true},
		{name: "list fails", listErr: errors.New("apiserver unavailable"), wantState: "discovery_failed", wantDegraded: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := k8sfake.NewSimpleClientset(tt.objects...)
			if tt.listErr != nil {
				client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.listErr
				})
			}
			c := &ContainerResourceCollector{nodemonClient: &NodemonClient{k8sClient: client, namespace: "devzero-system", log: logr.Discard()}}

			pods, _, _, fallback := coverageInput(0, 10, 0)
			cov := computeNodemonCoverage(pods, map[string]bool{}, nil, fallback, time.Second)
			c.classifyNoRunningNodemon(context.Background(), &cov)

			require.Equal(t, tt.wantState, cov.nodemonState())
			require.Equal(t, tt.wantDegraded, cov.degraded())
		})
	}
}

// The collection cycle runs the not-installed check: a cluster whose only
// nodemon pod is stuck Pending is reported not_running and DEGRADED, not
// not_installed.
func TestCollectAllContainerResources_PendingNodemonIsNotRunningNotNotInstalled(t *testing.T) {
	informer, stopCh := newSyncedPodInformer(t, testPod("ns1", "pod-a", "node-a", "app"))
	defer close(stopCh)

	pending := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "nm-a", Namespace: "devzero-system", Labels: map[string]string{"app.kubernetes.io/name": "zxporter-nodemon"}},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	kubeletK8s, err := kubernetes.NewForConfigAndClient(
		&rest.Config{Host: "http://fake-apiserver", QPS: -1},
		&http.Client{Transport: summaryRoundTripper{podsByNode: map[string][]string{"node-a": {"pod-a"}}}},
	)
	require.NoError(t, err)

	hm := health.NewHealthManager()
	c := &ContainerResourceCollector{
		nodemonClient: &NodemonClient{
			k8sClient: k8sfake.NewSimpleClientset(pending), namespace: "devzero-system", log: logr.Discard(),
			// Discovery found no Running nodemon pod.
			nodeToIP: map[string]string{}, lastRefreshed: time.Now(),
		},
		kubeletClient:    NewKubeletSummaryClient(kubeletK8s, logr.Discard(), 0),
		podInformer:      informer,
		batchChan:        make(chan CollectedResource, 10),
		config:           ContainerResourceCollectorConfig{DisableGPUMetrics: true},
		excludedPods:     map[types.NamespacedName]bool{},
		logger:           logr.Discard(),
		telemetryLogger:  &fakeTelemetryLogger{},
		throttle:         throttleTracker{lastEmitted: make(map[string]time.Time)},
		networkByteRates: nodemon.NewRateCalculator(),
	}
	c.SetHealthManager(hm)
	c.coverageDegradedStreak = nodemonCoverageDegradedCycles - 1

	c.collectAllContainerResources(context.Background())

	st, ok := hm.GetStatus(health.ComponentNodemonCoverage)
	require.True(t, ok)
	require.Equal(t, "not_running", st.Metadata["nodemon"])
	require.Equal(t, "1", st.Metadata["nodemon_pods_not_running"])
	require.Equal(t, health.HealthStatusDegraded, st.Status)
}
