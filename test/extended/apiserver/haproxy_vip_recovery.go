package apiserver

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	ote "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"

	configv1 "github.com/openshift/api/config/v1"
	disruptiontransport "github.com/openshift/origin/pkg/disruption/backend/transport"
	"github.com/openshift/origin/pkg/monitor/monitorapi"
	exutil "github.com/openshift/origin/test/extended/util"
	"github.com/openshift/origin/test/extended/util/image"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	e2e "k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	admissionapi "k8s.io/pod-security-admission/api"
	"k8s.io/utils/ptr"
)

const (
	apiVIPPollInterval     = time.Second
	apiVIPPinnedTimeout    = 900 * time.Millisecond
	apiVIPHandshakeTimeout = 5 * time.Second
	apiVIPRecoveryLimit    = 15 * time.Second
	apiVIPObserveFor       = 55 * time.Second
	apiVIPFaultPodLabel    = "api-vip-backend-fault"
)

// Match the node addresses so the VIP listener can still receive traffic if
// HAProxy and the selected backend are on the same master.
const apiVIPFaultScript = `
set -eu

rule() {
    local action=$1 chain=$2 direction=$3 address=$4
    local bin=iptables port=--dport
    [[ "$address" != *:* ]] || bin=ip6tables
    [[ "$chain" != OUTPUT ]] || port=--sport
    chroot /host "$bin" -w 5 "$action" "$chain" "$direction" "$address" -p tcp "$port" 6443 \
        -m comment --comment "$POD_UID" -j DROP
}

cleanup_rule() {
    local result=0
    rule "$@" || result=$?
    # xtables reports a lock timeout as a resource error (exit status 4).
    if [[ "$result" -eq 4 ]]; then
        sleep 1
        rule "$@"
    else
        return "$result"
    fi
}

remove_rule() {
    local result=0
    cleanup_rule -C "$@" || result=$?
    case "$result" in
        0) cleanup_rule -D "$@" ;;
        1) return 0 ;;
        *) return "$result" ;;
    esac
}

cleanup() {
    local status=$? address
    trap '' TERM INT
    rm -f /tmp/vip-fault-active || status=1
    for address in "$@"; do
        remove_rule INPUT -d "$address" || status=1
        remove_rule OUTPUT -s "$address" || status=1
    done
    exit "$status"
}

trap 'exit 0' TERM INT
until [[ -f /tmp/vip-fault-start ]]; do
    [[ ! -f /tmp/vip-fault-stop ]] || exit 0
    sleep 0.2
done
trap 'cleanup "$@"' EXIT
# Let the start command close its API stream before the network changes.
sleep 1
[[ ! -f /tmp/vip-fault-stop ]] || exit 0
for address in "$@"; do
    rule -I INPUT -d "$address"
    rule -I OUTPUT -s "$address"
done
date -u +%Y-%m-%dT%H:%M:%S.%NZ > /tmp/vip-fault-active
# Bound the fault even if the test runner or its API connection disappears.
for ((second=0; second<75; second++)); do
    [[ ! -f /tmp/vip-fault-stop ]] || break
    sleep 1
done
`

