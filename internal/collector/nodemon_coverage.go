package collector

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
	"github.com/devzero-inc/zxporter/internal/health"
	"github.com/devzero-inc/zxporter/internal/version"
)

// nodemonCoverageDegradedPercent is the share of nodes with running pods that
// may lack nodemon data before the nodemon_coverage health component reports
// DEGRADED. Exceeding it (strictly more than 10%) means a meaningful slice of
// the cluster is reporting CPU/memory only: the kubelet fallback carries no
// CFS throttling, pressure (PSI), network or page-cache fields, and those are
// sent as zero, so dakr reads such containers as never throttled. A handful of
// nodes mid-rollout of the nodemon DaemonSet (maxUnavailable: 1) stays under it
// on any cluster of ten nodes or more.
const nodemonCoverageDegradedPercent = 10

// nodemonCoverageDegradedCycles is how many consecutive cycles must be over the
// threshold before the component reports DEGRADED. DEGRADED opens a
// customer-visible incident (dakr's observer), so a single bad cycle (a fresh
// install whose nodemon pods are not Running yet, a DaemonSet rollout, an
// apiserver blip during discovery) must not raise one. At the 60s cadence this
// is about three minutes of sustained loss.
const nodemonCoverageDegradedCycles = 3

// EKS Fargate runs each pod on its own virtual node that cannot run a
// DaemonSet, so nodemon can never serve it. The Fargate admission webhook sets
// the pod's scheduler to fargateSchedulerName, and the node it lands on is
// named "fargate-<ip>". Such nodes are left out of the coverage ratio:
// counting them would hold a cluster that runs, say, the Karpenter controller
// on Fargate (the layout Karpenter's own install guide offers) DEGRADED
// permanently, with nothing the customer could fix.
const (
	fargateSchedulerName = "fargate-scheduler"
	fargateNodePrefix    = "fargate-"
)

// onDaemonlessNode reports whether pod runs on a node that cannot host the
// nodemon DaemonSet (EKS Fargate).
func onDaemonlessNode(pod *corev1.Pod) bool {
	return pod.Spec.SchedulerName == fargateSchedulerName ||
		strings.HasPrefix(pod.Spec.NodeName, fargateNodePrefix)
}

// nodemonCoverage summarises, for one container collection cycle, where each
// node's container metrics came from.
type nodemonCoverage struct {
	// NodemonPods is the number of Running nodemon pods discovered.
	NodemonPods int
	// NodesWithPods is the number of nodes hosting at least one Running pod in
	// the watched namespaces, Fargate nodes excluded: the denominator of the
	// coverage ratio.
	NodesWithPods int
	// FargateNodes counts nodes hosting Running pods that cannot run nodemon
	// (EKS Fargate). They are not in NodesWithPods.
	FargateNodes int
	// Served counts nodes whose nodemon pod answered the snapshot request.
	Served int
	// KubeletFallback counts nodes nodemon did not serve whose kubelet Summary
	// API supplied container metrics instead (CPU/memory only).
	KubeletFallback int
	// NoData counts nodes that got container metrics from neither source.
	NoData int
	// Cycle is how long the metrics fetch took: the nodemon wave plus the
	// kubelet fallback, which is where a cycle's time goes.
	Cycle time.Duration
	// DiscoveryFailed is set when listing nodemon pods failed, so NodemonPods
	// being 0 says nothing about whether nodemon is installed.
	DiscoveryFailed bool
	// NotRunningPods counts nodemon pods that exist but are not Running
	// (Pending on an image pull or scheduling, Failed). Set only when no nodemon
	// pod is Running; see classifyNoRunningNodemon.
	NotRunningPods int
}

// notInstalled reports a cluster running no nodemon pod at all: nodemon is
// optional, and on such a cluster every node uses the kubelet fallback by
// design. That is reported as HEALTHY with nodemon=not_installed, never as
// DEGRADED: in prod (2026-12) three clusters run without nodemon and would
// otherwise read DEGRADED permanently, with an open incident nothing on the
// cluster is failing to cause. A DaemonSet whose pods are all down also lands
// here; its counts stay visible in the metadata.
func (cov nodemonCoverage) notInstalled() bool {
	return cov.NodemonPods == 0 && cov.NotRunningPods == 0 && !cov.DiscoveryFailed
}

// classifyNoRunningNodemon tells "nodemon is not installed" apart from "nodemon
// is installed but none of its pods is Running" (every pod Pending on a bad
// image tag or pull secret, or unschedulable): nodemon discovery lists Running
// pods only, so both arrive here as zero nodemon pods. One extra List, made
// only on a cycle that found no Running nodemon pod. A failed List is treated
// as a failed discovery, never as "not installed".
func (c *ContainerResourceCollector) classifyNoRunningNodemon(ctx context.Context, cov *nodemonCoverage) {
	if c.nodemonClient == nil || c.nodemonClient.k8sClient == nil {
		return
	}
	pods, err := c.nodemonClient.k8sClient.CoreV1().Pods(c.nodemonClient.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: nodemonLabelSelector,
	})
	if err != nil {
		cov.DiscoveryFailed = true
		return
	}
	cov.NotRunningPods = len(pods.Items)
}

