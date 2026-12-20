package nodemon

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

type containerInfo struct {
	Pod       string
	Namespace string
	Container string
}

// podInfo identifies a pod in the cluster nodemon's informer watches.
type podInfo struct {
	Pod       string
	Namespace string
}

// remotePodUIDAnnotation is set by DevZero's Liqo fork on a pod offloaded to a
// virtual node. Its value is the UID of the pod's remote copy: the pod that
// actually runs on the edge machine, whose UID is what that machine reports in
// kubelet stats and cgroup paths.
const remotePodUIDAnnotation = "offloading.liqo.io/remote-pod-uid"

// PodContainerIndex maintains a node-scoped containerID -> pod/namespace/container
// mapping via a Pod informer. It requires hostPID: true to be useful, since the
// collectors that consult it (JVMCollector, RuntimeCollector) resolve process
// container IDs from /proc, which is only populated with cross-namespace PIDs when
// hostPID is enabled.
//
// A single PodContainerIndex is shared across all process-introspection collectors
// on a node rather than each owning its own Pod watch, since they all need the exact
// same mapping.
//
// It also resolves pod UIDs (see LookupPod). On an edge machine behind a Liqo
// virtual node, the pods running locally are Liqo's remote copies, whose UIDs
// differ from the pods this informer lists; the remote-pod-uid annotation maps
// them back. Container IDs need no such alias: Liqo reflects the remote copy's
// container statuses, IDs included, onto the pod this informer lists.
type PodContainerIndex struct {
	nodeName        string
	k8sClient       kubernetes.Interface
	informerFactory informers.SharedInformerFactory
	procRoot        string
	expectHostPID   bool
	log             logr.Logger

	mu           sync.RWMutex
	containerMap map[string]containerInfo // containerID (hex) -> pod metadata
	// podMap holds each pod under its own (canonical) UID. Aliases never go here,
	// so an annotation can neither overwrite nor erase a canonical entry.
	podMap map[string]podInfo
	// aliasOwner maps an alias UID (a Liqo remote copy's, from the remote-pod-uid
	// annotation) to the canonical UID of the one pod that owns it.
	aliasOwner map[string]string
	// remoteUIDs maps a pod's canonical UID to the alias it owns, so an update or
	// delete drops exactly that pod's alias and nobody else's.
	remoteUIDs map[string]string
	// wantedAlias maps a pod's canonical UID to the alias its annotation asks for,
	// granted or not, so a refused claim can be granted once the alias is freed.
	wantedAlias map[string]string
	stopCh      chan struct{}
}

// NewPodContainerIndex creates a PodContainerIndex. procRoot defaults to "/proc".
//
// expectHostPID should be true only when the index feeds /proc-walking collectors
// (JVM/runtime), which require hostPID: true. The cgroup reader resolves identities
// from container statuses via the k8s API and does NOT need hostPID, so callers that
// only use the reader pass false to skip the /proc visibility warning.
func NewPodContainerIndex(
	nodeName string,
	k8sClient kubernetes.Interface,
	expectHostPID bool,
	log logr.Logger,
) *PodContainerIndex {
	return &PodContainerIndex{
		nodeName:      nodeName,
		k8sClient:     k8sClient,
		procRoot:      "/proc",
		expectHostPID: expectHostPID,
		log:           log.WithName("pod-container-index"),
		containerMap:  make(map[string]containerInfo),
		podMap:        make(map[string]podInfo),
		aliasOwner:    make(map[string]string),
		remoteUIDs:    make(map[string]string),
		wantedAlias:   make(map[string]string),
		stopCh:        make(chan struct{}),
	}
}

// Lookup returns the pod metadata for a given containerID (hex, no scheme prefix).
func (idx *PodContainerIndex) Lookup(containerID string) (containerInfo, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	info, ok := idx.containerMap[containerID]
	return info, ok
}

// LookupPod returns the pod with the given UID. The UID may be the pod's own or,
// for a pod offloaded to an edge machine through Liqo, its remote copy's UID
// (from the remote-pod-uid annotation). A canonical UID always wins over an
// alias. A nil index finds nothing.
func (idx *PodContainerIndex) LookupPod(uid string) (podInfo, bool) {
	if idx == nil || uid == "" {
		return podInfo{}, false
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if info, ok := idx.podMap[uid]; ok {
		return info, true
	}
	owner, ok := idx.aliasOwner[uid]
	if !ok {
		return podInfo{}, false
	}
	info, ok := idx.podMap[owner]
	return info, ok
}

// checkProcRootVisibility logs a warning if the index cannot see PIDs outside its
// own PID namespace (i.e. hostPID is not enabled or procRoot is wrong). This turns
// the silent count:0 failure into a clear diagnostic signal.
func (idx *PodContainerIndex) checkProcRootVisibility() {
	entries, err := os.ReadDir(idx.procRoot)
	if err != nil {
		idx.log.Error(err, "Cannot read procRoot — process discovery will not work", "procRoot", idx.procRoot)
		return
	}

	// With hostPID, we see hundreds/thousands of PIDs from all namespaces.
	// Without it, we only see our own PID namespace (typically < 10 entries).
	// A threshold of 20 dir entries is a conservative heuristic.
	pidCount := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(e.Name()); err == nil {
			pidCount++
		}
	}

	if pidCount < 20 {
		idx.log.Info("WARNING: process index can only see a small number of PIDs — hostPID may not be enabled. "+
			"Process discovery will likely find 0 processes. "+
			"Ensure runtimeMetrics.enabled=true in Helm values so the pod runs with hostPID: true.",
			"procRoot", idx.procRoot, "visiblePIDs", pidCount)
	} else {
		idx.log.Info("Host PID namespace visibility confirmed", "procRoot", idx.procRoot, "visiblePIDs", pidCount)
	}
}