var _ = g.Describe(`[sig-network][Jira:"Networking / On-Prem Load Balancer"][Feature:HAProxyAPIVIP] On-prem HAProxy API VIP`, func() {
	oc := exutil.NewCLIWithoutNamespace("api-vip-recovery")

	g.It("should recover reused HTTP/2 connections after abrupt master network failure [apigroup:config.openshift.io][Suite:openshift/network/on-prem-disruptive][Disruptive][Serial]", ote.Informing(), func(ctx g.SpecContext) {
		infra, err := oc.AdminConfigClient().ConfigV1().Infrastructures().Get(ctx, "cluster", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "read Infrastructure/cluster to identify the on-prem API VIP")
		vips := managedAPIVIPs(infra.Status.PlatformStatus)
		if len(vips) == 0 || infra.Status.ControlPlaneTopology == configv1.ExternalTopologyMode {
			g.Skip("requires an OpenShift-managed on-prem API VIP and a local control plane")
		}
		kubeClient := oc.AdminKubeClient()
		nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/master"})
		o.Expect(err).NotTo(o.HaveOccurred(), "list control-plane nodes for the fault pods")
		if len(nodes.Items) < 2 {
			g.Skip("requires at least two masters for API VIP failover")
		}
		masters := make(map[string]corev1.Node, len(nodes.Items))
		for _, node := range nodes.Items {
			masters[node.Name] = node
		}
		leases, err := kubeClient.CoordinationV1().Leases("kube-system").List(ctx, metav1.ListOptions{
			LabelSelector: "apiserver.kubernetes.io/identity=kube-apiserver",
		})
		o.Expect(err).NotTo(o.HaveOccurred(), "list kube-apiserver identity leases to map API responses to masters")
		mastersByIdentity := make(map[string]corev1.Node, len(leases.Items))
		for name, node := range masters {
			mastersByIdentity[name] = node
		}
		for _, lease := range leases.Items {
			if node, ok := masters[lease.Labels["kubernetes.io/hostname"]]; ok {
				mastersByIdentity[lease.Name] = node
			}
		}

		apiURL, err := url.Parse(infra.Status.APIServerURL)
		o.Expect(err).NotTo(o.HaveOccurred(), "parse the API endpoint from Infrastructure/cluster")
		o.Expect(apiURL.Scheme).To(o.Equal("https"), "the API endpoint must use TLS to negotiate HTTP/2")
		o.Expect(apiURL.Host).NotTo(o.BeEmpty(), "the API endpoint is missing a host")
		apiURL.Path = "/api/v1/namespaces/default"
		defaultNamespace, err := kubeClient.CoreV1().Namespaces().Get(ctx, "default", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "read the default namespace resource version for the API probe")
		apiURL.RawQuery = url.Values{"resourceVersion": {defaultNamespace.ResourceVersion}}.Encode()
		// A CONNECT proxy may resolve the advertised API hostname remotely
		// and appear as the socket peer.
		config := rest.CopyConfig(oc.AdminConfig())
		config.Host = infra.Status.APIServerURL
		oc.KubeFramework().NamespacePodSecurityLevel = admissionapi.LevelPrivileged
		namespace := oc.SetupProject()

		g.By("Preparing the fault pods on all masters before warming the connection")
		faultPods := prepareAPIVIPFaultPods(ctx, kubeClient, namespace, nodes.Items, vips)

		reusedClient := newAPIVIPClient(config, monitorapi.ReusedConnectionType)
		freshClient := newAPIVIPClient(config, monitorapi.NewConnectionType)
		control, err := probeAPIVIP(ctx, freshClient, apiURL.String(), apiVIPHandshakeTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(), "new-connection baseline must pass before injecting the fault")
		o.Expect(control.reused).To(o.BeFalse(), "the baseline control request must use a new connection")

		g.By("Warming an HTTP/2 connection and identifying its serving master")
		warm, err := probeAPIVIP(ctx, reusedClient, apiURL.String(), apiVIPHandshakeTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(), "establish the first HTTP/2 connection through the API endpoint")
		pinned, err := probeAPIVIP(ctx, reusedClient, apiURL.String(), apiVIPPinnedTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(), "confirm the warm HTTP/2 connection remains usable")
		o.Expect(pinned.reused && pinned.conn == warm.conn && pinned.identity == warm.identity).To(o.BeTrue(),
			"expected the second request to reuse the connection serving API identity %q", warm.identity)
		target := mastersByIdentity[pinned.identity].Name
		faultPod := faultPods[target]
		o.Expect(faultPod).NotTo(o.BeEmpty(), "no fault pod for the master serving API identity %q", pinned.identity)
		g.DeferCleanup(stopAPIVIPFaultPod, oc, kubeClient, namespace, faultPod, g.NodeTimeout(2*time.Minute))

		g.By(fmt.Sprintf("Blackholing master %s and measuring reused and new connection recovery", target))
		triggeredAt := time.Now()
		_, err = execAPIVIPFaultPod(ctx, oc, namespace, faultPod, "touch", "/tmp/vip-fault-start")
		o.Expect(err).NotTo(o.HaveOccurred(), "signal only the fault pod on the pinned master %s", target)
		reusedAt, freshAt, err := checkAPIVIPRecovery(ctx, reusedClient, freshClient, apiURL.String(), pinned, mastersByIdentity)
		o.Expect(err).NotTo(o.HaveOccurred(), "observe both clients recover after isolating master %s", target)

		injectedAt, err := execAPIVIPFaultPod(ctx, oc, namespace, faultPod, "cat", "/tmp/vip-fault-active")
		o.Expect(err).NotTo(o.HaveOccurred(), "read the injection time while the DROP rules are still active on master %s", target)
		e2e.Logf("Master %s recorded DROP rule injection at %s", target, strings.TrimSpace(injectedAt))
		// Measure on the runner's clock. Allow for signaling the pod and
		// the one-second delay before the script installs the rules.
		limitFromTrigger := apiVIPRecoveryLimit + 2*time.Second
		reusedElapsed, freshElapsed := reusedAt.Sub(triggeredAt), freshAt.Sub(triggeredAt)
		e2e.Logf("API VIP recovery after signaling master %s: reused connections %s, new connections %s", target, reusedElapsed, freshElapsed)
		for _, measurement := range []struct {
			connection string
			elapsed    time.Duration
		}{{"reused", reusedElapsed}, {"new", freshElapsed}} {
			o.Expect(measurement.elapsed).To(o.BeNumerically("<", limitFromTrigger), "%s connection recovered in %s after signaling the fault on master %s, expected less than %s", measurement.connection, measurement.elapsed, target, limitFromTrigger)
		}
	})
})

