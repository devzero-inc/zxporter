package collector

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/workqueue"
)

const (
	// oomReconcileInterval is how often the reconciler sweeps pods for missed OOM events.
	// 30s balances latency (operator gets missed OOMs within half a minute) against
	// K8s API load (one List call per namespace per sweep).
	oomReconcileInterval = 30 * time.Second

	// oomDeduplicationTTL is how long a published kill is remembered. Entries
	// are keyed by the kill itself (see oomKillID), so a new kill on the same
	// container is never mistaken for a remembered one; the TTL only bounds the
	// map. It outlasts the operator's own 24h claim on a kill, so a finished
	// pod that keeps its OOMKilled state (a failed Job's pod, kept until the
	// CronJob's history limit removes it) is not published again while it
	// exists.
	oomDeduplicationTTL = 25 * time.Hour
)

// OOMReconcilerMarker is the interface used by PodCollector to mark OOMs as seen,
// preventing the periodic sweep from re-publishing events already sent via the
// real-time informer path.
type OOMReconcilerMarker interface {
	MarkSeen(namespace, podName, containerName, killID string)
}

// oomSeenKey uniquely identifies one OOM kill for deduplication.
type oomSeenKey struct {
	namespace     string
	podName       string
	containerName string
	killID        string
}

// sandboxFailureKey identifies one pod for the sandbox failure queue. The UID
// keeps an old event of a pod from being applied to a new pod of the same name.
type sandboxFailureKey struct {
	namespace string
	podName   string
	podUID    types.UID
}

// OOMReconciler periodically sweeps pods for OOM termination states that the
// informer-based PodCollector may have missed (informer coalescing, rapid
// restart-then-recovery, zxporter restart). It also reports pods whose sandbox
// could not start for lack of memory (HandleSandboxStartFailure).
type OOMReconciler struct {
	client       kubernetes.Interface
	namespaces   []string
	mpaPublisher MpaMetricsPublisher
	logger       logr.Logger

	mu   sync.Mutex
	seen map[oomSeenKey]time.Time

	// sandboxQueue holds pods with a sandbox start failure still to decide,
	// one entry per pod however often the kubelet retries; sandboxMessages
	// holds each queued pod's latest failure message.
	sandboxQueue    *workqueue.Typed[sandboxFailureKey]
	sandboxMu       sync.Mutex
	sandboxMessages map[sandboxFailureKey]string
}

// NewOOMReconciler creates a new OOM reconciler.
func NewOOMReconciler(
	client kubernetes.Interface,
	namespaces []string,
	mpaPublisher MpaMetricsPublisher,
	logger logr.Logger,
) *OOMReconciler {
	return &OOMReconciler{
		client:          client,
		namespaces:      namespaces,
		mpaPublisher:    mpaPublisher,
		logger:          logger.WithName("oom-reconciler"),
		seen:            make(map[oomSeenKey]time.Time),
		sandboxQueue:    workqueue.NewTyped[sandboxFailureKey](),
		sandboxMessages: make(map[sandboxFailureKey]string),
	}
}

// MarkSeen records that an OOM kill has already been published (by the PodCollector's
// real-time path), so the periodic sweep will skip it.
func (r *OOMReconciler) MarkSeen(namespace, podName, containerName, killID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[oomSeenKey{namespace: namespace, podName: podName, containerName: containerName, killID: killID}] = time.Now()
}

// Start runs the periodic OOM reconciliation loop and the sandbox failure
// worker. Blocks until ctx is cancelled.
func (r *OOMReconciler) Start(ctx context.Context) {
	r.logger.Info("Starting OOM reconciler", "interval", oomReconcileInterval, "namespaces", r.namespaces)
	go r.runSandboxWorker(ctx)
	ticker := time.NewTicker(oomReconcileInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			r.sandboxQueue.ShutDown()
			r.logger.Info("OOM reconciler stopped")
			return
		case <-ticker.C:
			r.sweep(ctx)
			r.evictStaleEntries()
		}
	}
}

