package collector

import (
	"context"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
)

const (
	kindJob        = "Job"
	kindCronJob    = "CronJob"
	kindReplicaSet = "ReplicaSet"
	kindDeployment = "Deployment"
	kindRollout    = "Rollout"

	argoRolloutsGroup = "argoproj.io"
)

// containerOOMKill is one OOM kill read from a pod's status.
//
// A kill shows up in one of two places. A container that the kubelet restarts
// carries it in lastState.terminated once it runs again. A container that never
// runs again (a pod with restartPolicy Never, typically a Job's, or a pod that
// has already failed) keeps it in state.terminated, with restartCount 0 and an
// empty lastState, so a reader that only looks at lastState never sees it.
type containerOOMKill struct {
	status     corev1.ContainerStatus
	terminated *corev1.ContainerStateTerminated
	// init is set for a kill read from initContainerStatuses.
	init bool
	// final is set when the kill was read from state.terminated of a container
	// that will not run again.
	final bool
	// sizable is set when the operator can resize the container: a regular
	// container or a native sidecar. A run-to-completion init container is
	// never resized, so a reaction to its kill would only spend the rule's
	// OOM budget.
	sizable bool
}

// How an OOM kill was detected, sent as the "detection" field of a
// container_oom_event so the backend can tell the kinds apart.
const (
	// oomDetectionRestart: a regular container's kill read from lastState
	// after the kubelet restarted it.
	oomDetectionRestart = "restart"
	// oomDetectionTerminal: a regular container's kill read from
	// state.terminated of a container that will not run again.
	oomDetectionTerminal = "terminal"
	// oomDetectionInit: a kill of an init container, a native sidecar or a
	// run-to-completion one.
	oomDetectionInit = "init"
)

// oomDetectionOf names how a kill was detected.
func oomDetectionOf(kill containerOOMKill) string {
	switch {
	case kill.init:
		return oomDetectionInit
	case kill.final:
		return oomDetectionTerminal
	default:
		return oomDetectionRestart
	}
}

// oomMarkers are the phrases a runtime uses to name an OOM kill. A bare "oom"
// substring would also match an image or path such as ".../zoom/...".
var oomMarkers = []string{"oom-kill", "oom kill", "oomkill", "oom_kill", "out of memory"}

// mentionsOOM reports whether a runtime message names an OOM kill.
func mentionsOOM(message string) bool {
	lower := strings.ToLower(message)
	for _, marker := range oomMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// isOOMTerminated reports whether a termination was an OOM kill. Kubernetes
// reports an init process OOM-killed during container start as StartError with
// runc's "container init was OOM-killed" in the message.
func isOOMTerminated(terminated *corev1.ContainerStateTerminated) bool {
	if terminated == nil {
		return false
	}
	if terminated.Reason == ReasonOOMKilled {
		return true
	}
	return terminated.Reason == ReasonStartError && mentionsOOM(terminated.Message)
}

// oomKillID identifies one kill of one container: the killed container's ID,
// which a restart replaces, or its finish time when the runtime gave none.
// Deduplicating on the restart count alone fails for a container that never
// restarts, whose count stays put while its kill stays in its status.
func oomKillID(kill containerOOMKill) string {
	if id := kill.terminated.ContainerID; id != "" {
		return id
	}
	if !kill.terminated.FinishedAt.IsZero() {
		return "finished/" + kill.terminated.FinishedAt.UTC().Format(time.RFC3339)
	}
	return "restart/" + strconv.Itoa(int(kill.status.RestartCount))
}

// oomFinalKillMaxAge is how long after it finished a final kill is still
// reported.
//
// A final kill stays in the status of a pod that is kept after it fails (a
// CronJob's failed run, kept until failedJobsHistoryLimit removes it), and
// the reconciler's memory of published kills starts empty after a zxporter
// restart, so without a bound every such kill would be published again. A
// kill read from lastState is not bounded: the container ran again since.
const oomFinalKillMaxAge = 10 * time.Minute

// isStaleFinalKill reports whether a final kill finished too long ago to be
// reported. A final kill without a finish time is fresh when the caller sees
// it as it happens (an informer event), and stale when the caller may be
// reading an old status (the reconciler sweep).
func isStaleFinalKill(kill containerOOMKill, now time.Time, unknownFinishIsFresh bool) bool {
	if !kill.final {
		return false
	}
	finished := kill.terminated.FinishedAt
	if finished.IsZero() {
		return !unknownFinishIsFresh
	}
	return now.Sub(finished.Time) > oomFinalKillMaxAge
}

// containerWillRestart reports whether the kubelet starts the container again
// after it terminates. An OOM kill exits non-zero, so restartPolicy OnFailure
// restarts it like Always does. A native sidecar restarts whatever the pod's
// policy, until the pod finishes.
func containerWillRestart(pod *corev1.Pod, name string, init bool) bool {
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return false
	}
	if init {
		if spec := findContainerSpec(pod, name); spec != nil && isNativeSidecar(spec) {
			return true
		}
	}
	return pod.Spec.RestartPolicy != corev1.RestartPolicyNever
}

