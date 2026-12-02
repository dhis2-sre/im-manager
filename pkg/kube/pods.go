package kube

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/dhis2-sre/im-manager/internal/errdef"
	"github.com/dhis2-sre/im-manager/pkg/model"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"
)

func (c *Client) Logs(ctx context.Context, instance *model.DeploymentInstance, typeSelector, container string, tailLines *int64) (io.ReadCloser, error) {
	pod, err := c.GetPod(ctx, instance.ID, typeSelector)
	if err != nil {
		return nil, err
	}

	return c.podLogs(ctx, pod, container, tailLines)
}

// PodLogs streams the log of the named container of the named pod, starting at its last tailLines
// lines, or at the beginning of the log when tailLines is nil.
func (c *Client) PodLogs(ctx context.Context, namespace, podName, container string, tailLines *int64) (io.ReadCloser, error) {
	pod, err := c.Clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("error getting pod %q: %v", podName, err)
	}

	return c.podLogs(ctx, *pod, container, tailLines)
}

func (c *Client) podLogs(ctx context.Context, pod v1.Pod, container string, tailLines *int64) (io.ReadCloser, error) {
	container, err := containerName(pod, container)
	if err != nil {
		return nil, err
	}

	podLogOptions := v1.PodLogOptions{
		Follow:    true,
		TailLines: tailLines,
		Container: container,
	}

	stream, err := c.Clientset.
		CoreV1().
		Pods(pod.Namespace).
		GetLogs(pod.Name, &podLogOptions).
		Stream(ctx)
	if err != nil {
		if strings.Contains(err.Error(), "ContainerCreating") || strings.Contains(err.Error(), "waiting to start") {
			return nil, errdef.NewConflict("instance is still starting up, logs not available yet")
		}
		return nil, err
	}
	return stream, nil
}

// containerName picks the container to read the log of. A pod usually runs one, so a caller which
// names none gets that one; naming a container matters for the pods carrying a sidecar.
func containerName(pod v1.Pod, container string) (string, error) {
	if len(pod.Spec.Containers) == 0 {
		return "", errdef.NewNotFound("pod %q has no containers", pod.Name)
	}

	if container == "" {
		return pod.Spec.Containers[0].Name, nil
	}

	if !slices.ContainsFunc(pod.Spec.Containers, func(c v1.Container) bool { return c.Name == container }) {
		return "", errdef.NewNotFound("container %q not found in pod %q", container, pod.Name)
	}

	return container, nil
}

func (c *Client) Exec(ctx context.Context, namespace, podName, container string, command []string, stdout, stderr io.Writer) error {
	req := c.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec")

	req.VersionedParams(&v1.PodExecOptions{
		Container: container,
		Command:   command,
		Stdin:     false,
		Stdout:    true,
		Stderr:    true,
		TTY:       false,
	}, scheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(c.RestConfig, "POST", req.URL())
	if err != nil {
		return err
	}

	return executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: stdout,
		Stderr: stderr,
	})
}

// ephemeralContainerStartTimeout covers pulling the container's image onto a node that never ran it.
const ephemeralContainerStartTimeout = 3 * time.Minute

// ephemeralContainerStartFailures are the waiting reasons an ephemeral container does not get out of.
var ephemeralContainerStartFailures = []string{"ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError"}

// StartEphemeralContainer adds container to a running pod and returns once it runs. Kubernetes
// never removes an ephemeral container: one that exited stays listed in the pod as terminated until
// the pod is replaced, and its name cannot be used again.
func (c *Client) StartEphemeralContainer(ctx context.Context, namespace, podName string, container v1.EphemeralContainer) error {
	pods := c.Clientset.CoreV1().Pods(namespace)

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pod, err := pods.Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		pod.Spec.EphemeralContainers = append(pod.Spec.EphemeralContainers, container)
		_, err = pods.UpdateEphemeralContainers(ctx, podName, pod, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("error adding container %q to pod %q: %v", container.Name, podName, err)
	}

	err = wait.PollUntilContextTimeout(ctx, time.Second, ephemeralContainerStartTimeout, true, func(ctx context.Context) (bool, error) {
		pod, err := pods.Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return ephemeralContainerRunning(*pod, container.Name)
	})
	if err != nil {
		return fmt.Errorf("container %q of pod %q did not start: %v", container.Name, podName, err)
	}
	return nil
}

