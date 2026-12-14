package hostconnectionintegrity

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/klog/v2"
	"k8s.io/kubectl/pkg/scheme"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
	monitorserialization "github.com/openshift/origin/pkg/monitor/serialization"
	"github.com/openshift/origin/pkg/monitortests/network/hostconnectionintegrity/poller"
)

const (
	// ovsNodeSelector selects the ovnkube-node DaemonSet pods that have ovs-appctl and the OVS control socket.
	ovsNodeSelector  = "app=ovnkube-node"
	ovsContainerName = "ovnkube-controller"
)

// ovsCapture holds the OVS conntrack and flow dumps collected from one node at the moment a Stalled
// episode is detected.
type ovsCapture struct {
	Timestamp  time.Time
	SourceNode string
	TargetNode string
	Node       string
	Conntrack  string
	Flows      string
	Err        string
}

// ovsCollector streams poller pod logs in real-time and, on the first probe of a Stalled episode,
// immediately execs ovs-appctl on both the source and target node's OVS pod.
type ovsCollector struct {
	kubeClient kubernetes.Interface
	restConfig *rest.Config

	mu       sync.Mutex
	captures []ovsCapture
}

func newOVSCollector(kubeClient kubernetes.Interface, restConfig *rest.Config) *ovsCollector {
	return &ovsCollector{
		kubeClient: kubeClient,
		restConfig: restConfig,
	}
}

// watchPollerLogs starts a goroutine per poller pod that streams its JSON interval output and triggers
// OVS dumps when a Stalled episode begins. Must be called after the poller pods are Ready.
func (c *ovsCollector) watchPollerLogs(ctx context.Context, namespace string) {
	pods, err := c.kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: pollerLabelKey + "=poller",
	})
	if err != nil {
		klog.Warningf("ovs-collector: failed to list poller pods: %v", err)
		return
	}
	for _, pod := range pods.Items {
		go c.streamPodLogs(ctx, namespace, pod.Name)
	}
}

func (c *ovsCollector) streamPodLogs(ctx context.Context, namespace, podName string) {
	req := c.kubeClient.CoreV1().Pods(namespace).GetLogs(podName, &corev1.PodLogOptions{
		Follow: true,
	})
	stream, err := req.Stream(ctx)
	if err != nil {
		klog.Warningf("ovs-collector: failed to stream logs from %s/%s: %v", namespace, podName, err)
		return
	}
	defer stream.Close()

	scanner := bufio.NewScanner(stream)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		c.handleLine(ctx, scanner.Text())
	}
}

func (c *ovsCollector) handleLine(ctx context.Context, line string) {
	interval, err := monitorserialization.IntervalFromJSON([]byte(line))
	if err != nil || interval == nil {
		return
	}
	if interval.Source != poller.IntervalSource {
		return
	}
	// ReasonStallDetected is a point interval emitted at the moment a stall begins, before the
	// episode closes, so we can collect OVS state while the black-hole is still active.
	if interval.Message.Reason != monitorapi.IntervalReason(poller.ReasonStallDetected) {
		return
	}

	sourceNode := string(interval.Locator.Keys[monitorapi.LocatorNodeKey])
	targetNode := string(interval.Locator.Keys[poller.LocatorTargetKey])
	if sourceNode == "" || targetNode == "" {
		return
	}

	klog.Infof("ovs-collector: stall detected source=%s target=%s, collecting OVS state", sourceNode, targetNode)
	go c.collect(ctx, sourceNode, targetNode)
}

func (c *ovsCollector) collect(ctx context.Context, sourceNode, targetNode string) {
	ts := time.Now()
	results := make([]ovsCapture, 2)
	var wg sync.WaitGroup

	for i, node := range []string{sourceNode, targetNode} {
		wg.Add(1)
		go func(idx int, nodeName string) {
			defer wg.Done()
			cap := ovsCapture{
				Timestamp:  ts,
				SourceNode: sourceNode,
				TargetNode: targetNode,
				Node:       nodeName,
			}
			conntrack, flows, err := c.execOVSCommands(ctx, nodeName)
			if err != nil {
				cap.Err = err.Error()
				klog.Warningf("ovs-collector: failed to collect from node/%s: %v", nodeName, err)
			} else {
				cap.Conntrack = conntrack
				cap.Flows = flows
			}
			results[idx] = cap
		}(i, node)
	}
	wg.Wait()

	c.mu.Lock()
	c.captures = append(c.captures, results...)
	c.mu.Unlock()
}

