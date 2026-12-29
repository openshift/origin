package networking

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/origin/test/extended/kubevirt"
	exutil "github.com/openshift/origin/test/extended/util"
	"github.com/openshift/origin/test/extended/util/image"

	kapiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	remoteexec "k8s.io/client-go/util/exec"
	"k8s.io/klog/v2"
	kubectlexec "k8s.io/kubectl/pkg/cmd/exec"
	podutils "k8s.io/kubernetes/pkg/api/v1/pod"
	e2e "k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	frameworkpod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
	admissionapi "k8s.io/pod-security-admission/api"
	"k8s.io/utils/ptr"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
)

const (
	egressFWTestPod   = "egressfirewall"
	egressFWE2E       = "egress-firewall-e2e"
	wcEgressFWE2E     = "wildcard-egress-firewall-e2e"
	noEgressFWE2E     = "no-egress-firewall-e2e"
	egressFWTestImage = "registry.k8s.io/e2e-test-images/agnhost:2.66.1"
	oVNKManifest      = "ovnk-egressfirewall-test.yaml"
	oVNKWCManifest    = "ovnk-egressfirewall-wildcard-test.yaml"
)

var _ = g.Describe("[sig-network][Feature:EgressFirewall]", func() {

	egFwoc := exutil.NewCLIWithPodSecurityLevel(egressFWE2E, admissionapi.LevelPrivileged)
	egFwf := egFwoc.KubeFramework()
	mgmtFw := e2e.NewDefaultFramework("mgmt-framework")
	mgmtFw.SkipNamespaceCreation = true

	InOVNKubernetesContext(
		func() {
			g.It("should ensure egressfirewall is created", func() {
				doEgressFwTest(egFwf, mgmtFw, egFwoc, oVNKManifest, true, false)
			})
		},
	)

	noegFwoc := exutil.NewCLIWithPodSecurityLevel(noEgressFWE2E, admissionapi.LevelBaseline)
	g.It("egressFirewall should have no impact outside its namespace", func(specCtx g.SpecContext) {
		egFwoc.SkipNamespaceDumpOnFailure()
		noegFwoc.SkipNamespaceDumpOnFailure()
		ctx := klog.NewContext(specCtx, logr.Discard())
		network, err := egFwoc.AdminConfigClient().ConfigV1().Networks().Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			e2e.Failf("could not read the cluster network configuration")
		}
		// Use the same guard as InOVNKubernetesContext while keeping the registered test name.
		if network.Spec.NetworkType != OVNKubernetesPluginName {
			e2eskipper.Skipf("Not using ovn-kubernetes")
		}

		nodes, err := egFwf.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			e2e.Failf("could not list nodes for the EgressFirewall fixture")
		}
		candidates := egressFirewallFixtureNodes(nodes.Items)
		if len(candidates) < 2 {
			e2eskipper.Skipf("EgressFirewall fixture requires two ready, schedulable nodes (found %d)", len(candidates))
		}
		clientNode, serverNode := candidates[0], candidates[1]

		g.By("starting an HTTP fixture on a separate node")
		destination, err := egressFirewallNodeAddress(serverNode, network)
		expectNoError(err)
		port := 9900 + rand.IntN(100)
		url := fmt.Sprintf("http://%s/", net.JoinHostPort(destination.Addr().String(), fmt.Sprint(port)))
		response := egFwf.Namespace.Name
		clients := []struct {
			role string
			cli  *exutil.CLI
		}{
			{role: "protected", cli: egFwoc},
			{role: "control", cli: noegFwoc},
		}
		for _, client := range clients {
			f := client.cli.KubeFramework()
			// Clear the project node selector so it cannot override explicit placement.
			_, err := f.ClientSet.CoreV1().Namespaces().Patch(ctx, f.Namespace.Name, types.MergePatchType,
				[]byte(`{"metadata":{"annotations":{"openshift.io/node-selector":""}}}`), metav1.PatchOptions{})
			if err != nil {
				e2e.Failf("could not configure node placement in the %s namespace", client.role)
			}
		}
		serverPod := &kapiv1.Pod{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "egress-firewall-server-"},
			Spec: kapiv1.PodSpec{
				// HostNetwork lets the fixture listener serve on the selected node's InternalIP.
				// The test verifies this address is outside the pod and service CIDRs and
				// targets it in the EgressFirewall assertion. A hostPort-only equivalent
				// for this assertion remains unverified.
				// This Pod is created in the spec-owned EgressFirewall test namespace.
				// Its spec leaves privileged mode, hostPID, and hostIPC off and disables
				// service account token automount.
				HostNetwork:                  true,
				AutomountServiceAccountToken: ptr.To(false),
				RestartPolicy:                kapiv1.RestartPolicyNever,
				Containers: []kapiv1.Container{{
					Name:  "http",
					Image: image.LocationFor(egressFWTestImage),
					// Route every request to a fixed response with the fixture identity.
					Command: []string{"/agnhost", "netexec", fmt.Sprintf("--http-port=%d", port),
						"--udp-port=-1", "--http-override=/echo?msg=" + response},
					Ports: []kapiv1.ContainerPort{{ContainerPort: int32(port)}},
					ReadinessProbe: &kapiv1.Probe{ProbeHandler: kapiv1.ProbeHandler{
						HTTPGet: &kapiv1.HTTPGetAction{Host: destination.Addr().String(), Port: intstr.FromInt(port)},
					}},
				}},
			},
		}
		frameworkpod.SetNodeAffinity(&serverPod.Spec, serverNode.Name)
		server, err := egFwf.ClientSet.CoreV1().Pods(egFwf.Namespace.Name).Create(ctx, serverPod, metav1.CreateOptions{})
		if err != nil {
			e2e.Failf("could not create the HTTP fixture pod")
		}
		waitForEgressFirewallFixtureReady(ctx, egFwf, server.Name, "HTTP fixture")

		const clientPod = "egress-firewall-client"
		g.By("starting the protected and control clients on the same node")
		for _, client := range clients {
			f := client.cli.KubeFramework()
			pod := newEgressFirewallClientPod(clientPod)
			frameworkpod.SetNodeAffinity(&pod.Spec, clientNode.Name)
			if _, err := f.ClientSet.CoreV1().Pods(f.Namespace.Name).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				e2e.Failf("could not create the %s client pod", client.role)
			}
			waitForEgressFirewallFixtureReady(ctx, f, clientPod, client.role+" client")
		}
		g.By("checking baseline connectivity to the fixture from both namespaces")
		for _, client := range clients {
			o.Eventually(ctx, func(ctx context.Context) error {
				return checkEgressFirewallFixture(ctx, client.cli, clientPod, url, response, false)
			}).WithTimeout(30*time.Second).WithPolling(time.Second).Should(o.Succeed(), "EgressFirewall fixture baseline failed for the %s client", client.role)
		}

		g.By("applying a destination-specific deny in the protected namespace")
		policies := egFwf.DynamicClient.Resource(schema.GroupVersionResource{
			Group: "k8s.ovn.org", Version: "v1", Resource: "egressfirewalls",
		}).Namespace(egFwf.Namespace.Name)
		const policy = "default"
		manifest := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "k8s.ovn.org/v1",
			"kind":       "EgressFirewall",
			"metadata":   map[string]any{"name": policy},
			"spec": map[string]any{
				"egress": []any{map[string]any{
					"type": "Deny",
					"to":   map[string]any{"cidrSelector": destination.String()},
				}},
			},
		}}
		createCtx, cancelCreate := context.WithTimeout(ctx, 30*time.Second)
		_, err = policies.Create(createCtx, manifest, metav1.CreateOptions{})
		cancelCreate()
		if err != nil {
			e2e.Failf("could not create the destination-specific EgressFirewall")
		}
		statusCtx, cancelStatus := context.WithTimeout(ctx, 30*time.Second)
		defer cancelStatus()
		o.Eventually(statusCtx, func(ctx context.Context) (bool, error) {
			firewall, err := policies.Get(ctx, policy, metav1.GetOptions{})
			if err != nil {
				return false, errors.New("could not read EgressFirewall status")
			}
			status, _, err := unstructured.NestedString(firewall.Object, "status", "status")
			if err != nil {
				return false, errors.New("invalid EgressFirewall status")
			}
			return status == "EgressFirewall Rules applied", nil
		}).WithPolling(time.Second).Should(o.BeTrue(), "EgressFirewall did not report its rules applied")

		g.By("checking that the firewall blocks the protected namespace only")
		o.Eventually(ctx, func(ctx context.Context) error {
			return checkEgressFirewallFixture(ctx, egFwoc, clientPod, url, response, true)
		}).WithTimeout(30*time.Second).WithPolling(time.Second).MustPassRepeatedly(2).Should(o.Succeed(), "EgressFirewall did not block the protected client")
		expectNoError(checkEgressFirewallFixture(ctx, noegFwoc, clientPod, url, response, false), "control client lost access after applying EgressFirewall")
	})
})

