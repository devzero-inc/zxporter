package nodemon

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestUpdateContainerMap(t *testing.T) {
	idx := &PodContainerIndex{
		containerMap: make(map[string]containerInfo),
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-app-abc",
			Namespace: "default",
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:        "app",
					ContainerID: "containerd://abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
				},
				{
					Name:        "sidecar",
					ContainerID: "containerd://1111111111111111111111111111111111111111111111111111111111111111",
				},
			},
		},
	}

	idx.updateContainerMap(pod)

	assert.Equal(t, containerInfo{Pod: "my-app-abc", Namespace: "default", Container: "app"},
		idx.containerMap["abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"])
	assert.Equal(t, containerInfo{Pod: "my-app-abc", Namespace: "default", Container: "sidecar"},
		idx.containerMap["1111111111111111111111111111111111111111111111111111111111111111"])
	assert.Len(t, idx.containerMap, 2)
}

func TestRemoveFromContainerMap(t *testing.T) {
	idx := &PodContainerIndex{
		containerMap: map[string]containerInfo{
			"abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789": {Pod: "my-app", Namespace: "default", Container: "app"},
			"1111111111111111111111111111111111111111111111111111111111111111": {Pod: "my-app", Namespace: "default", Container: "sidecar"},
			"2222222222222222222222222222222222222222222222222222222222222222": {Pod: "other-pod", Namespace: "kube-system", Container: "dns"},
		},
	}

	pod := &corev1.Pod{
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{ContainerID: "containerd://abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"},
				{ContainerID: "containerd://1111111111111111111111111111111111111111111111111111111111111111"},
			},
		},
	}

	idx.removeFromContainerMap(pod)

	assert.Len(t, idx.containerMap, 1)
	assert.Contains(t, idx.containerMap, "2222222222222222222222222222222222222222222222222222222222222222")
}

func TestUpdateContainerMap_SkipsEmptyID(t *testing.T) {
	idx := &PodContainerIndex{
		containerMap: make(map[string]containerInfo),
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-pod", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", ContainerID: ""},
			},
		},
	}

	idx.updateContainerMap(pod)
	assert.Empty(t, idx.containerMap)
}

func TestCheckProcRootVisibility_FewPIDs(t *testing.T) {
	// Simulate a procRoot with only a few PID dirs (no hostPID).
	tmpDir := t.TempDir()
	for i := 1; i <= 5; i++ {
		require.NoError(t, os.Mkdir(filepath.Join(tmpDir, fmt.Sprintf("%d", i)), 0o755))
	}

	idx := &PodContainerIndex{
		procRoot:     tmpDir,
		log:          testr.New(t).WithName("pod-container-index"),
		containerMap: make(map[string]containerInfo),
	}

	// Should not panic; will log a warning about low PID count.
	idx.checkProcRootVisibility()
}

func TestCheckProcRootVisibility_ManyPIDs(t *testing.T) {
	// Simulate a procRoot with many PID dirs (hostPID enabled).
	tmpDir := t.TempDir()
	for i := 1; i <= 50; i++ {
		require.NoError(t, os.Mkdir(filepath.Join(tmpDir, fmt.Sprintf("%d", i)), 0o755))
	}
	// Add some non-PID entries like real /proc has.
	require.NoError(t, os.Mkdir(filepath.Join(tmpDir, "self"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "meminfo"), []byte("fake"), 0o644))

	idx := &PodContainerIndex{
		procRoot:     tmpDir,
		log:          testr.New(t).WithName("pod-container-index"),
		containerMap: make(map[string]containerInfo),
	}

	// Should log confirmation of host PID visibility.
	idx.checkProcRootVisibility()
}

func TestCheckProcRootVisibility_InvalidProcRoot(t *testing.T) {
	idx := &PodContainerIndex{
		procRoot:     "/nonexistent/proc",
		log:          testr.New(t).WithName("pod-container-index"),
		containerMap: make(map[string]containerInfo),
	}

	// Should not panic; will log an error about unreadable procRoot.
	idx.checkProcRootVisibility()
}