// isNativeSidecar reports whether an init container is a native sidecar
// (restartPolicy Always), which runs beside the regular containers.
func isNativeSidecar(c *corev1.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// oomKillOf returns the container's OOM kill, if it has one: its current state
// when it will not run again, otherwise its last termination.
//
// A container that will restart is only read from lastState. Its
// state.terminated is the same kill seen before the restart, with a restart
// count one lower, and reading both would report the one kill twice.
func oomKillOf(pod *corev1.Pod, cs corev1.ContainerStatus, init bool) (containerOOMKill, bool) {
	sizable := !init
	if init {
		if spec := findContainerSpec(pod, cs.Name); spec != nil && isNativeSidecar(spec) {
			sizable = true
		}
	}
	if isOOMTerminated(cs.State.Terminated) && !containerWillRestart(pod, cs.Name, init) {
		return containerOOMKill{
			status: cs, terminated: cs.State.Terminated, init: init, final: true, sizable: sizable,
		}, true
	}
	if isOOMTerminated(cs.LastTerminationState.Terminated) {
		return containerOOMKill{
			status: cs, terminated: cs.LastTerminationState.Terminated, init: init, sizable: sizable,
		}, true
	}
	return containerOOMKill{}, false
}

// podOOMKills returns the OOM kills the pod's status still reports, regular
// containers first, then init containers.
func podOOMKills(pod *corev1.Pod) []containerOOMKill {
	var kills []containerOOMKill
	for _, cs := range pod.Status.ContainerStatuses {
		if kill, ok := oomKillOf(pod, cs, false); ok {
			kills = append(kills, kill)
		}
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if kill, ok := oomKillOf(pod, cs, true); ok {
			kills = append(kills, kill)
		}
	}
	return kills
}

// newOOMKills returns the OOM kills that a pod update reveals: a container
// restarted after an OOM kill, or a container that will not run again was
// OOM-killed since the previous update.
func newOOMKills(oldPod, newPod *corev1.Pod) []containerOOMKill {
	var kills []containerOOMKill
	collect := func(oldStatuses, newStatuses []corev1.ContainerStatus, init bool) {
		old := make(map[string]corev1.ContainerStatus, len(oldStatuses))
		for _, s := range oldStatuses {
			old[s.Name] = s
		}
		for _, cs := range newStatuses {
			kill, ok := oomKillOf(newPod, cs, init)
			if !ok {
				continue
			}
			prev, existed := old[cs.Name]
			if kill.final {
				// Already reported when the previous update carried this kill
				// as final too. A kill that was waiting for a restart which
				// never came (the pod failed instead) is reported now.
				if existed {
					if prevKill, ok := oomKillOf(oldPod, prev, init); ok && prevKill.final &&
						prevKill.terminated.ContainerID == kill.terminated.ContainerID {
						continue
					}
				}
				kills = append(kills, kill)
				continue
			}
			if existed && cs.RestartCount > prev.RestartCount {
				kills = append(kills, kill)
			}
		}
	}
	collect(oldPod.Status.ContainerStatuses, newPod.Status.ContainerStatuses, false)
	collect(oldPod.Status.InitContainerStatuses, newPod.Status.InitContainerStatuses, true)
	return kills
}

// oomWorkloadLookupTimeout bounds the API reads that resolve a Job pod's
// CronJob, so a slow API server cannot stall the informer handler.
const oomWorkloadLookupTimeout = 5 * time.Second

// resolveCronJobOwner returns the CronJob that owns the pod's Job, if any.
//
// The operator subscribes to a workload, and keys its rules, by the top-level
// workload. A CronJob's pod is owned by a Job created for one run
// (<cronjob>-<scheduled minute>), so an OOM delivered under that Job matches
// no subscription and is dropped before it reaches the operator.
//
// The Job is read first. When it is already gone (deleted by its TTL or the
// CronJob's history limit), the CronJob of the name the CronJob controller
// gives its Jobs is accepted only if the pod was built from its template.
// An error is returned when the owner could not be decided (an API read
// failed), so the caller can try again rather than publish under the Job.
func resolveCronJobOwner(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod) (string, bool, error) {
	ref := metav1.GetControllerOf(pod)
	if client == nil || ref == nil || ref.Kind != kindJob {
		return "", false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, oomWorkloadLookupTimeout)
	defer cancel()

	job, err := client.BatchV1().Jobs(pod.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err == nil {
		if owner := metav1.GetControllerOf(job); owner != nil && owner.Kind == kindCronJob {
			return owner.Name, true, nil
		}
		return "", false, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", false, err
	}
	name, ok := cronJobNameFromJobName(ref.Name)
	if !ok {
		return "", false, nil
	}
	cronJob, err := client.BatchV1().CronJobs(pod.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !builtFromTemplate(pod, &cronJob.Spec.JobTemplate.Spec.Template) {
		return "", false, nil
	}
	return name, true, nil
}

// builtFromTemplate reports whether the pod carries the template's labels and
// runs the template's containers, by name. A plain Job that happens to be
// named like a CronJob's run is not attributed to that CronJob.
func builtFromTemplate(pod *corev1.Pod, template *corev1.PodTemplateSpec) bool {
	for k, v := range template.Labels {
		if pod.Labels[k] != v {
			return false
		}
	}
	if len(pod.Spec.Containers) != len(template.Spec.Containers) {
		return false
	}
	names := make(map[string]bool, len(template.Spec.Containers))
	for i := range template.Spec.Containers {
		names[template.Spec.Containers[i].Name] = true
	}
	for i := range pod.Spec.Containers {
		if !names[pod.Spec.Containers[i].Name] {
			return false
		}
	}
	return true
}

// cronJobNameFromJobName strips the "-<scheduled minute>" suffix the CronJob
// controller appends to the Jobs it creates.
func cronJobNameFromJobName(jobName string) (string, bool) {
	idx := strings.LastIndex(jobName, "-")
	if idx <= 0 || idx == len(jobName)-1 {
		return "", false
	}
	for _, r := range jobName[idx+1:] {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return jobName[:idx], true
}

// resolveReplicaSetOwner returns the Deployment or Argo Rollout that controls
// the pod's ReplicaSet, or the ReplicaSet itself when nothing controls it.
//
// getWorkloadInfo names a ReplicaSet's pod after a Deployment by stripping the
// ReplicaSet's hash suffix, which also names an Argo Rollout's pod as a
// Deployment, so a kill delivered under it matches no Rollout subscription.
// The ReplicaSet is matched by UID as well as name, so a later ReplicaSet
// reusing the name does not claim the pod. ok is false whenever the owner
// cannot be read (the ReplicaSet is gone, or the read failed) or is a kind
// other than these: the caller keeps the identity it had rather than drop the
// kill.
func resolveReplicaSetOwner(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod) (string, string, bool) {
	ref := metav1.GetControllerOf(pod)
	if client == nil || ref == nil || ref.Kind != kindReplicaSet {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(ctx, oomWorkloadLookupTimeout)
	defer cancel()

	rs, err := client.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil || (ref.UID != "" && rs.UID != ref.UID) {
		return "", "", false
	}
	owner := metav1.GetControllerOf(rs)
	if owner == nil {
		return kindReplicaSet, rs.Name, true
	}
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	if err != nil {
		return "", "", false
	}
	switch {
	case owner.Kind == kindRollout && gv.Group == argoRolloutsGroup:
		return kindRollout, owner.Name, true
	case owner.Kind == kindDeployment && gv.Group == "apps":
		return kindDeployment, owner.Name, true
	default:
		return "", "", false
	}
}

// buildOperatorOOMSnapshot builds the snapshot an OOM kill is delivered to the
// operator under, naming a CronJob's pod by its CronJob and a ReplicaSet's pod
// by the Deployment or Argo Rollout that controls it, or by the ReplicaSet when
// nothing controls it. It fails when a Job
// pod's owner could not be decided; a ReplicaSet pod whose owner cannot be
// read keeps the name getWorkloadInfo gives it.
func buildOperatorOOMSnapshot(
	ctx context.Context,
	client kubernetes.Interface,
	pod *corev1.Pod,
	cs corev1.ContainerStatus,
) (*ContainerMetricsSnapshot, error) {
	name, ok, err := resolveCronJobOwner(ctx, client, pod)
	if err != nil {
		return nil, err
	}
	snapshot := BuildOOMSnapshot(pod, cs)
	if ok {
		snapshot.WorkloadKind = kindCronJob
		snapshot.WorkloadName = name
		return snapshot, nil
	}
	if kind, name, ok := resolveReplicaSetOwner(ctx, client, pod); ok {
		snapshot.WorkloadKind = kind
		snapshot.WorkloadName = name
	}
	return snapshot, nil
}

// EventReasonFailedCreatePodSandBox is the kubelet event for a pod sandbox that
// could not be started.
const EventReasonFailedCreatePodSandBox = "FailedCreatePodSandBox"

// sandboxOOMMaxPodMemoryBytes is the pod memory limit below which a sandbox
// whose init process died before signalling ready is taken to have run out of
// memory.
//
// runc names an OOM kill of its init process only when the container's own
// cgroup recorded it. The pod sandbox's cgroup has no limit of its own: the
// pod's cgroup holds it, records the kill, and runc reports only
// "procReady not received". Below this limit runc's init cannot start at all,
// so the bare message is still read as an OOM; above it the cause is left
// undecided rather than guessed.
const sandboxOOMMaxPodMemoryBytes = 16 << 20

// sandboxFailureKind classifies a FailedCreatePodSandBox message.
type sandboxFailureKind int

const (
	sandboxFailureOther sandboxFailureKind = iota
	// sandboxFailureOOM: the message names an OOM kill.
	sandboxFailureOOM
	// sandboxFailureInitDied: runc's init died before signalling ready, the
	// message an OOM kill recorded only by the pod's cgroup produces.
	sandboxFailureInitDied
)

func classifySandboxFailure(message string) sandboxFailureKind {
	switch {
	case mentionsOOM(message):
		return sandboxFailureOOM
	case strings.Contains(strings.ToLower(message), "procready not received"):
		return sandboxFailureInitDied
	default:
		return sandboxFailureOther
	}
}

// podMemoryLimitBytes returns the memory limit the kubelet gives the pod's
// cgroup, as it computes it: the regular containers and native sidecars
// together, or a run-to-completion init container with the sidecars started
// before it, whichever is larger, plus the pod overhead. The pod's cgroup has
// no limit unless every container, init containers included, declares one.
func podMemoryLimitBytes(pod *corev1.Pod) (int64, bool) {
	limitOf := func(c *corev1.Container) (int64, bool) {
		limit, ok := c.Resources.Limits[corev1.ResourceMemory]
		if !ok || limit.Value() <= 0 {
			return 0, false
		}
		return limit.Value(), true
	}
	if len(pod.Spec.Containers) == 0 {
		return 0, false
	}
	var containers int64
	for i := range pod.Spec.Containers {
		limit, ok := limitOf(&pod.Spec.Containers[i])
		if !ok {
			return 0, false
		}
		containers += limit
	}
	var sidecars, initPeak int64
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		limit, ok := limitOf(c)
		if !ok {
			return 0, false
		}
		if isNativeSidecar(c) {
			sidecars += limit
			initPeak = max(initPeak, sidecars)
			continue
		}
		initPeak = max(initPeak, limit+sidecars)
	}
	total := max(containers+sidecars, initPeak)
	if overhead, ok := pod.Spec.Overhead[corev1.ResourceMemory]; ok {
		total += overhead.Value()
	}
	return total, true
}

// isSandboxOOM reports whether the pod's sandbox failed to start for lack of
// memory, given the message of its FailedCreatePodSandBox event.
func isSandboxOOM(pod *corev1.Pod, message string) bool {
	switch classifySandboxFailure(message) {
	case sandboxFailureOOM:
		return true
	case sandboxFailureInitDied:
		limit, ok := podMemoryLimitBytes(pod)
		return ok && limit < sandboxOOMMaxPodMemoryBytes
	default:
		return false
	}
}

// sandboxOOMStatuses returns a status for each container a sandbox OOM is
// reported for: the regular containers and native sidecars with a memory
// limit, the ones the operator can raise. A container the kubelet has not
// reported a status for yet gets an empty one under its name.
func sandboxOOMStatuses(pod *corev1.Pod) []corev1.ContainerStatus {
	reported := make(map[string]corev1.ContainerStatus)
	for _, s := range pod.Status.ContainerStatuses {
		reported[s.Name] = s
	}
	for _, s := range pod.Status.InitContainerStatuses {
		reported[s.Name] = s
	}
	var statuses []corev1.ContainerStatus
	add := func(c *corev1.Container) {
		if _, ok := c.Resources.Limits[corev1.ResourceMemory]; !ok {
			return
		}
		s, ok := reported[c.Name]
		if !ok {
			s = corev1.ContainerStatus{Name: c.Name}
		}
		statuses = append(statuses, s)
	}
	for i := range pod.Spec.Containers {
		add(&pod.Spec.Containers[i])
	}
	for i := range pod.Spec.InitContainers {
		if isNativeSidecar(&pod.Spec.InitContainers[i]) {
			add(&pod.Spec.InitContainers[i])
		}
	}
	return statuses
}
