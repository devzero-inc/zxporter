package collector

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	batchlisters "k8s.io/client-go/listers/batch/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

type recordingPublisher struct {
	mu        sync.Mutex
	snapshots []*ContainerMetricsSnapshot
}

func (p *recordingPublisher) PublishMetrics(s *ContainerMetricsSnapshot, _ time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.snapshots = append(p.snapshots, s)
}

func (p *recordingPublisher) published() []*ContainerMetricsSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*ContainerMetricsSnapshot(nil), p.snapshots...)
}

// oomTerminated is an OOM kill that finished a minute ago, recent enough for
// a final kill to be reported (see oomFinalKillMaxAge).
func oomTerminated(containerID string) *corev1.ContainerStateTerminated {
	return &corev1.ContainerStateTerminated{
		Reason:      ReasonOOMKilled,
		ExitCode:    137,
		ContainerID: containerID,
		FinishedAt:  metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second)),
	}
}

func memoryLimited(name, limit string) corev1.Container {
	q := resource.MustParse(limit)
	return corev1.Container{
		Name: name,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: q},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: q},
		},
	}
}

// cronJobPod is a CronJob run's pod: restartPolicy Never, owned by the run's
// Job.
func cronJobPod(state corev1.ContainerState) *corev1.Pod {
	isController := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "heavy-cron-29959840-ct7cq",
			Namespace: "qa-us",
			Labels:    map[string]string{"app": "heavy-cron", "batch.kubernetes.io/job-name": "heavy-cron-29959840"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: "heavy-cron-29959840", Controller: &isController,
			}},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{memoryLimited("app", "72Mi")},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", State: state}},
		},
	}
}

func cronJobRunJob() *batchv1.Job {
	isController := true
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      "heavy-cron-29959840",
		Namespace: "qa-us",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "batch/v1", Kind: "CronJob", Name: "heavy-cron", Controller: &isController,
		}},
	}}
}

func cronJob() *batchv1.CronJob {
	cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "heavy-cron", Namespace: "qa-us"}}
	cj.Spec.JobTemplate.Spec.Template.Labels = map[string]string{"app": "heavy-cron"}
	cj.Spec.JobTemplate.Spec.Template.Spec.Containers = []corev1.Container{memoryLimited("app", "512Mi")}
	return cj
}

func TestPodOOMKills(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}

	tests := []struct {
		name string
		pod  func() *corev1.Pod
		// want lists container, final and sizable of each kill, in order.
		want []containerOOMKill
	}{
		{
			name: "a container that never restarts is reported from its final state",
			pod: func() *corev1.Pod {
				return cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c1")})
			},
			want: []containerOOMKill{{status: corev1.ContainerStatus{Name: "app"}, final: true, sizable: true}},
		},
		{
			name: "a container about to restart is not reported from its state, only from its last termination",
			pod: func() *corev1.Pod {
				p := cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c2")})
				p.Spec.RestartPolicy = corev1.RestartPolicyAlways
				return p
			},
			want: nil,
		},
		{
			name: "a restarted container is reported from its last termination",
			pod: func() *corev1.Pod {
				p := cronJobPod(running)
				p.Spec.RestartPolicy = corev1.RestartPolicyAlways
				p.Status.ContainerStatuses[0].RestartCount = 1
				p.Status.ContainerStatuses[0].LastTerminationState.Terminated = oomTerminated("c1")
				return p
			},
			want: []containerOOMKill{{status: corev1.ContainerStatus{Name: "app"}, sizable: true}},
		},
		{
			name: "a container of a failed pod is final whatever its restart policy",
			pod: func() *corev1.Pod {
				p := cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c1")})
				p.Spec.RestartPolicy = corev1.RestartPolicyAlways
				p.Status.Phase = corev1.PodFailed
				return p
			},
			want: []containerOOMKill{{status: corev1.ContainerStatus{Name: "app"}, final: true, sizable: true}},
		},
		{
			name: "a run-to-completion init container is reported but cannot be resized",
			pod: func() *corev1.Pod {
				p := cronJobPod(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}})
				p.Spec.InitContainers = []corev1.Container{memoryLimited("migrate", "32Mi")}
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
					Name: "migrate", State: corev1.ContainerState{Terminated: oomTerminated("i1")},
				}}
				return p
			},
			want: []containerOOMKill{{status: corev1.ContainerStatus{Name: "migrate"}, init: true, final: true}},
		},
		{
			name: "a native sidecar restarts in a Never pod and is reported from its last termination",
			pod: func() *corev1.Pod {
				p := cronJobPod(running)
				sidecar := memoryLimited("proxy", "32Mi")
				sidecar.RestartPolicy = &always
				p.Spec.InitContainers = []corev1.Container{sidecar}
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
					Name: "proxy", RestartCount: 1, State: running,
					LastTerminationState: corev1.ContainerState{Terminated: oomTerminated("s1")},
				}}
				return p
			},
			want: []containerOOMKill{{status: corev1.ContainerStatus{Name: "proxy"}, init: true, sizable: true}},
		},
		{
			name: "a container that completed is not a kill",
			pod: func() *corev1.Pod {
				return cronJobPod(corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: "Completed",
				}})
			},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kills := podOOMKills(tt.pod())
			require.Len(t, kills, len(tt.want))
			for i, want := range tt.want {
				assert.Equal(t, want.status.Name, kills[i].status.Name)
				assert.Equal(t, want.init, kills[i].init, "init")
				assert.Equal(t, want.final, kills[i].final, "final")
				assert.Equal(t, want.sizable, kills[i].sizable, "sizable")
			}
		})
	}
}