// sweep lists pods in all watched namespaces and checks for OOM termination states.
func (r *OOMReconciler) sweep(ctx context.Context) {
	namespaces := r.namespaces
	// Empty or single empty string means all namespaces
	if len(namespaces) == 0 || (len(namespaces) == 1 && namespaces[0] == "") {
		namespaces = []string{""}
	}

	for _, ns := range namespaces {
		if err := r.sweepNamespace(ctx, ns); err != nil {
			r.logger.Error(err, "Failed to sweep namespace for OOM events", "namespace", ns)
		}
	}
}

// sweepNamespace checks all pods in a single namespace for OOM termination.
// Uses chunked listing (500 pods per page) to bound memory usage on large clusters.
func (r *OOMReconciler) sweepNamespace(ctx context.Context, namespace string) error {
	continueToken := ""
	for {
		listOpts := metav1.ListOptions{
			Limit:    500,
			Continue: continueToken,
		}

		var podList *corev1.PodList
		var err error
		if namespace == "" {
			podList, err = r.client.CoreV1().Pods("").List(ctx, listOpts)
		} else {
			podList, err = r.client.CoreV1().Pods(namespace).List(ctx, listOpts)
		}
		if err != nil {
			return err
		}

		for i := range podList.Items {
			r.checkPodForOOM(ctx, &podList.Items[i])
		}

		continueToken = podList.Continue
		if continueToken == "" {
			break
		}
	}
	return nil
}

// checkPodForOOM inspects container and init container statuses for OOM
// kills and publishes each the operator can answer to the MPA stream, unless
// it has been published already.
func (r *OOMReconciler) checkPodForOOM(ctx context.Context, pod *corev1.Pod) {
	now := time.Now()
	for _, kill := range podOOMKills(pod) {
		if !kill.sizable {
			continue
		}
		if isStaleFinalKill(kill, now, false) {
			key := oomSeenKey{
				namespace: pod.Namespace, podName: pod.Name, containerName: kill.status.Name, killID: oomKillID(kill),
			}
			// Claimed so later sweeps skip it without logging it again.
			if r.claim(key) {
				r.logger.V(1).Info("OOM reconciler: not publishing a final OOM kill that finished too long ago",
					"namespace", pod.Namespace, "pod", pod.Name, "container", kill.status.Name,
					"finishedAt", kill.terminated.FinishedAt.Time, "maxAge", oomFinalKillMaxAge)
			}
			continue
		}
		r.publishOnce(ctx, pod, kill.status, oomKillID(kill),
			"OOM reconciler: published missed OOM event to MPA stream")
	}
}

func (r *OOMReconciler) isSeen(key oomSeenKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.seen[key]
	return ok
}

// claim records a kill as published and reports whether it had not been.
func (r *OOMReconciler) claim(key oomSeenKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.seen[key]; ok {
		return false
	}
	r.seen[key] = time.Now()
	return true
}

// publishOnce publishes a kill unless it has been published already. A kill
// whose workload cannot be named yet (a failed API read) is left unclaimed,
// so the next sweep tries it again.
func (r *OOMReconciler) publishOnce(
	ctx context.Context, pod *corev1.Pod, cs corev1.ContainerStatus, killID, msg string,
) {
	if r.mpaPublisher == nil {
		return
	}
	key := oomSeenKey{namespace: pod.Namespace, podName: pod.Name, containerName: cs.Name, killID: killID}
	if r.isSeen(key) {
		return
	}
	snapshot, err := buildOperatorOOMSnapshot(ctx, r.client, pod, cs)
	if err != nil {
		r.logger.Info("OOM reconciler: cannot name the killed container's workload yet, will retry",
			"namespace", pod.Namespace, "pod", pod.Name, "container", cs.Name, "error", err.Error())
		return
	}
	if !r.claim(key) {
		return
	}
	r.mpaPublisher.PublishMetrics(snapshot, time.Now())

	r.logger.Info(msg,
		"namespace", pod.Namespace,
		"pod", pod.Name,
		"container", cs.Name,
		"restartCount", cs.RestartCount,
		"memoryLimitBytes", snapshot.MemoryLimitBytes,
		"memoryRequestBytes", snapshot.MemoryRequestBytes,
		"workloadName", snapshot.WorkloadName,
		"workloadKind", snapshot.WorkloadKind)
}

