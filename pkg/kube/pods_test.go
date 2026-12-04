package kube

import (
	"context"
	"io"
	"testing"

	"github.com/dhis2-sre/im-manager/internal/errdef"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestPodLogs(t *testing.T) {
	pod := componentTestPod("mydb-0", "db")
	pod.Spec.Containers = []v1.Container{{Name: "postgres"}, {Name: "sidecar"}}
	client := &Client{Clientset: fake.NewSimpleClientset(pod)}

	stream, err := client.PodLogs(context.Background(), "ns", "mydb-0", "", nil)
	require.NoError(t, err)
	defer stream.Close()

	logs, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.NotEmpty(t, logs)
}

func TestPodLogsPodNotFound(t *testing.T) {
	client := &Client{Clientset: fake.NewSimpleClientset()}

	_, err := client.PodLogs(context.Background(), "ns", "mydb-0", "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mydb-0")
}

func TestPodLogsOfNamedContainer(t *testing.T) {
	pod := componentTestPod("mydb-0", "db")
	pod.Spec.Containers = []v1.Container{{Name: "postgres"}, {Name: "sidecar"}}
	client := &Client{Clientset: fake.NewSimpleClientset(pod)}

	stream, err := client.PodLogs(context.Background(), "ns", "mydb-0", "sidecar", nil)
	require.NoError(t, err)
	require.NoError(t, stream.Close())

	_, err = client.PodLogs(context.Background(), "ns", "mydb-0", "no-such-container", nil)
	require.Error(t, err)
	assert.True(t, errdef.IsNotFound(err), "expected a not found error, got %v", err)
}

func TestPodLogsWithoutContainers(t *testing.T) {
	pod := componentTestPod("mydb-0", "db")
	pod.Spec.Containers = nil
	client := &Client{Clientset: fake.NewSimpleClientset(pod)}

	_, err := client.PodLogs(context.Background(), "ns", "mydb-0", "", nil)
	require.Error(t, err)
	assert.True(t, errdef.IsNotFound(err), "expected a not found error, got %v", err)
}

func TestContainerName(t *testing.T) {
	pod := componentTestPod("mydb-0", "db")
	pod.Spec.Containers = []v1.Container{{Name: "postgres"}, {Name: "sidecar"}}

	container, err := containerName(*pod, "")
	require.NoError(t, err)
	assert.Equal(t, "postgres", container, "a caller naming no container gets the first one")

	container, err = containerName(*pod, "sidecar")
	require.NoError(t, err)
	assert.Equal(t, "sidecar", container)

	_, err = containerName(*pod, "postgres-exporter")
	require.Error(t, err)
	assert.True(t, errdef.IsNotFound(err), "expected a not found error, got %v", err)
}

// kubeletStarts stands in for the kubelet: it gives every ephemeral container added to a pod the
// state from stateOf.
func kubeletStarts(client *fake.Clientset, stateOf func(v1.EphemeralContainer) v1.ContainerState) {
	client.PrependReactor("update", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		update := action.(k8stesting.UpdateAction)
		if update.GetSubresource() != "ephemeralcontainers" {
			return false, nil, nil
		}
		pod := update.GetObject().(*v1.Pod)
		pod.Status.EphemeralContainerStatuses = nil
		for _, container := range pod.Spec.EphemeralContainers {
			pod.Status.EphemeralContainerStatuses = append(pod.Status.EphemeralContainerStatuses, v1.ContainerStatus{Name: container.Name, State: stateOf(container)})
		}
		return false, nil, nil
	})
}

func TestStartEphemeralContainer(t *testing.T) {
	pod := componentTestPod("dhis2-0", "dhis2")
	pod.Spec.EphemeralContainers = []v1.EphemeralContainer{{EphemeralContainerCommon: v1.EphemeralContainerCommon{Name: "earlier"}}}
	clientset := fake.NewSimpleClientset(pod)
	kubeletStarts(clientset, func(v1.EphemeralContainer) v1.ContainerState {
		return v1.ContainerState{Running: &v1.ContainerStateRunning{}}
	})
	client := &Client{Clientset: clientset}

	helper := v1.EphemeralContainer{EphemeralContainerCommon: v1.EphemeralContainerCommon{Name: "helper", Image: "debian"}}
	require.NoError(t, client.StartEphemeralContainer(context.Background(), "ns", "dhis2-0", helper))

	got, err := clientset.CoreV1().Pods("ns").Get(context.Background(), "dhis2-0", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, got.Spec.EphemeralContainers, 2, "the earlier container has to stay, Kubernetes rejects removing one")
	assert.Equal(t, "earlier", got.Spec.EphemeralContainers[0].Name)
	assert.Equal(t, "helper", got.Spec.EphemeralContainers[1].Name)
}

func TestStartEphemeralContainerFailsForOneThatWillNotRun(t *testing.T) {
	states := map[string]v1.ContainerState{
		"exited":   {Terminated: &v1.ContainerStateTerminated{ExitCode: 127, Reason: "Error"}},
		"no image": {Waiting: &v1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"}},
	}
	for name, state := range states {
		t.Run(name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(componentTestPod("dhis2-0", "dhis2"))
			kubeletStarts(clientset, func(v1.EphemeralContainer) v1.ContainerState { return state })
			client := &Client{Clientset: clientset}

			err := client.StartEphemeralContainer(context.Background(), "ns", "dhis2-0", v1.EphemeralContainer{EphemeralContainerCommon: v1.EphemeralContainerCommon{Name: "helper"}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "did not start")
		})
	}
}

func TestStartEphemeralContainerPodNotFound(t *testing.T) {
	client := &Client{Clientset: fake.NewSimpleClientset()}

	err := client.StartEphemeralContainer(context.Background(), "ns", "dhis2-0", v1.EphemeralContainer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dhis2-0")
}