func TestUpdateContainerMap_OverwritesOnUpdate(t *testing.T) {
	cid := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	idx := &PodContainerIndex{
		containerMap: map[string]containerInfo{
			cid: {Pod: "old-pod", Namespace: "default", Container: "app"},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "new-pod", Namespace: "staging"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "web", ContainerID: "containerd://" + cid},
			},
		},
	}

	idx.updateContainerMap(pod)
	assert.Equal(t, containerInfo{Pod: "new-pod", Namespace: "staging", Container: "web"}, idx.containerMap[cid])
}

func TestPodContainerIndex_Lookup(t *testing.T) {
	cid := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	idx := &PodContainerIndex{
		containerMap: map[string]containerInfo{
			cid: {Pod: "my-app", Namespace: "default", Container: "app"},
		},
	}

	info, ok := idx.Lookup(cid)
	assert.True(t, ok)
	assert.Equal(t, containerInfo{Pod: "my-app", Namespace: "default", Container: "app"}, info)

	_, ok = idx.Lookup("missing")
	assert.False(t, ok)
}

// webPod is the legitimately offloaded pod (UID local-1); evilPod (UID local-2)
// annotates itself to try to take over other UIDs.
func webPod(remoteUID string) *corev1.Pod { return annotatedPod("web-1", "local-1", remoteUID) }

func evilPod(remoteUID string) *corev1.Pod { return annotatedPod("evil", "local-2", remoteUID) }

func annotatedPod(name, uid, remoteUID string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", UID: types.UID(uid)},
	}
	if remoteUID != "" {
		pod.Annotations = map[string]string{remotePodUIDAnnotation: remoteUID}
	}
	return pod
}

type podEvent func(idx *PodContainerIndex)

func add(pod *corev1.Pod) podEvent {
	return func(idx *PodContainerIndex) { idx.updateContainerMap(pod) }
}

func del(pod *corev1.Pod) podEvent {
	return func(idx *PodContainerIndex) { idx.removeFromContainerMap(pod) }
}