// managedAPIVIPs returns the VIPs on the platforms that render the on-prem
// HAProxy configuration. User-managed load balancers have their own behavior.
func managedAPIVIPs(platform *configv1.PlatformStatus) []string {
	if platform == nil {
		return nil
	}
	var vips []string
	var legacyVIP string
	switch platform.Type {
	case configv1.BareMetalPlatformType:
		if p := platform.BareMetal; p != nil && (p.LoadBalancer == nil || p.LoadBalancer.Type != configv1.LoadBalancerTypeUserManaged) {
			vips, legacyVIP = p.APIServerInternalIPs, p.APIServerInternalIP
		}
	case configv1.VSpherePlatformType:
		if p := platform.VSphere; p != nil && (p.LoadBalancer == nil || p.LoadBalancer.Type != configv1.LoadBalancerTypeUserManaged) {
			vips, legacyVIP = p.APIServerInternalIPs, p.APIServerInternalIP
		}
	case configv1.OpenStackPlatformType:
		if p := platform.OpenStack; p != nil && (p.LoadBalancer == nil || p.LoadBalancer.Type != configv1.LoadBalancerTypeUserManaged) {
			vips, legacyVIP = p.APIServerInternalIPs, p.APIServerInternalIP
		}
	case configv1.NutanixPlatformType:
		if p := platform.Nutanix; p != nil && (p.LoadBalancer == nil || p.LoadBalancer.Type != configv1.LoadBalancerTypeUserManaged) {
			vips, legacyVIP = p.APIServerInternalIPs, p.APIServerInternalIP
		}
	}
	if len(vips) == 0 && legacyVIP != "" {
		vips = []string{legacyVIP}
	}
	normalized := make([]string, 0, len(vips))
	for _, vip := range vips {
		if ip := net.ParseIP(vip); ip != nil {
			normalized = append(normalized, ip.String())
		}
	}
	return normalized
}

func newAPIVIPClient(config *rest.Config, connectionType monitorapi.BackendConnectionType) *http.Client {
	rt, err := disruptiontransport.FromRestConfig(config, connectionType == monitorapi.ReusedConnectionType, 3*time.Minute, false)
	o.Expect(err).NotTo(o.HaveOccurred(), "build the HTTP/2 transport for %s connections", connectionType)
	g.DeferCleanup(utilnet.CloseIdleConnectionsFor, rt)
	return &http.Client{Transport: rt}
}

type apiVIPProbe struct {
	conn     net.Conn
	reused   bool
	identity string
}