func TestNewOOMKills_ReportsEachKillOnce(t *testing.T) {
	running := cronJobPod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
	killed := cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c1")})
	failed := killed.DeepCopy()
	failed.Status.Phase = corev1.PodFailed

	assert.Len(t, newOOMKills(running, killed), 1, "the update that carries the kill reports it")
	assert.Empty(t, newOOMKills(killed, failed), "a later update of the same kill does not")

	// A container that restarts: the kill is reported once, after the restart.
	alwaysRunning := running.DeepCopy()
	alwaysRunning.Spec.RestartPolicy = corev1.RestartPolicyAlways
	alwaysKilled := killed.DeepCopy()
	alwaysKilled.Spec.RestartPolicy = corev1.RestartPolicyAlways
	restarted := alwaysRunning.DeepCopy()
	restarted.Status.ContainerStatuses[0].RestartCount = 1
	restarted.Status.ContainerStatuses[0].LastTerminationState.Terminated = oomTerminated("c1")

	assert.Empty(t, newOOMKills(alwaysRunning, alwaysKilled), "not before the restart")
	assert.Len(t, newOOMKills(alwaysKilled, restarted), 1, "once the restart lands")

	// A kill waiting for a restart that never comes is reported when the pod fails.
	alwaysFailed := alwaysKilled.DeepCopy()
	alwaysFailed.Status.Phase = corev1.PodFailed
	assert.Len(t, newOOMKills(alwaysKilled, alwaysFailed), 1)
}

// failingFirstJobGet makes the first Job read fail with a server error.
func failingFirstJobGet(client *fake.Clientset) {
	failed := false
	client.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failed {
			return false, nil, nil
		}
		failed = true
		return true, nil, apierrors.NewInternalError(errors.New("etcd timeout"))
	})
}

func TestResolveCronJobOwner(t *testing.T) {
	plainJob := cronJobRunJob()
	plainJob.OwnerReferences = nil
	otherTemplate := cronJob()
	otherTemplate.Spec.JobTemplate.Spec.Template.Spec.Containers = []corev1.Container{{Name: "backup"}}
	otherLabels := cronJob()
	otherLabels.Spec.JobTemplate.Spec.Template.Labels = map[string]string{"app": "backup"}

	tests := []struct {
		name       string
		objects    []runtime.Object
		failJobGet bool
		wantName   string
		wantOK     bool
		wantErr    bool
	}{
		{name: "from the run's Job", objects: []runtime.Object{cronJobRunJob()}, wantName: "heavy-cron", wantOK: true},
		{name: "by the run's name when the Job is gone", objects: []runtime.Object{cronJob()}, wantName: "heavy-cron", wantOK: true},
		{name: "not for a Job no CronJob owns", objects: []runtime.Object{plainJob, cronJob()}},
		{name: "not when neither the Job nor a CronJob of that name exists"},
		{name: "not when the gone Job's namesake CronJob runs other containers", objects: []runtime.Object{otherTemplate}},
		{name: "not when the gone Job's namesake CronJob labels its pods otherwise", objects: []runtime.Object{otherLabels}},
		{name: "undecided when the Job cannot be read", objects: []runtime.Object{cronJobRunJob()}, failJobGet: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(tt.objects...)
			if tt.failJobGet {
				failingFirstJobGet(client)
			}
			pod := cronJobPod(corev1.ContainerState{})
			name, ok, err := resolveCronJobOwner(context.Background(), client, pod)
			assert.Equal(t, tt.wantErr, err != nil, "error: %v", err)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantName, name)
		})
	}
}

func TestIsSandboxOOM(t *testing.T) {
	const initDied = `failed to create containerd task: failed to create shim task: OCI runtime create failed: ` +
		`runc create failed: unable to start container process: error during container init: procReady not received`
	const namedOOM = `OCI runtime create failed: container init was OOM-killed (memory limit too low?)`
	const imageNamedZoom = `failed to get sandbox image "registry.example.com/zoom/pause:3.10": not found`

	pod := func(limits ...string) *corev1.Pod {
		p := &corev1.Pod{}
		for i, l := range limits {
			c := corev1.Container{Name: string(rune('a' + i))}
			if l != "" {
				c = memoryLimited(c.Name, l)
			}
			p.Spec.Containers = append(p.Spec.Containers, c)
		}
		return p
	}
	withInit := func(p *corev1.Pod, sidecar bool, limit string) *corev1.Pod {
		c := memoryLimited("init", limit)
		if sidecar {
			always := corev1.ContainerRestartPolicyAlways
			c.RestartPolicy = &always
		}
		p.Spec.InitContainers = append(p.Spec.InitContainers, c)
		return p
	}
	withOverhead := func(p *corev1.Pod, overhead string) *corev1.Pod {
		p.Spec.Overhead = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(overhead)}
		return p
	}

	tests := []struct {
		name    string
		pod     *corev1.Pod
		message string
		want    bool
	}{
		{name: "init died under a pod limit too small to start", pod: pod("1610755"), message: initDied, want: true},
		{name: "init died with the containers' limits summing past the floor", pod: pod("8Mi", "10Mi"), message: initDied},
		{name: "init died under an ordinary limit", pod: pod("64Mi"), message: initDied},
		{name: "init died in a pod without a memory limit", pod: pod("1610755", ""), message: initDied},
		{name: "init died where a larger init container sets the pod's limit", pod: withInit(pod("2Mi"), false, "64Mi"), message: initDied},
		{name: "init died with a sidecar taking the pod past the floor", pod: withInit(pod("2Mi"), true, "16Mi"), message: initDied},
		{name: "init died with the pod overhead taking it past the floor", pod: withOverhead(pod("2Mi"), "16Mi"), message: initDied},
		{name: "runc names the OOM kill", pod: pod("512Mi"), message: namedOOM, want: true},
		{name: "another sandbox failure", pod: pod("1610755"), message: "failed to setup network for sandbox"},
		{name: "a failure naming an image that contains oom", pod: pod("512Mi"), message: imageNamedZoom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isSandboxOOM(tt.pod, tt.message))
		})
	}
}

func TestOOMReconcilerSweep_PublishesACronJobRunsKillUnderItsCronJobOnce(t *testing.T) {
	pod := cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c1")})
	pod.Spec.InitContainers = []corev1.Container{memoryLimited("migrate", "32Mi")}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name: "migrate", State: corev1.ContainerState{Terminated: oomTerminated("i1")},
	}}
	client := fake.NewSimpleClientset(pod, cronJobRunJob())
	publisher := &recordingPublisher{}
	r := NewOOMReconciler(client, nil, publisher, logr.Discard())

	r.sweep(context.Background())
	r.evictStaleEntries()
	r.sweep(context.Background())

	published := publisher.published()
	require.Len(t, published, 1, "one kill, published once; the init container cannot be resized")
	got := published[0]
	assert.Equal(t, "CronJob", got.WorkloadKind)
	assert.Equal(t, "heavy-cron", got.WorkloadName)
	assert.Equal(t, "app", got.ContainerName)
	assert.Equal(t, ReasonOOMKilled, got.LastTerminationReason)
	assert.Equal(t, int64(72<<20), got.MemoryLimitBytes)
}

