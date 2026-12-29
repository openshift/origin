package util

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/openshift/origin/test/extended/util/image"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

const (
	disruptionPodNamespace        = "kube-system"
	networkDisruptionStarted      = "network disruption started"
	networkDisruptionStartTimeout = 2 * time.Minute
	networkDisruptionFenceTimeout = 10 * time.Minute
	networkDisruptionReadTimeout  = 5 * time.Second
)

// networkMode represents the networking mode for disruption pods
type networkMode int

const (
	// hostNetworkMode enables host networking for the disruption pod
	hostNetworkMode networkMode = iota
	// podNetworkMode disables host networking for the disruption pod
	podNetworkMode
)

// GetClusterNodesByRole returns the cluster nodes by role
func GetClusterNodesByRole(oc *CLI, role string) ([]string, error) {
	nodes, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("node", "-l", "node-role.kubernetes.io/"+role, "-o", "jsonpath='{.items[*].metadata.name}'").Output()
	return strings.Split(strings.Trim(nodes, "'"), " "), err
}

// GetFirstCoreOsWorkerNode returns the first CoreOS worker node
func GetFirstCoreOsWorkerNode(oc *CLI) (string, error) {
	return getFirstNodeByOsID(oc, "worker", "rhcos")
}

// getFirstNodeByOsID returns the cluster node by role and os id
func getFirstNodeByOsID(oc *CLI, role string, osID string) (string, error) {
	nodes, err := GetClusterNodesByRole(oc, role)
	for _, node := range nodes {
		stdout, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("node/"+node, "-o", "jsonpath=\"{.metadata.labels.node\\.openshift\\.io/os_id}\"").Output()
		if strings.Trim(stdout, "\"") == osID {
			return node, err
		}
	}
	return "", err
}

// DebugNodeRetryWithOptionsAndChroot launches debug container using chroot with options
// and waitPoll to avoid "error: unable to create the debug pod" and do retry
func DebugNodeRetryWithOptionsAndChroot(oc *CLI, nodeName string, debugNodeNamespace string, cmd ...string) (string, error) {
	var (
		cargs  []string
		stdOut string
		err    error
	)
	cargs = []string{"node/" + nodeName, "-n" + debugNodeNamespace, "--", "chroot", "/host"}
	cargs = append(cargs, cmd...)
	wait.Poll(3*time.Second, 30*time.Second, func() (bool, error) {
		stdOut, _, err = oc.AsAdmin().WithoutNamespace().Run("debug").Args(cargs...).Outputs()
		if err != nil {
			return false, nil
		}
		return true, nil
	})
	return stdOut, err
}

func GetClusterNodesBySelector(oc *CLI, selector string) ([]corev1.Node, error) {
	nodes, err := oc.AsAdmin().KubeClient().CoreV1().Nodes().List(
		context.TODO(),
		metav1.ListOptions{
			LabelSelector: selector,
		})
	if err != nil {
		return nil, err
	}
	return nodes.Items, nil
}

func GetAllClusterNodes(oc *CLI) ([]corev1.Node, error) {
	return GetClusterNodesBySelector(oc, "")
}

func DebugSelectedNodesRetryWithOptionsAndChroot(oc *CLI, selector string, debugNodeNamespace string, cmd ...string) (map[string]string, error) {
	nodes, err := GetClusterNodesBySelector(oc, selector)
	if err != nil {
		return nil, err
	}
	stdOut := make(map[string]string, len(nodes))
	for _, node := range nodes {
		stdOut[node.Name], err = DebugNodeRetryWithOptionsAndChroot(oc, node.Name, debugNodeNamespace, cmd...)
		if err != nil {
			return stdOut, err
		}
	}
	return stdOut, nil
}

func DebugAllNodesRetryWithOptionsAndChroot(oc *CLI, debugNodeNamespace string, cmd ...string) (map[string]string, error) {
	return DebugSelectedNodesRetryWithOptionsAndChroot(oc, "", debugNodeNamespace, cmd...)
}

// TriggerNodeRebootGraceful initiates a graceful node reboot which allows the system to terminate processes cleanly before rebooting.
func TriggerNodeRebootGraceful(kubeClient kubernetes.Interface, nodeName string) error {
	command := "echo 'reboot in 1 minute'; exec chroot /host shutdown -r 1"
	return createNodeDisruptionPod(kubeClient, nodeName, 0, podNetworkMode, command)
}