func probeAPIVIP(ctx context.Context, client *http.Client, url string, timeout time.Duration) (apiVIPProbe, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var mu sync.Mutex
	var trace httptrace.GotConnInfo
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		mu.Lock()
		trace = info
		mu.Unlock()
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return apiVIPProbe{}, err
	}
	req.Header.Set("X-Openshift-If-Disruption", "true")
	resp, err := client.Do(req)
	mu.Lock()
	probe := apiVIPProbe{conn: trace.Conn, reused: trace.Reused}
	mu.Unlock()
	if err != nil {
		return probe, err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return probe, err
	}
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 || probe.conn == nil {
		return probe, fmt.Errorf("expected HTTP/2 200 with a traced connection, got %s %s", resp.Proto, resp.Status)
	}
	for _, field := range strings.Fields(resp.Header.Get("X-OpenShift-Disruption")) {
		if identity, found := strings.CutPrefix(field, "host="); found && identity != "" {
			probe.identity = identity
			return probe, nil
		}
	}
	return probe, fmt.Errorf("API response is missing its serving identity in X-OpenShift-Disruption")
}

func checkAPIVIPRecovery(ctx context.Context, reusedClient, freshClient *http.Client, url string, pinned apiVIPProbe, masters map[string]corev1.Node) (time.Time, time.Time, error) {
	target := masters[pinned.identity].Name
	var observedPinnedFailure bool
	var reusedAt, freshAt time.Time
	err := wait.PollUntilContextTimeout(ctx, apiVIPPollInterval, apiVIPObserveFor, true, func(ctx context.Context) (bool, error) {
		// Probe the fresh-connection control concurrently so a timeout on
		// the established connection does not delay the control. Wait for
		// the first pinned failure so the control observes the fault.
		type result struct {
			probe apiVIPProbe
			err   error
			end   time.Time
		}
		var control chan result
		if observedPinnedFailure && freshAt.IsZero() {
			control = make(chan result, 1)
			go func() {
				probe, err := probeAPIVIP(ctx, freshClient, url, apiVIPHandshakeTimeout)
				control <- result{probe: probe, err: err, end: time.Now()}
			}()
		}
		if reusedAt.IsZero() {
			timeout := apiVIPPinnedTimeout
			if observedPinnedFailure {
				// A recovery request may need to connect to a healthy backend.
				timeout = apiVIPHandshakeTimeout
			}
			probe, err := probeAPIVIP(ctx, reusedClient, url, timeout)
			switch {
			case err != nil:
				if !observedPinnedFailure {
					if probe.conn != pinned.conn || !probe.reused {
						return false, fmt.Errorf("first failed poll did not use the pinned connection: %w", err)
					}
					observedPinnedFailure = true
					e2e.Logf("First failed poll on the HTTP/2 connection to %s: %v", target, err)
				}
			case probe.conn != pinned.conn:
				if !observedPinnedFailure {
					return false, fmt.Errorf("the client replaced the pinned connection before observing a failed poll")
				}
				if peer := masters[probe.identity].Name; peer != "" && peer != target {
					reusedAt = time.Now()
					e2e.Logf("Reused client recovered via master %s at %s", peer, reusedAt.UTC().Format(time.RFC3339Nano))
				}
			}
		}
		if control != nil {
			sample := <-control
			if peer := masters[sample.probe.identity].Name; sample.err == nil && !sample.probe.reused && peer != "" && peer != target {
				freshAt = sample.end
				e2e.Logf("New connection succeeded via master %s at %s", peer, freshAt.UTC().Format(time.RFC3339Nano))
			}
		}
		return !reusedAt.IsZero() && !freshAt.IsZero(), nil
	})
	if err != nil {
		return reusedAt, freshAt, fmt.Errorf("API VIP recovery after disrupting %s (pinned failure observed: %t, reused recovered: %t, new connection succeeded: %t): %w",
			target, observedPinnedFailure, !reusedAt.IsZero(), !freshAt.IsZero(), err)
	}
	return reusedAt, freshAt, nil
}