func egressFirewallFixtureNodes(nodes []kapiv1.Node) []*kapiv1.Node {
	var preferred, fallback []*kapiv1.Node
	for i := range nodes {
		node := &nodes[i]
		if node.Spec.Unschedulable || !e2enode.IsConditionSetAsExpectedSilent(node, kapiv1.NodeReady, true) ||
			slices.ContainsFunc(node.Status.Conditions, func(condition kapiv1.NodeCondition) bool {
				return condition.Type == kapiv1.NodeNetworkUnavailable && condition.Status == kapiv1.ConditionTrue
			}) || slices.ContainsFunc(node.Spec.Taints, func(taint kapiv1.Taint) bool {
			return taint.Effect == kapiv1.TaintEffectNoSchedule || taint.Effect == kapiv1.TaintEffectNoExecute
		}) {
			continue
		}
		_, master := node.Labels["node-role.kubernetes.io/master"]
		_, controlPlane := node.Labels["node-role.kubernetes.io/control-plane"]
		_, infra := node.Labels["node-role.kubernetes.io/infra"]
		if !master && !controlPlane && !infra {
			preferred = append(preferred, node)
		} else {
			fallback = append(fallback, node)
		}
	}
	if len(preferred) >= 2 {
		return preferred
	}
	return append(preferred, fallback...)
}