func TestOOMReconcilerSweep_PublishesASecondKillAtTheSameRestartCount(t *testing.T) {
	// Kill A restarted the container; kill B then ended the pod without
	// another restart, so both carry restart count 1.
	pod := cronJobPod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
	pod.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
	pod.Status.ContainerStatuses[0].RestartCount = 1
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated = oomTerminated("a")
	client := fake.NewSimpleClientset(pod, cronJobRunJob())
	publisher := &recordingPublisher{}
	r := NewOOMReconciler(client, nil, publisher, logr.Discard())

	r.sweep(context.Background())
	failed := pod.DeepCopy()
	failed.Status.Phase = corev1.PodFailed
	failed.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: oomTerminated("b")}
	_, err := client.CoreV1().Pods(pod.Namespace).UpdateStatus(context.Background(), failed, metav1.UpdateOptions{})
	require.NoError(t, err)
	r.sweep(context.Background())

	assert.Len(t, publisher.published(), 2)
}

func TestOOMReconcilerSweep_RetriesAKillWhoseWorkloadCouldNotBeRead(t *testing.T) {
	pod := cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c1")})
	client := fake.NewSimpleClientset(pod, cronJobRunJob())
	failingFirstJobGet(client)
	publisher := &recordingPublisher{}
	r := NewOOMReconciler(client, nil, publisher, logr.Discard())

	r.sweep(context.Background())
	assert.Empty(t, publisher.published(), "not published under the Job")

	r.sweep(context.Background())
	published := publisher.published()
	require.Len(t, published, 1)
	assert.Equal(t, "CronJob", published[0].WorkloadKind)
}

func TestOOMReconcilerSandboxStartFailure(t *testing.T) {
	const initDied = "error during container init: procReady not received"
	const podUID = types.UID("uid-1")
	sandboxPod := func(limit string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "loadgen-586c8b7fcc-vbwgg", Namespace: "demo", UID: podUID},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				memoryLimited("loadgen", limit),
				memoryLimited("sidecar", "1Mi"),
			}},
		}
	}
	key := sandboxFailureKey{namespace: "demo", podName: "loadgen-586c8b7fcc-vbwgg", podUID: podUID}

	t.Run("publishes each container once however often the kubelet retries", func(t *testing.T) {
		publisher := &recordingPublisher{}
		r := NewOOMReconciler(fake.NewSimpleClientset(sandboxPod("1610755")), nil, publisher, logr.Discard())

		r.processSandboxFailure(context.Background(), key, initDied)
		r.processSandboxFailure(context.Background(), key, initDied)

		published := publisher.published()
		require.Len(t, published, 2)
		assert.Equal(t, "loadgen", published[0].ContainerName)
		assert.Equal(t, int64(1610755), published[0].MemoryLimitBytes)
		assert.Equal(t, ReasonOOMKilled, published[0].LastTerminationReason)
		assert.Equal(t, "sidecar", published[1].ContainerName)
	})

	t.Run("publishes nothing when the pod's limit is ordinary", func(t *testing.T) {
		publisher := &recordingPublisher{}
		r := NewOOMReconciler(fake.NewSimpleClientset(sandboxPod("64Mi")), nil, publisher, logr.Discard())

		r.processSandboxFailure(context.Background(), key, initDied)

		assert.Empty(t, publisher.published())
	})

	t.Run("publishes nothing for an event of an earlier pod of the same name", func(t *testing.T) {
		publisher := &recordingPublisher{}
		r := NewOOMReconciler(fake.NewSimpleClientset(sandboxPod("1610755")), nil, publisher, logr.Discard())

		stale := key
		stale.podUID = "uid-0"
		r.processSandboxFailure(context.Background(), stale, initDied)

		assert.Empty(t, publisher.published())
	})

	t.Run("queues a pod once however many of its events arrive, and none once decided", func(t *testing.T) {
		publisher := &recordingPublisher{}
		r := NewOOMReconciler(fake.NewSimpleClientset(sandboxPod("1610755")), nil, publisher, logr.Discard())

		r.HandleSandboxStartFailure(key.namespace, key.podName, key.podUID, initDied)
		r.HandleSandboxStartFailure(key.namespace, key.podName, key.podUID, initDied)
		r.HandleSandboxStartFailure(key.namespace, key.podName, key.podUID, "network not ready")
		assert.Equal(t, 1, r.sandboxQueue.Len())

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.runSandboxWorker(ctx)
		require.Eventually(t, func() bool { return len(publisher.published()) == 2 }, time.Second, 10*time.Millisecond)

		r.HandleSandboxStartFailure(key.namespace, key.podName, key.podUID, initDied)
		assert.Equal(t, 0, r.sandboxQueue.Len())
		r.sandboxQueue.ShutDown()
	})
}

func TestPodCollectorUpdate_ReportsAFinalKillToBackendAndOperator(t *testing.T) {
	running := cronJobPod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
	killed := cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c1")})
	publisher := &recordingPublisher{}
	batchChan := make(chan CollectedResource, 10)
	c := &PodCollector{
		client:         fake.NewSimpleClientset(cronJobRunJob()),
		batchChan:      batchChan,
		logger:         logr.Discard(),
		startupTracker: make(map[startupLifecycleKey]*startupLifecycleEntry),
		mpaPublisher:   publisher,
	}

	c.handlePodUpdate(running, killed)
	close(batchChan)

	var oomEvents []CollectedResource
	for r := range batchChan {
		if r.ResourceType == ContainerOOMEvent {
			oomEvents = append(oomEvents, r)
		}
	}
	require.Len(t, oomEvents, 1)
	event := oomEvents[0].Object.(map[string]interface{})
	assert.Equal(t, int32(137), event["exit_code"])
	assert.Equal(t, int32(0), event["restart_count"])

	require.Eventually(t, func() bool { return len(publisher.published()) == 1 }, time.Second, 10*time.Millisecond)
	published := publisher.published()
	assert.Equal(t, "CronJob", published[0].WorkloadKind)
	assert.Equal(t, "heavy-cron", published[0].WorkloadName)
}