// startInformer creates the informer, starts it, and waits for cache sync
// with a 30-second timeout. Returns an error on failure and cleans up
// informer goroutines so the caller can retry.
func (idx *PodContainerIndex) startInformer() error {
	idx.informerFactory = informers.NewSharedInformerFactoryWithOptions(
		idx.k8sClient,
		0,
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			if idx.nodeName != "" {
				opts.FieldSelector = "spec.nodeName=" + idx.nodeName
			}
		}),
	)

	podInformer := idx.informerFactory.Core().V1().Pods().Informer()

	_, err := podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				return
			}
			idx.updateContainerMap(pod)
		},
		UpdateFunc: func(_, newObj interface{}) {
			pod, ok := newObj.(*corev1.Pod)
			if !ok {
				return
			}
			idx.updateContainerMap(pod)
		},
		DeleteFunc: func(obj interface{}) {
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
				if !ok {
					return
				}
				pod, ok = tombstone.Obj.(*corev1.Pod)
				if !ok {
					return
				}
			}
			idx.removeFromContainerMap(pod)
		},
	})
	if err != nil {
		idx.informerFactory = nil
		return fmt.Errorf("adding pod event handler: %w", err)
	}

	idx.informerFactory.Start(idx.stopCh)

	syncCtx, syncCancel := context.WithTimeout(
		context.Background(), 30*time.Second,
	)
	defer syncCancel()

	syncDone := make(chan bool, 1)
	// Capture the channel value: on the timeout path below, cleanupInformer
	// reassigns idx.stopCh while this goroutine may not have read the field yet.
	stopCh := idx.stopCh
	go func() {
		syncDone <- cache.WaitForCacheSync(
			stopCh, podInformer.HasSynced,
		)
	}()

	select {
	case synced := <-syncDone:
		if !synced {
			idx.cleanupInformer()
			return fmt.Errorf("pod informer cache failed to sync")
		}
	case <-syncCtx.Done():
		idx.cleanupInformer()
		return fmt.Errorf(
			"pod informer cache sync timed out after 30s",
		)
	}

	return nil
}

// cleanupInformer stops the informer factory and resets state so
// startInformer can be called again on retry.
func (idx *PodContainerIndex) cleanupInformer() {
	idx.Stop()
	// Reset so we can retry — Stop() closes stopCh, so make a new one.
	idx.stopCh = make(chan struct{})
	idx.informerFactory = nil
}

// Start creates a node-scoped pod informer and waits for the cache to
// sync. Retries up to 3 times with exponential backoff (5s, 10s, 20s)
// on transient failures.
func (idx *PodContainerIndex) Start() error {
	if idx.informerFactory != nil {
		return fmt.Errorf("PodContainerIndex already started")
	}

	const maxRetries = 3
	backoff := 5 * time.Second

	var lastErr error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		idx.log.Info("Starting pod informer",
			"attempt", attempt, "maxRetries", maxRetries)

		if err := idx.startInformer(); err != nil {
			lastErr = err
			idx.log.Error(err, "Pod informer failed to start",
				"attempt", attempt, "retryIn", backoff.String())
			if attempt < maxRetries {
				time.Sleep(backoff)
				backoff *= 2
			}
			continue
		}

		idx.log.Info("Pod informer cache synced")
		if idx.expectHostPID {
			idx.checkProcRootVisibility()
		}
		return nil
	}

	return fmt.Errorf(
		"pod container index failed after %d attempts: %w",
		maxRetries, lastErr,
	)
}

// Stop shuts down the informer factory. Safe to call multiple times.
func (idx *PodContainerIndex) Stop() {
	select {
	case <-idx.stopCh:
		// already closed
	default:
		close(idx.stopCh)
	}
}

func (idx *PodContainerIndex) updateContainerMap(pod *corev1.Pod) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.indexPodUIDsLocked(pod)
	for _, cs := range pod.Status.ContainerStatuses {
		id := stripContainerIDScheme(cs.ContainerID)
		if id == "" {
			continue
		}
		idx.containerMap[id] = containerInfo{
			Pod:       pod.Name,
			Namespace: pod.Namespace,
			Container: cs.Name,
		}
	}
}