func (c *ovsCollector) execOVSCommands(ctx context.Context, nodeName string) (conntrack, flows string, err error) {
	pod, err := c.findOVSPod(ctx, nodeName)
	if err != nil {
		return "", "", fmt.Errorf("finding OVS pod on node/%s: %w", nodeName, err)
	}

	conntrack, err = c.execInPod(ctx, pod.Namespace, pod.Name, ovsContainerName,
		[]string{"ovs-appctl", "dpctl/dump-conntrack", "zone=64000"})
	if err != nil {
		return "", "", fmt.Errorf("dump-conntrack on node/%s: %w", nodeName, err)
	}

	flows, err = c.execInPod(ctx, pod.Namespace, pod.Name, ovsContainerName,
		[]string{"ovs-appctl", "dpctl/dump-flows"})
	if err != nil {
		return "", "", fmt.Errorf("dump-flows on node/%s: %w", nodeName, err)
	}

	return conntrack, flows, nil
}

func (c *ovsCollector) findOVSPod(ctx context.Context, nodeName string) (*corev1.Pod, error) {
	pods, err := c.kubeClient.CoreV1().Pods(ovnKubernetesNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: ovsNodeSelector,
	})
	if err != nil {
		return nil, err
	}
	for i := range pods.Items {
		if pods.Items[i].Spec.NodeName == nodeName {
			return &pods.Items[i], nil
		}
	}
	return nil, fmt.Errorf("no pod matching %q found on node/%s", ovsNodeSelector, nodeName)
}

func (c *ovsCollector) execInPod(ctx context.Context, ns, podName, container string, command []string) (string, error) {
	u := c.kubeClient.CoreV1().RESTClient().Post().
		Resource("pods").Namespace(ns).Name(podName).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   command,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec).URL()

	executor, err := remotecommand.NewSPDYExecutor(c.restConfig, "POST", u)
	if err != nil {
		return "", fmt.Errorf("creating executor: %w", err)
	}
	var stdout, stderr bytes.Buffer
	if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		return "", fmt.Errorf("%w: stderr=%s", err, stderr.String())
	}
	return stdout.String(), nil
}

// writeTo writes all buffered OVS captures to the given storage directory.
func (c *ovsCollector) writeTo(storageDir string) error {
	c.mu.Lock()
	captures := append([]ovsCapture{}, c.captures...)
	c.mu.Unlock()

	for _, cap := range captures {
		prefix := fmt.Sprintf("ovs-state-%s-src%s-tgt%s-%d",
			cap.Node, cap.SourceNode, cap.TargetNode, cap.Timestamp.Unix())

		header := fmt.Sprintf("# node=%s source=%s target=%s timestamp=%s\n",
			cap.Node, cap.SourceNode, cap.TargetNode, cap.Timestamp.Format(time.RFC3339))

		if cap.Err != "" {
			errPath := filepath.Join(storageDir, prefix+"-error.txt")
			if err := os.WriteFile(errPath, []byte(header+"# error: "+cap.Err+"\n"), 0644); err != nil {
				return err
			}
			continue
		}

		ctPath := filepath.Join(storageDir, prefix+"-conntrack.txt")
		if err := os.WriteFile(ctPath, []byte(header+"# ovs-appctl dpctl/dump-conntrack zone=64000\n"+cap.Conntrack), 0644); err != nil {
			return err
		}

		flowsPath := filepath.Join(storageDir, prefix+"-flows.txt")
		if err := os.WriteFile(flowsPath, []byte(header+"# ovs-appctl dpctl/dump-flows\n"+cap.Flows), 0644); err != nil {
			return err
		}
	}
	return nil
}