// Use the node's primary network instead of a pod IP or a Service. With the
// clients on a different node, the connection must leave their pod network.
func egressFirewallNodeAddress(node *kapiv1.Node, network *configv1.Network) (netip.Prefix, error) {
	var podNetworks, serviceNetworks []netip.Prefix
	for _, entry := range network.Status.ClusterNetwork {
		prefix, err := netip.ParsePrefix(entry.CIDR)
		if err != nil {
			return netip.Prefix{}, errors.New("invalid cluster pod network for the EgressFirewall fixture")
		}
		podNetworks = append(podNetworks, prefix)
	}
	for _, cidr := range network.Status.ServiceNetwork {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return netip.Prefix{}, errors.New("invalid cluster service network for the EgressFirewall fixture")
		}
		serviceNetworks = append(serviceNetworks, prefix)
	}
	if len(podNetworks) == 0 || len(serviceNetworks) == 0 {
		return netip.Prefix{}, errors.New("cannot validate the EgressFirewall fixture address because pod or service CIDRs are missing")
	}
	for _, candidate := range node.Status.Addresses {
		addr, err := netip.ParseAddr(candidate.Address)
		if candidate.Type != kapiv1.NodeInternalIP || err != nil || addr.BitLen() != podNetworks[0].Addr().BitLen() {
			continue
		}
		for _, prefix := range append(podNetworks, serviceNetworks...) {
			if prefix.Contains(addr) {
				return netip.Prefix{}, errors.New("EgressFirewall fixture address overlaps a cluster pod or service CIDR")
			}
		}
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	return netip.Prefix{}, errors.New("no EgressFirewall fixture InternalIP matches the primary pod network family")
}