type sandboxFailure struct{ namespace, pod, message string }

type recordingSandboxHandler chan sandboxFailure

func (h recordingSandboxHandler) HandleSandboxStartFailure(namespace, podName string, _ types.UID, message string) {
	h <- sandboxFailure{namespace, podName, message}
}

func TestEventCollector_HandsSandboxFailuresThatMayBeOOMToTheHandler(t *testing.T) {
	const initDied = "error during container init: procReady not received"
	event := func(reason, kind, message string) *corev1.Event {
		return &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e", Namespace: "demo"},
			InvolvedObject: corev1.ObjectReference{Kind: kind, Namespace: "demo", Name: "loadgen-x"},
			Reason:         reason,
			Message:        message,
		}
	}
	tests := []struct {
		name      string
		event     *corev1.Event
		eventType EventType
		want      bool
	}{
		{name: "sandbox init died", event: event(EventReasonFailedCreatePodSandBox, "Pod", initDied), eventType: EventTypeAdd, want: true},
		{name: "a repeat of it", event: event(EventReasonFailedCreatePodSandBox, "Pod", initDied), eventType: EventTypeUpdate, want: true},
		{name: "its deletion", event: event(EventReasonFailedCreatePodSandBox, "Pod", initDied), eventType: EventTypeDelete},
		{name: "a sandbox failure of another cause", event: event(EventReasonFailedCreatePodSandBox, "Pod", "network not ready"), eventType: EventTypeAdd},
		{name: "another reason", event: event("BackOff", "Pod", initDied), eventType: EventTypeAdd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewEventCollector(fake.NewSimpleClientset(), nil, nil, 0, 0, 10, time.Second, logr.Discard(), nil)
			handler := make(recordingSandboxHandler, 1)
			c.SetSandboxOOMHandler(handler)

			c.handleEvent(tt.event, tt.eventType)

			if !tt.want {
				select {
				case got := <-handler:
					t.Fatalf("handler called with %+v", got)
				case <-time.After(50 * time.Millisecond):
				}
				return
			}
			select {
			case got := <-handler:
				assert.Equal(t, sandboxFailure{"demo", "loadgen-x", initDied}, got)
			case <-time.After(time.Second):
				t.Fatal("handler not called")
			}
		})
	}
}

// testPodCollector is a PodCollector whose batch channel the test reads.
func testPodCollector(client *fake.Clientset, publisher MpaMetricsPublisher) (*PodCollector, chan CollectedResource) {
	batchChan := make(chan CollectedResource, 20)
	return &PodCollector{
		client:         client,
		batchChan:      batchChan,
		logger:         logr.Discard(),
		startupTracker: make(map[startupLifecycleKey]*startupLifecycleEntry),
		mpaPublisher:   publisher,
	}, batchChan
}

// oomEventPayloads drains the batch channel and returns the payload of each
// container_oom_event in it.
func oomEventPayloads(batchChan chan CollectedResource) []map[string]interface{} {
	close(batchChan)
	var payloads []map[string]interface{}
	for r := range batchChan {
		if r.ResourceType == ContainerOOMEvent {
			payloads = append(payloads, r.Object.(map[string]interface{}))
		}
	}
	return payloads
}

func TestPodCollectorUpdate_TagsEachOOMEventWithHowItWasDetected(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}

	tests := []struct {
		name string
		// before and after are the pod the update carries; the update reveals
		// exactly one kill.
		before, after func() *corev1.Pod
		want          string
	}{
		{
			name: "a regular container restarted after the kill",
			before: func() *corev1.Pod {
				p := cronJobPod(running)
				p.Spec.RestartPolicy = corev1.RestartPolicyAlways
				return p
			},
			after: func() *corev1.Pod {
				p := cronJobPod(running)
				p.Spec.RestartPolicy = corev1.RestartPolicyAlways
				p.Status.ContainerStatuses[0].RestartCount = 1
				p.Status.ContainerStatuses[0].LastTerminationState.Terminated = oomTerminated("c1")
				return p
			},
			want: "restart",
		},
		{
			name:   "a regular container that will not run again",
			before: func() *corev1.Pod { return cronJobPod(running) },
			after:  func() *corev1.Pod { return cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c1")}) },
			want:   "terminal",
		},
		{
			name: "a run-to-completion init container",
			before: func() *corev1.Pod {
				p := cronJobPod(waiting)
				p.Spec.InitContainers = []corev1.Container{memoryLimited("migrate", "32Mi")}
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "migrate", State: running}}
				return p
			},
			after: func() *corev1.Pod {
				p := cronJobPod(waiting)
				p.Spec.InitContainers = []corev1.Container{memoryLimited("migrate", "32Mi")}
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
					Name: "migrate", State: corev1.ContainerState{Terminated: oomTerminated("i1")},
				}}
				return p
			},
			want: "init",
		},
		{
			name: "a native sidecar restarted after the kill",
			before: func() *corev1.Pod {
				p := cronJobPod(running)
				sidecar := memoryLimited("proxy", "32Mi")
				sidecar.RestartPolicy = &always
				p.Spec.InitContainers = []corev1.Container{sidecar}
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "proxy", State: running}}
				return p
			},
			after: func() *corev1.Pod {
				p := cronJobPod(running)
				sidecar := memoryLimited("proxy", "32Mi")
				sidecar.RestartPolicy = &always
				p.Spec.InitContainers = []corev1.Container{sidecar}
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
					Name: "proxy", RestartCount: 1, State: running,
					LastTerminationState: corev1.ContainerState{Terminated: oomTerminated("s1")},
				}}
				return p
			},
			want: "init",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, batchChan := testPodCollector(fake.NewSimpleClientset(cronJobRunJob()), nil)

			c.handlePodUpdate(tt.before(), tt.after())

			payloads := oomEventPayloads(batchChan)
			require.Len(t, payloads, 1)
			assert.Equal(t, tt.want, payloads[0]["detection"])
		})
	}
}