func TestPodContainerIndex_LookupPod(t *testing.T) {
	web := podInfo{Pod: "web-1", Namespace: "shop"}
	evil := podInfo{Pod: "evil", Namespace: "shop"}

	tests := []struct {
		name   string
		events []podEvent         // informer events, applied in order
		found  map[string]podInfo // UID -> expected pod
		absent []string
	}{
		{
			name:   "pod without annotation resolves by its own UID only",
			events: []podEvent{add(webPod(""))},
			found:  map[string]podInfo{"local-1": web},
			absent: []string{"remote-1", ""},
		},
		{
			name:   "offloaded pod resolves by its own UID and its remote UID",
			events: []podEvent{add(webPod("remote-1"))},
			found:  map[string]podInfo{"local-1": web, "remote-1": web},
		},
		{
			name:   "annotation set after the pod was first seen adds the alias",
			events: []podEvent{add(webPod("")), add(webPod("remote-1"))},
			found:  map[string]podInfo{"local-1": web, "remote-1": web},
		},
		{
			name:   "remote copy recreated replaces the old alias",
			events: []podEvent{add(webPod("remote-1")), add(webPod("remote-2"))},
			found:  map[string]podInfo{"local-1": web, "remote-2": web},
			absent: []string{"remote-1"},
		},
		{
			name:   "annotation removed drops the alias",
			events: []podEvent{add(webPod("remote-1")), add(webPod(""))},
			found:  map[string]podInfo{"local-1": web},
			absent: []string{"remote-1"},
		},
		{
			name:   "delete removes the pod and its alias",
			events: []podEvent{add(webPod("remote-1")), del(webPod("remote-1"))},
			absent: []string{"local-1", "remote-1"},
		},
		{
			name:   "delete of a tombstone without the annotation still removes the alias",
			events: []podEvent{add(webPod("remote-1")), del(webPod(""))},
			absent: []string{"local-1", "remote-1"},
		},
		// Spoofing: a pod annotating itself with a UID it does not own.
		{
			name:   "alias naming another pod's own UID is ignored",
			events: []podEvent{add(webPod("")), add(evilPod("local-1"))},
			found:  map[string]podInfo{"local-1": web, "local-2": evil},
		},
		{
			name:   "spoofer dropping the annotation leaves the victim's UID intact",
			events: []podEvent{add(webPod("")), add(evilPod("local-1")), add(evilPod(""))},
			found:  map[string]podInfo{"local-1": web, "local-2": evil},
		},
		{
			name:   "spoofer deleted leaves the victim's UID intact",
			events: []podEvent{add(webPod("")), add(evilPod("local-1")), del(evilPod("local-1"))},
			found:  map[string]podInfo{"local-1": web},
			absent: []string{"local-2"},
		},
		{
			name:   "alias claimed before the real pod is seen is revoked when it arrives",
			events: []podEvent{add(evilPod("local-1")), add(webPod(""))},
			found:  map[string]podInfo{"local-1": web, "local-2": evil},
		},
		{
			name:   "revoked alias does not come back when the real pod is deleted",
			events: []podEvent{add(evilPod("local-1")), add(webPod("")), del(webPod(""))},
			found:  map[string]podInfo{"local-2": evil},
			absent: []string{"local-1"},
		},
		{
			name:   "alias already owned by another pod is ignored",
			events: []podEvent{add(webPod("remote-1")), add(evilPod("remote-1"))},
			found:  map[string]podInfo{"local-1": web, "remote-1": web, "local-2": evil},
		},
		{
			name:   "rejected claimant dropping the annotation leaves the owner's alias",
			events: []podEvent{add(webPod("remote-1")), add(evilPod("remote-1")), add(evilPod(""))},
			found:  map[string]podInfo{"local-1": web, "remote-1": web, "local-2": evil},
		},
		{
			name:   "rejected claimant deleted leaves the owner's alias",
			events: []podEvent{add(webPod("remote-1")), add(evilPod("remote-1")), del(evilPod("remote-1"))},
			found:  map[string]podInfo{"local-1": web, "remote-1": web},
			absent: []string{"local-2"},
		},
		{
			name:   "squatter claiming the alias first keeps it while it lives",
			events: []podEvent{add(evilPod("remote-1")), add(webPod("remote-1"))},
			found:  map[string]podInfo{"local-1": web, "remote-1": evil, "local-2": evil},
		},
		{
			name: "squatter deleted hands the alias to the waiting pod",
			events: []podEvent{
				add(evilPod("remote-1")), add(webPod("remote-1")), del(evilPod("remote-1")),
			},
			found:  map[string]podInfo{"local-1": web, "remote-1": web},
			absent: []string{"local-2"},
		},
		{
			name: "squatter dropping the annotation hands the alias to the waiting pod",
			events: []podEvent{
				add(evilPod("remote-1")), add(webPod("remote-1")), add(evilPod("")),
			},
			found: map[string]podInfo{"local-1": web, "remote-1": web, "local-2": evil},
		},
		{
			name: "freed alias is not handed to a pod that no longer asks for it",
			events: []podEvent{
				add(evilPod("remote-1")), add(webPod("remote-1")), add(webPod("")), del(evilPod("remote-1")),
			},
			found:  map[string]podInfo{"local-1": web},
			absent: []string{"remote-1", "local-2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			idx := NewPodContainerIndex("node-a", nil, false, testr.New(t))
			for _, ev := range tt.events {
				ev(idx)
			}
			for uid, want := range tt.found {
				got, ok := idx.LookupPod(uid)
				assert.True(t, ok, "uid %q", uid)
				assert.Equal(t, want, got, "uid %q", uid)
			}
			for _, uid := range tt.absent {
				_, ok := idx.LookupPod(uid)
				assert.False(t, ok, "uid %q", uid)
			}
			// Alias bookkeeping stays consistent: the two alias maps are inverses,
			// every owner is a live pod, and no alias shadows a canonical UID.
			assert.Len(t, idx.aliasOwner, len(idx.remoteUIDs))
			for owner, alias := range idx.remoteUIDs {
				assert.Equal(t, owner, idx.aliasOwner[alias])
				assert.Contains(t, idx.podMap, owner)
				assert.NotContains(t, idx.podMap, alias)
				assert.Equal(t, alias, idx.wantedAlias[owner])
			}
			for uid := range idx.wantedAlias {
				assert.Contains(t, idx.podMap, uid)
			}
		})
	}
}

func TestPodContainerIndex_LookupPod_NilIndex(t *testing.T) {
	var idx *PodContainerIndex
	_, ok := idx.LookupPod("local-1")
	assert.False(t, ok)
}