// HandleSandboxStartFailure queues a pod whose sandbox failed to start, to be
// reported as OOM-killed if its memory limit is too small for the sandbox. It
// never blocks: a pod already queued is queued once, with its latest message,
// however often the kubelet retries, and a single worker reads the pods.
func (r *OOMReconciler) HandleSandboxStartFailure(namespace, podName string, podUID types.UID, message string) {
	if classifySandboxFailure(message) == sandboxFailureOther {
		return
	}
	key := sandboxFailureKey{namespace: namespace, podName: podName, podUID: podUID}
	if r.isSeen(sandboxDecidedKey(key)) {
		return
	}
	r.sandboxMu.Lock()
	r.sandboxMessages[key] = message
	r.sandboxMu.Unlock()
	r.sandboxQueue.Add(key)
}

// sandboxDecidedKey marks a pod whose sandbox failures have been decided, so a
// repeat of its event costs no pod read.
func sandboxDecidedKey(key sandboxFailureKey) oomSeenKey {
	return oomSeenKey{namespace: key.namespace, podName: key.podName, killID: "sandbox-decided/" + string(key.podUID)}
}

func (r *OOMReconciler) runSandboxWorker(ctx context.Context) {
	for {
		key, shutdown := r.sandboxQueue.Get()
		if shutdown {
			return
		}
		r.sandboxMu.Lock()
		message := r.sandboxMessages[key]
		delete(r.sandboxMessages, key)
		r.sandboxMu.Unlock()
		r.processSandboxFailure(ctx, key, message)
		r.sandboxQueue.Done(key)
	}
}

// processSandboxFailure publishes an OOM kill for each container the operator
// can raise in a pod whose sandbox could not start because the pod's memory
// limit is too small for it. Such a pod never gets a container status that
// says OOMKilled: its containers never run, and the kubelet's
// FailedCreatePodSandBox event is the only record of the kill.
func (r *OOMReconciler) processSandboxFailure(ctx context.Context, key sandboxFailureKey, message string) {
	if r.mpaPublisher == nil {
		return
	}
	getCtx, cancel := context.WithTimeout(ctx, oomWorkloadLookupTimeout)
	pod, err := r.client.CoreV1().Pods(key.namespace).Get(getCtx, key.podName, metav1.GetOptions{})
	cancel()
	if err != nil {
		r.logger.V(1).Info("Sandbox start failure: pod unreadable, not reporting an OOM",
			"namespace", key.namespace, "pod", key.podName, "error", err.Error())
		return
	}
	if key.podUID != "" && pod.UID != key.podUID {
		// The event belongs to an earlier pod of the same name.
		return
	}
	if !isSandboxOOM(pod, message) {
		r.claim(sandboxDecidedKey(key))
		return
	}
	published := true
	for _, cs := range sandboxOOMStatuses(pod) {
		r.publishOnce(ctx, pod, cs, "sandbox/"+string(pod.UID),
			"OOM reconciler: pod sandbox could not start for lack of memory, published OOM to MPA stream")
		if !r.isSeen(oomSeenKey{
			namespace: pod.Namespace, podName: pod.Name, containerName: cs.Name, killID: "sandbox/" + string(pod.UID),
		}) {
			published = false
		}
	}
	if published {
		r.claim(sandboxDecidedKey(key))
	}
}

// evictStaleEntries removes dedup entries older than oomDeduplicationTTL.
func (r *OOMReconciler) evictStaleEntries() {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := time.Now().Add(-oomDeduplicationTTL)
	for key, seenAt := range r.seen {
		if seenAt.Before(cutoff) {
			delete(r.seen, key)
		}
	}
}