func prepareAPIVIPFaultPods(ctx context.Context, client kubernetes.Interface, namespace string, nodes []corev1.Node, vips []string) map[string]string {
	pods := client.CoreV1().Pods(namespace)
	faultPods := make(map[string]string, len(nodes))
	for _, node := range nodes {
		var addresses []string
		for _, addr := range node.Status.Addresses {
			if ip := net.ParseIP(addr.Address); addr.Type == corev1.NodeInternalIP && ip != nil {
				o.Expect(vips).NotTo(o.ContainElement(ip.String()), "master %s and the API VIP share address %s", node.Name, ip)
				addresses = append(addresses, ip.String())
			}
		}
		o.Expect(addresses).NotTo(o.BeEmpty(), "master %s has no internal addresses to blackhole", node.Name)

		// The test project's teardown deletes all of these pods. Only the
		// signaled pod needs a separate cleanup to confirm rule removal.
		pod, err := pods.Create(ctx, newAPIVIPFaultPod(namespace, node.Name, addresses), metav1.CreateOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "create the fault pod on master %s", node.Name)
		faultPods[node.Name] = pod.Name
	}
	_, err := e2epod.WaitForPods(ctx, client, namespace, metav1.ListOptions{LabelSelector: apiVIPFaultPodLabel + "=true"},
		e2epod.Range{MinFound: len(nodes), AllMatching: true}, 2*time.Minute, "be running", func(pod *corev1.Pod) bool {
			return pod.Status.Phase == corev1.PodRunning
		})
	o.Expect(err).NotTo(o.HaveOccurred(), "wait for all %d fault pods to be running before warming the API connection", len(nodes))
	return faultPods
}

func newAPIVIPFaultPod(namespace, node string, addresses []string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: apiVIPFaultPodLabel + "-",
			Namespace:    namespace,
			Labels:       map[string]string{apiVIPFaultPodLabel: "true"},
		},
		Spec: corev1.PodSpec{
			NodeName: node,
			// Apply firewall rules in the master's network namespace.
			HostNetwork:                  true,
			RestartPolicy:                corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:        ptr.To[int64](240),
			AutomountServiceAccountToken: ptr.To(false),
			Tolerations:                  []corev1.Toleration{{Key: "node-role.kubernetes.io/master", Operator: corev1.TolerationOpExists}},
			Volumes: []corev1.Volume{
				{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}},
				// Legacy iptables needs a writable bind mount for the shared
				// lock. ReadOnly on /host applies to the root bind mount.
				{Name: "xtables-lock", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: "/run/xtables.lock", Type: ptr.To(corev1.HostPathFileOrCreate),
				}}},
			},
			Containers: []corev1.Container{{
				Name: "fault", Image: image.ShellImage(),
				Command: []string{"/bin/bash", "-c", apiVIPFaultScript, "--"},
				Args:    addresses,
				Env: []corev1.EnvVar{{Name: "POD_UID", ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"},
				}}},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "host", MountPath: "/host", ReadOnly: true},
					{Name: "xtables-lock", MountPath: "/host/run/xtables.lock"},
				},
				// Privileged grants access to the host netfilter table. Root
				// is needed to chroot into the host and run its iptables binary.
				SecurityContext:          &corev1.SecurityContext{Privileged: ptr.To(true), RunAsUser: ptr.To[int64](0)},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			}},
		},
	}
}

func stopAPIVIPFaultPod(ctx context.Context, oc *exutil.CLI, client kubernetes.Interface, namespace, pod string) error {
	if _, err := execAPIVIPFaultPod(ctx, oc, namespace, pod, "touch", "/tmp/vip-fault-stop"); err != nil {
		e2e.Logf("Waiting for fault pod %s to clean up automatically: %v", pod, err)
	}
	// The script exits successfully once its rules have been removed.
	if err := e2epod.WaitForPodSuccessInNamespaceTimeout(ctx, client, pod, namespace, 100*time.Second); err != nil {
		return fmt.Errorf("confirm that fault pod %s removed its rules: %w", pod, err)
	}
	return nil
}

func execAPIVIPFaultPod(ctx context.Context, oc *exutil.CLI, namespace, pod string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	stdout, stderr, err := oc.AsAdmin().WithoutNamespace().Run("exec").WithContext(ctx).
		Args(append([]string{"-n", namespace, pod, "--"}, args...)...).Outputs()
	if err != nil {
		return "", fmt.Errorf("fault pod %s running %s: %w\nstdout: %s\nstderr: %s", pod, strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout, nil
}