func waitForEgressFirewallFixtureReady(ctx context.Context, f *e2e.Framework, name, role string) {
	ctx, cancel := context.WithTimeout(ctx, podStartTimeout)
	defer cancel()
	pods := f.ClientSet.CoreV1().Pods(f.Namespace.Name)
	o.Eventually(ctx, func(ctx context.Context) error {
		pod, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return errors.New("could not read pod readiness")
		}
		switch pod.Status.Phase {
		case kapiv1.PodFailed, kapiv1.PodSucceeded:
			return o.StopTrying("pod terminated before becoming ready")
		case kapiv1.PodRunning:
			if podutils.IsPodReady(pod) {
				return nil
			}
			return errors.New("pod is running but its readiness check has not passed")
		default:
			return errors.New("pod is not yet running")
		}
	}).WithPolling(time.Second).Should(o.Succeed(), "the %s pod did not become ready", role)
}

func checkEgressFirewallFixture(ctx context.Context, cli *exutil.CLI, pod, url, response string, wantBlocked bool) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// Keep the command, response body, and raw errors out of test logs.
	ctx = klog.NewContext(ctx, logr.Discard())
	command := []string{"curl", "-q", "--noproxy", "*", "--globoff", "--silent", "--show-error", "--fail",
		"--connect-timeout", "3", "--max-time", "5", "--write-out", "\n%{num_connects}", url}
	req := cli.KubeClient().CoreV1().RESTClient().Post().Resource("pods").Namespace(cli.Namespace()).Name(pod).SubResource("exec").
		VersionedParams(&kapiv1.PodExecOptions{Container: pod + "-container", Command: command, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	var stdout bytes.Buffer
	err := (&kubectlexec.DefaultRemoteExecutor{}).ExecuteWithContext(ctx, req.URL(), cli.UserConfig(), nil, &stdout, io.Discard, false, nil)
	return egressFirewallProbeResult(stdout.String(), err, response, wantBlocked)
}

func egressFirewallProbeResult(stdout string, err error, response string, wantBlocked bool) error {
	output := strings.TrimSpace(stdout)
	lastNewline := strings.LastIndexByte(output, '\n')
	responseMatched := lastNewline >= 0 && output[:lastNewline] == response
	connections := output[lastNewline+1:]
	if !wantBlocked && err == nil && responseMatched && connections == "1" {
		return nil
	}
	exitCode := 0
	var exitErr remoteexec.ExitError
	if err != nil {
		if !errors.As(err, &exitErr) {
			return errors.New("could not complete curl in the fixture client")
		}
		exitCode = exitErr.ExitStatus()
	}
	// OVN drops denied traffic. A timeout after connecting is a probe failure.
	if wantBlocked && exitCode == 28 && output == "0" {
		return nil
	}
	if connections != "0" && connections != "1" {
		connections = "unknown"
	}
	return fmt.Errorf("curl exit code %d, TCP connections %s, expected response matched: %t", exitCode, connections, responseMatched)
}

var _ = g.Describe("[sig-network][OCPFeatureGate:DNSNameResolver][Feature:EgressFirewall]", func() {
	// When OVNKubernetes subnet and coredns-ocp-dnsnameresolver plugins are enabled.
	// coredns-ocp-dnsnameresolver plugin is a TechPreview feature.
	// TODO:
	// - Merge this section with main section when feature is GA.
	// - Merge oVNKManifest & oVNKWCManifest contents.
	// - Update doEgressFwTest and sendEgressFwTraffic functions.
	wcEgFwOc := exutil.NewCLIWithPodSecurityLevel(wcEgressFWE2E, admissionapi.LevelPrivileged)
	wcEgFwF := wcEgFwOc.KubeFramework()
	mgmtFramework := e2e.NewDefaultFramework("mgmt-framework")
	mgmtFramework.SkipNamespaceCreation = true
	InOVNKubernetesContext(
		func() {
			g.It("should ensure egressfirewall with wildcard dns rules is created", func() {
				doEgressFwTest(wcEgFwF, mgmtFramework, wcEgFwOc, oVNKWCManifest, true, true)
			})
		},
	)
})

func doEgressFwTest(f *e2e.Framework, mgmtFw *e2e.Framework, oc *exutil.CLI, manifest string, nodeSelectorSupport, checkWildcard bool) error {
	g.By("creating test pod")
	o.Expect(createTestEgressFw(f, egressFWTestPod)).To(o.Succeed())

	// Skip EgressFw test if we cannot reach to external servers
	if !checkConnectivityToExternalHost(f, oc, egressFWTestPod) {
		e2e.Logf("Skip doing egress firewall")
		deleteTestEgressFw(f)
		return nil
	}
	g.By("creating an egressfirewall object")
	egFwYaml := exutil.FixturePath("testdata", "egress-firewall", manifest)

	g.By(fmt.Sprintf("calling oc create -f %s", egFwYaml))
	err := oc.AsAdmin().Run("create").Args("-f", egFwYaml).Execute()
	o.Expect(err).NotTo(o.HaveOccurred(), "created egress-firewall object")

	g.By("waiting for egressfirewall rules to be applied successfully")
	// Fetch the name of the egressfirewall object. As there can be only
	// one egressfirewall object per namespace, we can use the first one.
	egfwName, err := oc.AsAdmin().Run("get").Args("egressfirewall", "-o", "jsonpath={.items[0].metadata.name}").Output()
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get egressfirewall object")

	// Start polling for the egressfirewall rules to be applied successfully
	// with a 1 second initial delay.
	err = wait.PollUntilContextTimeout(context.TODO(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		out, err := oc.AsAdmin().Run("get").Args("egressfirewall", egfwName, "-o", "jsonpath={.status.status}").Output()
		if err != nil {
			return false, nil
		}
		return strings.Contains(out, "EgressFirewall Rules applied"), nil
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to wait for egressfirewall rules to be applied successfully")

	o.Expect(sendEgressFwTraffic(f, mgmtFw, oc, egressFWTestPod, nodeSelectorSupport, checkWildcard)).To(o.Succeed())

	g.By("deleting test pod")
	deleteTestEgressFw(f)
	return err
}

func waitForSuccessfulPodCurl(ctx context.Context, oc *exutil.CLI, pod, url string) error {
	lastRequestStderr := ""
	lastRequestExitCode := 0

	// EgressFirewall status can be updated before its DNS address sets are populated.
	err := wait.PollUntilContextTimeout(ctx, 1*time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		var err error
		_, lastRequestStderr, err = oc.Run("exec").Args(pod, "--", "curl", "-q", "-sS", "-I", "-m15", url).Outputs()
		if err == nil {
			return true, nil
		}

		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return false, fmt.Errorf("unexpected oc exec or curl failure for %s: %w", url, err)
		}
		lastRequestExitCode = exitErr.ExitCode()
		switch lastRequestExitCode {
		case 5, 6, 7, 28:
			return false, nil
		default:
			return false, fmt.Errorf("unexpected oc exec or curl failure for %s with exit code %d: %s", url, lastRequestExitCode, lastRequestStderr)
		}
	})
	if err != nil {
		return fmt.Errorf("curl to %s did not succeed; last exit code: %d; last stderr: %s: %w", url, lastRequestExitCode, lastRequestStderr, err)
	}
	return nil
}

func sendEgressFwTraffic(f *e2e.Framework, mgmtFw *e2e.Framework, oc *exutil.CLI, pod string, nodeSelectorSupport, checkWildcard bool) error {
	infra, err := oc.AdminConfigClient().ConfigV1().Infrastructures().Get(context.Background(), "cluster", metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get cluster-wide infrastructure")

	if platformSupportICMP(infra.Status.PlatformStatus.Type, mgmtFw) {
		// Test ICMP / Ping to Cloudfare DNS IP (1.1.1.1) should fail
		// because there is no allow cidr match for 1.1.1.1
		g.By("sending traffic that does not match allow cidr rule")
		out := ""
		err := wait.PollUntilContextTimeout(context.TODO(), 1*time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
			var err error
			out, err = oc.Run("exec").Args(pod, "--", "ping", "-c", "1", "1.1.1.1").Output()
			if err == nil {
				return false, nil
			}
			return true, nil
		})
		expectNoError(err, "ping to 1.1.1.1 should fail: %s", out)

		// Test ICMP / Ping to Google’s DNS IP (8.8.8.8) should pass
		// because we have allow cidr rule for 8.8.8.8
		g.By("sending traffic that matches allow cidr rule")
		err = wait.PollUntilContextTimeout(context.TODO(), 1*time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
			_, err := oc.Run("exec").Args(pod, "--", "ping", "-c", "1", "8.8.8.8").Output()
			if err != nil {
				return false, nil
			}
			return true, nil
		})
		expectNoError(err, "ping to 8.8.8.8 should pass")
	}
	// Test curl to redhat.com should pass
	// because we have allow dns rule for redhat.com.
	g.By("sending traffic that matches allow dns rule")
	expectNoError(waitForSuccessfulPodCurl(context.TODO(), oc, pod, "https://redhat.com"))

	// Test curl to amazon.com should pass
	// because we have allow dns rule for amazon.com
	g.By("sending traffic that matches allow dns rule")
	expectNoError(waitForSuccessfulPodCurl(context.TODO(), oc, pod, "https://amazon.com"))

	if checkWildcard {
		// Test curl to `www.google.com` and `translate.google.com` should pass
		// because we have allow dns rule for `*.google.com`.
		g.By("sending traffic to `www.google.com` that matches allow dns rule for `*.google.com`")
		expectNoError(waitForSuccessfulPodCurl(context.TODO(), oc, pod, "https://www.google.com"))

		g.By("sending traffic to `translate.google.com` that matches allow dns rule for `*.google.com`")
		expectNoError(waitForSuccessfulPodCurl(context.TODO(), oc, pod, "https://translate.google.com"))
	}

	// Test curl to www.redhat.com should fail
	// because we don't have allow dns rule for www.redhat.com
	g.By("sending traffic that does not match allow dns rule")
	lastRequestStderr := ""
	lastRequestExitCode := 0
	var lastRequestErr error
	err = wait.PollUntilContextTimeout(context.TODO(), 1*time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		_, lastRequestStderr, lastRequestErr = oc.Run("exec").Args(pod, "--", "curl", "-q", "-sS", "-I", "-m15", "https://www.redhat.com").Outputs()
		if lastRequestErr == nil {
			return false, nil
		}

		var exitErr *exec.ExitError
		if !errors.As(lastRequestErr, &exitErr) {
			return false, lastRequestErr
		}
		lastRequestExitCode = exitErr.ExitCode()
		switch lastRequestExitCode {
		case 5, 6, 7, 28:
			return true, nil
		default:
			return false, fmt.Errorf("unexpected oc exec or curl failure with exit code %d: %s", lastRequestExitCode, lastRequestStderr)
		}
	})
	expectNoError(err, "curl to www.redhat.com should fail; last exit code: %d; last stderr: %s", lastRequestExitCode, lastRequestStderr)

	if nodeSelectorSupport {
		// Access to control plane nodes should work
		g.By("sending traffic to control plane nodes should work")
		nodes, err := oc.AdminKubeClient().CoreV1().Nodes().List(context.TODO(),
			metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/control-plane"})
		expectNoError(err)
		for _, node := range nodes.Items {
			var nodeIP string
			for _, ip := range node.Status.Addresses {
				if ip.Type == kapiv1.NodeInternalIP && len(ip.Address) > 0 {
					nodeIP = ip.Address
					break
				}
			}
			o.Expect(len(nodeIP)).NotTo(o.BeZero())
			hostPort := net.JoinHostPort(nodeIP, "6443")
			url := fmt.Sprintf("https://%s", hostPort)
			_, err = oc.Run("exec").Args(pod, "--", "curl", "-q", "-s", "-I", "-m15", "-k", url).Output()
			expectNoError(err)
		}
	}
	return nil
}