// replicaSetPod is a pod of ReplicaSet checkout-7d9f8b6c5 whose container
// restarted after an OOM kill.
func replicaSetPod() *corev1.Pod {
	isController := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "checkout-7d9f8b6c5-x2x9q",
			Namespace: "shop",
			Labels:    map[string]string{podTemplateHashLabel: "7d9f8b6c5"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "checkout-7d9f8b6c5", UID: "rs-uid",
				Controller: &isController,
			}},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers:    []corev1.Container{memoryLimited("app", "256Mi")},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "app", RestartCount: 1,
				State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: corev1.ContainerState{Terminated: oomTerminated("c1")},
			}},
		},
	}
}

// replicaSetControlledBy is the pod's ReplicaSet, controlled by the given owner.
func replicaSetControlledBy(apiVersion, kind, name string) *appsv1.ReplicaSet {
	isController := true
	return &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "checkout-7d9f8b6c5", Namespace: "shop", UID: "rs-uid",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: apiVersion, Kind: kind, Name: name, Controller: &isController,
		}},
	}}
}

func TestOOMReconcilerSweep_NamesAReplicaSetPodByTheWorkloadThatControlsIt(t *testing.T) {
	recreated := replicaSetControlledBy("argoproj.io/v1alpha1", "Rollout", "checkout-canary")
	recreated.UID = "rs-uid-2"

	tests := []struct {
		name     string
		objects  []runtime.Object
		failRead bool
		wantKind string
		wantName string
	}{
		{
			name:     "an Argo Rollout's ReplicaSet",
			objects:  []runtime.Object{replicaSetControlledBy("argoproj.io/v1alpha1", "Rollout", "checkout-canary")},
			wantKind: "Rollout", wantName: "checkout-canary",
		},
		{
			name:     "a Deployment's ReplicaSet",
			objects:  []runtime.Object{replicaSetControlledBy("apps/v1", "Deployment", "checkout-main")},
			wantKind: "Deployment", wantName: "checkout-main",
		},
		{
			name: "a ReplicaSet nothing controls is named after itself",
			objects: []runtime.Object{&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
				Name: "checkout-7d9f8b6c5", Namespace: "shop", UID: "rs-uid",
			}}},
			wantKind: "ReplicaSet", wantName: "checkout-7d9f8b6c5",
		},
		{
			name:     "a ReplicaSet that is gone keeps the name guessed from the ReplicaSet",
			wantKind: "Deployment", wantName: "checkout",
		},
		{
			name:     "a ReplicaSet that cannot be read keeps the name guessed from the ReplicaSet",
			objects:  []runtime.Object{replicaSetControlledBy("argoproj.io/v1alpha1", "Rollout", "checkout-canary")},
			failRead: true,
			wantKind: "Deployment", wantName: "checkout",
		},
		{
			name:     "a later ReplicaSet of the same name does not claim the pod",
			objects:  []runtime.Object{recreated},
			wantKind: "Deployment", wantName: "checkout",
		},
		{
			name:     "a Rollout kind of another API group is not an Argo Rollout",
			objects:  []runtime.Object{replicaSetControlledBy("example.com/v1", "Rollout", "checkout-canary")},
			wantKind: "Deployment", wantName: "checkout",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(append(tt.objects, replicaSetPod())...)
			if tt.failRead {
				client.PrependReactor("get", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewInternalError(errors.New("etcd timeout"))
				})
			}
			publisher := &recordingPublisher{}
			r := NewOOMReconciler(client, nil, publisher, logr.Discard())

			r.sweep(context.Background())

			published := publisher.published()
			require.Len(t, published, 1, "the kill is published whether or not its owner can be read")
			assert.Equal(t, tt.wantKind, published[0].WorkloadKind)
			assert.Equal(t, tt.wantName, published[0].WorkloadName)
		})
	}
}

// A ReplicaSet's pod is named after a Deployment only when it carries the
// pod template hash its ReplicaSet's name ends in. A ReplicaSet applied on its
// own, by hand or by a GitOps tool, keeps its own name: cutting its last
// "-segment" off names a Deployment that does not exist.
func TestGetWorkloadInfo_NamesAReplicaSetPodAfterADeploymentOnlyWhenItCarriesTheTemplateHash(t *testing.T) {
	tests := []struct {
		name     string
		rsName   string
		labels   map[string]string
		wantKind string
		wantName string
	}{
		{
			name:     "a Deployment's pod",
			rsName:   "api-5d8f7c9b4",
			labels:   map[string]string{"app": "api", podTemplateHashLabel: "5d8f7c9b4"},
			wantKind: "Deployment", wantName: "api",
		},
		{
			name:     "an Argo Rollout's pod keeps the Deployment name the ReplicaSet's owner corrects",
			rsName:   "checkout-6b7c8d9f4",
			labels:   map[string]string{"app": "checkout", rolloutsPodTemplateHashLabel: "6b7c8d9f4"},
			wantKind: "Deployment", wantName: "checkout",
		},
		{
			name:     "a ReplicaSet of its own with a dash in its name",
			rsName:   "queue-offline-ca",
			labels:   map[string]string{"app": "queue-offline-ca"},
			wantKind: "ReplicaSet", wantName: "queue-offline-ca",
		},
		{
			name:     "a ReplicaSet of its own without a dash in its name",
			rsName:   "queue",
			wantKind: "ReplicaSet", wantName: "queue",
		},
		{
			name:     "a template hash its ReplicaSet's name does not end in",
			rsName:   "queue-offline-ca",
			labels:   map[string]string{podTemplateHashLabel: "5d8f7c9b4"},
			wantKind: "ReplicaSet", wantName: "queue-offline-ca",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isController := true
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: tt.rsName + "-x7k2p", Namespace: "ns", Labels: tt.labels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "ReplicaSet", Name: tt.rsName, UID: "rs-uid", Controller: &isController,
				}},
			}}

			name, kind := getWorkloadInfo(pod)

			assert.Equal(t, tt.wantKind, kind)
			assert.Equal(t, tt.wantName, name)
		})
	}
}