// ephemeralContainerRunning tells whether the named ephemeral container runs, and fails for one
// that never will: it exited already or is stuck on its image or configuration.
func ephemeralContainerRunning(pod v1.Pod, name string) (bool, error) {
	for _, status := range pod.Status.EphemeralContainerStatuses {
		if status.Name != name {
			continue
		}
		switch state := status.State; {
		case state.Running != nil:
			return true, nil
		case state.Terminated != nil:
			return false, fmt.Errorf("it exited with code %d: %s", state.Terminated.ExitCode, state.Terminated.Reason)
		case state.Waiting != nil && slices.Contains(ephemeralContainerStartFailures, state.Waiting.Reason):
			return false, fmt.Errorf("%s: %s", state.Waiting.Reason, state.Waiting.Message)
		}
	}
	return false, nil
}

// Lingering wraps a command so its exec stays open three seconds after the command ends and then
// exits with the command's status. An exec that ends while output is still on its way to the
// client can lose the last megabytes of it. The command is passed as arguments, never as script.
func Lingering(command ...string) []string {
	return append([]string{"sh", "-c", `"$@"; status=$?; sleep 3; exit $status`, "sh"}, command...)
}

func (c *Client) GetPod(ctx context.Context, instanceID uint, typeSelector string) (v1.Pod, error) {
	selector, err := labelSelector(instanceID, typeSelector)
	if err != nil {
		return v1.Pod{}, err
	}
	return c.podBySelector(ctx, selector)
}

func (c *Client) GetPodByLabels(ctx context.Context, labels map[string]string) (v1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: labels})
	if err != nil {
		return v1.Pod{}, fmt.Errorf("error creating label selector: %v", err)
	}
	return c.podBySelector(ctx, selector.String())
}

// ListPods returns the non-evicted pods matching the selector in the given namespace, served
// from the informer cache when it is synced and live from the API server otherwise.
func (c *Client) ListPods(ctx context.Context, namespace, selector string) ([]v1.Pod, error) {
	if c.pods.ready() {
		pods, err := c.pods.list(namespace, selector)
		if err == nil {
			return dropEvicted(pods), nil
		}
		c.pods.logger.WarnContext(ctx, "Pod cache list failed, listing from the API server instead", "selector", selector, "error", err)
	} else {
		c.pods.logNotReady(ctx)
	}

	pods, err := c.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("error listing pods for selector %q: %v", selector, err)
	}

	return dropEvicted(pods.Items), nil
}

// 'Evicted' pods are safe to filter out, as for each pod there will be another pod created in a
// different state in place of it.
func dropEvicted(pods []v1.Pod) []v1.Pod {
	return slices.DeleteFunc(pods, func(pod v1.Pod) bool {
		return pod.Status.Phase == v1.PodFailed && pod.Status.Reason == "Evicted"
	})
}

func (c *Client) podBySelector(ctx context.Context, selector string) (v1.Pod, error) {
	pods, err := c.ListPods(ctx, "", selector)
	if err != nil {
		return v1.Pod{}, fmt.Errorf("error getting pod for selector %q: %v", selector, err)
	}

	if len(pods) == 0 {
		return v1.Pod{}, errdef.NewNotFound("failed to find pod using the selector: %q", selector)
	}

	if len(pods) > 1 {
		return v1.Pod{}, errdef.NewConflict("multiple pods found using the selector: %q", selector)
	}

	return pods[0], nil
}

// labelSelector returns a selector with requirements for im-id=instanceId and either the im-default
// or im-type=typeSelector.
func labelSelector(instanceID uint, typeSelector string) (string, error) {
	labels := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			"im-id": fmt.Sprint(instanceID),
		},
	}
	if typeSelector == "" {
		labels.MatchLabels["im-default"] = "true"
	} else {
		labels.MatchLabels["im-type"] = typeSelector
	}

	sl, err := metav1.LabelSelectorAsSelector(labels)
	if err != nil {
		return "", fmt.Errorf("error creating label selector: %v", err)
	}

	return sl.String(), nil
}