// TriggerNodeRebootUngraceful initiates an ungraceful node reboot which does not allow the system to terminate processes cleanly before rebooting.
func TriggerNodeRebootUngraceful(kubeClient kubernetes.Interface, nodeName string) error {
	command := "echo 'reboot in 1 minute'; exec chroot /host sudo systemd-run sh -c 'sleep 60 && reboot --force --force'"
	return createNodeDisruptionPod(kubeClient, nodeName, 0, podNetworkMode, command)
}

// TriggerKernelPanic triggers an immediate kernel panic on a node via sysrq trigger.
func TriggerKernelPanic(kubeClient kubernetes.Interface, nodeName string) error {
	command := "exec chroot /host sh -c 'echo c > /proc/sysrq-trigger'"
	return createNodeDisruptionPod(kubeClient, nodeName, 0, podNetworkMode, command)
}

// TriggerNetworkDisruption blocks network traffic between the target and peer nodes for a given duration.
func TriggerNetworkDisruption(kubeClient kubernetes.Interface, target, peer *corev1.Node, disruptionDuration time.Duration) (string, error) {
	command, _, err := triggerNetworkDisruption(context.Background(), kubeClient, target, peer, disruptionDuration, false)
	return command, err
}

// TriggerNetworkDisruptionAndWait confirms the disruption by its log marker or, if
// fencing cuts off the kubelet logs, by a successful fence after the container started.
func TriggerNetworkDisruptionAndWait(ctx context.Context, kubeClient kubernetes.Interface, target, peer *corev1.Node, disruptionDuration time.Duration, confirmFence func(context.Context, time.Time) (bool, error)) (string, error) {
	startCtx, cancelStart := context.WithTimeout(ctx, networkDisruptionStartTimeout)
	defer cancelStart()
	command, pod, err := triggerNetworkDisruption(startCtx, kubeClient, target, peer, disruptionDuration, true)
	if err != nil {
		return command, err
	}

	// Allow time for the API to recover and the surviving side to publish the
	// fence. Keep the shorter deadline if only the log marker can confirm it.
	if confirmFence == nil {
		ctx = startCtx
	}
	ctx, cancel := context.WithTimeout(ctx, networkDisruptionFenceTimeout)
	defer cancel()
	pods := kubeClient.CoreV1().Pods(disruptionPodNamespace)
	var startedAt time.Time
	var logErr, fenceErr error
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		// A request to a fenced kubelet can hang even while the API itself is
		// serving requests. Give each observation a short deadline of its own.
		if confirmFence != nil && startedAt.IsZero() {
			startedAt = observedDisruptionStart(ctx, kubeClient, pod)
		}
		readCtx, cancel := context.WithTimeout(ctx, networkDisruptionReadTimeout)
		var logs []byte
		logs, logErr = pods.GetLogs(pod.Name, &corev1.PodLogOptions{Container: "disruption"}).DoRaw(readCtx)
		cancel()
		if logErr == nil {
			for line := range strings.SplitSeq(string(logs), "\n") {
				if line == networkDisruptionStarted {
					return true, nil
				}
			}
		}
		if startedAt.IsZero() {
			return false, nil
		}

		readCtx, cancel = context.WithTimeout(ctx, networkDisruptionReadTimeout)
		defer cancel()
		var confirmed bool
		confirmed, fenceErr = confirmFence(readCtx, startedAt)
		return confirmed && fenceErr == nil, nil
	})
	if err != nil {
		return command, fmt.Errorf("disruption pod %s/%s did not confirm network disruption: %w (last log error: %v; last fencing check error: %v)",
			disruptionPodNamespace, pod.Name, err, logErr, fenceErr)
	}
	return command, nil
}

// observedDisruptionStart uses a matching kubelet Event when the original pod
// has already disappeared or its last status was lost during fencing.
func observedDisruptionStart(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod) time.Time {
	readCtx, cancel := context.WithTimeout(ctx, networkDisruptionReadTimeout)
	current, err := client.CoreV1().Pods(pod.Namespace).Get(readCtx, pod.Name, metav1.GetOptions{})
	cancel()
	if err == nil && current.UID == pod.UID {
		for _, status := range current.Status.ContainerStatuses {
			if status.Name != "disruption" {
				continue
			}
			if status.State.Running != nil && !status.State.Running.StartedAt.IsZero() {
				return status.State.Running.StartedAt.Time
			}
			if status.State.Terminated != nil && !status.State.Terminated.StartedAt.IsZero() {
				return status.State.Terminated.StartedAt.Time
			}
		}
	}
	if pod.UID == "" {
		return time.Time{}
	}

	readCtx, cancel = context.WithTimeout(ctx, networkDisruptionReadTimeout)
	defer cancel()
	events, err := client.CoreV1().Events(pod.Namespace).List(readCtx, metav1.ListOptions{
		FieldSelector: fields.Set{"involvedObject.uid": string(pod.UID), "reason": "Started"}.AsSelector().String(),
	})
	if err != nil {
		return time.Time{}
	}
	for _, event := range events.Items {
		if event.InvolvedObject.UID != pod.UID || event.InvolvedObject.FieldPath != "spec.containers{disruption}" || event.Reason != "Started" ||
			(event.Source.Component != "kubelet" && event.ReportingController != "kubelet") {
			continue
		}
		if !event.EventTime.IsZero() {
			return event.EventTime.Time
		}
		if !event.FirstTimestamp.IsZero() {
			return event.FirstTimestamp.Time
		}
	}
	return time.Time{}
}