func TestPodCollectorDelete_ReportsAKillOnlyTheDeleteCarriesOnce(t *testing.T) {
	withUID := func(p *corev1.Pod) *corev1.Pod {
		p.UID = testPodUID
		return p
	}
	running := func() *corev1.Pod {
		return withUID(cronJobPod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}))
	}
	killed := func() *corev1.Pod {
		p := withUID(cronJobPod(corev1.ContainerState{Terminated: oomTerminated("c1")}))
		p.Status.Phase = corev1.PodFailed
		return p
	}
	// restartedAfterKill restarted after a kill no earlier event showed: a
	// lastState kill, which the delete path never reports.
	restartedAfterKill := func() *corev1.Pod {
		p := running()
		p.Spec.RestartPolicy = corev1.RestartPolicyAlways
		p.Status.ContainerStatuses[0].RestartCount = 1
		p.Status.ContainerStatuses[0].LastTerminationState.Terminated = oomTerminated("c1")
		return p
	}

	tests := []struct {
		name string
		// events drives the collector as its informer would.
		events func(c *PodCollector)
		want   int
	}{
		{
			name: "a kill only the delete carries",
			events: func(c *PodCollector) {
				c.handlePodEvent(running(), EventTypeAdd)
				c.handlePodDelete(killed())
			},
			want: 1,
		},
		{
			name: "a kill only the delete carries, handed over as a tombstone",
			events: func(c *PodCollector) {
				c.handlePodEvent(running(), EventTypeAdd)
				c.handlePodDelete(cache.DeletedFinalStateUnknown{Key: "qa-us/heavy-cron-29959840-ct7cq", Obj: killed()})
			},
			want: 1,
		},
		{
			name: "a kill an update reported before the delete",
			events: func(c *PodCollector) {
				c.handlePodEvent(running(), EventTypeAdd)
				c.handlePodUpdate(running(), killed())
				c.handlePodDelete(killed())
			},
			want: 1,
		},
		{
			name: "a lastState kill only the delete carries",
			events: func(c *PodCollector) {
				c.handlePodEvent(running(), EventTypeAdd)
				c.handlePodDelete(restartedAfterKill())
			},
			want: 0,
		},
		{
			name: "an old kill the pod already carried when first seen",
			events: func(c *PodCollector) {
				old := killed()
				old.Status.ContainerStatuses[0].State.Terminated = oomTerminatedAt(time.Now().Add(-3 * time.Hour))
				c.handlePodEvent(old, EventTypeAdd)
				c.handlePodDelete(old)
			},
			want: 0,
		},
		{
			name: "a pod deleted without a kill",
			events: func(c *PodCollector) {
				c.handlePodEvent(running(), EventTypeAdd)
				c.handlePodDelete(cache.DeletedFinalStateUnknown{Key: "qa-us/heavy-cron-29959840-ct7cq", Obj: running()})
			},
			want: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publisher := &recordingPublisher{}
			c, batchChan := testPodCollector(fake.NewSimpleClientset(cronJobRunJob()), publisher)

			tt.events(c)

			assert.Len(t, oomEventPayloads(batchChan), tt.want, "OOM events sent to the backend")
			if tt.want > 0 {
				require.Eventually(t, func() bool { return len(publisher.published()) == tt.want },
					time.Second, 10*time.Millisecond, "OOM kills published to the operator")
			}
			assert.Empty(t, c.observedKills, "the deleted pod is forgotten")
		})
	}
}

// testPodUID is the UID of the pod a test feeds the collector several times.
const testPodUID = "pod-uid"

// oomTerminatedAt is an OOM kill that finished at the given time.
func oomTerminatedAt(finishedAt time.Time) *corev1.ContainerStateTerminated {
	terminated := oomTerminated("c1")
	terminated.FinishedAt = metav1.NewTime(finishedAt)
	return terminated
}

func TestOOMReconcilerSweep_AfterARestartPublishesOnlyFreshFinalKills(t *testing.T) {
	now := time.Now()
	failedRun := func(terminated *corev1.ContainerStateTerminated) *corev1.Pod {
		p := cronJobPod(corev1.ContainerState{Terminated: terminated})
		p.Status.Phase = corev1.PodFailed
		return p
	}
	restarted := func(terminated *corev1.ContainerStateTerminated) *corev1.Pod {
		p := cronJobPod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		p.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
		p.Status.ContainerStatuses[0].RestartCount = 1
		p.Status.ContainerStatuses[0].LastTerminationState.Terminated = terminated
		return p
	}

	tests := []struct {
		name string
		pod  *corev1.Pod
		want int
	}{
		{name: "a failed run kept by the history limit, killed hours ago", pod: failedRun(oomTerminatedAt(now.Add(-3 * time.Hour)))},
		{name: "a final kill without a finish time", pod: failedRun(oomTerminatedAt(time.Time{}))},
		{name: "a final kill that just finished", pod: failedRun(oomTerminatedAt(now.Add(-time.Minute))), want: 1},
		{name: "a restart kill read from lastState, however old", pod: restarted(oomTerminatedAt(now.Add(-3 * time.Hour))), want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publisher := &recordingPublisher{}
			// A new reconciler, as after a zxporter restart: nothing is marked seen.
			r := NewOOMReconciler(fake.NewSimpleClientset(tt.pod, cronJobRunJob()), nil, publisher, logr.Discard())

			r.sweep(context.Background())

			assert.Len(t, publisher.published(), tt.want)
		})
	}
}

func TestPodCollectorUpdate_ReportsAFinalKillOnlyWhileFresh(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name       string
		finishedAt time.Time
		want       int
	}{
		{name: "finished a minute ago", finishedAt: now.Add(-time.Minute), want: 1},
		{name: "finished an hour ago", finishedAt: now.Add(-time.Hour)},
		{name: "no finish time, seen as it happens", want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publisher := &recordingPublisher{}
			c, batchChan := testPodCollector(fake.NewSimpleClientset(cronJobRunJob()), publisher)
			running := cronJobPod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
			killed := cronJobPod(corev1.ContainerState{Terminated: oomTerminatedAt(tt.finishedAt)})

			c.handlePodUpdate(running, killed)

			assert.Len(t, oomEventPayloads(batchChan), tt.want, "OOM events sent to the backend")
			if tt.want > 0 {
				require.Eventually(t, func() bool { return len(publisher.published()) == tt.want },
					time.Second, 10*time.Millisecond, "OOM kills published to the operator")
			}
		})
	}
}