func checkConnectivityToExternalHost(f *e2e.Framework, oc *exutil.CLI, pod string) bool {
	g.By("executing a successful access to external internet")
	_, err := oc.Run("exec").Args(pod, "--", "curl", "-q", "-s", "-I", "-m5", "http://www.google.com:80").Output()
	if err != nil {
		e2e.Logf("Unable to connect/talk to the internet: %v", err)
		return false
	}
	return true
}

func createTestEgressFw(f *e2e.Framework, pod string) error {
	makeNamespaceScheduleToAllNodes(f)

	var nodes *kapiv1.Node
	var err error
	nodes, _, err = findAppropriateNodes(f, DIFFERENT_NODE)
	if err != nil {
		return err
	}
	err = launchTestEgressFwPod(f, nodes.Name, pod)
	expectNoError(err)

	_, err = waitForTestEgressFwPod(f, pod)
	expectNoError(err)
	return nil
}

func deleteTestEgressFw(f *e2e.Framework) error {
	var zero int64
	pod := egressFWTestPod
	err := f.ClientSet.CoreV1().Pods(f.Namespace.Name).Delete(context.Background(), pod, metav1.DeleteOptions{GracePeriodSeconds: &zero})
	return err
}

func launchTestEgressFwPod(f *e2e.Framework, nodeName string, podName string) error {
	pod := newEgressFirewallClientPod(podName)
	pod.Spec.NodeName = nodeName
	_, err := f.ClientSet.CoreV1().Pods(f.Namespace.Name).Create(context.Background(), pod, metav1.CreateOptions{})
	return err
}