// computeNodemonCoverage classifies every node hosting a Running pod as served
// by nodemon, covered by the kubelet fallback, or without data.
//
//   - nodemonNodes: nodes with a Running nodemon pod (NodemonClient.CoveredNodes).
//   - failedNodes: nodes whose nodemon pod failed to serve the snapshot.
//   - fallbackMetrics: what the kubelet fallback returned; the kubelet client
//     stamps each metric with the node it scraped.
func computeNodemonCoverage(
	pods map[string]*corev1.Pod,
	nodemonNodes map[string]bool,
	failedNodes map[string]struct{},
	fallbackMetrics []UnifiedContainerMetric,
	cycle time.Duration,
) nodemonCoverage {
	fallbackNodes := make(map[string]struct{})
	for _, m := range fallbackMetrics {
		fallbackNodes[m.NodeName] = struct{}{}
	}

	nodesWithPods := make(map[string]struct{})
	fargateNodes := make(map[string]struct{})
	for _, pod := range pods {
		if pod == nil || pod.Spec.NodeName == "" || pod.Status.Phase != corev1.PodRunning {
			continue
		}
		if onDaemonlessNode(pod) {
			fargateNodes[pod.Spec.NodeName] = struct{}{}
			continue
		}
		nodesWithPods[pod.Spec.NodeName] = struct{}{}
	}
	for node := range fargateNodes {
		delete(nodesWithPods, node)
	}

	cov := nodemonCoverage{
		NodemonPods:   len(nodemonNodes),
		NodesWithPods: len(nodesWithPods),
		FargateNodes:  len(fargateNodes),
		Cycle:         cycle,
	}
	for node := range nodesWithPods {
		_, failed := failedNodes[node]
		_, viaKubelet := fallbackNodes[node]
		switch {
		case nodemonNodes[node] && !failed:
			cov.Served++
		case viaKubelet:
			cov.KubeletFallback++
		default:
			cov.NoData++
		}
	}
	return cov
}

// degraded reports whether more than nodemonCoverageDegradedPercent of the
// nodes with pods lack nodemon data.
func (cov nodemonCoverage) degraded() bool {
	if cov.notInstalled() {
		return false
	}
	uncovered := cov.KubeletFallback + cov.NoData
	return uncovered*100 > nodemonCoverageDegradedPercent*cov.NodesWithPods
}

func (cov nodemonCoverage) metadata() map[string]string {
	return map[string]string{
		"nodemon_pods":             strconv.Itoa(cov.NodemonPods),
		"nodes_with_pods":          strconv.Itoa(cov.NodesWithPods),
		"served":                   strconv.Itoa(cov.Served),
		"kubelet_fallback":         strconv.Itoa(cov.KubeletFallback),
		"no_data":                  strconv.Itoa(cov.NoData),
		"fargate_nodes":            strconv.Itoa(cov.FargateNodes),
		"nodemon_pods_not_running": strconv.Itoa(cov.NotRunningPods),
		"cycle_seconds":            strconv.FormatFloat(cov.Cycle.Seconds(), 'f', 1, 64),
		"nodemon":                  cov.nodemonState(),
	}
}

func (cov nodemonCoverage) nodemonState() string {
	switch {
	case cov.DiscoveryFailed:
		return "discovery_failed"
	case cov.notInstalled():
		return "not_installed"
	case cov.NodemonPods == 0:
		return "not_running"
	default:
		return "installed"
	}
}

// SetHealthManager wires the HealthManager the collector reports nodemon
// coverage to, and registers the nodemon_coverage component, which reads
// UNSPECIFIED until the first collection cycle reports. CollectionManager
// calls it on RegisterCollector; a replaced collector is stopped (which
// deregisters the component) before its successor is registered.
func (c *ContainerResourceCollector) SetHealthManager(hm *health.HealthManager) {
	c.healthManager = hm
	if hm != nil {
		hm.Register(health.ComponentNodemonCoverage)
	}
}

// reportNodemonCoverage publishes one cycle's coverage to the health component.
// It reports DEGRADED only once nodemonCoverageDegradedCycles consecutive
// cycles were over the threshold, and then emits a single telemetry WARN per
// degraded cycle (never one per node).
func (c *ContainerResourceCollector) reportNodemonCoverage(cov nodemonCoverage) {
	meta := cov.metadata()
	status := health.HealthStatusHealthy
	message := fmt.Sprintf("nodemon served %d of %d nodes with pods", cov.Served, cov.NodesWithPods)
	if cov.notInstalled() {
		message = "nodemon is not installed: container metrics come from the kubelet, without CPU throttling, pressure, network or page-cache data"
	}
	if cov.degraded() {
		c.coverageDegradedStreak++
	} else {
		c.coverageDegradedStreak = 0
	}
	meta["degraded_cycles"] = strconv.Itoa(c.coverageDegradedStreak)
	if c.coverageDegradedStreak > 0 && c.coverageDegradedStreak < nodemonCoverageDegradedCycles {
		message = fmt.Sprintf("%s; below threshold for %d of %d cycles before DEGRADED",
			message, c.coverageDegradedStreak, nodemonCoverageDegradedCycles)
	}
	if c.coverageDegradedStreak >= nodemonCoverageDegradedCycles {
		status = health.HealthStatusDegraded
		message = fmt.Sprintf(
			"nodemon served %d of %d nodes with pods; %d fell back to kubelet (no CPU throttling, pressure, network or page-cache metrics), %d had no metrics",
			cov.Served, cov.NodesWithPods, cov.KubeletFallback, cov.NoData)
	}

	if c.healthManager != nil {
		// Register is idempotent; repeating it here re-adds the component if a
		// predecessor collector's late Stop deregistered it after this one
		// was registered.
		c.healthManager.Register(health.ComponentNodemonCoverage)
		c.healthManager.UpdateStatus(health.ComponentNodemonCoverage, status, message, meta)
	}

	if status == health.HealthStatusDegraded && c.telemetryLogger != nil {
		fields := make(map[string]string, len(meta)+3)
		for k, v := range meta {
			fields[k] = v
		}
		fields["collector_type"] = c.GetType()
		fields["event_type"] = "nodemon_coverage_degraded"
		fields["zxporter_version"] = version.Get().String()
		c.telemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_WARN,
			"ContainerResourceCollector",
			message,
			nil,
			fields,
		)
	}
}