func TestPodCollectorAdd_SendsAFreshFinalKillFoundAtStartupOnce(t *testing.T) {
	now := time.Now()
	failedRun := func(terminated *corev1.ContainerStateTerminated) func() *corev1.Pod {
		return func() *corev1.Pod {
			p := cronJobPod(corev1.ContainerState{Terminated: terminated})
			p.UID = testPodUID
			p.Status.Phase = corev1.PodFailed
			return p
		}
	}
	failedInit := func() *corev1.Pod {
		p := cronJobPod(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}})
		p.UID = testPodUID
		p.Status.Phase = corev1.PodFailed
		p.Spec.InitContainers = []corev1.Container{memoryLimited("migrate", "32Mi")}
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: "migrate", State: corev1.ContainerState{Terminated: oomTerminatedAt(now.Add(-time.Minute))},
		}}
		return p
	}
	restarted := func() *corev1.Pod {
		p := cronJobPod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		p.UID = testPodUID
		p.Spec.RestartPolicy = corev1.RestartPolicyAlways
		p.Status.ContainerStatuses[0].RestartCount = 1
		p.Status.ContainerStatuses[0].LastTerminationState.Terminated = oomTerminatedAt(now.Add(-time.Minute))
		return p
	}
	fresh := failedRun(oomTerminatedAt(now.Add(-time.Minute)))

	tests := []struct {
		name string
		pod  func() *corev1.Pod
		// then is what the informer delivers after the add, if anything.
		then          func(c *PodCollector, pod func() *corev1.Pod)
		wantDetection []interface{}
	}{
		{name: "a fresh final kill", pod: fresh, wantDetection: []interface{}{"terminal"}},
		{name: "a fresh final init container kill", pod: failedInit, wantDetection: []interface{}{"init"}},
		{name: "a final kill that finished hours ago", pod: failedRun(oomTerminatedAt(now.Add(-3 * time.Hour)))},
		{name: "a final kill without a finish time", pod: failedRun(oomTerminatedAt(time.Time{}))},
		{name: "a fresh restart kill read from lastState", pod: restarted},
		{
			name: "a fresh final kill, then an update of the pod",
			pod:  fresh,
			then: func(c *PodCollector, pod func() *corev1.Pod) {
				updated := pod()
				updated.ResourceVersion = "2"
				c.handlePodUpdate(pod(), updated)
			},
			wantDetection: []interface{}{"terminal"},
		},
		{
			name: "a fresh final kill, then the pod's delete",
			pod:  fresh,
			then: func(c *PodCollector, pod func() *corev1.Pod) {
				c.handlePodDelete(pod())
			},
			wantDetection: []interface{}{"terminal"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, batchChan := testPodCollector(fake.NewSimpleClientset(cronJobRunJob()), nil)

			c.handlePodEvent(tt.pod(), EventTypeAdd)
			if tt.then != nil {
				tt.then(c, tt.pod)
			}

			var detections []interface{}
			for _, payload := range oomEventPayloads(batchChan) {
				detections = append(detections, payload["detection"])
			}
			assert.Equal(t, tt.wantDetection, detections)
		})
	}
}