func (idx *PodContainerIndex) removeFromContainerMap(pod *corev1.Pod) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.unindexPodUIDsLocked(pod)
	for _, cs := range pod.Status.ContainerStatuses {
		id := stripContainerIDScheme(cs.ContainerID)
		if id == "" {
			continue
		}
		delete(idx.containerMap, id)
	}
}

// indexPodUIDsLocked indexes the pod under its own UID and, when it carries the
// remote-pod-uid annotation, records that UID as the pod's alias. An alias the
// pod no longer carries (annotation removed, or changed because Liqo recreated
// the remote copy) is released.
//
// Any pod that can annotate itself can name any UID, so an alias is untrusted:
// it is refused when it is another pod's canonical UID or an alias another pod
// already owns, and a canonical UID that arrives later revokes an alias claimed
// on it. A claim refused because another pod owns the alias is remembered and
// granted when that alias is released. Callers hold idx.mu.
func (idx *PodContainerIndex) indexPodUIDsLocked(pod *corev1.Pod) {
	uid := string(pod.UID)
	if uid == "" {
		return
	}
	if idx.podMap == nil {
		idx.podMap = make(map[string]podInfo)
	}
	if idx.aliasOwner == nil {
		idx.aliasOwner = make(map[string]string)
	}
	if idx.remoteUIDs == nil {
		idx.remoteUIDs = make(map[string]string)
	}
	if idx.wantedAlias == nil {
		idx.wantedAlias = make(map[string]string)
	}

	idx.podMap[uid] = podInfo{Pod: pod.Name, Namespace: pod.Namespace}
	if owner, ok := idx.aliasOwner[uid]; ok {
		idx.releaseAliasLocked(owner)
	}

	remoteUID := pod.Annotations[remotePodUIDAnnotation]
	if remoteUID == uid {
		remoteUID = ""
	}
	if remoteUID == "" {
		delete(idx.wantedAlias, uid)
	} else {
		idx.wantedAlias[uid] = remoteUID
	}
	if old, ok := idx.remoteUIDs[uid]; ok && old != remoteUID {
		idx.releaseAliasLocked(uid)
	}
	if remoteUID == "" {
		return
	}
	if _, isCanonical := idx.podMap[remoteUID]; isCanonical {
		idx.log.V(1).Info("Ignoring remote pod UID that is another pod's own UID",
			"namespace", pod.Namespace, "pod", pod.Name, "remoteUID", remoteUID)
		return
	}
	if owner, taken := idx.aliasOwner[remoteUID]; taken && owner != uid {
		idx.log.V(1).Info("Remote pod UID already claimed by another pod; waiting for it to be released",
			"namespace", pod.Namespace, "pod", pod.Name, "remoteUID", remoteUID)
		return
	}
	idx.aliasOwner[remoteUID] = uid
	idx.remoteUIDs[uid] = remoteUID
}

// releaseAliasLocked drops the alias owned by the pod with canonical UID owner.
// It only deletes an alias entry that owner actually owns, so one pod's cleanup
// never removes another pod's mapping. A freed alias goes to a pod still waiting
// for it, so a squatter that claimed it first does not block the real pod for
// good: the informer has no resync, so the waiting pod may never be re-indexed
// on its own. Callers hold idx.mu.
func (idx *PodContainerIndex) releaseAliasLocked(owner string) {
	alias, ok := idx.remoteUIDs[owner]
	if !ok {
		return
	}
	delete(idx.remoteUIDs, owner)
	if idx.aliasOwner[alias] != owner {
		return
	}
	delete(idx.aliasOwner, alias)
	idx.grantWaitingAliasLocked(alias)
}

// grantWaitingAliasLocked gives a free alias to a live pod whose annotation
// asks for it and that holds no alias. The lowest canonical UID wins, so the
// outcome does not depend on map iteration order. An alias that is now some
// pod's own UID is never granted. Callers hold idx.mu.
func (idx *PodContainerIndex) grantWaitingAliasLocked(alias string) {
	if _, isCanonical := idx.podMap[alias]; isCanonical {
		return
	}
	winner := ""
	for uid, wanted := range idx.wantedAlias {
		if wanted != alias {
			continue
		}
		if _, live := idx.podMap[uid]; !live {
			continue
		}
		if _, holds := idx.remoteUIDs[uid]; holds {
			continue
		}
		if winner == "" || uid < winner {
			winner = uid
		}
	}
	if winner == "" {
		return
	}
	idx.aliasOwner[alias] = winner
	idx.remoteUIDs[winner] = alias
}

// unindexPodUIDsLocked removes the pod's own UID, its pending claim and the
// alias it owns. Callers hold idx.mu.
func (idx *PodContainerIndex) unindexPodUIDsLocked(pod *corev1.Pod) {
	uid := string(pod.UID)
	if uid == "" {
		return
	}
	delete(idx.podMap, uid)
	delete(idx.wantedAlias, uid)
	idx.releaseAliasLocked(uid)
}