func newEgressFirewallClientPod(podName string) *kapiv1.Pod {
	contName := fmt.Sprintf("%s-container", podName)
	return &kapiv1.Pod{
		TypeMeta: metav1.TypeMeta{
			Kind: "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: podName,
		},
		Spec: kapiv1.PodSpec{
			Containers: []kapiv1.Container{
				{
					Name:    contName,
					Image:   image.LocationFor(egressFWTestImage),
					Command: []string{"sleep", "1000"},
				},
			},
			RestartPolicy: kapiv1.RestartPolicyNever,
		},
	}
}

func waitForTestEgressFwPod(f *e2e.Framework, podName string) (string, error) {
	podIP := ""
	err := frameworkpod.WaitForPodCondition(context.TODO(), f.ClientSet, f.Namespace.Name, podName, "running", podStartTimeout, func(pod *kapiv1.Pod) (bool, error) {
		podIP = pod.Status.PodIP
		return (podIP != "" && pod.Status.Phase != kapiv1.PodPending), nil
	})
	return podIP, err
}

func platformSupportICMP(platformType configv1.PlatformType, framework *e2e.Framework) bool {
	switch platformType {
	// Azure has security rules to prevent icmp response from outside the cluster by default
	case configv1.AzurePlatformType:
		return false
	case configv1.KubevirtPlatformType:
		kubevirt.SetMgmtFramework(framework)
		isAzure, err := kubevirt.MgmtClusterIsType(framework, configv1.AzurePlatformType)
		expectNoError(err)
		return !isAzure
	default:
		return true
	}
}