func triggerNetworkDisruption(ctx context.Context, kubeClient kubernetes.Interface, target, peer *corev1.Node, disruptionDuration time.Duration, confirmStart bool) (string, *corev1.Pod, error) {
	preambleCmd := fmt.Sprintf("echo 'temporarily disabling network connection between %s and %s for %v'; exec chroot /host sh -c ", target.Name, peer.Name, disruptionDuration)

	peerIP := getNodeInternalAddress(peer)

	// Use iptables for IPv4 addresses, ip6tables for IPv6.
	ip := net.ParseIP(peerIP)
	if ip == nil {
		return "", nil, fmt.Errorf("invalid peer IP: %s", peerIP)
	}
	ipTablesBin := "iptables"
	if ip.To4() == nil {
		ipTablesBin = "ip6tables"
	}

	blockTrafficCmd := fmt.Sprintf("sudo %s -I INPUT -j DROP -s %s && sudo %s -I OUTPUT -j DROP -d %s", ipTablesBin, peerIP, ipTablesBin, peerIP)
	if confirmStart {
		// A running container does not mean both rules were applied.
		blockTrafficCmd += " && echo " + networkDisruptionStarted
	}
	cleanupCmd := fmt.Sprintf("sudo %s -D INPUT -j DROP -s %s; sudo %s -D OUTPUT -j DROP -d %s", ipTablesBin, peerIP, ipTablesBin, peerIP)
	sleepCmd := fmt.Sprintf("sleep %d", int(disruptionDuration.Seconds()))
	disruptionCmd := fmt.Sprintf("%s 'trap \"%s\" EXIT; %s ; %s'", preambleCmd, cleanupCmd, blockTrafficCmd, sleepCmd)

	pod, err := createNodeDisruptionPodWithContext(ctx, kubeClient, target.Name, 0, hostNetworkMode, disruptionCmd)
	return disruptionCmd, pod, err
}

func getNodeInternalAddress(node *corev1.Node) string {
	for _, addr := range node.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP {
			return addr.Address
		}
	}
	// fallback
	return node.Status.Addresses[0].Address
}

func createNodeDisruptionPod(kubeClient kubernetes.Interface, nodeName string, attempt int, networkMode networkMode, command string) error {
	_, err := createNodeDisruptionPodWithContext(context.Background(), kubeClient, nodeName, attempt, networkMode, command)
	return err
}

func createNodeDisruptionPodWithContext(ctx context.Context, kubeClient kubernetes.Interface, nodeName string, attempt int, networkMode networkMode, command string) (*corev1.Pod, error) {
	isTrue := true
	zero := int64(0)
	name := fmt.Sprintf("disrupt-%s-%d", nodeName, attempt)
	pod, err := kubeClient.CoreV1().Pods(disruptionPodNamespace).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				"test.openshift.io/disrupt-target": nodeName,
			},
		},
		Spec: corev1.PodSpec{
			HostNetwork:   networkMode == hostNetworkMode,
			HostPID:       true,
			RestartPolicy: corev1.RestartPolicyNever,
			NodeName:      nodeName,
			Volumes: []corev1.Volume{
				{
					Name: "host",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/",
						},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Name: "disruption",
					SecurityContext: &corev1.SecurityContext{
						RunAsUser:  &zero,
						Privileged: &isTrue,
					},
					Image: image.ShellImage(),
					Command: []string{
						"/bin/bash",
						"-c",
						command,
					},
					TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					VolumeMounts: []corev1.VolumeMount{
						{
							MountPath: "/host",
							Name:      "host",
						},
					},
				},
			},
		},
	}, metav1.CreateOptions{})
	if errors.IsAlreadyExists(err) {
		return createNodeDisruptionPodWithContext(ctx, kubeClient, nodeName, attempt+1, hostNetworkMode, command)
	}
	return pod, err
}