func TestPodCollector_DatesAFinalKillByWhenItFinishedOnEveryPath(t *testing.T) {
	finished := time.Now().Add(-2 * time.Minute).Truncate(time.Second)
	failedRun := func() *corev1.Pod {
		p := cronJobPod(corev1.ContainerState{Terminated: oomTerminatedAt(finished)})
		p.UID = testPodUID
		p.Status.Phase = corev1.PodFailed
		return p
	}
	running := func() *corev1.Pod {
		p := cronJobPod(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		p.UID = testPodUID
		return p
	}
	restarted := func() *corev1.Pod {
		p := running()
		p.Spec.RestartPolicy = corev1.RestartPolicyAlways
		p.Status.ContainerStatuses[0].RestartCount = 1
		p.Status.ContainerStatuses[0].LastTerminationState.Terminated = oomTerminatedAt(finished)
		return p
	}

	tests := []struct {
		name   string
		events func(c *PodCollector)
		// wantFinished is whether the event is dated by the kill's finish
		// time; otherwise it is dated by when zxporter saw it.
		wantFinished bool
	}{
		{
			name:         "a final kill an update reveals",
			events:       func(c *PodCollector) { c.handlePodUpdate(running(), failedRun()) },
			wantFinished: true,
		},
		{
			name:         "a final kill found at startup",
			events:       func(c *PodCollector) { c.handlePodEvent(failedRun(), EventTypeAdd) },
			wantFinished: true,
		},
		{
			name: "a final kill only the delete carries",
			events: func(c *PodCollector) {
				c.handlePodEvent(running(), EventTypeAdd)
				c.handlePodDelete(failedRun())
			},
			wantFinished: true,
		},
		{
			name:   "a restart kill",
			events: func(c *PodCollector) { c.handlePodUpdate(running(), restarted()) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, batchChan := testPodCollector(fake.NewSimpleClientset(cronJobRunJob()), nil)
			before := time.Now()

			tt.events(c)

			payloads := oomEventPayloads(batchChan)
			require.Len(t, payloads, 1)
			at, err := time.Parse(time.RFC3339Nano, payloads[0]["timestamp"].(string))
			require.NoError(t, err)
			if tt.wantFinished {
				assert.True(t, finished.Equal(at), "dated %s, want the finish time %s", at, finished)
			} else {
				assert.False(t, at.Before(before), "dated %s, want the time it was seen", at)
			}
		})
	}
}

// A pod's health events are recorded under the workload its live metrics are
// (cronJobOfJobPod): a CronJob run's pod under its CronJob, so the CronJob's
// health shows the kills of its runs. A plain Job, and every other owner, keep
// the name getWorkloadInfo gives them. The pod keeps its own name.
func TestPodCollector_RecordsHealthEventsUnderTheWorkloadItsMetricsUse(t *testing.T) {
	isController := true
	cronRun := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "heavy-cron-29974140", Namespace: "ns", UID: "job-cron",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "batch/v1", Kind: "CronJob", Name: "heavy-cron", UID: "cj-uid", Controller: &isController,
		}},
	}}
	plain := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "migrate-7", Namespace: "ns", UID: "job-plain"}}
	client := fake.NewSimpleClientset(cronRun, plain)
	factory := newJobOwnerInformerFactory(client, nil)
	jobs := factory.Batch().V1().Jobs()
	stop := make(chan struct{})
	defer close(stop)
	informer := jobs.Informer()
	factory.Start(stop)
	require.True(t, cache.WaitForCacheSync(stop, informer.HasSynced))

	tests := []struct {
		name     string
		owner    metav1.OwnerReference
		labels   map[string]string
		wantKind string
		wantName string
	}{
		{
			name:     "a CronJob run's pod is recorded under its CronJob",
			owner:    metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: "heavy-cron-29974140", UID: "job-cron"},
			wantKind: "CronJob", wantName: "heavy-cron",
		},
		{
			name:     "a plain Job's pod stays under its Job",
			owner:    metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: "migrate-7", UID: "job-plain"},
			wantKind: "Job", wantName: "migrate-7",
		},
		{
			name:     "a Deployment's pod stays under its Deployment",
			owner:    metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "api-5d8f7c9b4", UID: "rs-uid"},
			labels:   map[string]string{podTemplateHashLabel: "5d8f7c9b4"},
			wantKind: "Deployment", wantName: "api",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			owner := tt.owner
			owner.Controller = &isController
			pod := func(cs corev1.ContainerStatus) *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "run-pod-x7k2p", Namespace: "ns", UID: "pod-uid",
						Labels:          tt.labels,
						OwnerReferences: []metav1.OwnerReference{owner},
					},
					Spec: corev1.PodSpec{
						RestartPolicy: corev1.RestartPolicyOnFailure,
						Containers:    []corev1.Container{memoryLimited("app", "72Mi")},
					},
					Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{cs}},
				}
			}
			running := pod(corev1.ContainerStatus{Name: "app", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}})
			// Restarted after an OOM kill and now backing off: one OOM event
			// and one crash-loop event.
			crashLooping := pod(corev1.ContainerStatus{
				Name: "app", RestartCount: 1,
				State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{Terminated: oomTerminated("c1")},
			})
			// Running and ready when first seen: one startup lifecycle event.
			started := metav1.NewTime(time.Now().Add(-time.Minute))
			ready := pod(corev1.ContainerStatus{
				Name: "app", Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}},
			})
			readyStart := metav1.NewTime(started.Add(-time.Minute))
			ready.Status.StartTime = &readyStart
			ready.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.ContainersReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(started.Add(time.Second)),
			}}

			c, batchChan := testPodCollector(client, nil)
			c.jobLister = jobs.Lister()
			c.handlePodUpdate(running, crashLooping)
			c.snapshotStartupLifecycles(ready)
			close(batchChan)

			got := map[ResourceType][]map[string]interface{}{}
			for r := range batchChan {
				switch r.ResourceType {
				case ContainerOOMEvent, ContainerCrashLoopEvent, ContainerStartupLifecycle:
					got[r.ResourceType] = append(got[r.ResourceType], r.Object.(map[string]interface{}))
				}
			}
			for _, rt := range []ResourceType{ContainerOOMEvent, ContainerCrashLoopEvent, ContainerStartupLifecycle} {
				require.Len(t, got[rt], 1, rt.String())
				event := got[rt][0]
				assert.Equal(t, tt.wantKind, event["workload_kind"], rt.String())
				assert.Equal(t, tt.wantName, event["workload_name"], rt.String())
				assert.Equal(t, "run-pod-x7k2p", event["pod_name"], rt.String())
			}
		})
	}
}

// A startup lifecycle whose entry was created before the Job cache held the
// pod's Job is emitted under the CronJob once the cache does.
func TestTrackStartupLifecycle_NamesTheCronJobOnceTheJobIsCached(t *testing.T) {
	isController := true
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	c, batchChan := testPodCollector(fake.NewSimpleClientset(), nil)
	c.jobLister = batchlisters.NewJobLister(indexer)

	scheduledAt := time.Now().Add(-5 * time.Second)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: "pod-uid", Name: "heavy-cron-29974140-x7k2p", Namespace: "ns",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: "heavy-cron-29974140", UID: "job-cron", Controller: &isController,
			}},
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(scheduledAt)}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
			}},
		},
	}
	c.trackStartupLifecycle(nil, pod)

	require.NoError(t, indexer.Add(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "heavy-cron-29974140", Namespace: "ns", UID: "job-cron",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "batch/v1", Kind: "CronJob", Name: "heavy-cron", Controller: &isController,
		}},
	}}))
	pod.Status.ContainerStatuses[0].Ready = true
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{
		Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(scheduledAt.Add(2 * time.Second))},
	}
	c.trackStartupLifecycle(nil, pod)
	close(batchChan)

	var lifecycles []map[string]interface{}
	for r := range batchChan {
		if r.ResourceType == ContainerStartupLifecycle {
			lifecycles = append(lifecycles, r.Object.(map[string]interface{}))
		}
	}
	require.Len(t, lifecycles, 1)
	assert.Equal(t, "CronJob", lifecycles[0]["workload_kind"])
	assert.Equal(t, "heavy-cron", lifecycles[0]["workload_name"])
}

// Pod collection does not wait on a Job cache that cannot sync: Start returns
// after jobCacheSyncTimeout, and a CronJob run's events keep its Job's name.
func TestPodCollectorStart_CollectsPodsWhenTheJobCacheCannotSync(t *testing.T) {
	prev := jobCacheSyncTimeout
	jobCacheSyncTimeout = 100 * time.Millisecond
	t.Cleanup(func() { jobCacheSyncTimeout = prev })

	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("jobs are forbidden")
	})
	c := NewPodCollector(client, nil, nil, 10, time.Second, logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Start blocked on the Job cache")
	}
	t.Cleanup(func() { _ = c.Stop() })

	name, kind := c.workloadInfo(cronJobPod(corev1.ContainerState{}))
	assert.Equal(t, "Job", kind)
	assert.Equal(t, "heavy-cron-29959840", name)
}
