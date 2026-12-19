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
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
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

func oomTerminated(containerID string) *corev1.ContainerStateTerminated {
	return &corev1.ContainerStateTerminated{
		Reason:      ReasonOOMKilled,
		ExitCode:    137,
		ContainerID: containerID,
		FinishedAt:  metav1.NewTime(time.Date(2026, 12, 18, 10, 40, 24, 0, time.UTC)),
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
